package hclwf

import (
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
// lowered to the text of one expression of package expr (fully parenthesised,
// so the text is its own canonical form), and that text is read back by
// expr.Parse, which stays the ONLY parser and evaluator of expressions: what
// expr does not accept is refused here, whatever the lowering wrote.
//
//	needs.build-linux.result == "success"      (needs.build-linux.result == 'success')
//	matrix.os[0]                               matrix.os[0]
//	!cancelled() && github.ref == "main"       (!(cancelled()) && (github.ref == 'main'))
//	"v${github.run_id}"                        format('v{0}', github.run_id)
//
// In a string position an expression becomes ${{ e }}: a template string with
// parts "x${e}y" becomes "x${{ e }}y", a bare expression becomes "${{ e }}".
//
// Refused, with a message that names the construct: arithmetic, ?:, for
// expressions, %{ } directives, tuple and object literals, a splat that does
// not end the path, and "..." in a call.

// exprText lowers e to expr text and checks it with expr.Parse.
func (b *builder) exprText(e hclsyntax.Expression) string {
	var sb strings.Builder
	b.lower(&sb, e)
	return b.checked(sb.String(), e.Range())
}

func (b *builder) checked(text string, r hcl.Range) string {
	// the text is charged to the document budget, and expr's own length bound is
	// what is left of it: no expression is read on fresh limits
	b.must(len(text))
	lim := expr.DefaultLimits()
	lim.MaxLength = int(min(int64(lim.MaxLength), b.bud.left))
	if lim.MaxLength < 1 {
		lim.MaxLength = 1
	}
	if _, err := expr.Parse(text, lim); err != nil {
		panic(b.errAt(r, "expression refused: %v", err))
	}
	return text
}

func (b *builder) refuse(e hclsyntax.Expression, what string) {
	panic(b.errAt(e.Range(), "%s is not supported in an expression", what))
}

func (b *builder) lower(sb *strings.Builder, e hclsyntax.Expression) {
	b.enter(1, e.Range())
	defer b.leave()
	switch e := e.(type) {
	case *hclsyntax.LiteralValueExpr:
		b.lowerLiteral(sb, e)
	case *hclsyntax.ParenthesesExpr:
		// kept: expr reads (e) as one primary, so a step after it applies to the
		// whole of e, as in HCL
		sb.WriteByte('(')
		b.lower(sb, e.Expression)
		sb.WriteByte(')')
	case *hclsyntax.ScopeTraversalExpr:
		root, ok := e.Traversal[0].(hcl.TraverseRoot)
		if !ok {
			b.refuse(e, "a traversal that does not start at a name")
		}
		b.must(len(root.Name))
		sb.WriteString(root.Name)
		b.steps(sb, e, e.Traversal[1:])
	case *hclsyntax.RelativeTraversalExpr:
		b.postfixSource(e, e.Source, len(e.Traversal) > 0 && isNumberIndex(e.Traversal[0]))
		b.lower(sb, e.Source)
		b.steps(sb, e, e.Traversal)
	case *hclsyntax.IndexExpr:
		b.postfixSource(e, e.Collection, isNumberLiteral(e.Key))
		b.lower(sb, e.Collection)
		sb.WriteByte('[')
		b.lower(sb, e.Key)
		sb.WriteByte(']')
	case *hclsyntax.SplatExpr:
		b.lowerSplat(sb, e)
	case *hclsyntax.UnaryOpExpr:
		b.lowerUnary(sb, e)
	case *hclsyntax.BinaryOpExpr:
		b.lowerBinary(sb, e)
	case *hclsyntax.FunctionCallExpr:
		b.lowerCall(sb, e)
	case *hclsyntax.TemplateExpr:
		b.lowerTemplate(sb, e)
	case *hclsyntax.TemplateWrapExpr:
		b.lower(sb, e.Wrapped)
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
	default:
		b.refuse(e, "this construct")
	}
}

func (b *builder) lowerLiteral(sb *strings.Builder, l *hclsyntax.LiteralValueExpr) {
	r := l.Range()
	switch {
	case l.Val.IsNull():
		sb.WriteString("null")
	case l.Val.Type() == cty.Bool:
		if l.Val.True() {
			sb.WriteString("true")
		} else {
			sb.WriteString("false")
		}
	case l.Val.Type() == cty.Number:
		text := string(b.src[r.Start.Byte:r.End.Byte])
		b.must(len(text))
		sb.WriteString(text)
	default:
		b.refuse(l, "this literal")
	}
}

// quote writes s as an expr string: single quotes, a quote doubled.
func (b *builder) quote(sb *strings.Builder, s string) {
	b.must(len(s))
	sb.WriteByte('\'')
	sb.WriteString(strings.ReplaceAll(s, "'", "''"))
	sb.WriteByte('\'')
}

// steps writes the .name and [key] steps of a traversal.
func (b *builder) steps(sb *strings.Builder, at hclsyntax.Expression, tr hcl.Traversal) {
	b.must(1 + len(tr))
	for _, s := range tr {
		switch s := s.(type) {
		case hcl.TraverseAttr:
			b.must(len(s.Name))
			sb.WriteByte('.')
			sb.WriteString(s.Name)
		case hcl.TraverseIndex:
			sb.WriteByte('[')
			switch {
			case s.Key.IsNull() || !s.Key.IsKnown():
				b.refuse(at, "this index")
			case s.Key.Type() == cty.String:
				b.quote(sb, s.Key.AsString())
			case s.Key.Type() == cty.Number:
				// bounded BEFORE any formatting: Text('f') of 1e30000000 is a
				// 30 MB string. An index is a whole number below 2^31.
				n, ok := smallIndex(s.Key)
				if !ok {
					b.refuse(at, "an index that is not a whole number below 2^31")
				}
				txt := strconv.Itoa(n)
				b.must(len(txt))
				sb.WriteString(txt)
			default:
				b.refuse(at, "this index")
			}
			sb.WriteByte(']')
		default:
			b.refuse(at, "this traversal step")
		}
	}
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

// pathSource: what a step may follow without changing the tree. expr reads
// "a.b" as prop(a, b), the same tree HCL builds, and "(e).b" as prop((e), b);
// the text of a literal, a unary, a binary or a template followed by a step
// does not read back as the tree HCL built ("1.e5", "!(a).b").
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

// postfixSource refuses a step whose source expr would not read the way HCL
// does. After a splat result only a numeric index is the same operation in
// both (expr indexes the filtered list; a property maps over it in both).
func (b *builder) postfixSource(at, src hclsyntax.Expression, numeric bool) {
	if pathSource(src) || (numeric && splatSource(src)) {
		return
	}
	b.refuse(at, "a step after this expression")
}

// lowerSplat handles a.*.b and a[*].b, which expr spells a.*.b: the path after
// the splat is a plain traversal of the item.
func (b *builder) lowerSplat(sb *strings.Builder, e *hclsyntax.SplatExpr) {
	b.lower(sb, e.Source)
	sb.WriteString(".*")
	switch each := e.Each.(type) {
	case *hclsyntax.AnonSymbolExpr:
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
		b.steps(sb, e, each.Traversal)
	default:
		b.refuse(e, "a splat over anything but a path")
	}
}

func (b *builder) lowerUnary(sb *strings.Builder, e *hclsyntax.UnaryOpExpr) {
	switch e.Op {
	case hclsyntax.OpLogicalNot:
		sb.WriteString("!(")
		b.lower(sb, e.Val)
		sb.WriteByte(')')
	case hclsyntax.OpNegate:
		l, ok := e.Val.(*hclsyntax.LiteralValueExpr)
		if !ok || l.Val.IsNull() || l.Val.Type() != cty.Number {
			b.refuse(e, "arithmetic")
		}
		sb.WriteByte('-')
		b.lowerLiteral(sb, l)
	default:
		b.refuse(e, "this operator")
	}
}

var binaryOps = map[*hclsyntax.Operation]string{
	hclsyntax.OpEqual: "==", hclsyntax.OpNotEqual: "!=",
	hclsyntax.OpLessThan: "<", hclsyntax.OpLessThanOrEqual: "<=",
	hclsyntax.OpGreaterThan: ">", hclsyntax.OpGreaterThanOrEqual: ">=",
	hclsyntax.OpLogicalAnd: "&&", hclsyntax.OpLogicalOr: "||",
}

func (b *builder) lowerBinary(sb *strings.Builder, e *hclsyntax.BinaryOpExpr) {
	op, ok := binaryOps[e.Op]
	if !ok {
		b.refuse(e, "arithmetic")
	}
	sb.WriteByte('(')
	b.lower(sb, e.LHS)
	sb.WriteString(" " + op + " ")
	b.lower(sb, e.RHS)
	sb.WriteByte(')')
}

func (b *builder) lowerCall(sb *strings.Builder, e *hclsyntax.FunctionCallExpr) {
	if e.ExpandFinal {
		b.refuse(e, `"..." in a call`)
	}
	b.must(len(e.Name) + len(e.Args))
	sb.WriteString(e.Name)
	sb.WriteByte('(')
	for i, a := range e.Args {
		if i > 0 {
			sb.WriteString(", ")
		}
		b.lower(sb, a)
	}
	sb.WriteByte(')')
}

// interpolation reports whether a template part is text (a string literal) or
// an interpolated expression.
func interpolation(p hclsyntax.Expression) bool {
	l, ok := p.(*hclsyntax.LiteralValueExpr)
	return !ok || l.Val.IsNull() || l.Val.Type() != cty.String
}

// lowerTemplate writes a template in expression position: a string literal, or
// format('text{0}text', e0, ...).
func (b *builder) lowerTemplate(sb *strings.Builder, t *hclsyntax.TemplateExpr) {
	if s, ok := literalString(t); ok {
		b.quote(sb, s)
		return
	}
	var fmtStr strings.Builder
	var args []hclsyntax.Expression
	for _, p := range t.Parts {
		if interpolation(p) {
			fmtStr.WriteString("{" + strconv.Itoa(len(args)) + "}")
			args = append(args, p)
			continue
		}
		s := p.(*hclsyntax.LiteralValueExpr).Val.AsString()
		b.must(len(s))
		fmtStr.WriteString(strings.NewReplacer("{", "{{", "}", "}}").Replace(s))
	}
	sb.WriteString("format(")
	b.quote(sb, fmtStr.String())
	for _, a := range args {
		sb.WriteString(", ")
		b.lower(sb, a)
	}
	sb.WriteByte(')')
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
