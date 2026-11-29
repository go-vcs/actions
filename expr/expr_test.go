package expr

import (
	"context"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
)

func testEnv() *Env {
	return &Env{Contexts: map[string]any{
		"github": map[string]any{
			"event_name": "push", "ref": "refs/heads/main",
			"event": map[string]any{"labels": []any{
				map[string]any{"name": "bug"}, map[string]any{"name": "Docs"},
			}},
		},
		"matrix": map[string]any{"os": "linux", "n": 3, "list": []string{"a", "b"}},
		"env":    map[string]any{"EMPTY": "", "ZERO": "0"},
		"needs":  map[string]any{"build": map[string]any{"result": "success", "outputs": map[string]any{"v": "1.2"}}},
	}}
}

func TestEvaluate(t *testing.T) {
	cases := []struct {
		src  string
		want any
	}{
		{"1", 1.0}, {"-1.5", -1.5}, {"0xff", 255.0}, {"1e3", 1000.0}, {"'it''s'", "it's"},
		{"true", true}, {"null", nil}, {"1 == 1.0", true}, {"'ABC' == 'abc'", true},
		{"'a' < 'B'", true}, {"2 < 10", true}, {"'2' < '10'", false},
		{"null == 0", true}, {"null == ''", true}, {"'' == 0", true}, {"'1' == 1", true},
		{"true == 1", true}, {"'x' == 1", false}, {"NaN == NaN", false}, {"NaN != NaN", true},
		{"NaN < 1", false}, {"'abc' == null", false},
		{"matrix.os == 'linux'", true}, {"MATRIX.OS", "linux"}, {"matrix['os']", "linux"},
		{"matrix.list[1]", "b"}, {"matrix.list[5]", nil}, {"matrix.missing.deeper", nil},
		{"github.event.labels.*.name", filteredWant("bug", "Docs")},
		{"contains(github.event.labels.*.name, 'bug')", true},
		{"contains(github.event.labels.*.name, 'BUG')", true},
		{"contains('Hello World', 'WORLD')", true}, {"contains(matrix.n, 3)", true},
		{"startsWith(github.ref, 'refs/heads/')", true}, {"endsWith('abc', 'BC')", true},
		{"format('{0}-{1}-{0}', 'a', 2)", "a-2-a"}, {"format('{{x}} {0}', 1)", "{x} 1"},
		{"join(matrix.list, '+')", "a+b"}, {"join(matrix.list)", "a,b"}, {"join('x', ',')", "x"},
		{"toJSON(matrix.list)", "[\n  \"a\",\n  \"b\"\n]"}, {"toJSON(null)", "null"},
		{"fromJSON('{\"a\":[1,2]}').a[1]", 2.0}, {"fromJSON('true')", true},
		{"!true", false}, {"!''", true}, {"!!'x'", true},
		{"0 || 'x'", "x"}, {"'a' && 'b'", "b"}, {"'' && 'b'", ""}, {"null || false", false},
		{"1 == 1 && 2 == 3 || true", true}, {"1 < 2 == true", true},
		{"(1 == 1) == true", true}, {"success()", true}, {"failure()", false},
		{"always()", true}, {"cancelled()", false}, {"SUCCESS()", true},
		{"needs.build.outputs.v == 1.2", true}, {"env.EMPTY", ""}, {"!env.ZERO", false},
		{"inputs.x", nil}, {"join(null)", ""}, {"format('{0}', null)", ""},
		{"format('{0}', matrix.list)", "Array"}, {"format('{0}', github)", "Object"},
		{"1.5 + 0", nil},
	}
	for _, c := range cases {
		got, err := Evaluate(c.src, testEnv())
		if c.src == "1.5 + 0" {
			if err == nil {
				t.Errorf("%q: expected a syntax error", c.src)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", c.src, err)
			continue
		}
		if f, ok := c.want.(wantFiltered); ok {
			if !reflect.DeepEqual(got, []any(f)) {
				t.Errorf("%q = %#v, want %#v", c.src, got, []any(f))
			}
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q = %#v, want %#v", c.src, got, c.want)
		}
	}
}

type wantFiltered []any

func filteredWant(v ...any) wantFiltered { return v }

func TestNumbersAndStrings(t *testing.T) {
	for in, want := range map[string]string{
		"1": "1", "1.5": "1.5", "100000": "100000", "-0": "0", "1e21": "1e+21", "0.1": "0.1",
	} {
		v, err := Evaluate(in, nil)
		if err != nil {
			t.Fatal(in, err)
		}
		if got := ToString(v); got != want {
			t.Errorf("ToString(%s) = %q, want %q", in, got, want)
		}
	}
	if ToString(math.Inf(1)) != "Infinity" || ToString(math.NaN()) != "NaN" {
		t.Error("special numbers")
	}
	if !math.IsNaN(ToNumber("12abc")) || ToNumber(" 12 ") != 12 || ToNumber("0x10") != 16 {
		t.Error("ToNumber")
	}
}

func TestSyntaxErrors(t *testing.T) {
	for _, src := range []string{
		"", "1 +", "(", ")", "a.", "a[", "a[1", "'open", "foo(", "nosuchfn(1)", "contains(1)",
		"format()", "success(1)", "a b", "1 = 1", "a.*.", "@", "a..b", "0x", "1e",
	} {
		if _, err := Parse(src, Limits{}); err == nil {
			t.Errorf("%q parsed", src)
		}
	}
}

func TestUnavailableContext(t *testing.T) {
	_, err := Evaluate("bogus.x", testEnv())
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("got %v", err)
	}
	// a known context that is absent is null, not an error
	if v, err := Evaluate("secrets.X", testEnv()); err != nil || v != nil {
		t.Errorf("secrets.X = %v, %v", v, err)
	}
}

type fakeFiles struct{ got []string }

func (f *fakeFiles) HashFiles(_ context.Context, p []string) (string, error) {
	f.got = p
	return "h", nil
}

func TestHashFilesAndStatus(t *testing.T) {
	ff := &fakeFiles{}
	env := &Env{Files: ff, Status: StaticStatus{Failed: true}}
	v, err := Evaluate("hashFiles('**/go.sum', 'go.mod')", env)
	if err != nil || v != "h" || !reflect.DeepEqual(ff.got, []string{"**/go.sum", "go.mod"}) {
		t.Errorf("hashFiles: %v %v %v", v, err, ff.got)
	}
	if _, err := Evaluate("hashFiles('x')", nil); err == nil {
		t.Error("hashFiles without a HashFiler")
	}
	if _, err := Evaluate("hashFiles(1)", env); err == nil {
		t.Error("non-string pattern")
	}
	if v, _ := Evaluate("failure() && !success()", env); v != true {
		t.Error("status")
	}
}

func TestTemplate(t *testing.T) {
	env := testEnv()
	tp, err := ParseTemplate("os=${{ matrix.os }} n=${{ matrix.n }} s=${{ format('}}{0}', 'x') }}", Limits{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := tp.EvalString(env)
	if err != nil || got != "os=linux n=3 s=}x" {
		t.Errorf("%q %v", got, err)
	}
	one, _ := ParseTemplate("${{ matrix.list }}", Limits{})
	if v, _ := one.Eval(env); !reflect.DeepEqual(v, []any{"a", "b"}) || !one.Single() {
		t.Errorf("single expression keeps its type: %#v", v)
	}
	if _, err := ParseTemplate("a ${{ 1 ", Limits{}); err == nil {
		t.Error("unterminated")
	}
	lit, _ := ParseTemplate("plain", Limits{})
	if lit.HasExpr() {
		t.Error("literal has expr")
	}
}

func TestCondition(t *testing.T) {
	failed := &Env{Status: StaticStatus{Failed: true}, Contexts: testEnv().Contexts}
	for _, c := range []struct {
		src  string
		env  *Env
		want bool
	}{
		{"", failed, false}, // implicit success()
		{"always()", failed, true},
		{"failure()", failed, true},
		{"${{ failure() && github.event_name == 'push' }}", failed, true},
		{"github.event_name == 'push'", testEnv(), true},
		{"github.event_name == 'push'", failed, false},
		{"${{ false }}", testEnv(), false},
		{"cancelled() || always()", failed, true},
	} {
		tp, err := ParseCondition(c.src, Limits{})
		if err != nil {
			t.Fatal(c.src, err)
		}
		got, err := tp.EvalCondition(c.env)
		if err != nil || got != c.want {
			t.Errorf("%q = %v, %v, want %v", c.src, got, err, c.want)
		}
	}
}

// Every bound has a test that proves a refusal.
func TestBounds(t *testing.T) {
	lim := Limits{MaxLength: 100, MaxDepth: 10, MaxResult: 64, MaxJSONBytes: 32, MaxJSONDepth: 3, MaxJSONNodes: 8, MaxTemplate: 64, MaxTemplateEx: 2}
	refuse := func(name string, err error) {
		t.Helper()
		if err == nil {
			t.Errorf("%s: not refused", name)
		}
	}
	_, err := Parse(strings.Repeat("1 || ", 40)+"1", lim)
	refuse("length", err)
	_, err = Parse(strings.Repeat("(", 30)+"1"+strings.Repeat(")", 30), Limits{MaxDepth: 10})
	refuse("paren depth", err)
	_, err = Parse(strings.Repeat("!(", 30)+"1"+strings.Repeat(")", 30), Limits{MaxDepth: 10})
	refuse("not/paren depth", err)
	_, err = Parse("a"+strings.Repeat(".b", 30), Limits{MaxDepth: 10})
	refuse("property chain", err)
	_, err = Parse("a"+strings.Repeat("[0]", 30), Limits{MaxDepth: 10})
	refuse("index chain", err)
	_, err = Parse(strings.Repeat("!", 30)+"1", Limits{MaxDepth: 10})
	refuse("not run", err)
	_, err = Parse("1"+strings.Repeat(" == 1", 30), Limits{MaxDepth: 10})
	refuse("comparison chain", err)
	_, err = Parse(strings.Repeat("contains(", 30)+"1"+strings.Repeat(",1)", 30), Limits{MaxDepth: 10})
	refuse("call nesting", err)
	// flat && / || chains stay within the depth bound
	if _, err := Parse(strings.Repeat("a && ", 500)+"a", Limits{MaxDepth: 10}); err != nil {
		t.Errorf("a long && chain must parse: %v", err)
	}
	_, err = Evaluate("format('{0}{0}{0}{0}', 'xxxxxxxxxxxxxxxxxxxxxxxxx')", &Env{Limits: lim})
	refuse("format result", err)
	_, err = Evaluate("join(matrix.l, 'xxxxxxxxxx')", &Env{Limits: lim, Contexts: map[string]any{"matrix": map[string]any{"l": []any{"aaaaaaaaaa", "bbbbbbbbbb", "cccccccccc", "dddddddddd", "eeeeeeeeee", "ffffffffff"}}}})
	refuse("join result", err)
	_, err = Evaluate("toJSON(matrix.l)", &Env{Limits: lim, Contexts: map[string]any{"matrix": map[string]any{"l": []any{"aaaaaaaaaa", "bbbbbbbbbb", "cccccccccc", "dddddddddd", "eeeeeeeeee", "ffffffffff"}}}})
	refuse("toJSON result", err)
	_, err = Evaluate("fromJSON('"+strings.Repeat("1,", 40)+"1')", &Env{Limits: Limits{MaxJSONBytes: 32}})
	refuse("fromJSON size", err)
	_, err = Evaluate("fromJSON('[[[[1]]]]')", &Env{Limits: lim})
	refuse("fromJSON depth", err)
	_, err = Evaluate("fromJSON('[1,2,3,4,5,6,7,8,9]')", &Env{Limits: Limits{MaxJSONNodes: 8}})
	refuse("fromJSON nodes", err)
	_, err = Evaluate("fromJSON('[1] 2')", nil)
	refuse("fromJSON trailing data", err)
	_, err = ParseTemplate(strings.Repeat("x", 100), lim)
	refuse("template length", err)
	_, err = ParseTemplate("${{1}}${{2}}${{3}}", lim)
	refuse("template expression count", err)
	_, err = Parse("a", Limits{}) // defaults are sane
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("a", DefaultLimits().MaxLength+1)
	_, err = Parse(long, Limits{})
	refuse("default length", err)
}

// A secret that flows through an expression must never reach an error.
func TestErrorsNeverContainValues(t *testing.T) {
	const secret = "s3cr3t-TOKEN-value"
	env := &Env{Contexts: map[string]any{"secrets": map[string]any{"T": secret}}, Limits: Limits{MaxResult: 8, MaxJSONBytes: 8}}
	for _, src := range []string{
		"fromJSON(secrets.T)", "format(secrets.T)", "format('{0}{1}', secrets.T)",
		"format('{' , secrets.T)", "format(secrets.T, secrets.T)", "toJSON(secrets.T)",
		"join(secrets.T, secrets.T)", "hashFiles(secrets.T)", "hashFiles(1, secrets.T)",
		"format('{0}{0}{0}', secrets.T)", "bogus(secrets.T)", "secrets.T.x.y bogus",
		"fromJSON('" + secret + "')",
	} {
		_, err := Evaluate(src, env)
		if err == nil {
			// source text may legitimately hold a literal; only a VALUE is secret
			continue
		}
		if strings.Contains(src, "'"+secret) {
			continue
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("%q leaked the value: %v", src, err)
		}
	}
	tp, _ := ParseTemplate("x ${{ format('{0}{0}{0}', secrets.T) }}", Limits{})
	if _, err := tp.Eval(env); err == nil || strings.Contains(err.Error(), secret) {
		t.Errorf("template error: %v", err)
	}
}
