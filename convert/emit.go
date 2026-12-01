package convert

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/go-vcs/actions/expr"
	"github.com/go-vcs/actions/hclwf"
	"gopkg.in/yaml.v3"
)

// Bounds on the emitter, behind the bounds the YAML parser already applies: an
// alias can make one node many, so the walk counts what it visits and what it
// writes.
//
// The output is bounded by what the reader of it accepts: verify hands it to
// hclwf, which refuses a text over its own MaxBytes, so the emitter stops
// writing there instead of building up to 16 MiB first.
const maxSteps = 1 << 20

var maxOut = hclwf.DefaultLimits().MaxBytes

// Error is a conversion refusal. Its text names a position and a key, never a
// value of the document.
type Error struct {
	Line, Col int
	Msg       string
}

func (e *Error) Error() string {
	if e.Line > 0 {
		return fmt.Sprintf("line %d:%d: %s", e.Line, e.Col, e.Msg)
	}
	return e.Msg
}

type kind int

const (
	kScalar kind = iota // a string, number, bool or null
	kList               // a scalar or a list of scalars
	kMap                // { name = scalar }
	kAny                // a JSON-shaped value
	kPerm               // a scalar or { name = scalar }
	kRunsOn             // a list or { group, labels }
	kCond               // an if
)

type emitter struct {
	buf   []byte
	steps int
	cur   string // the attribute being written, named in a refusal
}

type pair struct {
	key     string
	keyNode *yaml.Node
	val     *yaml.Node
}

func (e *emitter) fail(n *yaml.Node, f string, a ...any) {
	err := &Error{Msg: fmt.Sprintf(f, a...)}
	if n != nil {
		err.Line, err.Col = n.Line, n.Column
	}
	panic(err)
}

func (e *emitter) tick(n *yaml.Node) {
	if e.steps++; e.steps > maxSteps {
		e.fail(n, "the document expands to more than %d nodes", maxSteps)
	}
}

func short(s string) string {
	if len(s) > 48 {
		return s[:48] + "..."
	}
	return s
}

func deref(n *yaml.Node) *yaml.Node {
	if n != nil && n.Kind == yaml.AliasNode && n.Alias != nil {
		return n.Alias
	}
	return n
}

func isNull(n *yaml.Node) bool {
	return n.Kind == yaml.ScalarNode && n.ShortTag() == "!!null"
}

func (e *emitter) pairs(n *yaml.Node) []pair {
	n = deref(n)
	if n == nil || n.Kind != yaml.MappingNode {
		e.fail(n, "a mapping is expected")
	}
	out := make([]pair, 0, len(n.Content)/2)
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := deref(n.Content[i])
		if k.Kind != yaml.ScalarNode {
			e.fail(k, "a key must be a scalar")
		}
		if k.ShortTag() == "!!merge" {
			e.fail(k, "a YAML merge key is not converted")
		}
		e.tick(k)
		out = append(out, pair{key: k.Value, keyNode: k, val: n.Content[i+1]})
	}
	return out
}

func (e *emitter) write(s string) {
	e.buf = append(e.buf, s...)
	if len(e.buf) > maxOut {
		e.fail(nil, "the HCL text would be longer than %d bytes", maxOut)
	}
}

func (e *emitter) line(ind int, s string) {
	e.write(strings.Repeat(" ", ind) + s + "\n")
}

// block writes "header { ... }", a blank line before it unless it opens its
// parent, and "{}" for an empty body.
func (e *emitter) block(ind int, header string, body func()) {
	if len(e.buf) > 0 && !bytes.HasSuffix(e.buf, []byte("{\n")) {
		e.write("\n")
	}
	e.line(ind, header+" {")
	body()
	if bytes.HasSuffix(e.buf, []byte(" {\n")) {
		e.buf = append(e.buf[:len(e.buf)-2], "{}\n"...)
		return
	}
	e.line(ind, "}")
}

// body writes the attributes of m (those in attrs) in document order, then
// hands every other key to blocks, which writes it and says whether it knows it.
func (e *emitter) body(ind int, m *yaml.Node, attrs map[string]kind, blocks func(p pair) bool) {
	ps := e.pairs(m)
	isAttr := func(p pair) (kind, bool) {
		k, ok := attrs[p.key]
		// environment is an attribute (a name) or, long form, a block
		return k, ok && !(p.key == "environment" && deref(p.val).Kind == yaml.MappingNode)
	}
	for _, p := range ps {
		if k, ok := isAttr(p); ok {
			e.cur = p.key
			e.line(ind, strings.ReplaceAll(p.key, "-", "_")+" = "+e.value(k, p.val, ind, true))
		}
	}
	for _, p := range ps {
		if _, ok := isAttr(p); ok {
			continue
		}
		if blocks == nil || !blocks(p) {
			e.fail(p.keyNode, "the key %q cannot be written in HCL", short(p.key))
		}
	}
}

// ---- values ----

func (e *emitter) value(k kind, n *yaml.Node, ind int, top bool) string {
	n = deref(n)
	e.tick(n)
	var s string
	switch k {
	case kScalar:
		s = e.scalar(n, top)
	case kList:
		s = e.list(n, ind)
	case kMap:
		s = e.object(n, ind, kScalar)
	case kAny:
		switch n.Kind {
		case yaml.MappingNode:
			s = e.object(n, ind, kAny)
		case yaml.SequenceNode:
			s = e.tuple(n, ind, kAny)
		default:
			s = e.scalar(n, false)
		}
	case kPerm:
		if n.Kind == yaml.MappingNode {
			s = e.object(n, ind, kScalar)
		} else {
			s = e.scalar(n, false)
		}
	case kRunsOn:
		if n.Kind == yaml.MappingNode {
			s = e.object(n, ind, kList)
		} else {
			s = e.list(n, ind)
		}
	case kCond:
		s = e.cond(n)
	}
	if len(s) > maxOut {
		e.fail(n, "the HCL text would be longer than %d bytes", maxOut)
	}
	return s
}

func (e *emitter) list(n *yaml.Node, ind int) string {
	if n.Kind == yaml.SequenceNode {
		return e.tuple(n, ind, kScalar)
	}
	return e.scalar(n, false)
}

func (e *emitter) tuple(n *yaml.Node, ind int, item kind) string {
	multi := false
	parts := make([]string, 0, len(n.Content))
	for _, c := range n.Content {
		c = deref(c)
		if c.Kind == yaml.MappingNode || c.Kind == yaml.SequenceNode {
			multi = true
		}
		parts = append(parts, e.value(item, c, ind+2, false))
	}
	if !multi {
		return "[" + strings.Join(parts, ", ") + "]"
	}
	var sb strings.Builder
	sb.WriteString("[\n")
	for _, p := range parts {
		sb.WriteString(strings.Repeat(" ", ind+2) + p + ",\n")
	}
	sb.WriteString(strings.Repeat(" ", ind) + "]")
	return sb.String()
}

func (e *emitter) object(n *yaml.Node, ind int, item kind) string {
	ps := e.pairs(n)
	if len(ps) == 0 {
		return "{}"
	}
	var sb strings.Builder
	sb.WriteString("{\n")
	for _, p := range ps {
		key := p.key
		if ident(key) {
			sb.WriteString(strings.Repeat(" ", ind+2) + key)
		} else {
			sb.WriteString(strings.Repeat(" ", ind+2) + quote(key))
		}
		sb.WriteString(" = " + e.value(item, p.val, ind+2, false) + "\n")
	}
	sb.WriteString(strings.Repeat(" ", ind) + "}")
	return sb.String()
}

// scalar writes a scalar by its YAML type: null, bool and number as HCL
// literals, anything else as a string.
func (e *emitter) scalar(n *yaml.Node, heredoc bool) string {
	if n.Kind != yaml.ScalarNode {
		e.fail(n, "%s: a scalar is expected", short(e.cur))
	}
	switch n.ShortTag() {
	case "!!null":
		return "null"
	case "!!bool":
		if v := strings.ToLower(n.Value); v == "true" || v == "false" {
			return v
		}
	case "!!int", "!!float":
		if hclNumber(n.Value) {
			return n.Value
		}
	}
	return e.str(n, n.Value, heredoc)
}

// str writes a string: with ${{ e }} parts it is a template, a lone expression
// is the bare HCL expression, and a multi-line text is a heredoc when it can be.
func (e *emitter) str(n *yaml.Node, s string, heredoc bool) string {
	t, err := expr.ParseTemplate(s, expr.Limits{})
	if err != nil {
		e.fail(n, "%v", err)
	}
	var parts []tpart
	t.Each(func(lit string, x expr.Node) {
		if x == nil {
			parts = append(parts, tpart{lit: lit})
			return
		}
		parts = append(parts, tpart{node: x, text: e.hcl(n, x)})
	})
	if len(parts) == 1 && parts[0].node != nil {
		if expr.IsLiteral(parts[0].node) {
			return `"${` + parts[0].text + `}"`
		}
		return parts[0].text
	}
	if heredoc && canHeredoc(s) {
		var sb strings.Builder
		for _, p := range parts {
			if p.node == nil {
				sb.WriteString(escapeText(p.lit))
			} else {
				sb.WriteString("${" + p.text + "}")
			}
		}
		return heredocOf(s, sb.String())
	}
	var sb strings.Builder
	sb.WriteByte('"')
	for _, p := range parts {
		if p.node == nil {
			sb.WriteString(quoteBody(p.lit))
		} else {
			sb.WriteString("${" + p.text + "}")
		}
	}
	sb.WriteByte('"')
	return sb.String()
}

type tpart struct {
	lit  string
	node expr.Node
	text string
}

func (e *emitter) hcl(n *yaml.Node, x expr.Node) string {
	h, err := expr.FormatHCL(x, quote)
	if err != nil {
		e.fail(n, "%v", err)
	}
	return h
}

// canHeredoc: a text of several lines ending in a newline, with no character a
// heredoc could not carry as it is.
func canHeredoc(s string) bool {
	if !strings.HasSuffix(s, "\n") || strings.Count(s, "\n") < 2 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 && c != '\n' && c != '\t' || c == 0x7f {
			return false
		}
	}
	return true
}

// heredocOf writes body as a heredoc whose marker no line of the text uses.
func heredocOf(text, body string) string {
	used := map[string]bool{}
	for _, l := range strings.Split(text+"\n"+body, "\n") {
		used[strings.TrimSpace(l)] = true
	}
	marker := "EOT"
	for used[marker] {
		marker += "_"
	}
	return "<<" + marker + "\n" + body + marker
}

// cond writes an if: a bool as a bool, an expression bare (or the template it
// is when text surrounds the expressions).
func (e *emitter) cond(n *yaml.Node) string {
	if n.Kind != yaml.ScalarNode {
		e.fail(n, "a scalar is expected")
	}
	if n.ShortTag() == "!!bool" {
		return e.scalar(n, false)
	}
	if n.ShortTag() == "!!null" {
		e.fail(n, "a condition is an expression or a bool, not null")
	}
	s := n.Value
	if strings.Contains(s, "${{") {
		return e.str(n, s, false)
	}
	x, err := expr.Parse(s, expr.Limits{})
	if err != nil {
		e.fail(n, "%v", err)
	}
	h := e.hcl(n, x)
	if expr.IsLiteral(x) {
		return `"${` + h + `}"`
	}
	return h
}
