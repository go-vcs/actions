package hclwf

import (
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/actions/expr"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

// The differential test of the lowering. Three descriptions of one expression
// are written independently and must agree:
//
//	hclShape   the tree hclsyntax built, read from its AST
//	nodeShape  the tree the lowering built, read by reflection on package expr
//	textShape  the tree expr.Parse builds from the text Render printed
//
// An expression the lowering or Render refuses is out of the question; one it
// accepts must have the same shape in all three, or its meaning changed on the
// way. The shapes are strings so that a disagreement prints.

func shapeNum(v cty.Value) string {
	f, _ := v.AsBigFloat().Float64()
	return fmt.Sprintf("num(%v)", f)
}

func hclStrip(e hclsyntax.Expression) hclsyntax.Expression {
	for {
		switch x := e.(type) {
		case *hclsyntax.ParenthesesExpr:
			e = x.Expression
		case *hclsyntax.TemplateWrapExpr:
			e = x.Wrapped
		default:
			return e
		}
	}
}

func hclSteps(s string, tr hcl.Traversal) string {
	for _, st := range tr {
		switch st := st.(type) {
		case hcl.TraverseAttr:
			s = "prop(" + s + "," + strings.ToLower(st.Name) + ")"
		case hcl.TraverseIndex:
			switch st.Key.Type() {
			case cty.String:
				s = "idx(" + s + "," + fmt.Sprintf("str(%q)", st.Key.AsString()) + ")"
			case cty.Number:
				s = "idx(" + s + "," + shapeNum(st.Key) + ")"
			default:
				s = "idx(" + s + ",?)"
			}
		default:
			s = "?step(" + s + ")"
		}
	}
	return s
}

func hclLogic(e hclsyntax.Expression, op *hclsyntax.Operation, out *[]string) {
	if b, ok := hclStrip(e).(*hclsyntax.BinaryOpExpr); ok && b.Op == op {
		hclLogic(b.LHS, op, out)
		hclLogic(b.RHS, op, out)
		return
	}
	*out = append(*out, hclShape(e))
}

func hclShape(e hclsyntax.Expression) string {
	switch e := hclStrip(e).(type) {
	case *hclsyntax.LiteralValueExpr:
		switch {
		case e.Val.IsNull():
			return "null"
		case e.Val.Type() == cty.Bool:
			return fmt.Sprint(e.Val.True())
		case e.Val.Type() == cty.Number:
			return shapeNum(e.Val)
		case e.Val.Type() == cty.String:
			return fmt.Sprintf("str(%q)", e.Val.AsString())
		}
		return "?lit"
	case *hclsyntax.ScopeTraversalExpr:
		return hclSteps("var("+strings.ToLower(e.Traversal.RootName())+")", e.Traversal[1:])
	case *hclsyntax.RelativeTraversalExpr:
		return hclSteps(hclShape(e.Source), e.Traversal)
	case *hclsyntax.IndexExpr:
		return "idx(" + hclShape(e.Collection) + "," + hclShape(e.Key) + ")"
	case *hclsyntax.SplatExpr:
		s := "star(" + hclShape(e.Source) + ")"
		switch each := e.Each.(type) {
		case *hclsyntax.AnonSymbolExpr:
			return s
		case *hclsyntax.RelativeTraversalExpr:
			if _, ok := each.Source.(*hclsyntax.AnonSymbolExpr); ok {
				return hclSteps(s, each.Traversal)
			}
		}
		return "?splat(" + s + ")"
	case *hclsyntax.UnaryOpExpr:
		if e.Op == hclsyntax.OpLogicalNot {
			return "not(" + hclShape(e.Val) + ")"
		}
		if l, ok := e.Val.(*hclsyntax.LiteralValueExpr); ok && !l.Val.IsNull() && l.Val.Type() == cty.Number {
			f, _ := l.Val.AsBigFloat().Float64()
			return fmt.Sprintf("num(%v)", -f)
		}
		return "neg(" + hclShape(e.Val) + ")"
	case *hclsyntax.BinaryOpExpr:
		if e.Op == hclsyntax.OpLogicalAnd || e.Op == hclsyntax.OpLogicalOr {
			var ops []string
			hclLogic(e, e.Op, &ops)
			name := "or"
			if e.Op == hclsyntax.OpLogicalAnd {
				name = "and"
			}
			return name + "(" + strings.Join(ops, ",") + ")"
		}
		op, ok := binaryOps[e.Op]
		if !ok {
			return "?arith"
		}
		return "cmp(" + op + "," + hclShape(e.LHS) + "," + hclShape(e.RHS) + ")"
	case *hclsyntax.FunctionCallExpr:
		var args []string
		for _, a := range e.Args {
			args = append(args, hclShape(a))
		}
		return "call(" + strings.ToLower(e.Name) + ":" + strings.Join(args, ",") + ")"
	case *hclsyntax.TemplateExpr:
		var f strings.Builder
		var args []string
		for _, p := range e.Parts {
			if l, ok := p.(*hclsyntax.LiteralValueExpr); ok && !l.Val.IsNull() && l.Val.Type() == cty.String {
				f.WriteString(strings.NewReplacer("{", "{{", "}", "}}").Replace(l.Val.AsString()))
				continue
			}
			fmt.Fprintf(&f, "{%d}", len(args))
			args = append(args, hclShape(p))
		}
		if len(args) == 0 {
			s := ""
			for _, p := range e.Parts {
				s += p.(*hclsyntax.LiteralValueExpr).Val.AsString()
			}
			return fmt.Sprintf("str(%q)", s)
		}
		return "call(format:" + strings.Join(append([]string{fmt.Sprintf("str(%q)", f.String())}, args...), ",") + ")"
	}
	return fmt.Sprintf("?%T", e)
}

func nodeLogic(v reflect.Value, and bool, out *[]string) {
	for v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	if v.Type().Name() == "logicNode" && v.FieldByName("and").Bool() == and {
		ops := v.FieldByName("ops")
		for i := 0; i < ops.Len(); i++ {
			nodeLogic(ops.Index(i), and, out)
		}
		return
	}
	*out = append(*out, nodeShapeOf(v))
}

// nodeShapeOf reads a tree of package expr by reflection: it must not use the
// package's own printer or comparison, which are what is under test.
func nodeShapeOf(v reflect.Value) string {
	for v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	f := func(n string) reflect.Value { return v.FieldByName(n) }
	switch v.Type().Name() {
	case "litNode":
		x := f("v")
		if x.IsNil() {
			return "null"
		}
		x = x.Elem()
		switch x.Kind() {
		case reflect.Bool:
			return fmt.Sprint(x.Bool())
		case reflect.Float64:
			return fmt.Sprintf("num(%v)", x.Float())
		case reflect.String:
			return fmt.Sprintf("str(%q)", x.String())
		}
		return "?lit"
	case "varNode":
		return "var(" + strings.ToLower(f("name").String()) + ")"
	case "propNode":
		return "prop(" + nodeShapeOf(f("recv")) + "," + strings.ToLower(f("name").String()) + ")"
	case "indexNode":
		return "idx(" + nodeShapeOf(f("recv")) + "," + nodeShapeOf(f("idx")) + ")"
	case "starNode":
		return "star(" + nodeShapeOf(f("recv")) + ")"
	case "notNode":
		return "not(" + nodeShapeOf(f("x")) + ")"
	case "cmpNode":
		return "cmp(" + f("op").String() + "," + nodeShapeOf(f("l")) + "," + nodeShapeOf(f("r")) + ")"
	case "logicNode":
		var ops []string
		nodeLogic(v, f("and").Bool(), &ops)
		name := "or"
		if f("and").Bool() {
			name = "and"
		}
		return name + "(" + strings.Join(ops, ",") + ")"
	case "callNode":
		var args []string
		a := f("args")
		for i := 0; i < a.Len(); i++ {
			args = append(args, nodeShapeOf(a.Index(i)))
		}
		return "call(" + strings.ToLower(f("name").String()) + ":" + strings.Join(args, ",") + ")"
	}
	return "?" + v.Type().Name()
}

// lowerOne lowers one expression. refused says why HCL, the lowering or Render
// declined it ("" when none did); a panic that is not a refusal is a failure.
func lowerOne(t testing.TB, src string) (hclTree, nodeTree, textTree, text, refused string, parsed bool) {
	t.Helper()
	e, diags := hclsyntax.ParseExpression([]byte(src), "x.hcl", hcl.InitialPos)
	if diags.HasErrors() {
		return "", "", "", "", "", false
	}
	b := &builder{src: []byte(src), bud: newBudget(len(src), time.Hour, nil), maxDepth: 64}
	var n expr.Node
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(*Error); !ok {
					t.Fatalf("%q: the lowering panicked: %v", src, r)
				}
				refused = fmt.Sprint(r)
			}
		}()
		n = b.lower(e)
		text = b.render(n, e.Range())
	}()
	if refused != "" {
		return "", "", "", "", refused, true
	}
	back, err := expr.Parse(text, expr.Limits{})
	if err != nil {
		t.Fatalf("%q: Render printed %q, which expr refuses: %v", src, text, err)
	}
	return hclShape(e), nodeShapeOf(reflect.ValueOf(n)), nodeShapeOf(reflect.ValueOf(back)), text, "", true
}

func checkLowering(t testing.TB, src string) (accepted bool) {
	t.Helper()
	h, n, x, text, refused, parsed := lowerOne(t, src)
	if !parsed || refused != "" {
		return false
	}
	if h != n || h != x {
		t.Fatalf("HCL %q lowered to %q\n  HCL tree   %s\n  built tree %s\n  text tree  %s", src, text, h, n, x)
	}
	return true
}

var loweringSeeds = []string{
	`"${!github.x}".*`, `"${!github.x}"[*].y`, `"${!a}".*.b`, `"${-1}".*`, `1.*`, `"${a == b}".*`,
	`(!a).*`, `!a.*`, `!a.b`, `!a == b`, `!a != b`, `a!=b`, `a ! = b`, `-1 == a`, `a == -1`, `a[-1]`,
	`a.0`, `a.*.0`, `a.*.b[0]`, `a[*].b[0]`, `(a.*.b)[0]`, `(a.*.b).c`, `a.*.b.*`, `a[*].b[*].c`,
	`"x${a}y".b`, `"a".b`, `"a"[0]`, `f(a).b`, `f(a)[0].c`, `(a).b`, `((a)).b[0]`, `(a == b).c`,
	`a && b || c`, `a || b && c`, `a == b == c`, `a < b == c`, `!(a && b)`, `!!a`, `NaN`, `Infinity`, `NaN.x`,
	`-NaN`, `-Infinity`, `NaN == NaN`, `Infinity[0]`, `a[NaN]`, `contains(NaN, Infinity)`,
	`1e5`, `1e+5`, `1.e5`, `010`, `0.1`, `9007199254740993`, `True`, `a.True`, `a.null`, `a.true`,
	`1e400`, `-1e400`, `1e-400`, `-0`, `0.0`, `a[-0]`, `a[1e5]`, `a[1.5]`,
	`"$${{"`, `"${a}}}"`, `"{{${a}"`, `"'${a}'"`, `a["}}"]`, `a["'"] == "''"`, `"a }} ${b}"`,
	`success()`, `contains(a, b)`, `CONTAINS(a, b)`, `format("{0}${a}", b)`, `a && (b && c)`, `(a && b) && c`,
}

// FuzzLoweringDifferential: whatever HCL expression the lowering accepts has
// one tree, in HCL, in the lowering, and in the text expr reads.
func FuzzLoweringDifferential(f *testing.F) {
	for _, s := range loweringSeeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, src string) {
		if len(src) > 4096 {
			return
		}
		checkLowering(t, src)
	})
}

func TestLoweringSeedsAgree(t *testing.T) {
	accepted := 0
	for _, s := range loweringSeeds {
		if checkLowering(t, s) {
			accepted++
		}
	}
	// the seeds are mostly there to be refused; some must get through, or the
	// comparison compares nothing
	if accepted < 20 {
		t.Fatalf("only %d of %d seeds were accepted", accepted, len(loweringSeeds))
	}
}

type loweringGen struct{ r *rand.Rand }

func (g *loweringGen) pick(s ...string) string { return s[g.r.Intn(len(s))] }

func (g *loweringGen) atom() string {
	switch g.r.Intn(10) {
	case 0, 1, 2, 3:
		return g.pick("a", "b", "github", "needs", "x-y", "_z", "A", "é", "matrix", "NaN", "Infinity")
	case 4:
		return g.pick("true", "false", "null")
	case 5, 6:
		return g.pick("0", "1", "10", "1.5", "1e5", "1E5", "1e+5", "010", "0.5", "100000", "1e-2", "00", "1.0", "9007199254740993", "0.1")
	default:
		return g.pick(`"s"`, `"a'b"`, `"x{y}"`, `""`, `"$${{"`, `"é"`, `"a\"b"`, `"}}"`, `"é"`, `"%%{"`, `"a }} b"`, `"'"`, `"{0}"`, `"\n"`)
	}
}

func (g *loweringGen) expr(d int) string {
	if d <= 0 {
		return g.atom()
	}
	switch k := g.r.Intn(100); {
	case k < 22:
		return g.atom()
	case k < 50:
		p := g.pick(".b", ".x-y", ".0", "[0]", "[1]", `["k"]`, `["a'b"]`, ".*", "[*]", ".*.b", "[*].b", "[*][0]", ".*.b[0]", "[a]", "[!a]", "[-1]", ".e5", ".B", "[1e5]", "[1.5]", ".*.*", "[*].*", ".*[0]", ".b.c")
		if g.r.Intn(8) == 0 {
			p = "[" + g.expr(d-1) + "]"
		}
		return g.expr(d-1) + p
	case k < 60:
		return g.pick("!", "! ", "-", "!!", "- ") + g.expr(d-1)
	case k < 78:
		op := g.pick("==", "!=", "<", "<=", ">", ">=", "&&", "||", "==", "!=", "&&", "||", "+", "-", "*")
		if g.r.Intn(2) == 0 {
			op = " " + op + " "
		}
		return g.expr(d-1) + op + g.expr(d-1)
	case k < 86:
		return "(" + g.expr(d-1) + ")"
	case k < 92:
		name := g.pick("contains", "startsWith", "format", "toJSON", "fromJSON", "success", "join", "always", "hashFiles")
		var args []string
		for i, n := 0, g.r.Intn(3); i < n; i++ {
			args = append(args, g.expr(d-1))
		}
		return name + "(" + strings.Join(args, g.pick(",", ", ")) + ")"
	case k < 99:
		switch g.r.Intn(4) {
		case 0:
			return `"${` + g.expr(d-1) + `}"`
		case 1:
			return `"p${` + g.expr(d-1) + `}q"`
		case 2:
			return `"${` + g.expr(d-1) + `}${` + g.expr(d-1) + `}"`
		}
		return `"{${` + g.expr(d-1) + `}}"`
	}
	return g.expr(d-1) + " ? " + g.expr(d-1) + " : " + g.expr(d-1)
}

// A generated population, on a fixed seed, so a plain `go test` compares as
// many expressions as the fuzzer's seeds do in a second.
func TestLoweringGeneratedAgree(t *testing.T) {
	n := 60000
	if testing.Short() {
		n = 5000
	}
	g := &loweringGen{r: rand.New(rand.NewSource(20261130))}
	accepted := 0
	for i := 0; i < n; i++ {
		if checkLowering(t, g.expr(1+g.r.Intn(4))) {
			accepted++
		}
	}
	if accepted < n/10 {
		t.Fatalf("%d of %d accepted: the generator no longer reaches the lowering", accepted, n)
	}
	t.Logf("%d expressions, %d accepted, the three trees agree on each", n, accepted)
}

// A variable named NaN or Infinity is a variable in HCL and a number in expr
// text: the lowering must not let the text change which it is. (Refused, as
// Render proves.)
func TestLoweringRefusesWhatTheTextWouldReadAsANumber(t *testing.T) {
	for _, src := range []string{"NaN", "Infinity", "NaN.x", "a[NaN]", "NaN == 1", "contains(Infinity, a)"} {
		if _, err := lowered(src); err == nil {
			t.Errorf("%s accepted", src)
		}
	}
	if _, err := lowered("NaNa == 1"); err != nil {
		t.Errorf("a longer name: %v", err)
	}
}

// What a divergence would have done to a condition, through the public Parse.
func TestLoweringKeepsTheMeaningOfACondition(t *testing.T) {
	if w, err := Parse(lowerDoc(`"${!github.x}".*`), Limits{}); err == nil {
		t.Fatalf("a splat of a template accepted as %q", w.Jobs["a"].If)
	}
	w, err := Parse(lowerDoc(`(!github.x) == true`), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	c, err := expr.ParseCondition(strings.TrimSuffix(strings.TrimPrefix(w.Jobs["a"].If, "${{ "), " }}"), expr.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	env := &expr.Env{Contexts: map[string]any{"github": map[string]any{"x": ""}}}
	if v, err := c.EvalCondition(env); err != nil || v != true {
		t.Fatalf("(!github.x) == true with github.x empty = %v, %v", v, err)
	}
}
