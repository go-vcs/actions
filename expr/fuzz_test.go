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
		"secrets": map[string]any{"TOKEN": "tok"},
	}}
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
		if err != nil {
			if strings.Contains(err.Error(), "tok") && !strings.Contains(s, "tok") {
				t.Fatalf("error holds a context value: %v", err)
			}
		} else if str, ok := v.(string); ok && len(str) > fuzzLimits.MaxResult {
			t.Fatalf("result %d bytes over the bound", len(str))
		}
		if time.Since(start) > 5*time.Second {
			t.Fatalf("took %v", time.Since(start))
		}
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
