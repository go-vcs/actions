package plan

import (
	"errors"
	"math"
	"strings"
	"testing"
)

func small(n int, masks ...string) *budget {
	return newBudget(Options{Limits: Limits{MaxWork: n}, Mask: masks})
}

// catch runs f and returns the refusal it stopped with, as an entry point does.
func catch(f func()) (err error) {
	defer guard(&err)
	f()
	return nil
}

func TestBudgetSpend(t *testing.T) {
	b := small(10)
	if err := b.spend(10); err != nil {
		t.Fatalf("exactly the budget: %v", err)
	}
	if err := b.spend(1); !errors.Is(err, ErrBudget) {
		t.Fatalf("one over: %v", err)
	}
	if err := small(10).spend(11); !errors.Is(err, ErrBudget) {
		t.Fatalf("11 of 10: %v", err)
	}
	if err := small(10).spend(-1); !errors.Is(err, ErrBudget) {
		t.Fatalf("negative: %v", err)
	}
	b = small(10)
	b.c.used = -5
	if err := b.spend(1); !errors.Is(err, ErrBudget) {
		t.Fatalf("negative used: %v", err)
	}
	b = small(math.MaxInt)
	b.c.used = math.MaxInt - 1
	if err := b.spend(math.MaxInt); !errors.Is(err, ErrBudget) {
		t.Fatalf("wrap: %v", err)
	}
	// a refusal charges nothing
	b = small(10)
	_ = b.spend(11)
	if err := b.spend(10); err != nil || b.c.used != 10 {
		t.Fatalf("after a refusal: %v %d", err, b.c.used)
	}
	// charge stops the plan, and guard returns the refusal as an error
	if err := catch(func() { small(3).charge(4) }); !errors.Is(err, ErrBudget) {
		t.Errorf("charge: %v", err)
	}
	if err := catch(func() { small(3).charge(3) }); err != nil {
		t.Errorf("charge to the limit: %v", err)
	}
	// a panic that is not a refusal goes on
	defer func() {
		if r := recover(); r != "boom" {
			t.Errorf("recovered %v", r)
		}
	}()
	_ = catch(func() { panic("boom") })
}

func TestBudgetTemplateCompiledOnce(t *testing.T) {
	b := small(100)
	a, err := b.template("x ${{ 1 }}")
	if err != nil {
		t.Fatal(err)
	}
	used := b.c.used
	c, err := b.template("x ${{ 1 }}")
	if err != nil || c != a || b.c.used != used {
		t.Fatalf("second parse: same=%v used %d->%d %v", c == a, used, b.c.used, err)
	}
	if _, err := b.template("${{ 1 +"); err == nil || errors.Is(err, ErrBudget) {
		t.Fatalf("a syntax error: %v", err)
	}
	if err := catch(func() { _, _ = small(3).template("abcdef") }); !errors.Is(err, ErrBudget) {
		t.Fatalf("a parse over the budget: %v", err)
	}
}

func TestBudgetEval(t *testing.T) {
	b := small(1 << 20)
	v, err := b.eval(map[string]any{"a": "z"}, "${{ a }}")
	if err != nil || v != "z" {
		t.Fatalf("%v %v", v, err)
	}
	if b.c.used == 0 {
		t.Error("an evaluation is free")
	}
	if _, err := b.eval(nil, "${{ fromJSON('[') }}"); err == nil || errors.Is(err, ErrBudget) {
		t.Errorf("an evaluation error is not the budget: %v", err)
	}
	spent := small(100)
	if _, err := spent.template("1"); err != nil {
		t.Fatal(err)
	}
	spent.c.used = 100
	if err := catch(func() { _, _ = spent.eval(nil, "1") }); !errors.Is(err, ErrBudget) {
		t.Errorf("nothing left: %v", err)
	}
	// an evaluation that outgrows what the plan has left is the plan's refusal
	err = catch(func() {
		_, _ = small(60).eval(nil, "${{ format('{0}{0}{0}{0}', format('{0}{0}{0}{0}', format('{0}{0}{0}{0}', 'abcdefgh'))) }}")
	})
	if !errors.Is(err, ErrBudget) || strings.Contains(err.Error(), "abcdefgh") {
		t.Errorf("heavy: %v", err)
	}
	// an evaluation error that uses the budget up exactly is still its own error
	probe := small(1 << 20)
	_, _ = probe.eval(nil, "${{ fromJSON('[') }}")
	exact := small(probe.c.used)
	if _, err := exact.eval(nil, "${{ fromJSON('[') }}"); err == nil || errors.Is(err, ErrBudget) {
		t.Errorf("exact budget: %v", err)
	}
}

func TestBudgetReadsAndContexts(t *testing.T) {
	b := small(1 << 20)
	if !b.reads("needs", "", "${{ needs.a.outputs.x }}") || b.reads("needs", "", "${{ 'needs' }}", "${{ 1 +") {
		t.Error("reads")
	}
	if err := catch(func() { small(5).contexts(Options{}) }); !errors.Is(err, ErrBudget) {
		t.Errorf("a context copy over the budget: %v", err)
	}
	if c := b.contexts(Options{Contexts: map[string]any{"k": 1}}); c["k"] != 1 {
		t.Errorf("%v", c)
	}
}

func TestBudgetMask(t *testing.T) {
	b := small(1<<20, "sec")
	if s := b.mask("a sec b"); s != "a *** b" {
		t.Errorf("%q", s)
	}
	if s := small(10).mask(strings.Repeat("x", 1000)); len(s) != 1000 {
		t.Errorf("no mask scans nothing: %d", len(s))
	}
	if err := catch(func() { small(100, "sec", "ret").mask(strings.Repeat("x", 1000)) }); !errors.Is(err, ErrBudget) {
		t.Errorf("a string too long to charge: %v", err)
	}
	if err := catch(func() { small(7*maskWeight, "sec").mask("abcdefg") }); !errors.Is(err, ErrBudget) {
		t.Errorf("a charge over the rest: %v", err)
	}
	if err := catch(func() { small(7*maskWeight+1, "sec").mask("abcdefg") }); err != nil {
		t.Errorf("a charge of exactly the rest: %v", err)
	}
}

func TestBudgetMaskValue(t *testing.T) {
	b := small(1<<20, "sec")
	m := b.maskValue(map[string]any{"sec": []any{"a sec", 1.0, map[string]any{"k": "sec"}}}).(map[string]any)
	l := m["***"].([]any)
	if l[0] != "a ***" || l[1] != 1.0 || l[2].(map[string]any)["k"] != "***" {
		t.Errorf("%v", m)
	}
	var deep any = "x"
	for i := 0; i < maxDepth+2; i++ {
		deep = []any{deep}
	}
	if err := catch(func() { b.maskValue(deep) }); err == nil || errors.Is(err, ErrBudget) {
		t.Errorf("too deep: %v", err)
	}
	deep = "x"
	for i := 0; i < maxDepth; i++ {
		deep = []any{deep}
	}
	if err := catch(func() { small(1<<20, "sec").maskValue(deep) }); err != nil {
		t.Errorf("exactly deep enough: %v", err)
	}
	for name, v := range map[string]any{
		"list":      []any{"a", "b", "c", "d"},
		"map":       map[string]any{"a": "b", "c": "d"},
		"map value": map[string]any{"a": "bbbbbb"},
	} {
		if err := catch(func() { small(5, "sec").maskValue(v) }); !errors.Is(err, ErrBudget) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := catch(func() { small(3, "sec").maskValue(map[string]any{"aaaa": "b"}) }); !errors.Is(err, ErrBudget) {
		t.Errorf("map key: %v", err)
	}
}

func TestBudgetWrapMasks(t *testing.T) {
	b := small(100, "sec")
	err := b.wrap("job sec: ", errors.New("bad sec"))
	if err.Error() != "job ***: bad ***" || errors.Unwrap(err) != nil {
		t.Errorf("%v", err)
	}
	if got := b.wrap("x: ", ErrBudget); got != ErrBudget {
		t.Errorf("%v", got)
	}
	if maskString([]string{"a"}, "") != "" {
		t.Error("empty")
	}
}
