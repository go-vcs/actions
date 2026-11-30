package hclwf

import (
	"math"
	"math/big"
	"strconv"
	"strings"

	"github.com/go-vcs/actions/expr"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"gopkg.in/yaml.v3"
)

// Lowering of HCL expressions.
//
// An HCL expression is never evaluated, not by HCL and not through cty. It is
// lowered to a TREE of package expr (expr.Lit, expr.Prop, ...), never to the
// text of one: a front end that writes text and has it parsed back has two
// readings of the same expression, and they differ (a literal followed by a
// step, a variable named NaN). The tree is the model's own; expr.Render prints
// it only where the workflow model wants text, and proves the text first by
// parsing it back and requiring the same tree.
//
//	needs.build-linux.result == "success"      (needs.build-linux.result == 'success')
//	matrix.os[0]                               matrix.os[0]
//	!cancelled() && github.ref == "main"       (!(cancelled()) && (github.ref == 'main'))
//	"v${github.run_id}"                        format('v{0}', github.run_id)
//
// In a string position an expression becomes ${{ e }}: a template string with
// parts "x${e}y" becomes "x${{ e }}y", a bare expression becomes "${{ e }}".
// That is the one place a tree becomes text again: the workflow model reads
// the text of the result with its own parser (workflow.ParseNode), and the
// two are held together by Render's round trip, not by a shared tree.
//
// Refused, with a message that names the construct: arithmetic, ?:, for
// expressions, %{ } directives, tuple and object literals, a splat that does
// not end the path, and "..." in a call.

// exprText lowers e to a tree and prints it, proven by a round trip.
func (b *builder) exprText(e hclsyntax.Expression) string {
	return b.render(b.lower(e), e.Range())
}

// render prints n. The text is charged to the document budget, and expr's own
// length bound is what is left of it: no expression is read on fresh limits.
func (b *builder) render(n expr.Node, r hcl.Range) string {
	lim := expr.DefaultLimits()
	lim.MaxLength = int(min(int64(lim.MaxLength), b.bud.left))
	if lim.MaxLength < 1 {
		lim.MaxLength = 1
	}
	text, err := expr.Render(n, lim)
	if err != nil {
		panic(b.errAt(r, "expression refused: %v", err))
	}
	b.must(len(text))
	return text
}

func (b *builder) refuse(e hclsyntax.Expression, what string) {
	panic(b.errAt(e.Range(), "%s is not supported in an expression", what))
}

// built unwraps a constructor's answer: its refusal is that of the expression
// being lowered.
func (b *builder) built(n expr.Node, err error) expr.Node {
	if err != nil {
		panic(b.errAt(b.cur, "expression refused: %v", err))
	}
	return n
}

func (b *builder) lower(e hclsyntax.Expression) expr.Node {
	b.enter(1, e.Range())
	prev := b.cur
	b.cur = e.Range()
	defer func() { b.cur = prev; b.leave() }()
	b.must(1)
	switch e := e.(type) {
	case *hclsyntax.LiteralValueExpr:
		return b.lowerLiteral(e)
	case *hclsyntax.ParenthesesExpr:
		// a tree has no parentheses: the step after (e) applies to the whole of e
		// because the node is the whole of e
		return b.lower(e.Expression)
	case *hclsyntax.ScopeTraversalExpr:
		root, ok := e.Traversal[0].(hcl.TraverseRoot)
		if !ok {
			b.refuse(e, "a traversal that does not start at a name")
		}
		b.must(len(root.Name))
		// a root named NaN or Infinity is a variable here, as in HCL; expr reads
		// those two names as numbers, and Render refuses the tree that says so
		return b.steps(b.built(expr.Var(root.Name)), e, e.Traversal[1:])
	case *hclsyntax.RelativeTraversalExpr:
		b.postfixSource(e, e.Source, len(e.Traversal) > 0 && isNumberIndex(e.Traversal[0]))
		return b.steps(b.lower(e.Source), e, e.Traversal)
	case *hclsyntax.IndexExpr:
		b.postfixSource(e, e.Collection, isNumberLiteral(e.Key))
		recv := b.lower(e.Collection)
		return expr.Index(recv, b.lower(e.Key))
	case *hclsyntax.SplatExpr:
		return b.lowerSplat(e)
	case *hclsyntax.UnaryOpExpr:
		return b.lowerUnary(e)
	case *hclsyntax.BinaryOpExpr:
		return b.lowerBinary(e)
	case *hclsyntax.FunctionCallExpr:
		return b.lowerCall(e)
	case *hclsyntax.TemplateExpr:
		return b.lowerTemplate(e)
	case *hclsyntax.TemplateWrapExpr:
		return b.lower(e.Wrapped)
	case *hclsyntax.ConditionalExpr:
		b.refuse(e, "a conditional (?:), which expr has no form for,")
	case *hclsyntax.ForExpr:
		b.refuse(e, "a for expression")
	case *hclsyntax.TemplateJoinExpr:
		b.refuse(e, "a %{for} directive")
	case *hclsyntax.TupleConsExpr:
		b.refuse(e, "a list")
	case *hclsyntax.ObjectConsExpr:
		b.refuse(e, "an object")
	}
	b.refuse(e, "this construct")
	return nil
}

func (b *builder) lowerLiteral(l *hclsyntax.LiteralValueExpr) expr.Node {
	switch {
	case l.Val.IsNull():
		return b.built(expr.Lit(nil))
	case l.Val.Type() == cty.Bool:
		return b.built(expr.Lit(l.Val.True()))
	case l.Val.Type() == cty.Number:
		return b.built(expr.Lit(b.number(l)))
	}
	b.refuse(l, "this literal")
	return nil
}

// number reads the source text of a number literal as expr does: the nearest
// float64 of the text. An overflow is refused, not turned into Infinity.
func (b *builder) number(l *hclsyntax.LiteralValueExpr) float64 {
	r := l.Range()
	text := string(b.src[r.Start.Byte:r.End.Byte])
	b.must(len(text))
	f, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		b.refuse(l, "a number outside the range of a float64")
	}
	return f
}

// steps applies the .name and [key] steps of a traversal to recv.
func (b *builder) steps(recv expr.Node, at hclsyntax.Expression, tr hcl.Traversal) expr.Node {
	b.must(1 + len(tr))
	for _, s := range tr {
		switch s := s.(type) {
		case hcl.TraverseAttr:
			b.must(len(s.Name))
			p, err := expr.Prop(recv, s.Name)
			recv = b.built(p, err)
		case hcl.TraverseIndex:
			var idx expr.Node
			switch {
			case s.Key.IsNull() || !s.Key.IsKnown():
				b.refuse(at, "this index")
			case s.Key.Type() == cty.String:
				b.must(len(s.Key.AsString()))
				idx = b.built(expr.Lit(s.Key.AsString()))
			case s.Key.Type() == cty.Number:
				// the number is bounded BEFORE any formatting: Text('f') of
				// 1e30000000 is a 30 MB string. An index is a whole number below 2^31.
				n, ok := smallIndex(s.Key)
				if !ok {
					b.refuse(at, "an index that is not a whole number below 2^31")
				}
				idx = b.built(expr.Lit(float64(n)))
			default:
				b.refuse(at, "this index")
			}
			recv = expr.Index(recv, idx)
		default:
			b.refuse(at, "this traversal step")
		}
	}
	return recv
}

var maxIndex = big.NewFloat(1<<31 - 1)

// smallIndex reads a number as an index without formatting it: the comparison
// against the bound costs O(1) whatever the exponent.
func smallIndex(v cty.Value) (int, bool) {
	f := v.AsBigFloat()
	if f.Sign() < 0 || f.Cmp(maxIndex) > 0 || !f.IsInt() {
		return 0, false
	}
	i, _ := f.Int64()
	return int(i), true
}

func isNumberIndex(t hcl.Traverser) bool {
	i, ok := t.(hcl.TraverseIndex)
	return ok && !i.Key.IsNull() && i.Key.IsKnown() && i.Key.Type() == cty.Number
}

func isNumberLiteral(e hclsyntax.Expression) bool {
	l, ok := e.(*hclsyntax.LiteralValueExpr)
	return ok && !l.Val.IsNull() && l.Val.Type() == cty.Number
}

// pathSource: what a step may follow. A step after a literal, a unary, a
// binary or a template does the same thing in no two readings ("1.e5" is a
// number, "!(a).b" negates a property): the shapes HCL gives a step are paths,
// calls and what a parenthesis holds.
func pathSource(e hclsyntax.Expression) bool {
	switch e := e.(type) {
	case *hclsyntax.ScopeTraversalExpr, *hclsyntax.FunctionCallExpr:
		return true
	case *hclsyntax.RelativeTraversalExpr:
		return pathSource(e.Source)
	case *hclsyntax.IndexExpr:
		return pathSource(e.Collection)
	case *hclsyntax.ParenthesesExpr:
		return pathSource(e.Expression)
	}
	return false
}

func splatSource(e hclsyntax.Expression) bool {
	switch e := e.(type) {
	case *hclsyntax.SplatExpr:
		return true
	case *hclsyntax.ParenthesesExpr:
		return splatSource(e.Expression)
	}
	return false
}

// postfixSource refuses a step whose source expr would not evaluate the way
// HCL does. After a splat result only a numeric index is the same operation in
// both (expr indexes the filtered list; a property maps over it in both).
func (b *builder) postfixSource(at, src hclsyntax.Expression, numeric bool) {
	if pathSource(src) || (numeric && splatSource(src)) {
		return
	}
	b.refuse(at, "a step after this expression")
}

// lowerSplat handles a.*.b and a[*].b, which expr spells a.*.b: the path after
// the splat is a plain traversal of the item.
func (b *builder) lowerSplat(e *hclsyntax.SplatExpr) expr.Node {
	n := expr.Star(b.lower(e.Source))
	switch each := e.Each.(type) {
	case *hclsyntax.AnonSymbolExpr:
		return n
	case *hclsyntax.RelativeTraversalExpr:
		if _, ok := each.Source.(*hclsyntax.AnonSymbolExpr); !ok {
			b.refuse(e, "a splat over anything but a path")
		}
		// in HCL every step runs on EACH item (a[*].b[0] is the first of every
		// b); in expr an index after .* picks from the filtered list. The two
		// agree on names only.
		for _, s := range each.Traversal {
			if isNumberIndex(s) {
				b.refuse(e, "an index after a splat")
			}
		}
		return b.steps(n, e, each.Traversal)
	}
	b.refuse(e, "a splat over anything but a path")
	return nil
}

func (b *builder) lowerUnary(e *hclsyntax.UnaryOpExpr) expr.Node {
	switch e.Op {
	case hclsyntax.OpLogicalNot:
		return expr.Not(b.lower(e.Val))
	case hclsyntax.OpNegate:
		l, ok := e.Val.(*hclsyntax.LiteralValueExpr)
		if !ok || l.Val.IsNull() || l.Val.Type() != cty.Number {
			b.refuse(e, "arithmetic")
		}
		return b.built(expr.Lit(-b.number(l)))
	}
	b.refuse(e, "this operator")
	return nil
}

var binaryOps = map[*hclsyntax.Operation]string{
	hclsyntax.OpEqual: "==", hclsyntax.OpNotEqual: "!=",
	hclsyntax.OpLessThan: "<", hclsyntax.OpLessThanOrEqual: "<=",
	hclsyntax.OpGreaterThan: ">", hclsyntax.OpGreaterThanOrEqual: ">=",
}

func (b *builder) lowerBinary(e *hclsyntax.BinaryOpExpr) expr.Node {
	op, cmp := binaryOps[e.Op]
	logic := e.Op == hclsyntax.OpLogicalAnd || e.Op == hclsyntax.OpLogicalOr
	if !cmp && !logic {
		b.refuse(e, "arithmetic")
	}
	l := b.lower(e.LHS)
	r := b.lower(e.RHS)
	if logic {
		return b.built(expr.Logic(e.Op == hclsyntax.OpLogicalAnd, l, r))
	}
	return b.built(expr.Cmp(op, l, r))
}

func (b *builder) lowerCall(e *hclsyntax.FunctionCallExpr) expr.Node {
	if e.ExpandFinal {
		b.refuse(e, `"..." in a call`)
	}
	b.must(len(e.Name) + len(e.Args))
	args := make([]expr.Node, len(e.Args))
	for i, a := range e.Args {
		args[i] = b.lower(a)
	}
	return b.built(expr.Call(e.Name, args...))
}

// interpolation reports whether a template part is text (a string literal) or
// an interpolated expression.
func interpolation(p hclsyntax.Expression) bool {
	l, ok := p.(*hclsyntax.LiteralValueExpr)
	return !ok || l.Val.IsNull() || l.Val.Type() != cty.String
}

// lowerTemplate lowers a template in expression position: a string literal, or
// format('text{0}text', e0, ...).
func (b *builder) lowerTemplate(t *hclsyntax.TemplateExpr) expr.Node {
	if s, ok := literalString(t); ok {
		b.must(len(s))
		return b.built(expr.Lit(s))
	}
	var fmtStr strings.Builder
	var args []expr.Node
	for _, p := range t.Parts {
		if interpolation(p) {
			fmtStr.WriteString("{" + strconv.Itoa(len(args)) + "}")
			args = append(args, b.lower(p))
			continue
		}
		s := p.(*hclsyntax.LiteralValueExpr).Val.AsString()
		b.must(len(s))
		fmtStr.WriteString(strings.NewReplacer("{", "{{", "}", "}}").Replace(s))
	}
	f := b.built(expr.Lit(fmtStr.String()))
	return b.built(expr.Call("format", append([]expr.Node{f}, args...)...))
}

// native lowers a value that is not a literal, in a string position: the
// result is a template string of the model, "${{ e }}" parts in literal text.
func (b *builder) native(e hclsyntax.Expression) (*yaml.Node, error) {
	t, ok := e.(*hclsyntax.TemplateExpr)
	if !ok {
		return str("${{ "+b.exprText(e)+" }}", e.Range()), nil
	}
	var sb strings.Builder
	n := 0
	for _, p := range t.Parts {
		if !interpolation(p) {
			s := p.(*hclsyntax.LiteralValueExpr).Val.AsString()
			b.must(len(s))
			sb.WriteString(s)
			continue
		}
		n++
		sb.WriteString("${{ " + b.exprText(p) + " }}")
	}
	out := sb.String()
	// every "${{" of the result is one this function wrote: a literal part that
	// held one (written $${{) would be an expression nobody lowered
	if strings.Count(out, "${{") != n {
		return nil, b.errAt(e.Range(), "a literal \"${{\" would be read as an expression by the workflow model; write the expression natively")
	}
	return str(out, e.Range()), nil
}
