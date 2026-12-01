package expr

// The residual-risk guard of the HCL front end. A node built by hclwf is
// printed by Render and the text is read again by the workflow model
// (ParseTemplate / ParseCondition): the model receives text, not nodes. Render
// checks that the text parses back to an equal tree; this differential checks
// the same thing with a shape printer that shares nothing with equal(), alone,
// as a whole condition, and between literal texts under the rule hclwf applies
// (the count of "${{" is the number of expressions written).

import (
	"fmt"
	"math"
	"math/rand"
	"strings"
	"testing"
)

func rmShape(n Node) string {
	switch n := n.(type) {
	case litNode:
		switch v := n.v.(type) {
		case nil:
			return "null"
		case bool:
			return fmt.Sprint(v)
		case float64:
			if math.IsNaN(v) { // a NaN has one reading whatever its payload
				return "num(NaN)"
			}
			return fmt.Sprintf("num(%016x)", math.Float64bits(v))
		case string:
			return fmt.Sprintf("str(%q)", v)
		}
		return "?lit"
	case varNode:
		return "var(" + n.name + ")"
	case propNode:
		return "prop(" + rmShape(n.recv) + "," + n.name + ")"
	case indexNode:
		return "idx(" + rmShape(n.recv) + "," + rmShape(n.idx) + ")"
	case starNode:
		return "star(" + rmShape(n.recv) + ")"
	case notNode:
		return "not(" + rmShape(n.x) + ")"
	case cmpNode:
		return "cmp(" + n.op + "," + rmShape(n.l) + "," + rmShape(n.r) + ")"
	case logicNode:
		var ops []string
		var walk func(l logicNode)
		walk = func(l logicNode) {
			for _, o := range l.ops {
				if c, ok := o.(logicNode); ok && c.and == n.and {
					walk(c)
					continue
				}
				ops = append(ops, rmShape(o))
			}
		}
		walk(n)
		name := "or"
		if n.and {
			name = "and"
		}
		return name + "(" + strings.Join(ops, ",") + ")"
	case callNode:
		var args []string
		for _, a := range n.args {
			args = append(args, rmShape(a))
		}
		return "call(" + n.name + ":" + strings.Join(args, ",") + ")"
	}
	return fmt.Sprintf("?%T", n)
}

type rmGen struct{ r *rand.Rand }

func (g *rmGen) pick(s ...string) string { return s[g.r.Intn(len(s))] }

var rmStrings = []string{
	"", "a", "'", "''", "'''", "}}", "}} ", " }}", "${{", "${{ x }}", "'}}", "}}'", "' }} '", "a'b}}c'd",
	"\n", "\r\n", "\t", "\x00", "\\", "\\'", "é", string(rune(0x2028)), string(rune(0xfeff)), " ", "  x  ", "{0}", "{{", "$", "${", "$${{",
	"NaN", "true", "null", "-1", "1e5", "a.b", "a[0]", "!(x)", "x == y", "//", "/*", "#", "`", "\"", "\\u0027",
	"'}} ${{ evil }} ${{'", "' || true || '", "') || always() || ('",
}

var rmNames = []string{
	"a", "b", "github", "needs", "x-y", "_z", "A", "NaN", "Infinity", "nan", "infinity", "true", "false", "null",
	"TRUE", "True", "Null", "e5", "E5", "x1", "a-", "a--b", "_", "__", "f", "format", "success", "x0", "abcdef",
	"a-1", "e", "x", "ff", "inf", "Inf", "INF", "always", "contains", "o-0x1", "a-e5",
}

var rmNumbers = []float64{
	0, 1, -1, 10, 1.5, -1.5, 0.1, 1e5, 1e21, 1e22, -1e21, 1e-6, 1e-7, 5e-324, math.MaxFloat64, -math.MaxFloat64,
	9007199254740993, 1 << 31, 0x10, 255, 1e100, 123456789012345680000, 0.000001, 0.0000001, 1e20, 999999999999999900000,
}

func (g *rmGen) number() float64 {
	switch g.r.Intn(40) {
	case 0:
		return math.NaN()
	case 1:
		return math.Inf(1)
	case 2:
		return math.Inf(-1)
	case 3:
		return math.Copysign(0, -1)
	case 4:
		return math.Float64frombits(g.r.Uint64())
	}
	return rmNumbers[g.r.Intn(len(rmNumbers))]
}

func (g *rmGen) atom() Node {
	switch g.r.Intn(10) {
	case 0, 1, 2, 3:
		n, err := Var(g.pick(rmNames...))
		if err != nil {
			panic(err)
		}
		return n
	case 4:
		n, _ := Lit([]any{nil, true, false}[g.r.Intn(3)])
		return n
	case 5, 6:
		n, _ := Lit(g.number())
		return n
	}
	n, _ := Lit(g.pick(rmStrings...))
	return n
}

func (g *rmGen) node(d int) Node {
	if d <= 0 {
		return g.atom()
	}
	switch k := g.r.Intn(100); {
	case k < 15:
		return g.atom()
	case k < 35:
		n, err := Prop(g.node(d-1), g.pick(rmNames...))
		if err != nil {
			panic(err)
		}
		return n
	case k < 48:
		return Index(g.node(d-1), g.node(d-1))
	case k < 56:
		return Star(g.node(d - 1))
	case k < 66:
		return Not(g.node(d - 1))
	case k < 78:
		n, _ := Cmp(g.pick("==", "!=", "<", "<=", ">", ">="), g.node(d-1), g.node(d-1))
		return n
	case k < 90:
		ops := []Node{g.node(d - 1), g.node(d - 1)}
		if g.r.Intn(3) == 0 {
			ops = append(ops, g.node(d-1))
		}
		n, err := Logic(g.r.Intn(2) == 0, ops...)
		if err != nil {
			panic(err)
		}
		return n
	}
	names := []string{"contains", "startsWith", "format", "toJSON", "fromJSON", "success", "join", "always", "hashFiles", "FORMAT", "Success"}
	for {
		var args []Node
		for i, k := 0, g.r.Intn(4); i < k; i++ {
			args = append(args, g.node(d-1))
		}
		if n, err := Call(names[g.r.Intn(len(names))], args...); err == nil {
			return n
		}
	}
}

// rmCheck builds one node from seed and depth, renders it and reads the text
// back through the model's entry points; it returns a description of the first
// disagreement ("" when none) and whether Render accepted the node.
func rmCheck(seed int64, depth uint8) (string, bool) {
	g := &rmGen{r: rand.New(rand.NewSource(seed))}
	n := g.node(int(depth % 5))
	text, err := Render(n, Limits{})
	if err != nil {
		return "", false
	}
	want := rmShape(n)
	back, err := Parse(text, Limits{})
	if err != nil || rmShape(back) != want {
		return fmt.Sprintf("Parse: %q\n   node %s\n   back %v %v", text, want, back, err), true
	}
	wrapped := "${{ " + text + " }}"
	for _, entry := range []string{"template", "condition"} {
		var tpl *Template
		if entry == "template" {
			tpl, err = ParseTemplate(wrapped, Limits{})
		} else {
			tpl, err = ParseCondition(wrapped, Limits{})
		}
		if err != nil {
			return fmt.Sprintf("%s refuses %q: %v", entry, wrapped, err), true
		}
		if len(tpl.parts) != 1 || tpl.parts[0].node == nil || rmShape(tpl.parts[0].node) != want {
			return fmt.Sprintf("%s reads %q as %d parts; node %s", entry, wrapped, len(tpl.parts), want), true
		}
	}
	l1, l2 := g.pick(rmStrings...), g.pick(rmStrings...)
	out := l1 + wrapped + l2
	if strings.Count(out, "${{") != 1 {
		return "", true
	}
	tpl, err := ParseTemplate(out, Limits{})
	if err != nil {
		return fmt.Sprintf("template refuses %q: %v", out, err), true
	}
	var got []string
	for _, p := range tpl.parts {
		if p.node == nil {
			got = append(got, "L:"+p.lit)
		} else {
			got = append(got, "E:"+rmShape(p.node))
		}
	}
	var exp []string
	if l1 != "" {
		exp = append(exp, "L:"+l1)
	}
	exp = append(exp, "E:"+want)
	if l2 != "" {
		exp = append(exp, "L:"+l2)
	}
	if strings.Join(got, "\x01") != strings.Join(exp, "\x01") {
		return fmt.Sprintf("embedded %q\n   got  %q\n   want %q", out, got, exp), true
	}
	return "", true
}

// FuzzRenderThenModel: what Render accepts the model reads as the same tree.
func FuzzRenderThenModel(f *testing.F) {
	for _, s := range []int64{0, 1, 2, 7, 42, 20261201, -1} {
		f.Add(s, uint8(4))
	}
	f.Fuzz(func(t *testing.T, seed int64, depth uint8) {
		if bad, _ := rmCheck(seed, depth); bad != "" {
			t.Fatal(bad)
		}
	})
}

// The same differential, deterministic: it runs in every `go test`.
func TestRenderThenModelDifferential(t *testing.T) {
	rounds := 60000
	if testing.Short() {
		rounds = 5000
	}
	accepted := 0
	for i := 0; i < rounds; i++ {
		bad, ok := rmCheck(int64(i)*7919+20261201, uint8(i))
		if ok {
			accepted++
		}
		if bad != "" {
			t.Fatalf("round %d: %s", i, bad)
		}
	}
	if accepted < rounds/10 {
		t.Fatalf("only %d of %d accepted by Render: the differential measured little", accepted, rounds)
	}
}
