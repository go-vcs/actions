package conformance

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"testing"

	"github.com/go-vcs/actions/plan"
	"github.com/go-vcs/actions/workflow"
)

// Every corpus document goes through the whole planner, on ONE plan: the
// trigger filters (Matches, Filter, Glob), Resolve, and the condition of every
// job (ShouldRun). A refusal of the budget, or work out of proportion to the
// document, is a difference to list, not a skip.
// The corpus files under testdata/patterns carry their expected answer on a
// first line, "# expect: push=true pull_request=false", for the five changed
// files of patternFiles. The star loop, '**' and the classes are matched, and
// the answer is asserted, not only that nothing was refused.
var patternFiles = []string{"README.md", "src/main.go", "docs/guide/index.md", ".github/workflows/ci.yml", "a/b/c/d/e/f.txt"}

func TestPatternExpectations(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("testdata", "patterns", "*.yml"))
	if err != nil || len(paths) < 5 {
		t.Fatalf("the pattern corpus is missing: %v, %d files", err, len(paths))
	}
	asserted := 0
	for _, f := range paths {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		first, _, _ := strings.Cut(string(data), "\n")
		spec, ok := strings.CutPrefix(first, "# expect: ")
		if !ok {
			t.Errorf("%s: no '# expect:' line", f)
			continue
		}
		w, err := workflow.Parse(data, workflow.Limits{})
		if err != nil {
			t.Errorf("%s: %v", f, err)
			continue
		}
		p := plan.New(w, plan.Options{})
		for _, kv := range strings.Fields(spec) {
			name, val, _ := strings.Cut(kv, "=")
			want := val == "true"
			event := plan.Event{Name: name, Ref: "refs/heads/main", BaseRef: "main", Action: "opened", Files: patternFiles}
			m := plan.NewEventMeter(event, p)
			got, err := p.MatchesIn(m, event)
			m.Close()
			if err != nil {
				t.Errorf("%s %s: %v", f, name, err)
			} else if got != want {
				t.Errorf("%s %s: matched %v, want %v", f, name, got, want)
			}
			asserted++
		}
	}
	if asserted < 10 {
		t.Errorf("only %d answers asserted", asserted)
	}
}

const (
	corpusMaxTime  = 5 * time.Second
	corpusMaxAlloc = 256 << 20
)

func feedPlan(t *testing.T, name string, w *workflow.Workflow, p *plan.Plan, rec func(string, ...any)) {
	t.Helper()
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	start := time.Now()
	refused := func(what string, err error) {
		if errors.Is(err, plan.ErrBudget) {
			rec("%s: the plan refused a corpus workflow: %v", what, err)
		} else if err != nil {
			rec("%s: the plan failed on a corpus workflow: %v", what, err)
		}
	}
	files := []string{"README.md", "src/main.go", "docs/guide/index.md", ".github/workflows/ci.yml", "a/b/c/d/e/f.txt"}
	for ev, cfg := range w.On {
		event := plan.Event{Name: ev, Ref: "refs/heads/main", BaseRef: "main", Files: files}
		m := plan.NewEventMeter(event, p) // one meter per event, as a caller has
		_, err := p.MatchesIn(m, event)
		refused("Matches "+ev, err)
		if cfg != nil {
			for _, pats := range [][]string{cfg.Paths, cfg.PathsIgnore, cfg.Branches, cfg.BranchesIgnore, cfg.Tags, cfg.TagsIgnore} {
				if len(pats) == 0 {
					continue
				}
				for _, f := range files {
					_, err := p.FilterIn(m, pats, f)
					refused("Filter "+ev, err)
				}
				_, err := p.GlobIn(m, pats[0], "refs/heads/main")
				refused("Glob "+ev, err)
			}
		}
		m.Close()
	}
	refused("Resolve", p.Resolve())
	results := map[string]plan.Result{}
	for _, j := range p.Jobs {
		results[j.ID] = plan.Success
	}
	for _, j := range p.Jobs {
		_, err := j.ShouldRun(results, nil)
		refused("ShouldRun "+j.ID, err)
	}
	runtime.ReadMemStats(&m1)
	if d := time.Since(start); d > corpusMaxTime {
		rec("the plan took %v (bound %v)", d, corpusMaxTime)
	}
	if a := m1.TotalAlloc - m0.TotalAlloc; a > corpusMaxAlloc {
		rec("the plan allocated %d bytes (bound %d)", a, corpusMaxAlloc)
	}
}
