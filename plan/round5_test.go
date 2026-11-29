package plan

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func axisWorkflow(n int, extra string) string {
	var sb strings.Builder
	sb.WriteString("on: push\njobs:\n  a:\n    runs-on: x\n    steps: [{run: a}]\n  b:\n    needs: a\n    runs-on: [x, y, z]\n    strategy:\n      matrix:\n        v: [")
	for i := 0; i < n; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		fmt.Fprintf(&sb, "%d", i)
	}
	sb.WriteString("]\n")
	sb.WriteString(extra)
	sb.WriteString("    steps: [{run: a}]\n")
	return sb.String()
}

// One budget serves the whole plan: the combinations, the labels and the
// copies of needs per combination all draw on it, so a small MaxWork refuses a
// plan that the default accepts.
func TestRound5OneBudgetForThePlan(t *testing.T) {
	w := parse(t, axisWorkflow(200, ""))
	if _, err := Build(w, Options{}); err != nil {
		t.Fatalf("default budget: %v", err)
	}
	_, err := Build(w, Options{Limits: Limits{MaxWork: 600}})
	if !errors.Is(err, ErrBudget) {
		t.Fatalf("small budget: %v", err)
	}
	if _, err := Expand(w, "b", Options{Limits: Limits{MaxWork: 600}}); !errors.Is(err, ErrBudget) {
		t.Fatalf("Expand with a small budget: %v", err)
	}
	// a budget that is exactly enough for nothing fails closed, never wraps
	if _, err := Build(w, Options{Limits: Limits{MaxWork: 1}}); !errors.Is(err, ErrBudget) {
		t.Fatalf("tiny budget: %v", err)
	}
}

func TestRound5DefaultNameIsBounded(t *testing.T) {
	long := strings.Repeat("x", maxName+10)
	w := parse(t, "on: push\njobs:\n  b:\n    runs-on: x\n    strategy:\n      matrix:\n        v: ["+long+"]\n    steps: [{run: a}]\n")
	_, err := Build(w, Options{})
	if err == nil || !strings.Contains(err.Error(), "default name") {
		t.Fatalf("%v", err)
	}
}

func TestRound5PathFiltersShareOneBudget(t *testing.T) {
	skipTiming(t)
	skipBig(t)
	w := parse(t, "on:\n  push:\n    paths: ['"+strings.Repeat("*", 1000)+"b']\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n")
	files := make([]string, MaxFiles)
	for i := range files {
		files[i] = strings.Repeat("a", MaxSubject)
	}
	// the filter's budget is proportional to its input up to the absolute
	// ceiling: a push this large (1001 weight x 12M cells) is over it, so it is
	// refused with an error, never skipped
	ok, err := Matches(w, Event{Name: "push", Ref: "refs/heads/main", Files: files})
	if ok || !errors.Is(err, ErrBudget) {
		t.Fatalf("%v %v", ok, err)
	}
	// a third of it fits, and is matched (false: no path ends in b)
	ok, err = Matches(w, Event{Name: "push", Ref: "refs/heads/main", Files: files[:60]})
	if err != nil || ok {
		t.Fatalf("%v %v", ok, err)
	}
	// a few small files are still matched
	ok, err = Matches(w, Event{Name: "push", Ref: "refs/heads/main", Files: []string{"ab"}})
	if err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
}

func TestRound5MatcherCompilesOnce(t *testing.T) {
	m := tb()
	for i := 0; i < 3; i++ {
		if ok, err := m.glob("a*", "abc"); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	if len(m.globs) != 1 {
		t.Errorf("%d patterns compiled", len(m.globs))
	}
	m.c.used = m.lim.MaxWork - 2
	if err := catch(func() { _, _ = m.glob("zz*", "abc") }); !errors.Is(err, ErrBudget) {
		t.Errorf("%v", err)
	}
	if err := catch(func() { m.charge(-1) }); !errors.Is(err, ErrBudget) {
		t.Errorf("negative charge: %v", err)
	}
}

func TestRound5MaskedMatrixKeyDoesNotLeak(t *testing.T) {
	w := parse(t, "on: push\njobs:\n  b:\n    runs-on: x\n    strategy:\n      matrix:\n        sekret: [1, 2]\n    steps: [{run: a}]\n")
	p, err := Build(w, Options{Mask: []string{"sekret"}})
	if err != nil {
		t.Fatal(err)
	}
	if k := p.Jobs[0].MatrixKeys[0]; k != "***" {
		t.Errorf("key %q", k)
	}
	js, _ := json.Marshal(p)
	for _, s := range []string{p.String(), string(js)} {
		if strings.Contains(s, "sekret") {
			t.Errorf("leak: %s", s)
		}
	}
	// an error that names it is masked too, and unwraps to nothing
	w = parse(t, "on: push\njobs:\n  b:\n    runs-on: x\n    strategy:\n      matrix:\n        sekret: ${{ 1 }}\n    steps: [{run: a}]\n")
	_, err = Build(w, Options{Mask: []string{"sekret"}})
	if err == nil || strings.Contains(err.Error(), "sekret") || errors.Unwrap(err) != nil {
		t.Errorf("%v", err)
	}
}

func TestRound5OverlappingMasksLeaveNoTail(t *testing.T) {
	cases := []struct{ s, want string }{
		{"abcdefgh", "***"},
		{"xabcdefghy", "x***y"},
		{"abcdef", "***"},
		{"defgh", "***"},
		{"abc-defgh", "abc-***"},
		{"none", "none"},
	}
	for _, c := range cases {
		if got := maskString([]string{"abcdef", "defgh"}, c.s); got != c.want {
			t.Errorf("%q: %q, want %q", c.s, got, c.want)
		}
	}
	if got := maskString(nil, "x"); got != "x" {
		t.Error(got)
	}
}

// A word in a literal is not a read of the needs context.
func TestRound5NeedsInAStringIsNotDeferred(t *testing.T) {
	w := parse(t, "on: push\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n  b:\n    needs: a\n    runs-on: x\n    strategy:\n      matrix:\n        k: ${{ fromJSON('[needs') }}\n    steps: [{run: a}]\n")
	if p, err := Build(w, Options{}); err == nil {
		t.Fatalf("deferred or accepted: %s", p)
	}
}

// exactWork is the smallest MaxWork a plan builds with.
func exactWork(t *testing.T, src string, mask ...string) int {
	t.Helper()
	w := parse(t, src)
	for n := 1; n < 100000; n++ {
		if _, err := Build(w, Options{Mask: mask, Limits: Limits{MaxWork: n}}); err == nil {
			return n
		} else if !errors.Is(err, ErrBudget) {
			t.Fatalf("MaxWork %d: %v", n, err)
		}
	}
	t.Fatal("no budget is enough")
	return 0
}

// Every charge is load-bearing: with one unit less than it takes, the plan is
// refused, wherever that last unit is spent. The numbers are the work of the
// workflow as measured; a change that makes a charge disappear lowers one.
func TestRound5ExactBudget(t *testing.T) {
	cases := []struct {
		name string
		src  string
		mask []string
		want int
	}{
		{"matrix", `
on: push
jobs:
  a: {runs-on: x, steps: [{run: a}]}
  b:
    needs: a
    name: n-${{ matrix.v }}
    runs-on: [x, "${{ matrix.o }}"]
    timeout-minutes: ${{ 5 }}
    continue-on-error: ${{ matrix.v == 1 }}
    strategy:
      fail-fast: ${{ false }}
      max-parallel: ${{ 2 }}
      matrix:
        v: [1, 2]
        o: [p, q]
        include: [{v: 1, z: 9}, {w: 3}]
        exclude: [{v: 2, o: q}]
    steps: [{run: a}]
`, []string{"sekret"}, 4292},
		{"expr-matrix", `
on: push
jobs:
  b:
    runs-on: x
    strategy:
      matrix: ${{ fromJSON('{"v":[1,2],"include":[{"v":1,"k":2}],"exclude":[{"v":2}]}') }}
    steps: [{run: a}]
`, nil, 968},
		{"axis-expr", `
on: push
jobs:
  b:
    runs-on: x
    strategy:
      matrix:
        v: ${{ fromJSON('[1,2]') }}
        include: ${{ fromJSON('[{"v":1,"k":2}]') }}
        exclude: ${{ fromJSON('[{"v":2}]') }}
    steps: [{run: a}]
`, nil, 948},
		{"deferred", `
on: push
jobs:
  a: {runs-on: x, steps: [{run: a}]}
  b:
    needs: a
    runs-on: x
    strategy:
      matrix:
        k: ${{ fromJSON(needs.a.outputs.l) }}
    steps: [{run: a}]
`, []string{"b"}, 636},
	}
	for _, c := range cases {
		got := exactWork(t, c.src, c.mask...)
		if got != c.want {
			t.Errorf("%s: the smallest budget is %d, want %d", c.name, got, c.want)
		}
	}
}
