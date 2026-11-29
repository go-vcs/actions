package plan

import (
	"encoding/json"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/go-vcs/actions/expr"
	"github.com/go-vcs/actions/workflow"
)

// A text with no expression is returned as Eval would return it.
func TestLiteralIsWhatEvalReturns(t *testing.T) {
	for _, s := range []string{"", "ubuntu-latest", "a b", "x}}y"} {
		tp, err := expr.ParseTemplate(s, expr.Limits{})
		if err != nil {
			continue
		}
		lit, ok := tp.Literal()
		if !ok {
			t.Errorf("%q: not a literal", s)
			continue
		}
		v, err := tp.Eval(&expr.Env{})
		if err != nil || v != lit {
			t.Errorf("%q: Literal %q, Eval %v %v", s, lit, v, err)
		}
	}
	tp, _ := expr.ParseTemplate("a ${{ 1 }}", expr.Limits{})
	if _, ok := tp.Literal(); ok {
		t.Error("a template with an expression is not a literal")
	}
}

// The literal path of eval gives the value and refuses once the plan's budget
// is spent, as the evaluation did.
func TestEvalLiteralRespectsTheBudget(t *testing.T) {
	b := newBudget(Options{})
	if v, err := b.eval(map[string]any{}, "linux"); err != nil || v != "linux" {
		t.Fatalf("%v %v", v, err)
	}
	b.c.mu.Lock()
	b.c.used = b.lim.MaxWork
	b.c.mu.Unlock()
	defer func() {
		if recover() == nil {
			t.Error("a spent budget answered a literal")
		}
	}()
	b.eval(map[string]any{}, "linux")
}

// With nothing masked sortedKeys sorts the raw keys and charges what the
// masking path charges.
func TestSortedKeysUnmaskedMatchesMasked(t *testing.T) {
	m := map[string]any{"b": 1, "a": 2, "c": 3, "B": 4}
	plain := newBudget(Options{})
	masked := newBudget(Options{Mask: []string{"zz-never-present"}})
	if masked.ac.empty() || !plain.ac.empty() {
		t.Fatal("the two budgets do not differ in masks")
	}
	p, q := plain.sortedKeys(m), masked.sortedKeys(m)
	if !reflect.DeepEqual(p, q) {
		t.Errorf("order %v, with masks %v", p, q)
	}
	// per key one unit for its mask (nothing to scan), then len+1 for the sort
	if want := 2*len(m) + 1; plain.c.used != want {
		t.Errorf("charged %d, want %d", plain.c.used, want)
	}
}

// The shared-map path charges exactly what maskDeep charges, and hands back
// the same content.
func TestMaskScalarMapChargesAsMaskDeep(t *testing.T) {
	m := map[string]any{"os": "linux", "go": 1.0, "race": true, "x": nil, "long-key-name": "a longer value"}
	a, b := newBudget(Options{}), newBudget(Options{})
	want, _ := a.maskDeep(m, 0).(map[string]any)
	got, ok := b.maskScalarMap(m)
	if !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("%v %v, want %v", got, ok, want)
	}
	if a.c.used != b.c.used || a.ret.Load() != b.ret.Load() {
		t.Errorf("work %d retained %d, maskDeep %d %d", b.c.used, b.ret.Load(), a.c.used, a.ret.Load())
	}
	if _, ok := b.maskScalarMap(map[string]any{"l": []any{1.0}}); ok {
		t.Error("a nested value must take the copying path")
	}
}

// BenchmarkMatrixCombos is the matrix alone (evaluate the axes, take the
// product, exclude, include), without building a Job per combination: the
// work act's GetMatrixes does, to compare against it.
func BenchmarkMatrixCombos(b *testing.B) {
	w, err := workflow.Parse([]byte(`
on: push
jobs:
  t:
    runs-on: x
    strategy:
      matrix:
        os: [a, b, c, d]
        go: [1, 2, 3, 4]
        v: [x, y, z]
        exclude:
          - {os: a, go: 1}
        include:
          - {os: e, go: 9}
    steps: [{run: y}]
`), workflow.Limits{})
	if err != nil {
		b.Fatal(err)
	}
	m := w.Jobs["t"].Strategy.Matrix
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		bu := newBudget(Options{})
		base := bu.contexts(Options{})
		ev := func(s string) (any, error) { return bu.eval(base, s) }
		def, err := evalMatrix(m, ev, bu)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := def.expand(bu.lim.MaxMatrix, bu); err != nil {
			b.Fatal(err)
		}
	}
}

// An unmasked number or flag is returned as it is, without formatting it to
// text: the fast path allocates nothing, the slow one formats the value.
func TestMaskDeepScalarFastPathAllocatesNothing(t *testing.T) {
	b := newBudget(Options{})
	if n := testing.AllocsPerRun(100, func() {
		b.maskDeep(float64(1.5), 0)
		b.maskDeep(true, 0)
	}); n != 0 {
		t.Errorf("%v allocations for an unmasked number and flag", n)
	}
}

// Review of #10 (S1, S2): a budget that cannot pay is refused before the work
// is done. A copy or a sort of a large map allocates megabytes; the refusal
// must not.
func allocatedBy(f func()) (bytes uint64, refused bool) {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(stop); !ok {
					panic(r)
				}
				refused = true
			}
		}()
		f()
	}()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc, refused
}

func bigKeys(n int) map[string]any {
	m := make(map[string]any, n)
	for i := 0; i < n; i++ {
		m[fmt.Sprintf("%s%07d", strings.Repeat("p", 40), i)] = 1.0
	}
	return m
}

func TestSortedKeysRefusesBeforeCopying(t *testing.T) {
	m := bigKeys(1 << 16) // copying the keys alone is 1 MiB
	b := newBudget(Options{})
	b.c.used = b.lim.MaxWork
	n, refused := allocatedBy(func() { b.sortedKeys(m) })
	if !refused || n > 64<<10 {
		t.Errorf("refused=%v after allocating %d bytes", refused, n)
	}
}

func TestExcludeEntryRefusedBeforeItIsSorted(t *testing.T) {
	m := bigKeys(1 << 16)
	def := &matrixDef{order: []string{"a"}, axes: map[string][]any{"a": {1.0}}, exclude: []map[string]any{m}}
	b := newBudget(Options{})
	b.c.used = b.lim.MaxWork - 8 // the combination is paid, the exclude entry is not
	n, refused := allocatedBy(func() { def.expand(256, b) })
	if !refused || n > 64<<10 {
		t.Errorf("refused=%v after allocating %d bytes", refused, n)
	}
}

// A literal text is as long as the evaluator would let it be.
func TestLiteralPathHonoursMaxResult(t *testing.T) {
	var o Options
	o.Limits.Expr.MaxResult = 10
	b := newBudget(o)
	if _, err := b.eval(map[string]any{}, strings.Repeat("a", 20)); err == nil {
		t.Error("a literal longer than MaxResult was returned")
	}
	if v, err := b.eval(map[string]any{}, "short"); err != nil || v != "short" {
		t.Errorf("a short literal: %v, %v", v, err)
	}
}

// Keys that mask alike are one key, on the scan (few keys) and on the map
// (more than 32, which include entries reach).
func TestMaskedKeysAreOne(t *testing.T) {
	for _, n := range []int{2, 32, 33, 60} {
		var keys, mask []string
		for i := 0; i < n; i++ {
			keys = append(keys, fmt.Sprintf("sek%02d: 1", i))
			mask = append(mask, fmt.Sprintf("sek%02d", i))
		}
		src := "on: push\njobs:\n  a:\n    runs-on: x\n    strategy:\n      matrix:\n        os: [l]\n        include:\n          - {" + strings.Join(keys, ", ") + "}\n    steps: [{run: a}]\n"
		w, err := workflow.Parse([]byte(src), workflow.DefaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		p := New(w, Options{Mask: mask})
		if err := p.Resolve(); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(p.Jobs[0].MatrixKeys, ","); got != "os,***" || len(p.Jobs[0].Matrix) != 2 {
			t.Errorf("%d keys: MatrixKeys %s, Matrix of %d", n, got, len(p.Jobs[0].Matrix))
		}
	}
}

// A job's Matrix is its own: not another instance's, not the workflow's.
func TestJobMatrixIsNotShared(t *testing.T) {
	src := "on: push\njobs:\n  a:\n    runs-on: ${{ matrix.os }}\n    strategy:\n      matrix:\n        os: [linux, mac]\n        v: [1, 2]\n    steps: [{run: a}]\n"
	w, err := workflow.Parse([]byte(src), workflow.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	p := New(w, Options{})
	if err := p.Resolve(); err != nil {
		t.Fatal(err)
	}
	axes, _ := json.Marshal(w.Jobs["a"].Strategy.Matrix)
	seen := map[uintptr]string{}
	for _, j := range p.Jobs {
		ptr := reflect.ValueOf(j.Matrix).Pointer()
		if o, dup := seen[ptr]; dup {
			t.Errorf("%s and %s share one Matrix map", o, j.Key)
		}
		seen[ptr] = j.Key
	}
	for _, j := range p.Jobs {
		j.Matrix["added"] = "EDITED"
	}
	if after, _ := json.Marshal(w.Jobs["a"].Strategy.Matrix); string(after) != string(axes) {
		t.Errorf("editing Job.Matrix changed the workflow's matrix")
	}
}
