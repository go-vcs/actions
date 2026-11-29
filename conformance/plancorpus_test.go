package conformance

import (
	"errors"
	"runtime"
	"time"

	"testing"

	"github.com/go-vcs/actions/plan"
	"github.com/go-vcs/actions/workflow"
)

// Every corpus document goes through the whole planner, on ONE plan: the
// trigger filters (Matches, Filter, Glob), Resolve, and the condition of every
// job (ShouldRun). A refusal of the budget, or work out of proportion to the
// document, is a difference to list, not a skip.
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
		_, err := p.Matches(event)
		refused("Matches "+ev, err)
		if cfg == nil {
			continue
		}
		for _, pats := range [][]string{cfg.Paths, cfg.PathsIgnore, cfg.Branches, cfg.BranchesIgnore, cfg.Tags, cfg.TagsIgnore} {
			if len(pats) == 0 {
				continue
			}
			for _, f := range files {
				_, err := p.Filter(pats, f)
				refused("Filter "+ev, err)
			}
			_, err := p.Glob(pats[0], "refs/heads/main")
			refused("Glob "+ev, err)
		}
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
