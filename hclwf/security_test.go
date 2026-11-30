package hclwf

// Security regressions of the stacked review of the HCL front end. Every bomb
// asserts a REFUSAL that costs little: an input refused only after the stack or
// the memory was spent fails here. The shapes run in a child process under
// GOMEMLIMIT with Go's default stack limit and a time bound, because a stack
// overflow is a fatal error no recover sees.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/actions/workflow"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"gopkg.in/yaml.v3"
)

func secDoc(cond string) []byte {
	return []byte("workflow \"w\" {\n  on \"push\" {}\n  job \"a\" {\n    runs_on = \"x\"\n    if = " + cond + "\n    step { run = \"true\" }\n  }\n}\n")
}

// secShape is the document of one bomb, at most the 256 KiB default cap.
func secShape(which string) []byte {
	const n = 120000
	switch which {
	case "unary":
		return secDoc(strings.Repeat("!", n) + "x")
	case "unary-minus":
		return secDoc(strings.Repeat("-", n) + "1")
	case "unary-then-index":
		// the run of operators is still pending when the index opens
		return secDoc(strings.Repeat("!!!!!!!!(x)[", n/12) + "x")
	case "ternary":
		return secDoc(strings.Repeat("x?x:", n/4) + "x")
	case "ternary-true-branch":
		return secDoc(strings.Repeat("x?", n/2) + "x")
	case "ternary-across-newlines":
		return secDoc("[" + strings.Repeat("x ?\n", n/4) + "x")
	case "heredoc-unicode-tag":
		// a hand-written pre-scan did not know <<É as a heredoc
		var sb strings.Builder
		for i := 0; i < 400; i++ {
			sb.WriteString(strings.Repeat("[", 60))
			sb.WriteString("<<É\n" + strings.Repeat("]", 60) + "\nÉ\n,")
		}
		return secDoc(sb.String())
	case "string-newline":
		return secDoc("\"\n\" " + strings.Repeat("[", n))
	case "template-if":
		return secDoc("\"" + strings.Repeat("%{if x}", n/8) + "\"")
	case "template-for":
		return secDoc("\"" + strings.Repeat("%{~ for x in y}", n/16) + "\"")
	case "interp":
		// the worst case of the lexer itself, which allocates per token and
		// diagnostic: a text at the cap made of nothing else
		return secDoc("\"" + strings.Repeat("${", 126000) + "\"")
	case "paren":
		return secDoc(strings.Repeat("(", n))
	case "call":
		return secDoc(strings.Repeat("f(", n/2))
	case "object":
		return secDoc(strings.Repeat("{a=", n/3))
	}
	return nil
}

var secShapes = []string{
	"unary", "unary-minus", "unary-then-index", "ternary", "ternary-true-branch",
	"ternary-across-newlines", "heredoc-unicode-tag", "string-newline",
	"template-if", "template-for", "interp", "paren", "call", "object",
}

// secMeasure runs Parse on its own goroutine and returns the error, the bytes
// allocated and the stack the goroutine grew.
func secMeasure(data []byte) (err error, alloc uint64, stack uint64, dur time.Duration) {
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	t0 := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err = Parse(data, Limits{})
		var m runtime.MemStats
		runtime.ReadMemStats(&m) // still on the grown stack
		stack = m.StackInuse
	}()
	<-done
	dur = time.Since(t0)
	runtime.ReadMemStats(&b)
	if stack > a.StackInuse {
		stack -= a.StackInuse
	} else {
		stack = 0
	}
	return err, b.TotalAlloc - a.TotalAlloc, stack, dur
}

func TestSecHelper(t *testing.T) {
	which := os.Getenv("HCLWF_SEC_HELPER")
	if which == "" {
		t.Skip("helper of the bomb tests")
	}
	err, alloc, stack, dur := secMeasure(secShape(which))
	fmt.Printf("SEC-RESULT nested=%v stackKiB=%d allocMiB=%d timeMs=%d err=%v\n",
		err != nil && strings.Contains(err.Error(), "nested deeper"), stack>>10, alloc>>20, dur.Milliseconds(), err)
}

// Bounds the bombs must stay under: the parser must not have recursed (a
// refusal before hclsyntax runs grows no stack), nor allocated beyond what the
// lexer spends on a 256 KiB text (measured 150 MiB for 126000 "${": linear in
// the cap, under the 512 MiB GOMEMLIMIT of the child).
const (
	secMaxStackKiB = 1024
	secMaxAllocMiB = 256
	secMaxTime     = 5 * time.Second
)

func TestRecursionRefusedBeforeTheParser(t *testing.T) {
	for _, which := range secShapes {
		t.Run(which, func(t *testing.T) {
			data := secShape(which)
			if len(data) > DefaultLimits().MaxBytes {
				t.Fatalf("shape of %d bytes is over the cap: the test would measure nothing", len(data))
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSecHelper$", "-test.v")
			cmd.Env = append(os.Environ(), "HCLWF_SEC_HELPER="+which, "GOMEMLIMIT=512MiB")
			outb, cerr := cmd.CombinedOutput()
			out := string(outb)
			line := ""
			if i := strings.Index(out, "SEC-RESULT"); i >= 0 {
				line = strings.SplitN(out[i:], "\n", 2)[0]
			} else if i := strings.Index(out, "goroutine stack exceeds"); i >= 0 {
				line = strings.SplitN(out[i:], "\n", 2)[0]
			}
			t.Logf("%d bytes: %s", len(data), line)
			if cerr != nil || !strings.Contains(line, "nested=true") {
				t.Fatalf("the process died or did not refuse as too deep (%v): %s", cerr, line)
			}
			var kib, mib, ms int
			fmt.Sscanf(line[strings.Index(line, "stackKiB="):], "stackKiB=%d allocMiB=%d timeMs=%d", &kib, &mib, &ms)
			if kib > secMaxStackKiB {
				t.Errorf("stack grew %d KiB (bound %d) before the refusal", kib, secMaxStackKiB)
			}
			if mib > secMaxAllocMiB {
				t.Errorf("allocated %d MiB (bound %d) before the refusal", mib, secMaxAllocMiB)
			}
			if time.Duration(ms)*time.Millisecond > secMaxTime {
				t.Errorf("took %d ms (bound %v)", ms, secMaxTime)
			}
		})
	}
}

// The bound must not refuse documents a person writes: long chains and many
// items at one level are not nesting.
func TestDepthBoundAcceptsFlatDocuments(t *testing.T) {
	flat := map[string]string{
		"not-and-chain":      strings.Repeat("!a && ", 300) + "!a",
		"minus-chain":        strings.Repeat("a - ", 300) + "a",
		"minus-unary":        "1 - -1 - -1 - -1 - -1",
		"product":            strings.Repeat("a * ", 300) + "a",
		"tuple-of-ternaries": "[" + strings.Repeat("a ? b : c, ", 300) + "a ? b : c]",
		"ternaries-in-body":  "{\n" + strings.Repeat("k = a ? b : c\n", 300) + "}",
		"strings":            strings.Repeat(`"a" == "b" || `, 300) + "true",
		"directives":         `"` + strings.Repeat("%{if x}y%{endif}", 300) + `"`,
	}
	for name, src := range flat {
		if pos, deep := tooDeep([]byte("x = "+src+"\n"), DefaultLimits().MaxNesting); deep {
			t.Errorf("%s refused at byte %d", name, pos)
		}
	}
}

// What the bound counts, one case per token kind that makes the parser recurse.
func TestDepthBoundCounts(t *testing.T) {
	deep := func(s string, max int) bool { _, d := tooDeep([]byte(s), max); return d }
	cases := []struct {
		name string
		src  string
		max  int
		deep bool
	}{
		{"bang run", "x = !!!!x", 3, true},
		{"bang run at the bound", "x = !!!x", 3, false},
		{"bang run after a binary operator restarts", "x = !!a && !!a && !!a", 2, false},
		{"minus run", "x = ----1", 3, true},
		{"bang run pending across a closed paren", "x = !!(a)[(b)]", 3, true},
		{"splat keeps the run", "x = !!a.*[(b)]", 3, true},
		{"ternary", "x = a?b?c?d:e:f:g", 2, true},
		{"false chain", "x = a?b:c?d:e?f:g", 2, true},
		{"ternary after a comma restarts", "x = [a?b:c, a?b:c, a?b:c]", 2, false},
		{"ternary spanning newlines in a bracket", "x = [a ?\nb :\nc ?\nd : e]", 2, true},
		{"newline ends a ternary in a body", "{\nk = a ? b : c\nk = a ? b : c\nk = a ? b : c\n}", 2, false},
		{"if directive", `x = "%{if a}%{if b}%{if c}"`, 3, true},
		{"if directive closed", `x = "%{if a}%{endif}%{if b}%{endif}%{if c}%{endif}"`, 3, false},
		{"for directive, tilde", `x = "%{~ for a in b}%{~ for c in d}"`, 3, true},
		{"else is not nesting", `x = "%{if a}%{else}%{else}%{else}"`, 3, false},
		{"interp inside heredoc", "x = <<EOT\n${f(\"${f(\"${a}\")}\")}\nEOT\n", 3, true},
		{"a mismatched closer closes nothing", "x = [(]]]]]]]((((", 4, true},
		{"unicode heredoc tag", "x = [[[<<É\n]]]\nÉ\n", 3, true},
		{"newline inside a string is not a delimiter", "x = \"\n\" [[[[", 3, true},
	}
	for _, c := range cases {
		if got := deep(c.src, c.max); got != c.deep {
			t.Errorf("%s: deep = %v, want %v", c.name, got, c.deep)
		}
	}
}

// A closer closes the frame of its own kind and no other.
func TestClosesMatchesOnlyItsOwnOpener(t *testing.T) {
	pairs := map[hclsyntax.TokenType]hclsyntax.TokenType{
		hclsyntax.TokenCBrace:         hclsyntax.TokenOBrace,
		hclsyntax.TokenCBrack:         hclsyntax.TokenOBrack,
		hclsyntax.TokenCParen:         hclsyntax.TokenOParen,
		hclsyntax.TokenCQuote:         hclsyntax.TokenOQuote,
		hclsyntax.TokenCHeredoc:       hclsyntax.TokenOHeredoc,
		hclsyntax.TokenTemplateSeqEnd: hclsyntax.TokenTemplateInterp,
	}
	openers := []hclsyntax.TokenType{
		hclsyntax.TokenOBrace, hclsyntax.TokenOBrack, hclsyntax.TokenOParen, hclsyntax.TokenOQuote,
		hclsyntax.TokenOHeredoc, hclsyntax.TokenTemplateInterp, hclsyntax.TokenTemplateControl,
	}
	for closer, want := range pairs {
		for _, open := range openers {
			exp := open == want || (closer == hclsyntax.TokenTemplateSeqEnd && open == hclsyntax.TokenTemplateControl)
			if got := closes(open, closer); got != exp {
				t.Errorf("closes(%q, %q) = %v", open, closer, got)
			}
		}
	}
	if closes(hclsyntax.TokenOBrace, hclsyntax.TokenComma) {
		t.Error("a comma closes a brace")
	}
}

// Comments, and the operators that end an operand, do not leak into the count.
func TestDepthBoundTokenEdges(t *testing.T) {
	deep := func(s string, max int) bool { _, d := tooDeep([]byte(s), max); return d }
	for name, c := range map[string]struct {
		src  string
		max  int
		deep bool
	}{
		"a comment between operand and minus":  {"x = [a /*c*/ - a /*c*/ - a /*c*/ - a]", 2, false},
		"a line comment at the end":            {"x = [a # c\n- a # c\n- a # c\n- a]", 2, false},
		"a product ends the operand":           {"x = [!a * !a * !a * !a]", 2, false},
		"a splat does not":                     {"x = !!a.*[(b)]", 3, true},
		"a bracket splat does not":             {"x = !!a[*][(b)]", 3, true},
		"a comma restarts the run":             {"x = f(!!a, !!a, !!a)", 3, false},
		"a colon restarts the run":             {"x = a ? !!b : !!c", 3, false},
		"a comparison restarts the run":        {"x = [!a == !a == !a == !a]", 2, false},
		"EOF token is not counted":             {"x = !!", 2, false},
		"newline between operand and minus ok": {"x = (a\n- a\n- a\n- a)", 2, false},
	} {
		if got := deep(c.src, c.max); got != c.deep {
			t.Errorf("%s: deep = %v, want %v", name, got, c.deep)
		}
	}
}

// child returns the FIRST of two equal keys, as the scan it replaces did.
func TestChildReturnsTheFirstOfEqualKeys(t *testing.T) {
	m := &yaml.Node{Kind: yaml.MappingNode}
	first, second := &yaml.Node{Value: "1"}, &yaml.Node{Value: "2"}
	m.Content = []*yaml.Node{{Value: "k"}, first, {Value: "k"}, second}
	b := &builder{bud: newBudget(0, time.Minute, nil)}
	if got := b.child(m, "k", false, hcl.Range{}); got != first {
		t.Fatalf("child returned %q, want the first", got.Value)
	}
	// a key made by child is found by the next call, not made twice
	n := b.child(m, "new", true, hcl.Range{})
	if n.Kind != yaml.SequenceNode || b.child(m, "new", false, hcl.Range{}) != n || len(m.Content) != 6 {
		t.Fatalf("child did not remember what it made (content %d)", len(m.Content))
	}
}

// The tokens of the lexer are charged to the one document budget.
func TestScanChargesTheBudget(t *testing.T) {
	src := []byte("x = " + strings.Repeat("a + ", 5000) + "a\n")
	bud := newBudget(len(src), time.Minute, nil)
	before := bud.spent
	scanDepth(src, 64, bud)
	if bud.spent-before < 10000 {
		t.Fatalf("scan charged %d units for ~10000 tokens", bud.spent-before)
	}
	bud = newBudget(len(src), time.Minute, nil)
	bud.left = 100
	defer func() {
		if recover() == nil {
			t.Fatal("scan finished on a budget that could not pay for its tokens")
		}
	}()
	scanDepth(src, 64, bud)
}

// workflow.ParseNode ran on limits of its own; what is left of the document
// budget bounds them now, and a limit the caller set lower stays lower.
func TestClampBoundsTheModelByTheBudget(t *testing.T) {
	b := newBudget(0, time.Minute, nil)
	b.left = 1000
	got := b.clamp(workflow.Limits{})
	if got.MaxNodes != 1000 || got.MaxExpandedBytes != 1000 {
		t.Fatalf("clamp = %d nodes, %d bytes; want the 1000 units left", got.MaxNodes, got.MaxExpandedBytes)
	}
	got = b.clamp(workflow.Limits{MaxNodes: 10, MaxExpandedBytes: 20})
	if got.MaxNodes != 10 || got.MaxExpandedBytes != 20 {
		t.Fatalf("a lower caller limit was raised: %+v", got)
	}
	b.left = 1 << 40
	if got := b.clamp(workflow.Limits{}); got.MaxNodes != workflow.DefaultLimits().MaxNodes {
		t.Fatalf("a large budget raised the default: %d", got.MaxNodes)
	}
	// end to end: a document whose model needs more nodes than the budget
	// leaves is refused by the model, not walked on a fresh allowance
	b.left = 0
	if got := b.clamp(workflow.Limits{}); got.MaxNodes != 0 {
		t.Fatalf("no budget left, nodes = %d", got.MaxNodes)
	}
}

// build.go child(): a linear scan per block was not charged. Many blocks of the
// same kind under one parent must cost a bounded number of units each.
func TestChildLookupIsIndexedAndCharged(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("workflow \"w\" {\n  on \"push\" {}\n  job \"a\" {\n    runs_on = \"x\"\n")
	for i := 0; i < 11000; i++ {
		sb.WriteString("defaults{}\n")
	}
	for i := 0; i < 18000; i++ {
		sb.WriteString("step{}\n")
	}
	sb.WriteString("  }\n}\n")
	data := []byte(sb.String())
	t0 := time.Now()
	_, bud, err := run(data, Limits{MaxTime: time.Hour})
	dur := time.Since(t0)
	t.Logf("%d bytes: err=%v spent=%d units time=%v", len(data), err, bud.spent, dur)
	// measured 40-100 ms (under a fuzzer on every core); a scan per block is
	// ~29000^2/2 key comparisons, seconds, for the same few units charged
	//
	// The charge is checked everywhere (deterministic); the wall time is not
	// under the race detector, which slows the linear walk 10x by itself
	// (CI race-fuzz measured 1218 ns a unit on the correct code).
	if bud.spent > int64(4*len(data)) {
		t.Errorf("%d units charged for %d bytes: the lookup is charged by the scan again", bud.spent, len(data))
	}
	if raceEnabled {
		return
	}
	if ns := dur.Nanoseconds() / max(bud.spent, 1); ns > 1000 {
		t.Errorf("%d ns per charged unit: work that is not charged", ns)
	}
}
