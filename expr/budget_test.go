package expr

import (
	"context"
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
)

type fileStub struct{}

func (fileStub) HashFiles(_ context.Context, p []string) (string, error) {
	return strings.Join(p, "|"), nil
}

func sweepEnv(lim Limits) *Env {
	return &Env{Limits: lim, Files: fileStub{}, Contexts: map[string]any{
		"github": map[string]any{
			"a": []any{1.0, 2.0, map[string]any{"b": "x"}},
			"n": map[string]any{"m": map[string]any{"k": "v"}},
		},
		"env": map[string]string{"A": "b"},
		"inputs": map[string]any{
			"l": []string{"a", "B"}, "m": map[string]string{"k": "v"},
			"o": []map[string]any{{"x": 1}, {"X": 2}}, "p": [][]int{{1, 2}, {3}},
			"q": []any{map[string]any{"x": 1.0}, map[string]any{"x": 2.0}},
		},
	}}
}

// cost is what an evaluation spends, read from the evaluator itself.
func cost(t *testing.T, src string) (int, any) {
	t.Helper()
	n, err := Parse(src, Limits{})
	if err != nil {
		t.Fatalf("%s: %v", src, err)
	}
	ev := evaluator{env: sweepEnv(Limits{}), lim: Limits{}.withDefaults()}
	v, err := ev.eval(n)
	if err != nil {
		t.Fatalf("%s: %v", src, err)
	}
	return ev.work, norm(v)
}

// Every point at which the budget is charged must refuse: with a budget of
// cost-1 the evaluation fails, with cost it gives the unbudgeted answer. A
// charge whose refusal is dropped makes the smallest accepted budget fall
// below the true cost.
func TestWorkBudgetSweep(t *testing.T) {
	for _, src := range []string{
		"github.n.m.k", "github.a[2].b", "github['n']['m']", "github.a.*.b", "github.*.m", "github.*.*",
		"fromJSON('[[1,2],[3]]').*.*", "!github.a", "github.a[0] < 2 && github.n.m.k == 'V'",
		"join(github.a.*.b, '-')", "join(github.a)", "format('{0}{1}', github.n.m.k, 'z')", "toJSON(github)",
		"contains(github.a, 2)", "startsWith(github.n.m.k, 'v') || 0", "endsWith('abc', 'c')", "hashFiles('x', 'y')",
		"inputs.q.*.x", "inputs.q.*.x.*", "format('abc')", "format('{0}', 'xyz')", "join(inputs.q.*.x, '+')", "inputs.q.*.*", "fromJSON('[1]')",
		"inputs.l", "inputs.l[1]", "inputs.m.k", "inputs.*", "inputs.l.*", "inputs.o.*.x", "inputs.o.*.X", "inputs.p.*.*", "inputs.*.*",
		"github.*.M", "github.a.*.zz", "github.n.*.K", "contains('abc', 'B')", "contains(github.a, 'x')", "contains(inputs.l, 'b')",
		"startsWith('ab', 'A')", "'abc' < 'abd'", "github.n.m.k == 'v'", "github.n.m.k != 'V'", "format('{0}{0}', 'ab')", "format('{{x}}')",
		"join(github.a, '')", "join(inputs.l)", "fromJSON('[1,2]')", "fromJSON('[[1],{\"a\":[2,3]}]')[1].a", "toJSON(github.a)", "toJSON(inputs)",
		"env", "github", "toJSON(env)", "github.n.*", "github.a.*", "github.a[2]", "env.A", "success() && always()", "fromJSON('{\"a\":1}').a", "github.a[1.0]", "github.b || github.a[0]",
	} {
		c, want := cost(t, src)
		if c < 2 {
			t.Errorf("%s: cost %d", src, c)
		}
		for k := 1; k < c; k++ {
			_, err := Evaluate(src, sweepEnv(Limits{MaxWork: k}))
			if err == nil || !strings.Contains(err.Error(), "work budget") {
				t.Errorf("%s with %d of %d: %v", src, k, c, err)
				break
			}
		}
		got, err := Evaluate(src, sweepEnv(Limits{MaxWork: c}))
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s with exactly %d: %v %v, want %v", src, c, got, err, want)
		}
	}
}

// The toJSON bound, one byte at a time: below the output's size a refusal,
// at it the exact text. No refusal is swallowed by an enclosing structure.
func TestToJSONBoundSweep(t *testing.T) {
	long := strings.Repeat("L", 60)
	// a long item LAST: a refusal swallowed there would leave room for the
	// few bytes after it
	for _, x := range []any{
		[]any{1.0, 2.0, long},
		[]any{[]any{1.0, long}},
		map[string]any{"a": 1.0, long: 1.0},
		map[string]any{"a": 1.0, "z": long},
		map[string]any{"a": []any{1.0}, "z": map[string]any{long: nil}},
	} {
		sweepJSON(t, map[string]any{"x": x})
	}
	sweepJSON(t, map[string]any{"x": map[string]any{
		"b": []any{1.0, "é<", nil, true, map[string]any{}}, "a": []any{}, "c": map[string]any{"k": []any{[]any{2.5}}},
		"f": []any{[]any{[]any{[]any{[]any{[]any{[]any{[]any{[]any{1.0}}}}}}}}, 1.0},
	}})
}

func sweepJSON(t *testing.T, ctx map[string]any) {
	t.Helper()
	want, err := Evaluate("toJSON(x)", &Env{Contexts: ctx})
	if err != nil {
		t.Fatal(err)
	}
	size := len(want.(string))
	for k := 1; k <= size+2; k++ {
		got, err := Evaluate("toJSON(x)", &Env{Contexts: ctx, Limits: Limits{MaxResult: k}})
		switch {
		case k < size && err == nil:
			t.Errorf("bound %d of %d accepted", k, size)
		case k >= size && (err != nil || got != want):
			t.Errorf("bound %d of %d: %v %v", k, size, got, err)
		}
	}
}

// toJSON must write what encoding/json writes, number by number.
func TestToJSONNumbersAndStrings(t *testing.T) {
	for _, f := range []float64{0, math.Copysign(0, -1), 1, -1, 1.5, 123456789012345, 1e15, 1e19, -1e19, 1e21, 1e300, 5e-324, 0.1, 100} {
		for _, s := range []string{"", "plain", "a\"b", "back\\slash", "tab\t", "é", "\x7f", "<&>", " "} {
			ctx := map[string]any{"v": map[string]any{"n": f, s: s}}
			got, err := Evaluate("toJSON(v)", &Env{Contexts: ctx})
			var buf strings.Builder
			enc := json.NewEncoder(&buf)
			enc.SetEscapeHTML(false)
			enc.SetIndent("", "  ")
			if err2 := enc.Encode(ctx["v"]); err2 != nil {
				t.Fatal(err2)
			}
			if err != nil || got != strings.TrimSuffix(buf.String(), "\n") {
				t.Errorf("%v %q: %q vs %q (%v)", f, s, got, buf.String(), err)
			}
		}
	}
}

// The walk ends at the first refused write: a value of 2^20 paths costs a few
// visits, not a million.
func TestToJSONWalkStopsAtTheBound(t *testing.T) {
	var v any = "x"
	for i := 0; i < 20; i++ {
		v = []any{v, v}
	}
	w := &jsonWriter{max: 64}
	w.value(v, 100, 0)
	if !w.failed || w.visits > 200 {
		t.Errorf("failed=%v after %d visits", w.failed, w.visits)
	}
}

// A string longer than the bound is refused before it is escaped: no copy of
// it, let alone a six-times longer one, is made.
func TestToJSONRefusesBeforeEscaping(t *testing.T) {
	big := strings.Repeat("\n", 8<<20)
	w := &jsonWriter{max: 1 << 10}
	before := totalAlloc()
	w.str(big)
	if !w.failed || (totalAlloc()-before)>>20 > 1 {
		t.Errorf("failed=%v after %d MiB", w.failed, (totalAlloc()-before)>>20)
	}
}

func TestSyntaxErrorIsReportedAsParsed(t *testing.T) {
	_, perr := Parse("1 +", Limits{})
	_, err := Evaluate("1 +", nil)
	if perr == nil || err == nil || err.Error() != perr.Error() {
		t.Errorf("%v vs %v", err, perr)
	}
}

func TestASCIIFoldLengths(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"ab", "abc", false}, {"abc", "ab", false}, {"", "", true}, {"AbC", "aBc", true}, {"a", "b", false}, {"é", "É", false}, {"@", "`", false}, {"[", "{", false}} {
		func() {
			defer func() {
				if recover() != nil {
					t.Errorf("%q %q: crashed instead of answering", c.a, c.b)
				}
			}()
			if asciiEqualFold(c.a, c.b) != c.want {
				t.Errorf("%q %q", c.a, c.b)
			}
		}()
	}
	if asciiLower("AZaz@[`{é") != "azaz@[`{é" {
		t.Error(asciiLower("AZaz@[`{é"))
	}
}
