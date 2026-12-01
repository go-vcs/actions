package expr

import (
	"math"
	"strings"
	"testing"
)

func mustNode(t *testing.T) func(Node, error) Node {
	return func(n Node, err error) Node {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
}

// Every kind of node prints to text that parses back to the same tree.
func TestRenderRoundTripsEveryKind(t *testing.T) {
	must := mustNode(t)
	a := must(Var("a"))
	b := must(Var("needs-x"))
	for _, c := range []struct {
		name string
		n    Node
		want string
	}{
		{"null", must(Lit(nil)), "null"},
		{"true", must(Lit(true)), "true"},
		{"string", must(Lit("it's")), "'it''s'"},
		{"number", must(Lit(1.5)), "1.5"},
		{"negative", must(Lit(-3.0)), "-3"},
		{"negative zero", must(Lit(math.Copysign(0, -1))), "-0"},
		{"big", must(Lit(1e21)), "1e+21"},
		{"small", must(Lit(1e-7)), "1e-07"},
		{"var", b, "needs-x"},
		{"prop", must(Prop(a, "b")), "a.b"},
		{"index", Index(a, must(Lit(0.0))), "a[0]"},
		{"star", Star(a), "a.*"},
		{"not", Not(a), "!(a)"},
		{"cmp", must(Cmp("<=", a, b)), "(a <= needs-x)"},
		{"and", must(Logic(true, a, b)), "(a && needs-x)"},
		{"or", must(Logic(false, a, b)), "(a || needs-x)"},
		{"mixed", must(Logic(false, a, must(Logic(true, a, b)))), "(a || (a && needs-x))"},
		{"call", must(Call("Contains", a, must(Lit("x")))), "contains(a, 'x')"},
		{"call without arguments", must(Call("success")), "success()"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := Render(c.n, Limits{})
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Fatalf("rendered %q, want %q", got, c.want)
			}
		})
	}
}

// A tree whose text reads as another tree is refused: a variable named NaN
// prints as the number, a name with a character the lexer does not read as a
// name does not read at all.
func TestRenderRefusesWhatDoesNotReadBack(t *testing.T) {
	must := mustNode(t)
	for _, name := range []string{"NaN", "Infinity", "true", "false", "null"} {
		n := must(Var(name))
		if text, err := Render(n, Limits{}); err == nil {
			t.Errorf("a variable named %s rendered as %q", name, text)
		}
	}
	// "1.b" is read by the lexer as one malformed number
	n := must(Prop(must(Lit(1.0)), "b"))
	if text, err := Render(n, Limits{}); err == nil {
		t.Errorf("a property of a number rendered as %q", text)
	} else if strings.Contains(err.Error(), "does not read back") {
		t.Errorf("the parse error is hidden behind %v", err)
	}
}

func TestRenderIsBounded(t *testing.T) {
	must := mustNode(t)
	n := Node(must(Var("a")))
	for i := 0; i < 40; i++ {
		n = Not(n)
	}
	if _, err := Render(n, Limits{MaxDepth: 40}); err == nil || !strings.Contains(err.Error(), "deeper than 40") {
		t.Errorf("depth 41 under a bound of 40: %v", err)
	}
	if _, err := Render(n, Limits{MaxDepth: 41}); err != nil {
		t.Errorf("depth 41 under a bound of 41: %v", err)
	}
	long := must(Lit(strings.Repeat("x", 100)))
	if _, err := Render(long, Limits{MaxLength: 50}); err == nil {
		t.Error("a text longer than the bound was rendered")
	}
	if _, err := Render(long, Limits{MaxLength: 102}); err != nil {
		t.Errorf("a text of exactly the bound: %v", err)
	}
}

func TestConstructorsRefuse(t *testing.T) {
	a := Node(litNode{v: 1.0})
	for name, err := range map[string]error{
		"literal of a kind": second(Lit(1)),
		"empty name":        second(Var("")),
		"digit first":       second(Var("1a")),
		"dot in name":       second(Var("a.b")),
		"non-ASCII name":    second(Var("é")),
		"property":          second(Prop(a, "b c")),
		"comparison":        second(Cmp("=", a, a)),
		"no operands":       second(Logic(true)),
		"unknown function":  second(Call("nosuch")),
		"too few":           second(Call("contains", a)),
		"too many":          second(Call("success", a)),
	} {
		if err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if n, err := Logic(true, a); err != nil || n != a {
		t.Errorf("one operand: %v %v", n, err)
	}
	for _, name := range []string{"a", "_a", "a-b", "a1", "A_"} {
		if _, err := Var(name); err != nil {
			t.Errorf("Var(%q): %v", name, err)
		}
	}
}

func second(_ Node, err error) error { return err }

// The depth a constructor computes is the one Parse computes for the same
// tree, so a bound holds on a built tree as on a parsed one.
func TestDepthMatchesParse(t *testing.T) {
	for _, src := range []string{
		"a", "a.b.c", "a[b[c]]", "!a", "!!a", "(a == b)", "a && b && c", "a || b && c",
		"success()", "contains(a.b, 'x')", "format('{0}', a.*.b)", "a[0].b[1]", "!(a && (b || c))",
	} {
		p, err := Parse(src, Limits{})
		if err != nil {
			t.Fatal(src, err)
		}
		text, err := Render(p, Limits{})
		if err != nil {
			t.Fatal(src, err)
		}
		q, err := Parse(text, Limits{})
		if err != nil {
			t.Fatal(src, err)
		}
		if Depth(q) != Depth(p) {
			t.Errorf("%s: parsed depth %d, rendered %q depth %d", src, Depth(p), text, Depth(q))
		}
	}
}

// A built tree has the depth of its canonical text, however it was nested.
func TestLogicFoldsItsOwnOperator(t *testing.T) {
	must := mustNode(t)
	a, b, c := must(Var("a")), must(Var("b")), must(Var("c"))
	left := must(Logic(true, must(Logic(true, a, b)), c))
	right := must(Logic(true, a, must(Logic(true, b, c))))
	flat := must(Logic(true, a, b, c))
	if Depth(left) != 2 || Depth(right) != 2 || Depth(flat) != 2 {
		t.Fatalf("depths %d %d %d, want 2", Depth(left), Depth(right), Depth(flat))
	}
	if !equal(left, right) || !equal(left, flat) {
		t.Fatal("the same run of && is three trees")
	}
	// a tree built without the constructor (Parse does) is read as folded
	raw := logicNode{and: true, ops: []Node{a, logicNode{and: true, ops: []Node{b, c}, d: 2}}, d: 3}
	if got := Canonical(raw); got != "(a && b && c)" {
		t.Fatalf("Canonical of a nested run = %q", got)
	}
	if !equal(raw, flat) || !equal(flat, raw) {
		t.Fatal("a nested run and a flat one are two trees")
	}
	or := must(Logic(false, a, must(Logic(true, b, c))))
	if equal(or, must(Logic(true, a, must(Logic(true, b, c))))) {
		t.Fatal("|| equals &&")
	}
	if Depth(or) != 3 {
		t.Fatalf("depth of a || (b && c) = %d, want 3", Depth(or))
	}
}

func TestEqualTellsTreesApart(t *testing.T) {
	must := mustNode(t)
	a, b := must(Var("a")), must(Var("b"))
	one, two := must(Lit(1.0)), must(Lit(2.0))
	nan, nan2 := must(Lit(math.NaN())), must(Lit(math.NaN()))
	zero, negZero := must(Lit(0.0)), must(Lit(math.Copysign(0, -1)))
	same := [][2]Node{
		{a, a}, {one, one}, {nan, nan2}, {Not(a), Not(a)}, {Star(a), Star(a)},
		{must(Prop(a, "x")), must(Prop(a, "x"))},
		{Index(a, one), Index(a, one)},
		{must(Cmp("<", a, b)), must(Cmp("<", a, b))},
		{must(Call("contains", a, b)), must(Call("CONTAINS", a, b))},
		{must(Lit(nil)), must(Lit(nil))},
	}
	for i, p := range same {
		if !equal(p[0], p[1]) {
			t.Errorf("same %d: unequal", i)
		}
	}
	apart := [][2]Node{
		{a, b}, {a, one}, {one, two}, {one, must(Lit("1"))}, {must(Lit(nil)), must(Lit(false))},
		{zero, negZero}, {nan, one}, {a, Not(a)}, {Not(a), Not(b)}, {Star(a), Star(b)}, {Star(a), Not(a)},
		{must(Prop(a, "x")), must(Prop(a, "y"))}, {must(Prop(a, "x")), must(Prop(b, "x"))},
		{Index(a, one), Index(a, two)}, {Index(a, one), Index(b, one)},
		{must(Cmp("<", a, b)), must(Cmp("<=", a, b))}, {must(Cmp("<", a, b)), must(Cmp("<", a, a))},
		{must(Cmp("<", a, b)), must(Cmp("<", b, b))},
		{must(Logic(true, a, b)), must(Logic(false, a, b))},
		{must(Logic(true, a, b)), must(Logic(true, a, b, a))},
		{must(Logic(true, a, b)), must(Logic(true, a, a))},
		{must(Call("contains", a, b)), must(Call("startswith", a, b))},
		{must(Call("contains", a, b)), must(Call("contains", a, a))},
		{must(Call("success")), must(Call("contains", a, b))},
	}
	for i, p := range apart {
		if equal(p[0], p[1]) || equal(p[1], p[0]) {
			t.Errorf("apart %d: equal", i)
		}
	}
}

// numberProp reports whether n has a property of a number literal, the one
// tree whose canonical text cannot be read back.
func numberProp(n Node) bool {
	switch x := n.(type) {
	case propNode:
		if _, ok := x.recv.(litNode); ok {
			return true
		}
		return numberProp(x.recv)
	case indexNode:
		return numberProp(x.recv) || numberProp(x.idx)
	case starNode:
		if _, ok := x.recv.(litNode); ok {
			return true
		}
		return numberProp(x.recv)
	case notNode:
		return numberProp(x.x)
	case cmpNode:
		return numberProp(x.l) || numberProp(x.r)
	case logicNode:
		for _, o := range x.ops {
			if numberProp(o) {
				return true
			}
		}
	case callNode:
		for _, a := range x.args {
			if numberProp(a) {
				return true
			}
		}
	}
	return false
}

// Whatever Parse accepts, Render prints and Parse reads back to the same tree:
// the property that lets a tree stand for its text.
func FuzzRenderRoundTrip(f *testing.F) {
	for _, s := range []string{
		"a", "a.b[0].*", "!a && b || c", "contains(a, 'x')", "format('{0}', -1.5e3)",
		"a == b != c", "NaN", "-Infinity", "0x10", "'it''s'", "a[b[c]]", "!!!a", "success() || failure()",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, src string) {
		n, err := Parse(src, Limits{})
		if err != nil {
			return
		}
		text, err := Render(n, Limits{})
		if err != nil {
			// only a bound, or a property of a number ("0 .a" parses, but 0.a
			// prints as one malformed number), may refuse a tree Parse made
			if m := err.Error(); !strings.Contains(m, "longer than") && !strings.Contains(m, "deeper than") && !numberProp(n) {
				t.Fatalf("%q parsed but its tree is refused: %v", src, err)
			}
			return
		}
		back, err := Parse(text, Limits{})
		if err != nil || !equal(n, back) {
			t.Fatalf("%q rendered as %q, which reads as %v (%v)", src, text, back, err)
		}
		if again, err := Render(back, Limits{}); err != nil || again != text {
			t.Fatalf("%q: a second rendering is %q (%v), the first %q", src, again, err, text)
		}
	})
}
