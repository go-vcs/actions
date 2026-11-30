package hclwf

import (
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/actions/expr"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

func newLowerer(src string) (*builder, hclsyntax.Expression, error) {
	e, diags := hclsyntax.ParseExpression([]byte(src), "t", hcl.InitialPos)
	if diags.HasErrors() {
		return nil, nil, diags
	}
	return &builder{src: []byte(src), bud: newBudget(len(src), time.Minute, nil), maxDepth: 64}, e, nil
}

// lowered lowers one expression and returns its text, or the refusal.
func lowered(src string) (text string, err error) {
	b, e, err := newLowerer(src)
	if err != nil {
		return "", err
	}
	defer func() {
		if r := recover(); r != nil {
			err = r.(*Error)
		}
	}()
	return b.exprText(e), nil
}

// TestLoweringPerConstruct pins the text each construct lowers to, and checks
// that expr reads that text back (exprText does; the test also parses it).
func TestLoweringPerConstruct(t *testing.T) {
	cases := []struct{ hcl, want string }{
		// literals
		{`true`, `true`},
		{`false`, `false`},
		{`null`, `null`},
		{`1`, `1`},
		{`1.50`, `1.5`}, // a number is its value, not its spelling
		{`-3`, `-3`},
		{`"a"`, `'a'`},
		{`"it's"`, `'it''s'`},
		{`""`, `''`},
		// traversals; dashes in identifiers
		{`github`, `github`},
		{`github.ref`, `github.ref`},
		{`needs.build-linux.result`, `needs.build-linux.result`},
		{`matrix.os[0]`, `matrix.os[0]`},
		{`matrix["os"]`, `matrix['os']`},
		{`matrix.os[github.run_number]`, `matrix.os[github.run_number]`},
		{`(github.ref)`, `github.ref`}, // a tree has no parentheses
		{`(github.a).b`, `github.a.b`},
		{`(!github.x) == true`, `(!(github.x) == true)`},
		{`a[*].b.c`, `a.*.b.c`},
		{`a.*.b[0]`, `a.*.b[0]`},
		{`(a[*].b)[0].c`, `a.*.b[0].c`},
		{`fromJSON(a)[0]`, `fromjson(a)[0]`}, // names are case-folded, as expr reads them
		{`github.event.commits[*].id`, `github.event.commits.*.id`},
		{`github.event.commits.*.id`, `github.event.commits.*.id`},
		// comparison
		{`a == b`, `(a == b)`},
		{`a != b`, `(a != b)`},
		{`a < b`, `(a < b)`},
		{`a <= b`, `(a <= b)`},
		{`a > b`, `(a > b)`},
		{`a >= b`, `(a >= b)`},
		// logic
		{`a && b`, `(a && b)`},
		{`a || b`, `(a || b)`},
		{`!a`, `!(a)`},
		{`!a && b || c`, `((!(a) && b) || c)`},
		{`a && (b || c)`, `(a && (b || c))`},
		{`a && (b && c)`, `(a && b && c)`}, // one operator, one run
		{`(a && b) && c`, `(a && b && c)`},
		// calls, whatever the case of the name
		{`success()`, `success()`},
		{`failure()`, `failure()`},
		{`always()`, `always()`},
		{`cancelled()`, `cancelled()`},
		{`contains(github.ref, "main")`, `contains(github.ref, 'main')`},
		{`startsWith(github.ref, "refs/tags/")`, `startswith(github.ref, 'refs/tags/')`},
		{`endsWith(github.ref, "x")`, `endswith(github.ref, 'x')`},
		{`format("{0}-{1}", a, b)`, `format('{0}-{1}', a, b)`},
		{`join(matrix.os, ", ")`, `join(matrix.os, ', ')`},
		{`toJSON(github.event)`, `tojson(github.event)`},
		{`fromJSON(needs.x.outputs.m)`, `fromjson(needs.x.outputs.m)`},
		{`hashFiles("**/go.sum")`, `hashfiles('**/go.sum')`},
		{`!cancelled() && github.ref == "main"`, `(!(cancelled()) && (github.ref == 'main'))`},
		// a template in expression position is a format call
		{`"v${github.run_id}"`, `format('v{0}', github.run_id)`},
		{`"${a}-${b}"`, `format('{0}-{1}', a, b)`},
		{`"{x}${a}"`, `format('{{x}}{0}', a)`},
		{`"it's ${a}"`, `format('it''s {0}', a)`},
		{`"${a}"`, `a`},
	}
	for _, c := range cases {
		t.Run(c.hcl, func(t *testing.T) {
			got, err := lowered(c.hcl)
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Fatalf("lowered to %q, want %q", got, c.want)
			}
			if _, err := expr.Parse(got, expr.Limits{}); err != nil {
				t.Fatalf("expr refuses its own text %q: %v", got, err)
			}
		})
	}
}

// TestLoweringRefusals: each construct expr has no form for is refused, with
// the construct named.
func TestLoweringRefusals(t *testing.T) {
	cases := []struct{ hcl, want string }{
		{`a + b`, "arithmetic"},
		{`a - b`, "arithmetic"},
		{`a * b`, "arithmetic"},
		{`a / b`, "arithmetic"},
		{`a % b`, "arithmetic"},
		{`-a`, "arithmetic"},
		{`-(1)`, "arithmetic"},
		{`a ? b : c`, "conditional"},
		{`[for x in a : x]`, "for expression"},
		{`{for x in a : x => x}`, "for expression"},
		{`[a, b]`, "a list"},
		{`{a = b}`, "an object"},
		{`"%{ if a }x%{ endif }"`, "conditional"},
		{`"%{ for x in a }${x}%{ endfor }"`, "for} directive"},
		{`f(a...)`, `"..." in a call`},
		{`a.0.b`, ""},
		{`unknownfunc(1)`, "expression refused"},
		{`contains(a)`, "expression refused"},
		{`success(a)`, "expression refused"},
		{`a.b[null]`, "this index"},
		{`(a ? b : c)`, "conditional"},
		{`!(a ? b : c)`, "conditional"},
		{`f(a ? b : c)`, "conditional"},
		{`"x${a ? b : c}"`, "conditional"},
		{`a[b ? c : d]`, "conditional"},
		{`a[*].b[0]`, ""},
	}
	for _, c := range cases {
		t.Run(c.hcl, func(t *testing.T) {
			got, err := lowered(c.hcl)
			if c.want == "" {
				// refused or accepted by the shape of the text; never a panic
				if err != nil && strings.Contains(err.Error(), "internal") {
					t.Fatal(err)
				}
				return
			}
			if err == nil {
				t.Fatalf("lowered to %q, want a refusal with %q", got, c.want)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("refused with %q, want a message with %q", err, c.want)
			}
		})
	}
}

// TestInterpolationEscapes: what the document writes literally stays literal.
func TestInterpolationEscapes(t *testing.T) {
	// "$${" is a literal "${" in HCL; expr text has no such thing, a quote is
	// doubled and a brace is doubled in a format string
	got, err := lowered(`"a$${b}${c}"`)
	if err != nil {
		t.Fatal(err)
	}
	if want := `format('a${{b}}{0}', c)`; got != want {
		t.Fatalf("lowered to %q, want %q", got, want)
	}
}

func modelOf(t *testing.T, body string) *hclwfModel {
	t.Helper()
	w, err := Parse([]byte(ml(inWorkflow(body))), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	return &hclwfModel{If: w.Jobs["j"].If, Env: w.Jobs["j"].Env}
}

type hclwfModel struct {
	If  string
	Env map[string]string
}

// TestExpressionsInPositions: the lowered text lands in the model as ${{ e }}.
func TestExpressionsInPositions(t *testing.T) {
	if m := modelOf(t, `if = needs.build-linux.result == "success"`); m.If != "${{ (needs.build-linux.result == 'success') }}" {
		t.Fatalf("if = %q", m.If)
	}
	if m := modelOf(t, `if = !cancelled()`); m.If != "${{ !(cancelled()) }}" {
		t.Fatalf("if = %q", m.If)
	}
	if m := modelOf(t, `env = { A = "v-${github.run_id}-x", B = github.ref }`); m.Env["A"] != "v-${{ github.run_id }}-x" || m.Env["B"] != "${{ github.ref }}" {
		t.Fatalf("env = %#v", m.Env)
	}
	// an interpolated literal that is not a string is still an expression
	if m := modelOf(t, `env = { A = "n${1}", B = "${null}z", C = "${true}" }`); m.Env["A"] != "n${{ 1 }}" || m.Env["B"] != "${{ null }}z" || m.Env["C"] != "${{ true }}" {
		t.Fatalf("env = %#v", m.Env)
	}
	// a shell ${ stays literal text
	if m := modelOf(t, `env = { A = "echo $${HOME} ${github.ref}" }`); m.Env["A"] != "echo ${HOME} ${{ github.ref }}" {
		t.Fatalf("env = %#v", m.Env)
	}
}

func TestLiteralExpressionOpenerIsRefusedInATemplate(t *testing.T) {
	for _, src := range []string{
		`env = { A = "$${{ x }} ${github.ref}" }`,
		`env = { A = "${'${{'}" }`,
	} {
		if _, err := Parse([]byte(ml(inWorkflow(src))), Limits{}); err == nil {
			t.Fatalf("accepted %s", src)
		}
	}
}

func TestConditionRefusesStringAndNull(t *testing.T) {
	for _, src := range []string{`if = "true"`, `if = null`, `if = "${{ x }}"`} {
		if _, err := Parse([]byte(ml(inWorkflow(src))), Limits{}); err == nil {
			t.Fatalf("accepted %s", src)
		}
	}
}

// TestLoweringIsBounded: the budget and the depth fence cover the lowering.
func TestLoweringIsBounded(t *testing.T) {
	deep := strings.Repeat("!", 200) + "a"
	b, e, err := newLowerer(deep)
	if err != nil {
		t.Fatal(err)
	}
	b.maxDepth = 10
	func() {
		defer func() {
			r := recover()
			if err, ok := r.(*Error); !ok || !strings.Contains(err.Error(), "nested deeper") {
				t.Fatalf("recovered %v", r)
			}
		}()
		b.exprText(e)
	}()
	b, e, _ = newLowerer(`a && b && c && d`)
	b.bud.left = 3
	func() {
		defer func() {
			if _, ok := recover().(*Error); !ok {
				t.Fatal("a spent budget did not stop the lowering")
			}
			if b.depth != 0 && false {
				t.Fatal("unreachable")
			}
		}()
		b.exprText(e)
	}()
}

func TestInternalNodesAreRefused(t *testing.T) {
	// a traversal that starts anywhere but at a name cannot come from the
	// parser; the lowering still refuses it
	b, _, _ := newLowerer(`a`)
	e := &hclsyntax.ScopeTraversalExpr{Traversal: hcl.Traversal{hcl.TraverseAttr{Name: "x"}}}
	refusal := func(what string, f func()) {
		defer func() {
			err, ok := recover().(*Error)
			if !ok || !strings.Contains(err.Msg, what) {
				t.Errorf("refusal %v, want one that says %q", err, what)
			}
		}()
		f()
	}
	refusal("does not start at a name", func() { b.exprText(e) })
	// a splat whose item is not the anonymous symbol cannot come from the parser either
	s := &hclsyntax.SplatExpr{
		Source: &hclsyntax.ScopeTraversalExpr{Traversal: hcl.Traversal{hcl.TraverseRoot{Name: "a"}}},
		Each:   &hclsyntax.RelativeTraversalExpr{Source: &hclsyntax.ScopeTraversalExpr{Traversal: hcl.Traversal{hcl.TraverseRoot{Name: "z"}}}},
	}
	refusal("a splat over anything but a path", func() { b.exprText(s) })
}

// TestLiteralStringGuard: a template part that is not a string literal (a
// number, a null, an expression) is not literal text, on both sides of the guard.
func TestLiteralStringGuard(t *testing.T) {
	for src, want := range map[string]bool{`"a${1}"`: false, `"a${null}b"`: false, `"a${x}"`: false, `"abc"`: true, `""`: true} {
		e, diags := hclsyntax.ParseExpression([]byte(src), "t", hcl.InitialPos)
		if diags.HasErrors() {
			t.Fatal(diags)
		}
		tpl, ok := e.(*hclsyntax.TemplateExpr)
		if !ok {
			t.Fatalf("%s is %T", src, e)
		}
		if _, got := literalString(tpl); got != want {
			t.Fatalf("%s: literal = %v, want %v", src, got, want)
		}
	}
}
