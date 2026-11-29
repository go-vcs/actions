package plan

import (
	"reflect"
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
