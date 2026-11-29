package plan

import (
	"reflect"
	"testing"

	"github.com/go-vcs/actions/expr"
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
