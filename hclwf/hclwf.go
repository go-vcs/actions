// Package hclwf reads a workflow written in HCL, the native workflow format of
// go-vcs, into the same model the YAML parser of package workflow produces.
//
// It does not evaluate HCL. The HCL text is parsed with hclsyntax, the syntax
// tree is walked into a YAML node tree (the schema of the format is the
// mapping from block and attribute names to workflow keys, in build.go), and
// workflow.ParseNode validates that tree with the very code that validates a
// YAML document. Two front ends, one set of rules: a workflow cannot be valid
// in one format and invalid in the other.
//
// Bounds wrap hashicorp/hcl/v2, which has none: a size cap and an ALLOW-LIST of
// the grammar a workflow needs (scan.go) run on hclsyntax's own tokens before
// hcl.ParseConfig, which never sees anything outside the subset; then one work
// budget per document (budget.go) is charged before every step of the walk.
package hclwf

import (
	"bytes"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-vcs/actions/workflow"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

// Limits bounds what an HCL workflow may cost. Zero fields take the defaults.
type Limits struct {
	MaxBytes   int           // size of the text (default 128 KiB: three times the largest of the 403 workflows of the corpus; the lexer alone allocates ~0.5 KiB a byte)
	MaxNesting int           // depth weight of the allow-list scan: frames, operators, chained steps (default 32)
	MaxTime    time.Duration // deadline of one parse (default 2 s); an overrun is an error even if the parse finished
	Workflow   workflow.Limits

	// Now is the clock the deadline is read from (default time.Now); tests
	// replace it to make an overrun deterministic.
	Now func() time.Time
}

// DefaultLimits are applied to zero fields.
func DefaultLimits() Limits {
	return Limits{MaxBytes: 128 << 10, MaxNesting: 32, MaxTime: 2 * time.Second}
}

func (l Limits) withDefaults() Limits {
	d := DefaultLimits()
	if l.MaxBytes <= 0 {
		l.MaxBytes = d.MaxBytes
	}
	if l.MaxNesting <= 0 {
		l.MaxNesting = d.MaxNesting
	}
	if l.MaxTime <= 0 {
		l.MaxTime = d.MaxTime
	}
	return l
}

// Error is a parse error with a position. Its text names keys and kinds, never
// a value taken from the document.
type Error struct {
	Line, Col int
	Msg       string
}

func (e *Error) Error() string {
	if e.Line > 0 {
		return fmt.Sprintf("hclwf: line %d: %s", e.Line, e.Msg)
	}
	return "hclwf: " + e.Msg
}

const maxErrMsg = 160

func newError(line, col int, msg string) *Error {
	if len(msg) > maxErrMsg {
		cut := maxErrMsg
		for cut > 0 && !utf8.RuneStart(msg[cut]) {
			cut--
		}
		msg = msg[:cut] + "..."
	}
	return &Error{Line: line, Col: col, Msg: msg}
}

// Parse reads one HCL workflow. The text holds exactly one workflow block.
func Parse(data []byte, lim Limits) (*workflow.Workflow, error) {
	w, _, err := run(data, lim)
	return w, err
}

// run is Parse that also returns the budget, whose counters the under-charging
// test reads. It is the only place a budget is made.
func run(data []byte, lim Limits) (w *workflow.Workflow, bud *budget, err error) {
	lim = lim.withDefaults()
	bud = newBudget(len(data), lim.MaxTime, lim.Now)
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(*Error); ok { // a refusal of the walk (budget, depth)
				w, err = nil, e
				return
			}
			w, err = nil, newError(0, 0, "internal error while reading the document")
		}
	}()
	if len(data) > lim.MaxBytes {
		return nil, bud, newError(0, 0, fmt.Sprintf("document larger than %d bytes", lim.MaxBytes))
	}
	// YAML reads a CRLF line break as one LF; so does this, or a heredoc of a
	// file checked out on Windows would hold a "\r" the YAML model does not
	data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	bud.must(len(data)) // the lexing and the parse below are linear in the text
	if pos, why := scan(data, lim.MaxNesting, bud); why != "" {
		return nil, bud, newError(lineOf(data, pos), 0, why)
	}
	file, diags := hclsyntax.ParseConfig(data, "workflow.hcl", hcl.InitialPos)
	if diags.HasErrors() {
		return nil, bud, diagError(diags)
	}
	body := file.Body.(*hclsyntax.Body) // hclsyntax.ParseConfig always returns one; run recovers if it ever did not
	// the second fence is as deep as the scan lets a document be: an expression
	// of MaxNesting under the blocks that hold it (scan.go bounds those apart)
	b := &builder{src: data, bud: bud, maxDepth: lim.MaxNesting + maxBlocks}
	root, err := b.document(body)
	if err != nil {
		return nil, bud, err
	}
	cl := bud.clamp(lim.Workflow)
	w, err = workflow.ParseNode(root, len(data), cl)
	if err != nil {
		if bud.clampedBelow(lim.Workflow, cl) && strings.Contains(err.Error(), "after alias expansion") {
			// the bound that stopped it is this document's work budget, and
			// HCL has no aliases: do not answer in the words of the YAML layer
			return nil, bud, newError(0, 0, "work budget exhausted: the strings of the document cost more than its size pays for")
		}
		return nil, bud, err
	}
	if err := bud.finish(); err != nil {
		return nil, bud, err
	}
	return w, bud, nil
}

func lineOf(data []byte, pos int) int {
	line := 1
	for i := 0; i < pos && i < len(data); i++ {
		if data[i] == '\n' {
			line++
		}
	}
	return line
}

// diagError reports the first error diagnostic: its summary and position, not
// its detail, which may quote the document.
func diagError(diags hcl.Diagnostics) error {
	for _, d := range diags {
		if d.Severity != hcl.DiagError {
			continue
		}
		line, col := 0, 0
		if d.Subject != nil {
			line, col = d.Subject.Start.Line, d.Subject.Start.Column
		}
		return newError(line, col, "invalid HCL: "+d.Summary)
	}
	return newError(0, 0, "invalid HCL")
}
