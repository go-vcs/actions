package expr

import (
	"errors"
	"fmt"
	"math"
	"strings"
)

// The constructors below build the tree Parse would build, for a front end
// that reads another syntax (HCL) and must hand this package a tree, not the
// text of one: lowering to text and parsing it back lets the two readings of
// the text differ. Render is the one way back to text, and it checks.

// Lit is a literal: nil, a bool, a float64 or a string.
func Lit(v any) (Node, error) {
	switch v.(type) {
	case nil, bool, float64, string:
		return litNode{v: v}, nil
	}
	return nil, fmt.Errorf("expression: a literal cannot hold a %T", v)
}

// Var is a context name such as github or matrix.
func Var(name string) (Node, error) {
	if !isIdent(name) {
		return nil, fmt.Errorf("expression: %q is not a name", name)
	}
	return varNode{name: name}, nil
}

func isIdent(s string) bool {
	if s == "" || !isIdentStart(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if c := s[i]; !isIdentStart(c) && !(c >= '0' && c <= '9') && c != '-' {
			return false
		}
	}
	return true
}

// Prop is recv.name.
func Prop(recv Node, name string) (Node, error) {
	if !isIdent(name) {
		return nil, fmt.Errorf("expression: %q is not a property name", name)
	}
	return propNode{recv: recv, name: name, d: recv.depth() + 1}, nil
}

// Index is recv[idx].
func Index(recv, idx Node) Node {
	return indexNode{recv: recv, idx: idx, d: max(recv.depth(), idx.depth()) + 1}
}

// Star is recv.*.
func Star(recv Node) Node { return starNode{recv: recv, d: recv.depth() + 1} }

// Not is !x.
func Not(x Node) Node { return notNode{x: x, d: x.depth() + 1} }

// Cmp is l op r, op one of == != < <= > >=.
func Cmp(op string, l, r Node) (Node, error) {
	switch op {
	case "==", "!=", "<", "<=", ">", ">=":
		return cmpNode{op: op, l: l, r: r, d: max(l.depth(), r.depth()) + 1}, nil
	}
	return nil, fmt.Errorf("expression: %q is not a comparison", op)
}

// Logic is the && (and) or || of its operands. An operand of the same
// operator is folded in, as a && (b && c) and (a && b) && c are the one
// expression a && b && c.
func Logic(and bool, ops ...Node) (Node, error) {
	switch len(ops) {
	case 0:
		return nil, errors.New("expression: a logical operator without operands")
	case 1:
		return ops[0], nil
	}
	n := logicNode{and: and}
	for _, o := range ops {
		if c, ok := o.(logicNode); ok && c.and == and {
			n.ops = append(n.ops, flatten(c)...)
		} else {
			n.ops = append(n.ops, o)
		}
	}
	d := 0
	for _, o := range n.ops { // of the folded run: that is the depth its text parses to
		d = max(d, o.depth())
	}
	n.d = d + 1
	return n, nil
}

// Call is name(args...), name one of the functions of the language.
func Call(name string, args ...Node) (Node, error) {
	lname := strings.ToLower(name)
	ar, ok := arity[lname]
	if !ok {
		return nil, fmt.Errorf("expression: unknown function %q", name)
	}
	if len(args) < ar[0] || len(args) > ar[1] {
		return nil, fmt.Errorf("expression: function %q takes %d to %d arguments, not %d", name, ar[0], ar[1], len(args))
	}
	d := 0
	for _, a := range args {
		d = max(d, a.depth())
	}
	return callNode{name: lname, args: args, d: d + 1}, nil
}

// Depth is the nesting depth of n, the bound Parse puts on an expression.
func Depth(n Node) int { return n.depth() }

// Render prints n as expression text and proves the text: it parses the text
// back under lim and requires the tree it gets to be n. A tree whose text
// reads as another (a variable named NaN is the literal NaN, once printed) or
// not at all is refused, so the text is never a second reading of the tree.
func Render(n Node, lim Limits) (string, error) {
	lim = lim.withDefaults()
	if n.depth() > lim.MaxDepth {
		return "", fmt.Errorf("expression nested deeper than %d", lim.MaxDepth)
	}
	text := Canonical(n)
	back, err := Parse(text, lim)
	if err != nil {
		return "", err
	}
	if !equal(n, back) {
		return "", errors.New("expression: the text does not read back as the same expression")
	}
	return text, nil
}

// equal compares two trees by shape, not by the text that printed them and not
// by the positions they were read at. The recursion is bounded by the depth,
// which Render has checked.
func equal(a, b Node) bool {
	switch x := a.(type) {
	case litNode:
		y, ok := b.(litNode)
		return ok && sameLit(x.v, y.v)
	case varNode:
		y, ok := b.(varNode)
		return ok && x.name == y.name
	case propNode:
		y, ok := b.(propNode)
		return ok && x.name == y.name && equal(x.recv, y.recv)
	case indexNode:
		y, ok := b.(indexNode)
		return ok && equal(x.recv, y.recv) && equal(x.idx, y.idx)
	case starNode:
		y, ok := b.(starNode)
		return ok && equal(x.recv, y.recv)
	case notNode:
		y, ok := b.(notNode)
		return ok && equal(x.x, y.x)
	case cmpNode:
		y, ok := b.(cmpNode)
		return ok && x.op == y.op && equal(x.l, y.l) && equal(x.r, y.r)
	case logicNode:
		y, ok := b.(logicNode)
		return ok && x.and == y.and && equalList(flatten(x), flatten(y))
	default:
		x2 := a.(callNode)
		y, ok := b.(callNode)
		return ok && x2.name == y.name && equalList(x2.args, y.args)
	}
}

func equalList(a, b []Node) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !equal(a[i], b[i]) {
			return false
		}
	}
	return true
}

func sameLit(a, b any) bool {
	x, ok := a.(float64)
	if !ok {
		return a == b
	}
	y, ok := b.(float64)
	return ok && (math.Float64bits(x) == math.Float64bits(y) || math.IsNaN(x) && math.IsNaN(y))
}
