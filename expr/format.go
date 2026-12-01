package expr

import (
	"errors"
	"math"
	"strconv"
	"strings"
)

// Canonical prints n in one form: every operation parenthesised, a run of the
// same logic operator flattened, strings in single quotes. Two expressions that
// parse to the same tree print the same text, whatever spacing and parentheses
// their sources used; Parse(Canonical(n)) prints the same text again.
func Canonical(n Node) string {
	f := &formatter{quote: quoteExpr}
	f.node(n)
	return f.sb.String()
}

// FormatHCL prints n as an HCL expression that reads back as the same tree
// once HCL's own front end has lowered it. quote writes a string as an HCL
// quoted string, escapes included; the caller owns HCL's string rules. A value
// HCL cannot spell is an error: NaN and the infinities (in HCL they are
// variables, or a unary minus on one).
func FormatHCL(n Node, quote func(string) string) (string, error) {
	f := &formatter{quote: quote, hcl: true}
	f.node(n)
	if f.err != nil {
		return "", f.err
	}
	return f.sb.String(), nil
}

// IsLiteral reports whether n is a literal (a string, number, bool or null):
// its HCL text, written bare, would be that literal and not an expression.
func IsLiteral(n Node) bool {
	_, ok := n.(litNode)
	return ok
}

// Each calls fn for every part of the template in order: the text of a literal
// part with a nil node, or the parsed node of an expression part.
func (t *Template) Each(fn func(lit string, n Node)) {
	for _, p := range t.parts {
		fn(p.lit, p.node)
	}
}

// Canonical prints the template with every expression in canonical form.
func (t *Template) Canonical() string {
	var sb strings.Builder
	for _, p := range t.parts {
		if p.node == nil {
			sb.WriteString(p.lit)
			continue
		}
		sb.WriteString("${{ " + Canonical(p.node) + " }}")
	}
	return sb.String()
}

func quoteExpr(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

type formatter struct {
	sb    strings.Builder
	quote func(string) string
	hcl   bool
	err   error
}

func (f *formatter) node(n Node) {
	switch n := n.(type) {
	case litNode:
		f.lit(n.v)
	case varNode:
		f.sb.WriteString(n.name)
	case propNode:
		f.node(n.recv)
		f.sb.WriteString("." + n.name)
	case indexNode:
		f.node(n.recv)
		f.sb.WriteByte('[')
		f.node(n.idx)
		f.sb.WriteByte(']')
	case starNode:
		f.node(n.recv)
		f.sb.WriteString(".*")
	case notNode:
		f.sb.WriteString("!(")
		f.node(n.x)
		f.sb.WriteByte(')')
	case cmpNode:
		f.sb.WriteByte('(')
		f.node(n.l)
		f.sb.WriteString(" " + n.op + " ")
		f.node(n.r)
		f.sb.WriteByte(')')
	case logicNode:
		op := " || "
		if n.and {
			op = " && "
		}
		f.sb.WriteByte('(')
		for i, o := range flatten(n) {
			if i > 0 {
				f.sb.WriteString(op)
			}
			f.node(o)
		}
		f.sb.WriteByte(')')
	default: // a call: Node is closed, these are all its kinds
		c := n.(callNode)
		f.sb.WriteString(c.name + "(")
		for i, a := range c.args {
			if i > 0 {
				f.sb.WriteString(", ")
			}
			f.node(a)
		}
		f.sb.WriteByte(')')
	}
}

// flatten lists the operands of n, those of a nested node of the same operator
// included: a && (b && c) and (a && b) && c are the one expression a && b && c.
func flatten(n logicNode) []Node {
	var out []Node
	for _, o := range n.ops {
		if c, ok := o.(logicNode); ok && c.and == n.and {
			out = append(out, flatten(c)...)
			continue
		}
		out = append(out, o)
	}
	return out
}

func (f *formatter) lit(v any) {
	switch v := v.(type) {
	case nil:
		f.sb.WriteString("null")
	case bool:
		f.sb.WriteString(strconv.FormatBool(v))
	case string:
		f.sb.WriteString(f.quote(v))
	default: // a float64: Parse and Lit make no other kind
		f.number(v.(float64))
	}
}

func (f *formatter) number(v float64) {
	switch {
	case math.IsNaN(v):
		f.nonFinite("NaN")
	case math.IsInf(v, 1):
		f.nonFinite("Infinity")
	case math.IsInf(v, -1):
		f.nonFinite("-Infinity")
	case v != 0 && (math.Abs(v) >= 1e21 || math.Abs(v) < 1e-6):
		f.sb.WriteString(strconv.FormatFloat(v, 'g', -1, 64))
	default:
		f.sb.WriteString(strconv.FormatFloat(v, 'f', -1, 64))
	}
}

func (f *formatter) nonFinite(s string) {
	if f.hcl {
		f.err = errors.New("expression: " + s + " cannot be written in HCL")
	}
	f.sb.WriteString(s)
}
