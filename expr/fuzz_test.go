package expr

import (
	"os"
	"strings"
	"testing"
	"time"
)

func fuzzSeeds(f *testing.F) {
	b, err := os.ReadFile("testdata/seeds.txt")
	if err != nil {
		f.Fatal(err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		f.Add(l)
	}
}

var fuzzLimits = Limits{MaxLength: 2000, MaxDepth: 30, MaxResult: 1 << 14, MaxJSONBytes: 1 << 12, MaxTemplate: 4000}

func fuzzEnv() *Env {
	return &Env{Limits: fuzzLimits, Status: StaticStatus{Succeeded: true}, Contexts: map[string]any{
		"github":  map[string]any{"event_name": "push", "event": map[string]any{"labels": []any{map[string]any{"name": "x"}}}},
		"matrix":  map[string]any{"os": "linux", "list": []any{"a", 1.0, nil, true}, "include": []any{map[string]any{"os": "m"}}},
		"needs":   map[string]any{"build": map[string]any{"result": "success", "outputs": map[string]any{"matrix": `{"a":[1]}`}}},
		"secrets": map[string]any{"TOKEN": "tok", "PIN": "4815162342"},
	}}
}

// typedEnv carries the typed contexts a caller may pass instead of JSON
// shapes: string maps and slices, named types, pointers, numbers.
func typedEnv() *Env {
	type name string
	n := 7
	return &Env{Limits: fuzzLimits, Status: StaticStatus{Succeeded: true}, Contexts: map[string]any{
		"env":     map[string]string{"A": "b", "a": "c", "PIN": "4815162342"},
		"inputs":  map[string]any{"n": int64(3), "u": uint8(2), "f": float32(1.5), "p": &n, "s": name("x"), "l": []string{"a", "B"}},
		"matrix":  map[string][]string{"os": {"linux", "mac"}},
		"secrets": map[name]string{"PIN": "4815162342"},
		"github":  map[string]any{"event_name": "push"},
	}}
}

// checkRun is the invariant of every fuzz target: no error holds a secret
// that the expression did not itself contain, the result respects the bound
// and the run ends.
func checkRun(t *testing.T, s string, v any, err error, start time.Time) {
	t.Helper()
	if err != nil {
		for _, secret := range []string{"tok", "4815162342"} {
			if strings.Contains(err.Error(), secret) && !strings.Contains(s, secret) {
				t.Fatalf("error holds a context value: %v", err)
			}
		}
	} else if str, ok := v.(string); ok && len(str) > fuzzLimits.MaxResult {
		t.Fatalf("result %d bytes over the bound", len(str))
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("took %v", time.Since(start))
	}
}

// FuzzTyped: the same invariants on typed (non-JSON) contexts.
func FuzzTyped(f *testing.F) {
	fuzzSeeds(f)
	f.Add("env.a == env.A && inputs.p == 7 && join(inputs.l) && matrix.os[1]")
	f.Add("format('{0}', secrets.PIN)")
	f.Fuzz(func(t *testing.T, s string) {
		start := time.Now()
		v, err := Evaluate(s, typedEnv())
		checkRun(t, s, v, err, start)
	})
}

// FuzzEvalCondition: conditions, with and without a status function.
func FuzzEvalCondition(f *testing.F) {
	fuzzSeeds(f)
	f.Add("${{ failure() && endsWith(github.event_name, 'sh') }}")
	f.Add("success() && format(format('{{{0}}}', secrets.PIN))")
	f.Fuzz(func(t *testing.T, s string) {
		start := time.Now()
		tp, err := ParseTemplate(s, fuzzLimits)
		if err != nil {
			return
		}
		for _, env := range []*Env{fuzzEnv(), typedEnv()} {
			_, err = tp.EvalCondition(env)
			checkRun(t, s, nil, err, start)
		}
	})
}

// FuzzParse: the parser never panics, never hangs and honours its bounds.
func FuzzParse(f *testing.F) {
	fuzzSeeds(f)
	f.Fuzz(func(t *testing.T, s string) {
		n, err := Parse(s, fuzzLimits)
		if err == nil && n.depth() > fuzzLimits.MaxDepth {
			t.Fatalf("depth %d over the bound", n.depth())
		}
	})
}

// FuzzEvaluate: evaluation of any parsable input terminates, stays within the
// result bound and never puts the secret value in an error.
func FuzzEvaluate(f *testing.F) {
	fuzzSeeds(f)
	f.Fuzz(func(t *testing.T, s string) {
		start := time.Now()
		v, err := Evaluate(s, fuzzEnv())
		checkRun(t, s, v, err, start)
	})
}

// FuzzTemplate: ${{ }} scanning and evaluation.
func FuzzTemplate(f *testing.F) {
	fuzzSeeds(f)
	f.Add("a ${{ matrix.os }} b ${{ format('}}', 1) }}")
	f.Fuzz(func(t *testing.T, s string) {
		tp, err := ParseTemplate(s, fuzzLimits)
		if err != nil {
			return
		}
		_, _ = tp.Eval(fuzzEnv())
	})
}

// FuzzDecodeJSON: the fromJSON front end.
func FuzzDecodeJSON(f *testing.F) {
	for _, s := range []string{`{"a":[1,2]}`, `[]`, `[[[[[[[[1]]]]]]]]`, `"x"`, `1e999`, `{"a":`, ``} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		_, _ = DecodeJSON([]byte(s), Limits{MaxJSONBytes: 1 << 10, MaxJSONDepth: 8, MaxJSONNodes: 100})
	})
}
