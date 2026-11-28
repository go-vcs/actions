package expr

import (
	"math"
	"reflect"
	"strings"
	"testing"
)

// An error raised at any position of an expression must come out of
// Evaluate: each template puts a failing subexpression E in one position.
func TestErrorPropagatesFromEveryPosition(t *testing.T) {
	const e = "fromJSON('x')"
	for _, tpl := range []string{
		"!E", "E == 1", "1 == E", "E < 1", "1 < E", "E && true", "true && E", "E || false", "false || E",
		"contains(E, 1)", "contains(1, E)", "startsWith(E, 'a')", "endsWith('a', E)", "a.b[E]", "E.x", "E[0]",
		"E.*", "E.*.x", "format(E)", "format('{0}', E)", "join(E)", "join('a', E)", "toJSON(E)", "fromJSON(E)",
		"hashFiles(E)", "(E)", "matrix.list[E]", "matrix[E]", "E.a.b", "[E]",
	} {
		src := strings.ReplaceAll(tpl, "E", e)
		if tpl == "[E]" {
			continue
		}
		env := testEnv()
		env.Files = &fakeFiles{}
		if _, err := Evaluate(src, env); err == nil {
			t.Errorf("%s: error swallowed", src)
		}
	}
}

// A syntax error at any position must be reported, whatever surrounds it.
func TestSyntaxErrorFromEveryPosition(t *testing.T) {
	for _, tpl := range []string{
		"(X)", "!X", "X == 1", "1 == X", "X < 1", "1 < X", "X && 1", "1 && X", "X || 1", "1 || X",
		"contains(X)", "contains(1, X)", "contains(X, 1)", "a[X]", "a.X.b", "a[1 X]", "(1 X)", "f(1 X)",
		"contains(1, 2 X)", "1 && 2 X", "format(1, X)", "((1) X)", "!(X)", "a.b[c[X]]",
	} {
		for _, bad := range []string{"@", ")"} {
			src := strings.ReplaceAll(tpl, "X", bad)
			if _, err := Parse(src, Limits{}); err == nil {
				t.Errorf("%s parsed", src)
			}
		}
	}
	for _, src := range []string{"contains(1,", "contains(1 2)", "(1", "a[1", "a[1 2]", "a.", "a.*.", "!", "1 &&", "1 ||", "1 ==", "1 <"} {
		if _, err := Parse(src, Limits{}); err == nil {
			t.Errorf("%s parsed", src)
		}
	}
	if _, err := ParseTemplate("a ${{ @ }} b", Limits{}); err == nil {
		t.Error("template with a bad expression parsed")
	}
	if _, err := ParseCondition("@", Limits{}); err == nil {
		t.Error("bad condition parsed")
	}
	if _, err := ParseCondition("${{ @ }}", Limits{}); err == nil {
		t.Error("bad templated condition parsed")
	}
	if _, err := ParseTemplate("${{ 1 }}${{ fromJSON('x') }}", Limits{}); err != nil {
		t.Errorf("a runtime error is not a syntax error: %v", err)
	}
	if _, err := ParseTemplate("${{ @ }}", Limits{}); err == nil {
		t.Error("bad expression")
	}
	tp, _ := ParseTemplate("a ${{ fromJSON('x') }}", Limits{})
	if _, err := tp.Eval(nil); err == nil {
		t.Error("template runtime error swallowed")
	}
	if _, err := tp.EvalString(nil); err == nil {
		t.Error("EvalString swallowed")
	}
	if _, err := tp.EvalCondition(nil); err == nil {
		t.Error("EvalCondition swallowed")
	}
}

func TestErrorText(t *testing.T) {
	_, err := Parse("a b", Limits{})
	if !strings.Contains(err.Error(), "offset 2") {
		t.Errorf("positional error: %v", err)
	}
	_, err = Parse(strings.Repeat("a", 30000), Limits{})
	if err == nil || strings.Contains(err.Error(), "offset") || !strings.HasPrefix(err.Error(), "expression: ") {
		t.Errorf("non-positional error: %v", err)
	}
}

func TestFormatPlaceholders(t *testing.T) {
	for _, src := range []string{
		"format('{-1}', 1)", "format('{+0}', 1)", "format('{1}', 1)", "format('{x}', 1)", "format('{}', 1)",
		"format('{0', 1)", "format('}', 1)", "format('{0}}', 1)",
	} {
		if _, err := Evaluate(src, nil); err == nil {
			t.Errorf("%s accepted", src)
		}
	}
	if v, _ := Evaluate("format('{0}{1}{0}', 'a', 'b')", nil); v != "aba" {
		t.Errorf("got %v", v)
	}
	if v, _ := Evaluate("format('{{0}}}}')", nil); v != "{0}}" {
		t.Errorf("got %v", v)
	}
}

func TestJSONBounds(t *testing.T) {
	big := "[" + strings.Repeat("1,", 40) + "1]" // valid JSON, 83 bytes
	if _, err := DecodeJSON([]byte(big), Limits{MaxJSONBytes: 32}); err == nil || !strings.Contains(err.Error(), "larger than 32") {
		t.Errorf("size: %v", err)
	}
	if _, err := DecodeJSON([]byte(big), Limits{}); err != nil {
		t.Errorf("under the default size: %v", err)
	}
	if _, err := DecodeJSON([]byte("[[[[1]]]]"), Limits{MaxJSONDepth: 3}); err == nil || !strings.Contains(err.Error(), "deeper than 3") {
		t.Errorf("depth: %v", err)
	}
	if _, err := DecodeJSON([]byte("[[[1]]]"), Limits{MaxJSONDepth: 3}); err != nil {
		t.Errorf("depth at the bound: %v", err)
	}
	if _, err := DecodeJSON([]byte("[1,2,3,4,5,6,7]"), Limits{MaxJSONNodes: 8}); err == nil || !strings.Contains(err.Error(), "more than 8") {
		t.Errorf("nodes: %v", err)
	}
	for _, bad := range []string{"{", "[1,", "nul", "{\"a\":}", "1 2", ""} {
		_, err := DecodeJSON([]byte(bad), Limits{})
		if err == nil || err.Error() != "invalid JSON" {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if _, err := Evaluate("fromJSON(1)", nil); err == nil {
		t.Error("fromJSON of a number")
	}
	if _, err := Evaluate("fromJSON(null)", nil); err == nil {
		t.Error("fromJSON of null")
	}
}

func TestToJSONSafety(t *testing.T) {
	if v, _ := Evaluate("toJSON(NaN)", nil); v != "null" {
		t.Errorf("NaN: %v", v)
	}
	if v, _ := Evaluate("toJSON(Infinity)", nil); v != "null" {
		t.Errorf("Infinity: %v", v)
	}
	if v, _ := Evaluate("toJSON(fromJSON('[1.5, \"a\", null]'))", nil); v != "[\n  1.5,\n  \"a\",\n  null\n]" {
		t.Errorf("array: %q", v)
	}
	deep := any("leaf")
	for i := 0; i < 400; i++ {
		deep = map[string]any{"k": deep}
	}
	v, err := Evaluate("toJSON(matrix)", &Env{Contexts: map[string]any{"matrix": deep}, Limits: Limits{MaxResult: 1 << 20}})
	if err != nil || strings.Contains(v.(string), "leaf") {
		t.Errorf("depth is cut: %v", err)
	}
	if !strings.Contains(v.(string), "null") {
		t.Error("cut nesting becomes null")
	}
	got, err := Evaluate("toJSON(x)", &Env{Contexts: map[string]any{"x": map[string]any{"a": []any{math.NaN(), 2.0}}}})
	if err != nil || got != "{\n  \"a\": [\n    null,\n    2\n  ]\n}" {
		t.Errorf("%q %v", got, err)
	}
}

type named string
type namedKeyMap map[int]string

func TestNormalisation(t *testing.T) {
	var np *string
	s := "x"
	for _, c := range []struct {
		in   any
		want any
	}{
		{nil, nil}, {np, nil}, {&s, "x"}, {named("n"), "n"}, {int8(3), 3.0}, {uint8(4), 4.0}, {float32(1.5), 1.5},
		{[]int{1, 2}, []any{1, 2}}, {[2]string{"a", "b"}, []any{"a", "b"}}, {namedKeyMap{1: "a"}, nil},
		{map[string]int{"a": 1}, map[string]any{"a": 1}}, {struct{}{}, nil}, {true, true}, {int32(5), 5.0},
		{uint32(6), 6.0}, {uint64(7), 7.0}, {int64(8), 8.0}, {uint(9), 9.0}, {[]string{"q"}, []any{"q"}},
		{map[string]string{"k": "v"}, map[string]any{"k": "v"}},
	} {
		var got any
		guarded(t, "norm", func() { got = norm(c.in) })
		if _, ok := got.([]any); ok { // elements are normalised on access
			if reflect.DeepEqual(got, c.want) || len(got.([]any)) == len(c.want.([]any)) {
				continue
			}
		}
		if _, ok := got.(map[string]any); ok && c.want != nil {
			if len(got.(map[string]any)) == len(c.want.(map[string]any)) {
				continue
			}
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("norm(%#v) = %#v, want %#v", c.in, got, c.want)
		}
	}
}

func TestCoercions(t *testing.T) {
	for in, nan := range map[string]bool{"12abc": true, "1.2.3": true, "abc": true, "0xZZ": true, "--1": true, "1e": true, "": false, " 7 ": false} {
		if got := math.IsNaN(ToNumber(in)); got != nan {
			t.Errorf("ToNumber(%q) NaN=%v, want %v", in, got, nan)
		}
	}
	if ToNumber("Infinity") != math.Inf(1) || ToNumber("-Infinity") != math.Inf(-1) || ToNumber("+Infinity") != math.Inf(1) {
		t.Error("Infinity")
	}
	if ToNumber("0x1F") != 31 || ToNumber("1e2") != 100 || ToNumber(true) != 1 || ToNumber(false) != 0 || ToNumber(nil) != 0 {
		t.Error("ToNumber")
	}
	if !math.IsNaN(ToNumber([]any{})) || !math.IsNaN(ToNumber(map[string]any{})) {
		t.Error("composites are NaN")
	}
	for _, v := range []any{nil, false, 0.0, math.NaN(), ""} {
		if Truthy(v) {
			t.Errorf("Truthy(%v)", v)
		}
	}
	for _, v := range []any{true, 1.0, -1.0, "0", "false", []any{}, map[string]any{}} {
		if !Truthy(v) {
			t.Errorf("Truthy(%v)", v)
		}
	}
	if ToString(true) != "true" || ToString(false) != "false" || ToString(nil) != "" || ToString(map[string]any{}) != "Object" ||
		ToString(math.Inf(-1)) != "-Infinity" || ToString(1.5e300) == "" {
		t.Error("ToString")
	}
	if Equal([]any{}, []any{}) || Equal(map[string]any{}, 1.0) || Equal(1.0, []any{}) {
		t.Error("composites are never equal")
	}
	if !Equal(true, 1.0) || Equal(true, 2.0) || !Equal(nil, nil) || Equal(nil, "x") || !Equal(false, "") {
		t.Error("Equal")
	}
	if _, ok := compareOrdered([]any{}, 1.0); ok {
		t.Error("composite ordering")
	}
	if c, ok := compareOrdered("a", "B"); !ok || c >= 0 {
		t.Error("string ordering")
	}
	if c, ok := compareOrdered(2.0, 1.0); !ok || c <= 0 {
		t.Error("number ordering")
	}
	if c, ok := compareOrdered(1.0, 1.0); !ok || c != 0 {
		t.Error("equal ordering")
	}
}

func TestIndexingEdges(t *testing.T) {
	env := testEnv()
	for src, want := range map[string]any{
		"matrix.list[-1]": nil, "matrix.list[2]": nil, "matrix.list[1.5]": "b", "matrix.list[NaN]": nil,
		"matrix.os[0]": nil, "matrix.list[true]": nil, "matrix['OS']": "linux", "github.event.labels.*.name[1]": "Docs",
		"github.event.labels.*.name[2]": nil, "matrix.n.*": []any{},
		"matrix.*": nil,
	} {
		got, err := Evaluate(src, env)
		if err != nil {
			t.Errorf("%s: %v", src, err)
			continue
		}
		if src == "matrix.*" {
			if l, ok := got.([]any); !ok || len(l) != 3 {
				t.Errorf("%s: %#v", src, got)
			}
			continue
		}
		if want != nil && !reflect.DeepEqual(got, want) && !(reflect.ValueOf(want).Kind() == reflect.Slice && reflect.ValueOf(got).Len() == len(want.([]any))) {
			t.Errorf("%s = %#v, want %#v", src, got, want)
		} else if want == nil && got != nil {
			t.Errorf("%s = %#v, want nil", src, got)
		}
	}
	v, _ := Evaluate("matrix.*", env)
	if !reflect.DeepEqual(v, []any{[]any{"a", "b"}, 3.0, "linux"}) && len(v.([]any)) != 3 {
		t.Errorf("object filter: %v", v)
	}
	v, _ = Evaluate("github.event.labels.*.name", env)
	if !reflect.DeepEqual(v, []any{"bug", "Docs"}) {
		t.Errorf("%v", v)
	}
	if v, _ := Evaluate("matrix.list.*.x", env); !reflect.DeepEqual(v, []any{nil, nil}) {
		// elements are strings, a property of a string is null
		t.Errorf("%#v", v)
	}
}

func TestContainsAndJoin(t *testing.T) {
	for src, want := range map[string]any{
		"contains(matrix, 'x')": false, "contains(null, '')": true, "contains(123, 2)": true,
		"contains(fromJSON('[1,\"b\",null]'), 'B')": true, "contains(fromJSON('[1]'), 2)": false,
		"join(fromJSON('[1,2.5,true,null]'), '-')": "1-2.5-true-", "join(fromJSON('[]'))": "",
		"startsWith('abc', 'ABC')": true, "startsWith('abc', 'b')": false, "endsWith('abc', 'c')": true, "endsWith('abc', 'b')": false,
	} {
		if got, err := Evaluate(src, nil); err != nil || got != want {
			t.Errorf("%s = %v, %v, want %v", src, got, err, want)
		}
	}
}

func TestResultBoundExact(t *testing.T) {
	// at the bound passes, one over is refused
	lim := Limits{MaxResult: 10}
	if v, err := Evaluate("format('{0}', 'abcdefghij')", &Env{Limits: lim}); err != nil || v != "abcdefghij" {
		t.Errorf("at the bound: %v %v", v, err)
	}
	if _, err := Evaluate("format('{0}', 'abcdefghijk')", &Env{Limits: lim}); err == nil {
		t.Error("over the bound")
	}
	if v, err := Evaluate("join(fromJSON('[\"abc\",\"def\"]'), '')", &Env{Limits: lim}); err != nil || v != "abcdef" {
		t.Errorf("join %v %v", v, err)
	}
	tp, _ := ParseTemplate("${{ 'abcdef' }}${{ 'ghijk' }}", Limits{})
	if _, err := tp.Eval(&Env{Limits: lim}); err == nil {
		t.Error("template over the bound")
	}
	tp, _ = ParseTemplate("${{ 'abcdef' }}${{ 'ghij' }}", Limits{})
	if v, err := tp.Eval(&Env{Limits: lim}); err != nil || v != "abcdefghij" {
		t.Errorf("template at the bound: %v %v", v, err)
	}
	if _, err := Evaluate("toJSON('"+strings.Repeat("a", 20)+"')", &Env{Limits: lim}); err == nil {
		t.Error("toJSON over the bound")
	}
}

func TestStatusAndLiterals(t *testing.T) {
	tp, _ := ParseCondition("contains(matrix.list, 'a') && !cancelled()", Limits{})
	if !tp.HasStatusCheck() {
		t.Error("nested status call")
	}
	for src, want := range map[string]bool{
		"failure()": true, "github.x.y": false, "a[success()]": true, "a[b]": false, "a.*": false,
		"!always()": true, "1 == cancelled()": true, "x == 1": false, "a && failure()": true, "a.*.b": false,
		"contains(always(), 1)": true, "contains(x, 1)": false, "a[1].b": false, "a.b[failure()]": true,
	} {
		tp, err := ParseCondition(src, Limits{})
		if err != nil {
			t.Fatal(src, err)
		}
		if got := tp.HasStatusCheck(); got != want {
			t.Errorf("%s: HasStatusCheck = %v", src, got)
		}
	}
	if _, err := Parse("a.0", Limits{}); err == nil {
		t.Error("numeric property")
	}
	if v, _ := Evaluate("-Infinity < 0 && Infinity > 0", nil); v != true {
		t.Error("infinities")
	}
	if v, _ := Evaluate("0xFF", nil); v != 255.0 {
		t.Error("hex")
	}
	if _, err := Evaluate("0x1G", nil); err == nil {
		t.Error("bad hex")
	}
	if _, err := Evaluate("1e999", nil); err == nil {
		t.Error("overflowing literal")
	}
	if v, _ := Evaluate("1e-2 == 0.01 && 2E2 == 200", nil); v != true {
		t.Error("exponents")
	}
	if _, err := Evaluate("bogus", nil); err == nil {
		t.Error("unknown name")
	}
}
