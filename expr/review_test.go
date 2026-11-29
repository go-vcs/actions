package expr

import (
	"context"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"
)

// Regression tests for the security review of the first expr release.

func TestFormatErrorsNeverEchoPlaceholders(t *testing.T) {
	env := &Env{Contexts: map[string]any{"secrets": map[string]any{"PIN": "4815162342", "N": "-7"}}}
	for _, src := range []string{
		"format(format('{{{0}}}', secrets.PIN))", // the secret becomes a placeholder
		"format(format('{{{0}}}', secrets.N))",   // "{-7}"
		"format(format('{{{0}}} {{{0}}}', secrets.PIN), 1)",
		"format('{99999999999999999999}', 1)",
		"format('{5}', 1)",
	} {
		_, err := Evaluate(src, env)
		if err == nil {
			t.Errorf("%s: accepted", src)
			continue
		}
		if strings.Contains(err.Error(), "4815162342") || strings.Contains(err.Error(), "-7") || strings.Contains(err.Error(), "99999") {
			t.Errorf("%s: error holds the secret: %v", src, err)
		}
	}
}

func TestFormatPlaceholderIsDigitsOnly(t *testing.T) {
	for _, ph := range []string{"-0", "+0", " 0", "0 ", "", "0x0", "00a", "٣", "00", "01"} {
		if _, err := Evaluate("format('{"+ph+"}', 'x')", nil); err == nil {
			t.Errorf("{%s} accepted", ph)
		}
	}
	if v, err := Evaluate("format('{0}-{0}-{1}', 'x', 'y')", nil); err != nil || v != "x-x-y" {
		t.Errorf("%v %v", v, err)
	}
}

func TestPropertyCaseFoldIsDeterministic(t *testing.T) {
	for i := 0; i < 300; i++ {
		v, err := Evaluate(`fromJSON('{"Admin":false,"ADMIN":true,"admiN":false}').admin`, &Env{})
		if err != nil || v != true {
			t.Fatalf("run %d: %v %v (the smallest matching key, ADMIN, must win)", i, v, err)
		}
	}
	// two context names differing by case: the smallest, "GITHUB", wins
	env := &Env{Contexts: map[string]any{"github": map[string]any{"B": 1.0}, "GITHUB": map[string]any{"B": 9.0}}}
	for i := 0; i < 100; i++ {
		if v, _ := Evaluate("github.B", env); v != 9.0 {
			t.Fatalf("context choice: %v", v)
		}
	}
	if v, _ := Evaluate("-0 == 0 && toJSON(-0)", nil); v != "-0" && v != "0" {
		t.Errorf("%v", v)
	}
}

func TestEnvIsNotCachedAcrossEvaluations(t *testing.T) {
	env := &Env{Contexts: map[string]any{"env": map[string]any{"X": "old"}}}
	if v, _ := Evaluate("env.X", env); v != "old" {
		t.Fatal(v)
	}
	env.Contexts["env"] = map[string]any{"X": "new"}
	env.Contexts["steps"] = map[string]any{"s": map[string]any{"ok": "true"}}
	if v, _ := Evaluate("env.X", env); v != "new" {
		t.Errorf("stale context: %v", v)
	}
	if v, _ := Evaluate("steps.s.ok == 'true'", env); v != true {
		t.Errorf("a context added later is invisible: %v", v)
	}
}

func TestSharedEnvIsRaceFree(t *testing.T) {
	env := &Env{Contexts: map[string]any{"github": map[string]any{"ref": "main"}, "env": map[string]string{"A": "b"}}}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				if v, err := Evaluate("github.ref == 'main' && env.A == 'b'", env); err != nil || v != true {
					t.Errorf("%v %v", v, err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestOneOrdinalFold(t *testing.T) {
	env := &Env{Contexts: map[string]any{"github": map[string]any{"a": "maſter", "b": "İd", "c": "MaStEr"}}}
	for src, want := range map[string]bool{
		"github.a == 'master'":               false, // U+017F is not an ASCII letter
		"contains(github.a, 'master')":       false,
		"startsWith(github.a, 'mas')":        false,
		"endsWith(github.a, 'ter')":          true,
		"github.b == 'id'":                   false,
		"startsWith(github.b, 'id')":         false,
		"github.c == 'master'":               true,
		"contains(github.c, 'ASTE')":         true,
		"startsWith(github.c, 'MAS')":        true,
		"endsWith(github.c, 'TER')":          true,
		"'a' < 'B'":                          true,
		"'_' < 'a'":                          true, // ordinal: '_' (0x5f) sorts below 'a' after folding
		"'Z' > 'a'":                          true,
		"github.a < github.c":                false,
		"fromJSON('{\"É\":1}')['é'] == null": true,
		"fromJSON('{\"É\":1}')['É'] == 1":    true,
		"fromJSON('{\"AbC\":1}').aBc == 1":   true,
	} {
		got, err := Evaluate(src, env)
		if err != nil || got != want {
			t.Errorf("%s = %v, %v; want %v", src, got, err, want)
		}
	}
}

func TestCompositesAreNotText(t *testing.T) {
	env := &Env{Contexts: map[string]any{"github": map[string]any{"k": "v"}}}
	for _, src := range []string{
		"startsWith(github, 'obj')", "startsWith('Object', github)", "endsWith(github, 'ect')",
		"contains('an Object', github)", "contains(github, 'k')", "startsWith(fromJSON('[1]'), 'arr')",
		"endsWith('x', fromJSON('[]'))", "contains('Array', fromJSON('[]'))",
	} {
		if v, err := Evaluate(src, env); err != nil || v != false {
			t.Errorf("%s = %v, %v", src, v, err)
		}
	}
	if v, _ := Evaluate("contains(fromJSON('[1,\"a\"]'), 'A')", env); v != true {
		t.Errorf("array membership: %v", v)
	}
}

func TestStarStarFlattens(t *testing.T) {
	for src, want := range map[string]string{
		"join(fromJSON('[[1,2],[3]]').*.*)":           "1,2,3",
		"join(fromJSON('{\"a\":[1],\"b\":[2]}').*.*)": "1,2",
		"join(fromJSON('[[[1]],[[2]]]').*.*.*)":       "1,2",
		"join(fromJSON('[1,2]').*.*)":                 "",
	} {
		if v, err := Evaluate(src, nil); err != nil || v != want {
			t.Errorf("%s = %q, %v; want %q", src, v, err, want)
		}
	}
}

// bigCtx is about 0.9 MiB of pretty JSON for n = 7000.
func bigCtx(n int) map[string]any {
	arr := make([]any, n)
	for i := range arr {
		arr[i] = map[string]any{"id": float64(i), "message": strings.Repeat("m", 60)}
	}
	return map[string]any{"event": map[string]any{"commits": arr}}
}

func totalAlloc() uint64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.TotalAlloc
}

// withMemLimit runs f with a soft memory limit, as a CI runner would have.
func withMemLimit(t *testing.T, f func()) {
	t.Helper()
	old := debug.SetMemoryLimit(256 << 20)
	defer debug.SetMemoryLimit(old)
	f()
}

func TestWorkBudgetRefusesRepeatedToJSON(t *testing.T) {
	withMemLimit(t, func() {
		env := &Env{Contexts: map[string]any{"github": bigCtx(7000)}}
		if v, err := Evaluate("toJSON(github)", env); err != nil || len(v.(string)) < 500<<10 {
			t.Fatalf("one call must work: %v", err)
		}
		src := strings.Repeat("toJSON(github)<1||", 100) + "1"
		before := totalAlloc()
		_, err := Evaluate(src, env)
		if err == nil || !strings.Contains(err.Error(), "work budget") {
			t.Fatalf("100 toJSON calls were not refused: %v", err)
		}
		if used := (totalAlloc() - before) >> 20; used > 200 { // total allocation, not live memory
			t.Errorf("the refusal came after %d MiB of allocation", used)
		}
	})
}

func TestWorkBudgetRefusesLiveFormatResults(t *testing.T) {
	withMemLimit(t, func() {
		lit := "'aaaaaaaaaaaaaaaa'"
		for i := 0; i < 4; i++ { // 16 * 16^4 = 1 MiB
			lit = "format('" + strings.Repeat("{0}", 16) + "'," + lit + ")"
		}
		args := make([]string, 64)
		for i := range args {
			args[i] = lit
		}
		before := totalAlloc()
		_, err := Evaluate("hashFiles("+strings.Join(args, ",")+")", &Env{Files: noFiles{}})
		if err == nil || !strings.Contains(err.Error(), "work budget") {
			t.Fatalf("64 MiB of live results were not refused: %v", err)
		}
		if used := (totalAlloc() - before) >> 20; used > 120 {
			t.Errorf("the refusal came after %d MiB of allocation", used)
		}
	})
}

type noFiles struct{}

func (noFiles) HashFiles(context.Context, []string) (string, error) { return "", nil }

func TestToJSONStopsWhileWalking(t *testing.T) {
	withMemLimit(t, func() {
		env := &Env{Contexts: map[string]any{"github": bigCtx(100000)}}
		before := totalAlloc()
		_, err := Evaluate("toJSON(github)", env)
		if err == nil {
			t.Fatal("a value over the bound was encoded")
		}
		if used := (totalAlloc() - before) >> 20; used > 8 {
			t.Errorf("%d MiB allocated against a 1 MiB bound", used)
		}
	})
}

func TestToJSONSharedValuesAreBoundedByOutput(t *testing.T) {
	var v any = "x"
	for i := 0; i < 22; i++ { // 2^22 paths through one shared value (TestToJSONWalkStopsAtTheBound counts the visits)
		v = []any{v, v}
	}
	env := &Env{Contexts: map[string]any{"matrix": v}, Limits: Limits{MaxJSONDepth: 64}}
	start := time.Now()
	_, err := Evaluate("toJSON(matrix)", env)
	if err == nil {
		t.Fatal("accepted")
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("took %v", time.Since(start))
	}
}

func TestToJSONMatchesEncodingJSON(t *testing.T) {
	env := &Env{Contexts: map[string]any{"x": map[string]any{
		"b": []any{}, "a": map[string]any{}, "s": "<&> \"\n é", "n": 1.5e300, "i": 3.0, "t": true, "z": nil,
		"deep": []any{[]any{map[string]any{"k": []any{1.0}}}},
	}}}
	got, err := Evaluate("toJSON(x)", env)
	want := "{\n  \"a\": {},\n  \"b\": [],\n  \"deep\": [\n    [\n      {\n        \"k\": [\n          1\n        ]\n      }\n    ]\n  ],\n" +
		"  \"i\": 3,\n  \"n\": 1.5e+300,\n  \"s\": \"<&>\\u2028\\\"\\n é\",\n  \"t\": true,\n  \"z\": null\n}"
	if err != nil || got != want {
		t.Errorf("%q\n%v", got, err)
	}
}

func TestTypedContextsAreNormalisedOnce(t *testing.T) {
	m := make(map[string]string, 20000)
	for i := 0; i < 20000; i++ {
		m["K"+strings.Repeat("x", i%9)+time.Duration(i).String()] = "v"
	}
	env := &Env{Contexts: map[string]any{"env": m}}
	before := totalAlloc()
	if _, err := Evaluate(strings.Repeat("env.a||", 40)+"1", env); err != nil {
		t.Fatal(err)
	}
	// one copy of 20000 entries (a few MiB), not forty
	if used := (totalAlloc() - before) >> 20; used > 12 {
		t.Errorf("%d MiB allocated: the typed map is copied per access", used)
	}
	// the budget, not the clock, must be what refuses it: a slow runner (the race
	// detector) would otherwise reach the default time limit first
	env.Limits.MaxTime = time.Minute
	if _, err := Evaluate(strings.Repeat("env.a||", 2900)+"1", env); err == nil || !strings.Contains(err.Error(), "work budget") {
		t.Errorf("2900 scans of 20000 keys were not refused: %v", err)
	}
}

func TestWorkBudgetIsConfigurable(t *testing.T) {
	if _, err := Evaluate("0||0||0||0||0||0||0||0||0||0", &Env{Limits: Limits{MaxWork: 5}}); err == nil {
		t.Error("a budget of 5 allowed eleven nodes")
	}
	if v, err := Evaluate("0||0||0||0||0||0||0||0||0||0", &Env{Limits: Limits{MaxWork: 100}}); err != nil || v != 0.0 {
		t.Errorf("%v %v", v, err)
	}
}
