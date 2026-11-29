package expr

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
)

// guarded runs f and turns a panic into a test failure, so that a guard that
// disappears is reported by an assertion naming the input, not by a crash.
func guarded(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("%s: crashed instead of answering: %v", what, r)
		}
	}()
	f()
}

// Every position at which a sub-parse can fail must return that failure.
func TestNoPanicNoSilenceOnMalformedInput(t *testing.T) {
	for _, src := range []string{
		"1 + @", "1 +", ")", "1 || )", "1 && )", "1 == )", "1 < )", "!)", "!!)",
		"a[)", "a[]]", "a[1", "()", "(1", "join(,)", "join(a", "join(a b)", "'abc", "1 || 'abc",
		"a.", "a.1", "a[", "f(1)", "foo()", "contains(1)", "contains(1,2,3)", "(a))",
	} {
		guarded(t, src, func() {
			if _, err := Parse(src, Limits{}); err == nil {
				t.Errorf("%q: accepted", src)
			}
			if _, err := Evaluate(src, nil); err == nil {
				t.Errorf("%q: evaluated", src)
			}
			if _, err := ParseTemplate("x ${{ "+src+" }}", Limits{}); err == nil {
				t.Errorf("%q: accepted in a template", src)
			}
		})
	}
}

func TestUnterminatedTemplates(t *testing.T) {
	for _, src := range []string{"${{", "a ${{ 1", "${{ 1 }", "${{ 'x }}", "${{ 1 }} ${{ 2"} {
		guarded(t, src, func() {
			if _, err := ParseTemplate(src, Limits{}); err == nil || !strings.Contains(err.Error(), "unterminated") {
				t.Errorf("%q: %v", src, err)
			}
		})
	}
}

func TestEvaluateReportsParseError(t *testing.T) {
	_, err := Evaluate("1 +", nil)
	var e *Error
	if !errors.As(err, &e) || !strings.Contains(e.Msg, "unexpected") {
		t.Errorf("got %#v", err)
	}
	if _, err := Evaluate("foo()", nil); err == nil || !strings.Contains(err.Error(), "unknown function") {
		t.Errorf("unknown function: %v", err)
	}
	if _, err := Evaluate("join(a b)", nil); err == nil || !strings.Contains(err.Error(), "expected ')'") {
		t.Errorf("missing paren: %v", err)
	}
	if _, err := Evaluate("fromJSON(1)", nil); err == nil || !strings.Contains(err.Error(), "takes a string") {
		t.Errorf("fromJSON of a number: %v", err)
	}
}

func posOf(t *testing.T, src string, lim Limits) int {
	t.Helper()
	_, err := Parse(src, lim)
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("%q: want a parse error, got %v", src, err)
	}
	return e.Pos
}

// The depth refusal is raised where the bound is crossed, not only at the end.
func TestDepthRefusalPosition(t *testing.T) {
	lim := Limits{MaxDepth: 3}
	for _, c := range []struct {
		src  string
		want int
	}{
		{"a==a==a==a", 7},                 // the third comparison
		{"a == !!!!a", 5},                 // the run of "!"
		{"a.b.c.d", 5},                    // the third property access
		{"a[a[a[a[a]]]]", 7},              // the fourth bracket (parser nesting)
		{"join(join(join(join(a))))", 15}, // the fourth call (parser nesting)
		{"(((((a)))))", 3},
	} {
		if got := posOf(t, c.src, lim); got != c.want {
			t.Errorf("%q: error at %d, want %d", c.src, got, c.want)
		}
	}
	// the final check on the whole tree, and a leaf is depth 1
	if _, err := Parse("a||b", Limits{MaxDepth: 1}); err == nil {
		t.Error("a||b at depth 1 accepted")
	}
	if _, err := Parse("a||b", Limits{MaxDepth: 2}); err != nil {
		t.Errorf("a||b at depth 2: %v", err)
	}
	if _, err := Parse("a", Limits{MaxDepth: 1}); err != nil {
		t.Errorf("a at depth 1: %v", err)
	}
	if _, err := Parse("a&&b||c", Limits{MaxDepth: 3}); err != nil {
		t.Errorf("a&&b||c at depth 3: %v", err)
	}
	if _, err := Parse("a&&b||c", Limits{MaxDepth: 2}); err == nil {
		t.Error("a&&b||c at depth 2 accepted")
	}
}

func TestUnorderedComparisons(t *testing.T) {
	for src, want := range map[string]bool{
		"1 <= NaN": false, "1 >= NaN": false, "NaN <= 1": false, "NaN >= NaN": false,
		"NaN < 1": false, "NaN > 1": false, "NaN == NaN": false, "NaN != NaN": true,
		"'a' <= 1": false, "'a' >= 1": false, "1 <= 1": true, "1 >= 1": true, "1 < 2": true, "2 > 1": true,
		"fromJSON('[]') <= 1": false, "fromJSON('{}') >= 1": false, "fromJSON('[]') == fromJSON('[]')": false,
		"fromJSON('[]') == 0": false, "fromJSON('{}') != 1": true, "null <= 0": true,
	} {
		got, err := Evaluate(src, nil)
		if err != nil || got != want {
			t.Errorf("%s = %v, %v; want %v", src, got, err, want)
		}
	}
}

func TestPropertyExactKeyWins(t *testing.T) {
	env := &Env{Contexts: map[string]any{"github": map[string]any{"a": 1.0, "A": 2.0, "b": 3.0}}}
	for i := 0; i < 200; i++ {
		got, err := Evaluate("github.a", env)
		if err != nil || got != 1.0 {
			t.Fatalf("github.a = %v, %v", got, err)
		}
	}
	if got, _ := Evaluate("github.B", env); got != 3.0 {
		t.Errorf("case-insensitive fallback: %v", got)
	}
	if got, _ := Evaluate("github.c", env); got != nil {
		t.Errorf("missing: %v", got)
	}
	if got, _ := Evaluate("github.a.b", env); got != nil {
		t.Errorf("property of a number: %v", got)
	}
}

func TestIndexBoundaries(t *testing.T) { guarded(t, "index", func() { indexBoundaries(t) }) }

func indexBoundaries(t *testing.T) {
	env := &Env{Contexts: map[string]any{"github": map[string]any{"l": []any{"x", "y"}}}}
	for src, want := range map[string]any{
		"github.l[0]": "x", "github.l[1]": "y", "github.l[2]": nil, "github.l[-1]": nil,
		"github.l[NaN]": nil, "github.l[Infinity]": nil, "github.l[1.5]": "y",
		"github.nope[0]": nil, "github[0]": nil, "github.l.*[0]": "x", "github.l['x']": nil,
	} {
		got, err := Evaluate(src, env)
		if err != nil || got != want {
			t.Errorf("%s = %v, %v; want %v", src, got, err, want)
		}
	}
	got, _ := Evaluate("fromJSON('[{\"a\":[1,2]},{\"a\":[3]}]').*.a[1]", nil)
	if l, ok := got.([]any); !ok || len(l) != 1 || l[0] != 3.0 {
		t.Errorf("index of a filtered array: %#v", got)
	}
}

type errFiles struct{}

func (errFiles) HashFiles(context.Context, []string) (string, error) {
	return "", errors.New("secret-path /etc/shadow")
}

func TestHashFilesRefusals(t *testing.T) { guarded(t, "hashFiles", func() { hashFilesRefusals(t) }) }

func hashFilesRefusals(t *testing.T) {
	if _, err := Evaluate("hashFiles('a')", nil); err == nil || !strings.Contains(err.Error(), "not available") {
		t.Errorf("no file system: %v", err)
	}
	_, err := Evaluate("hashFiles('a')", &Env{Files: errFiles{}})
	if err == nil || !strings.Contains(err.Error(), "hashFiles failed") || strings.Contains(err.Error(), "shadow") {
		t.Errorf("a failing file system must be reported without its text: %v", err)
	}
	if _, err := Evaluate("hashFiles(1)", &Env{Files: errFiles{}}); err == nil || !strings.Contains(err.Error(), "string patterns") {
		t.Errorf("non-string pattern: %v", err)
	}
}

func TestNilStatus(t *testing.T) { guarded(t, "status", func() { nilStatus(t) }) }

func nilStatus(t *testing.T) {
	for src, want := range map[string]bool{"success()": true, "failure()": false, "cancelled()": false, "always()": true} {
		got, err := Evaluate(src, &Env{})
		if err != nil || got != want {
			t.Errorf("%s with no Status = %v, %v", src, got, err)
		}
	}
	st := &Env{Status: StaticStatus{Failed: true}}
	for src, want := range map[string]bool{"success()": false, "failure()": true, "cancelled()": false} {
		if got, _ := Evaluate(src, st); got != want {
			t.Errorf("%s with failed status = %v", src, got)
		}
	}
	if got, _ := Evaluate("cancelled()", &Env{Status: StaticStatus{Canceled: true}}); got != true {
		t.Error("cancelled()")
	}
}

func TestFormatErrors(t *testing.T) {
	for src, want := range map[string]string{
		"format('{0')": "unclosed", "format('{')": "unclosed", "format('{x}', 1)": "invalid placeholder",
		"format('{-1}', 1)": "invalid placeholder", "format('{+0}', 1)": "invalid placeholder",
		"format('{}', 1)": "invalid placeholder", "format('{1}', 1)": "has no argument", "format('{0}')": "has no argument",
	} {
		guarded(t, src, func() {
			if _, err := Evaluate(src, nil); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v, want %q", src, err, want)
			}
		})
	}
	if got, _ := Evaluate("format('{0}{1}', 'a', 'b')", nil); got != "ab" {
		t.Errorf("format: %v", got)
	}
}

func TestNormNilPointers(t *testing.T) {
	var p *int
	var m *map[string]any
	guarded(t, "nil pointer", func() {
		if norm(p) != nil || norm(m) != nil {
			t.Error("a nil pointer is null")
		}
	})
	guarded(t, "followed pointer", func() {
		n := 7
		if norm(&n) != 7.0 {
			t.Errorf("a pointer is followed: %v", norm(&n))
		}
		var ip any = (*string)(nil)
		if norm(ip) != nil {
			t.Error("typed nil in an interface")
		}
	})
}

func TestNumberStringsAreNotParsedLeniently(t *testing.T) {
	for _, s := range []string{"inf", "+Inf", "-inf", "infinity", "nan", "NaN ", "1_0", "0x", "0xZZ", "1,5", "e", "--1", "1 2"} {
		if f := ToNumber(s); !math.IsNaN(f) {
			if strings.TrimSpace(s) == "NaN" { // the literal NaN is NaN
				continue
			}
			t.Errorf("ToNumber(%q) = %v, want NaN", s, f)
		}
	}
	for s, want := range map[string]float64{"1e3": 1000, " 42 ": 42, "-1.5": -1.5, "+2": 2, "0x10": 16, ".5": 0.5} {
		if f := ToNumber(s); f != want {
			t.Errorf("ToNumber(%q) = %v", s, f)
		}
	}
}

func TestHasExpr(t *testing.T) {
	for src, want := range map[string]bool{"plain": false, "": false, "a ${{ 1 }}": true, "${{ 1 }}": true, "${{ 1 }} b ${{ 2 }}": true} {
		tpl, err := ParseTemplate(src, Limits{})
		if err != nil {
			t.Fatal(err)
		}
		if tpl.HasExpr() != want {
			t.Errorf("%q: HasExpr = %v", src, tpl.HasExpr())
		}
	}
}
