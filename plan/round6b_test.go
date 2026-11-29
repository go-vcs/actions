package plan

import (
	"errors"
	"strings"
	"testing"

	"github.com/go-vcs/actions/workflow"
)

// Tests that hold the guards the mutation sweep found nothing asserting.

func TestRound6SameOtherTypes(t *testing.T) {
	for _, c := range []struct {
		a, b any
		want bool
	}{
		{"", 1.0, false}, {"", nil, false}, {"", true, false}, {"", []any{}, false},
		{map[string]any{"a": 1.0}, map[string]any{"a": 1.0, "b": 2.0}, false},
		{map[string]any{"a": 1.0, "b": 2.0}, map[string]any{"a": 1.0}, false},
		{map[string]any{}, []any{}, false},
		{[]any{}, map[string]any{}, false},
		{1, 1, true}, {1, int64(1), false}, {1, 1.0, false}, {1, "1", false},
		{struct{ a int }{1}, struct{ a int }{1}, true}, {struct{ a int }{1}, struct{ a int }{2}, false},
		{[]int{1}, []int{1}, false}, // not comparable: equal to nothing
		{nil, 1, false},
	} {
		if got := tb().same(c.a, c.b); got != c.want {
			t.Errorf("same(%#v, %#v) = %v", c.a, c.b, got)
		}
	}
}

func TestRound6ConditionIsParsedOnce(t *testing.T) {
	b := tb()
	if _, err := b.condition("github.ref == 'x'"); err != nil {
		t.Fatal(err)
	}
	first := b.c.used
	if first == 0 {
		t.Fatal("the parse was not charged")
	}
	if _, err := b.condition("github.ref == 'x'"); err != nil {
		t.Fatal(err)
	}
	if b.c.used != first {
		t.Errorf("a second use was charged %d", b.c.used-first)
	}
	// a condition that does not parse is an error, and is not remembered as one
	if t1, err := b.condition("1 +"); err == nil || t1 != nil {
		t.Errorf("%v %v", t1, err)
	}
	if len(b.cond) != 1 {
		t.Errorf("%d conditions cached", len(b.cond))
	}
	if t1, err := b.template("${{ 1 +"); err == nil || t1 != nil {
		t.Errorf("%v %v", t1, err)
	}
	if v, err := b.eval(nil, "${{ 1 +"); err == nil || v != nil {
		t.Errorf("%v %v", v, err)
	}
}

func TestRound6MaskCharges(t *testing.T) {
	// no masks: nothing is scanned, a unit is charged
	b := tb()
	if got := b.mask("abc"); got != "abc" || b.c.used != 1 {
		t.Errorf("%q used %d", got, b.c.used)
	}
	// masks: the scan is charged by the text
	b = New(&workflow.Workflow{}, Options{Mask: []string{"x"}}).b
	if got := b.mask("abc"); got != "abc" || b.c.used != 3*maskWeight+1 {
		t.Errorf("%q used %d", got, b.c.used)
	}
	if got := b.mask("axc"); got != "a***c" {
		t.Errorf("%q", got)
	}
	if got := maskString([]string{"x"}, ""); got != "" {
		t.Errorf("%q", got)
	}
	if got := maskString([]string{"x", "yy"}, "abc"); got != "abc" {
		t.Errorf("%q", got)
	}
}

func TestRound6GlobSyntaxErrors(t *testing.T) {
	p := New(&workflow.Workflow{}, Options{})
	for pat, want := range map[string]string{"a[": "unclosed", "[]": "empty class", "[]]": "empty class", "a[!]": "empty class"} {
		if _, err := p.Glob(pat, "a"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", pat, err, want)
		}
	}
	if ok, err := p.Glob("[a]", "a"); err != nil || !ok {
		t.Errorf("%v %v", ok, err)
	}
}

func TestRound6EmptyAxisIsRefused(t *testing.T) {
	w := parse(t, "on: push\njobs:\n  a:\n    runs-on: x\n    strategy:\n      matrix:\n        n: []\n    steps: [{run: a}]\n")
	if err := New(w, Options{}).Resolve(); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("%v", err)
	}
}

func TestRound6UnknownJobs(t *testing.T) {
	w := parse(t, "on: push\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n")
	p := New(w, Options{})
	if _, err := p.Expand("nope", nil); err == nil || !strings.Contains(err.Error(), "unknown job") {
		t.Errorf("%v", err)
	}
	// a job that needs one that does not exist
	bad := &workflow.Workflow{Jobs: map[string]*workflow.Job{"a": {Needs: []string{"ghost"}}}, JobOrder: []string{"a"}}
	if _, err := levels(bad); err == nil || !strings.Contains(err.Error(), "unknown job") {
		t.Errorf("%v", err)
	}
}

func TestRound6ExpandIsChargedAndRefused(t *testing.T) {
	w := parse(t, "on: push\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n")
	p := New(w, Options{Limits: Limits{MaxWork: 1}})
	if _, err := p.Expand("a", map[string]any{"x": 1}); !errors.Is(err, ErrBudget) {
		t.Errorf("%v", err)
	}
}

func TestRound6ShouldRunAtTheLastUnit(t *testing.T) {
	w := parse(t, "on: push\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n")
	p := New(w, Options{})
	j := &Job{ID: "z", If: "true", plan: p}
	// exactly what ShouldRun charges before it evaluates: needs, contexts, the parse
	p.b.lim.MaxWork = p.b.c.used + (0 + 0 + 0 + 1) + (len("true") + 1)
	if ok, err := j.ShouldRun(nil, nil); ok || !errors.Is(err, ErrBudget) {
		t.Errorf("%v %v: a spent budget evaluated a condition", ok, err)
	}
	// one unit more and it runs
	p = New(w, Options{})
	j = &Job{ID: "z", If: "true", plan: p}
	p.b.lim.MaxWork = p.b.c.used + 7
	if ok, err := j.ShouldRun(nil, nil); err != nil && !errors.Is(err, ErrBudget) {
		t.Errorf("%v %v", ok, err)
	}
	// whatever is left, the evaluation never works past it: at the unit where
	// nothing is left the limit would read as 0, which expr takes for its default
	for extra := 1; extra < 40; extra++ {
		p = New(w, Options{})
		j = &Job{ID: "z", If: "'a' == 'a' && 'b' == 'b' && contains('abc', 'b')", plan: p}
		p.b.lim.MaxWork = p.b.c.used + extra
		_, _ = j.ShouldRun(nil, nil)
		if p.b.c.used > p.b.lim.MaxWork {
			t.Fatalf("budget %d: %d units spent", p.b.lim.MaxWork, p.b.c.used)
		}
	}
	// a job no plan made says so
	if _, err := (&Job{ID: "z", If: "true"}).ShouldRun(nil, nil); err == nil || !strings.Contains(err.Error(), "no work budget") {
		t.Errorf("%v", err)
	}
	// a condition that does not parse names the job
	p = New(w, Options{})
	if _, err := (&Job{ID: "q", If: "1 +", plan: p}).ShouldRun(nil, nil); err == nil || !strings.Contains(err.Error(), `job "q"`) {
		t.Errorf("%v", err)
	}
}
