package plan

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/actions/workflow"
)

// The generic undercharge detector of the planner, as workflow/cost_test.go is
// the parser's. The plan's budget counts every unit of work the planner does
// (globs, matrices, conditions, masks); whatever it does without charging shows
// up as a ratio blow-up, whatever its shape: allocated bytes and nanoseconds
// stay below
//
//	fixed + perUnit * used
//
// with the constants calibrated on benign workflows and the hostile
// reproductions below, with a wide margin.
const (
	allocFixed   = 256 << 10 // allocated bytes: maps, the plan's set-up
	allocPerUnit = 256       // per charged unit: K (measured <= 77 on small plans, < 4 on large ones)

	nsFixed   = 50 * time.Millisecond // scheduling and GC noise, a loaded runner
	nsPerUnit = 1000                  // ns per charged unit: K' (measured <= 101 on small plans, < 25 on large ones)
)

type planCost struct {
	ns    time.Duration
	alloc uint64
	used  int
}

// run does what a caller does with one workflow and one event, all of it on the
// plan's budget: New, Matches, Resolve, Expand and ShouldRun of every job.
func run(w *workflow.Workflow, ev Event, opt Options) (used int) {
	p := New(w, opt)
	_, _ = p.Matches(ev)
	_ = p.Resolve()
	for _, j := range p.Jobs {
		_, _ = p.Expand(j.ID, nil)
		_, _ = j.ShouldRun(map[string]Result{}, nil)
	}
	return p.b.used
}

// measure returns the cost of run. Time is the best of three runs, so a
// descheduled one does not read as a blow-up; allocation is exact.
func measureRun(w *workflow.Workflow, ev Event, opt Options) planCost {
	c := planCost{ns: time.Duration(1 << 62)}
	for i := 0; i < 3; i++ {
		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		start := time.Now()
		used := run(w, ev, opt)
		d := time.Since(start)
		runtime.ReadMemStats(&m1)
		if d < c.ns {
			c.ns = d
		}
		c.used = used
		c.alloc = m1.TotalAlloc - m0.TotalAlloc
	}
	return c
}

func (c planCost) over() string {
	if max := uint64(allocFixed + allocPerUnit*c.used); c.alloc > max {
		return fmt.Sprintf("%d bytes allocated for %d units (bound %d)", c.alloc, c.used, max)
	}
	if max := nsFixed + time.Duration(nsPerUnit*c.used); c.ns > max {
		return fmt.Sprintf("%v for %d units (bound %v)", c.ns, c.used, max)
	}
	return ""
}

type scenario struct {
	src string
	ev  Event
	opt Options
}

func benignScenarios(t testing.TB) map[string]scenario {
	push := Event{Name: "push", Ref: "refs/heads/main", Files: []string{"src/a.go", "docs/x.md", "README.md"}}
	m := map[string]scenario{}
	seeds, _ := filepath.Glob("../workflow/testdata/seeds/*.yml")
	for _, s := range seeds {
		b, err := os.ReadFile(s)
		if err != nil {
			t.Fatal(err)
		}
		m[filepath.Base(s)] = scenario{string(b), push, Options{}}
	}
	m["paths"] = scenario{"on:\n  push:\n    branches: [main, 'rel/**']\n    paths: ['src/**', '!src/gen/**', '*.md']\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n  b: {needs: a, if: always(), runs-on: x, steps: [{run: a}]}\n", push, Options{}}
	m["matrix"] = scenario{"on: push\njobs:\n  a:\n    runs-on: ${{ matrix.os }}\n    strategy:\n      matrix:\n        os: [a, b, c]\n        v: [1, 2, 3, 4]\n        exclude: [{os: a, v: 1}]\n        include: [{os: c, extra: z}]\n    steps: [{run: a}]\n", push, Options{Mask: []string{"b"}}}
	return m
}

func hostileScenarios() map[string]scenario {
	m := map[string]scenario{}
	push := func(files []string) Event {
		return Event{Name: "push", Ref: "refs/heads/main", Files: files}
	}
	class := "[" + strings.Repeat("abcdefghij", 10) + "]"
	files := make([]string, MaxFiles)
	for i := range files {
		files[i] = strings.Repeat("a", MaxSubject)
	}
	m["class atoms"] = scenario{"on:\n  push:\n    paths: ['" + strings.Repeat(class, 9) + "z']\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n", push(files), Options{}}
	// the same, within the budget: the work is really done, not refused
	m["class atoms 150"] = scenario{"on:\n  push:\n    paths: ['" + strings.Repeat(class, 9) + "z']\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n", push(files[:150]), Options{}}
	m["double star"] = scenario{"on:\n  push:\n    paths: ['" + strings.Repeat("**/a", 12) + "']\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n", push(files), Options{}}
	big := strings.Repeat("v", 1200)
	var sb strings.Builder
	sb.WriteString("on: push\njobs:\n  a:\n    runs-on: x\n    strategy:\n      matrix:\n        v: [")
	for i := 0; i < 8; i++ {
		fmt.Fprintf(&sb, "%q,", big+fmt.Sprint(i))
	}
	sb.WriteString("1]\n        exclude:\n")
	for i := 0; i < 100; i++ {
		fmt.Fprintf(&sb, "          - {v: %q}\n", big+"z")
	}
	sb.WriteString("    steps: [{run: a}]\n")
	m["excludes"] = scenario{sb.String(), push(nil), Options{}}
	m["long mask"] = scenario{"on: push\njobs:\n  a:\n    runs-on: x\n    strategy:\n      matrix:\n        v: [" + strings.Repeat(fmt.Sprintf("%q,", strings.Repeat("a", 4000)), 20) + "1]\n    steps: [{run: a}]\n",
		push(nil), Options{Mask: []string{strings.Repeat("a", 1000), "b"}}}
	return m
}

func TestCostPerChargedUnit(t *testing.T) {
	check := func(group string, all map[string]scenario) {
		for name, s := range all {
			w, err := workflow.Parse([]byte(s.src), workflow.DefaultLimits())
			if err != nil { // a seed made for other limits: the parser refused it
				t.Logf("%s %q: %v", group, name, err)
				continue
			}
			c := measureRun(w, s.ev, s.opt)
			t.Logf("%-8s %-14s %9d units %10v %8.1f B/unit %8.1f ns/unit", group, name, c.used, c.ns,
				float64(c.alloc)/float64(c.used+1), float64(c.ns)/float64(c.used+1))
			if o := c.over(); o != "" {
				t.Errorf("%s %q: work is done that is not charged: %s", group, name, o)
			}
		}
	}
	check("benign", benignScenarios(t))
	check("hostile", hostileScenarios())
}

// FuzzCost plans generated workflows, against a pattern-rich event, and asserts
// the same bounds: a path that does uncharged work is found by whatever input
// reaches it.
func FuzzCost(f *testing.F) {
	for _, s := range benignScenarios(f) {
		f.Add([]byte(s.src))
	}
	for _, s := range hostileScenarios() {
		f.Add([]byte(s.src))
	}
	ev := Event{Name: "push", Ref: "refs/heads/main", Files: []string{"src/a.go", "docs/x.md", "a/b/c/d/e"}}
	f.Fuzz(func(t *testing.T, data []byte) {
		w, err := workflow.Parse(data, workflow.DefaultLimits())
		if err != nil {
			return
		}
		if o := measureRun(w, ev, Options{Mask: []string{"a", "sekret"}}).over(); o != "" {
			t.Fatalf("work is done that is not charged: %s", o)
		}
	})
}
