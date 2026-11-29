package plan

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/actions/workflow"
)

func aliasWorkflow(pat string, n int) string {
	var sb strings.Builder
	sb.WriteString("on:\n  push:\n    paths:\n      - &p '" + pat + "'\n")
	for i := 1; i < n; i++ {
		sb.WriteString("      - *p\n")
	}
	sb.WriteString("jobs:\n  a: {runs-on: x, steps: [{run: a}]}\n")
	return sb.String()
}

func longNames(n int) []string {
	files := make([]string, n)
	for i := range files {
		files[i] = strings.Repeat("b", MaxSubject)
	}
	return files
}

// F1: a filter call needs at most maxFilterWork, whatever the input: the
// aliases of one pattern and the junk names of a pusher are refused up front,
// in far less than the deadline, with a budget error and never a "no match".
func TestRound10FilterWorkHasAnAbsoluteCeiling(t *testing.T) {
	skipBig(t)
	pushWith := func(t *testing.T, w *workflow.Workflow, files []string) {
		t.Helper()
		start := time.Now()
		p := New(w, Options{})
		ok, err := p.Matches(Event{Name: "push", Ref: "refs/heads/main", Files: files})
		if ok || !errors.Is(err, ErrBudget) {
			t.Errorf("%v %v, want false and a budget error", ok, err)
		}
		if p.b.spent() > maxFilterWork {
			t.Errorf("%d units were spent, more than the ceiling %d", p.b.spent(), maxFilterWork)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("the refusal took %v: it was not up front", d)
		}
	}
	t.Run("aliases of a 1 KB pattern", func(t *testing.T) {
		w := parse(t, aliasWorkflow(strings.Repeat("a", MaxPattern), 1000))
		pushWith(t, w, longNames(8))
	})
	t.Run("a pusher against fifty patterns", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("on:\n  push:\n    paths:\n")
		for i := 0; i < 50; i++ {
			fmt.Fprintf(&sb, "      - 'services/svc%02d/**/*.go'\n", i)
		}
		sb.WriteString("jobs:\n  a: {runs-on: x, steps: [{run: a}]}\n")
		pushWith(t, parse(t, sb.String()), longNames(MaxFiles-1))
	})
}

// The ceiling is on the need, exactly: a need at the ceiling is served, one
// unit over is refused.
func TestRound10FilterNeedCeilingEdge(t *testing.T) {
	const pairs = 1 << 20
	// need = filterK*(pbytes + weight*cells + pairs) + 1024
	lim := int64(maxFilterWork)
	room := lim/filterK - 1024 // the most that weight x cells + pairs can be
	if n, ok := filterNeed(0, 1, room-pairs, pairs, lim); !ok || int64(n) > lim {
		t.Errorf("a need at the ceiling: %d %v", n, ok)
	}
	if _, ok := filterNeed(0, 1, room-pairs+1, pairs, lim); ok {
		t.Error("a need over the ceiling was served")
	}
	// forFilter applies the ceiling, not only the platform's own count
	w := parse(t, aliasWorkflow(strings.Repeat("a", MaxPattern), 1000))
	if _, err := New(w, Options{}).b.forFilter(w.On["push"].Paths, longNames(8)); !errors.Is(err, errPlanBudget) {
		t.Errorf("forFilter: %v", err)
	}
}

// F2: what a job keeps of its name and its runs-on labels counts against
// MaxRetained: 4096 instances of a 40 KB label do not fit.
func TestRound10RetainedThroughRunsOnAndName(t *testing.T) {
	skipTiming(t)
	var body strings.Builder
	body.WriteString("[")
	for i := 0; i < 4999; i++ { // fromJSON refuses more than 10000 values
		if i > 0 {
			body.WriteString(",")
		}
		body.WriteString(`"a"`)
	}
	body.WriteString("]")
	for _, c := range []struct{ name, field string }{
		{"runs-on array", "    runs-on: ${{ fromJSON(github.event.body) }}\n"},
		{"name string", "    runs-on: x\n    name: ${{ format('{0} ', github.event.body) }}\n"},
	} {
		var sb strings.Builder
		sb.WriteString("on: push\n")
		for sb.Len() < 200<<10 {
			sb.WriteString("# " + strings.Repeat("x", 76) + "\n")
		}
		sb.WriteString("jobs:\n")
		for i := 0; i < 16; i++ {
			fmt.Fprintf(&sb, "  j%d:\n%s    strategy:\n      matrix:\n        v: [1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16]\n        w: [1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16]\n    steps: [{run: a}]\n", i, c.field)
		}
		opt := Options{Contexts: map[string]any{"github": map[string]any{"event": map[string]any{"body": body.String()}}}}
		p, err := Build(parse(t, sb.String()), opt)
		if err == nil || !errors.Is(err, ErrBudget) || p != nil {
			t.Errorf("%s: %v, want a budget refusal", c.name, err)
		}
	}
}

// F4 (cheap): the answer of a path filter does not depend on the order of the
// changed files, and a filter that cannot compile is refused at parse time.
func TestRound10PathsAreOrderIndependent(t *testing.T) {
	long := strings.Repeat("x", MaxSubject+1)
	w := parse(t, "on:\n  push:\n    paths: ['src/**']\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n")
	for name, files := range map[string][]string{
		"match, long": {"src/a.go", long},
		"long, match": {long, "src/a.go"},
		"long only":   {long},
	} {
		ok, err := New(w, Options{}).Matches(Event{Name: "push", Ref: "refs/heads/main", Files: files})
		if ok || err == nil {
			t.Errorf("%s: %v %v, want false and an error", name, ok, err)
		}
	}
	for name, files := range map[string][]string{"match": {"src/a.go"}, "no match": {"doc/a.md"}} {
		ok, err := New(w, Options{}).Matches(Event{Name: "push", Ref: "refs/heads/main", Files: files})
		if err != nil || ok != (name == "match") {
			t.Errorf("%s: %v %v", name, ok, err)
		}
	}
}

func TestRound10ParserRefusesAFilterThatCannotMatch(t *testing.T) {
	job := "jobs:\n  a: {runs-on: x, steps: [{run: a}]}\n"
	for name, c := range map[string]struct {
		field, pat string
		bad        bool
	}{
		"only negations (branches)": {"branches", "'!main'", true},
		"only negations (paths)":    {"paths", "'!docs/**'", true},
		"negation after a match":    {"paths", "'src/**', '!src/gen/**'", false},
		"unclosed class":            {"paths", "'[abc'", true},
		"empty class":               {"tags", "'[]'", true},
		"reversed range":            {"paths-ignore", "'[z-a]'", true},
		"closed class":              {"paths", "'[a-z]*'", false},
		"escaped bracket":           {"paths", `'\[abc'`, false},
		"at the limit":              {"paths", "'" + strings.Repeat("a", MaxPattern) + "'", false},
		"over the limit":            {"paths", "'" + strings.Repeat("a", MaxPattern+1) + "'", true},
		"negation only in ignore":   {"paths-ignore", "'!docs/**'", false},
	} {
		_, err := workflow.Parse([]byte("on:\n  push:\n    "+c.field+": ["+c.pat+"]\n"+job), workflow.DefaultLimits())
		if (err != nil) != c.bad {
			t.Errorf("%s: parser said %v, want refusal %v", name, err, c.bad)
		}
	}
}

// must turns an error of a match that cannot fail into a stop of the plan.
func TestRound10MustStopsOnAnError(t *testing.T) {
	if !must(true, nil) || must(false, nil) {
		t.Error("must changed the answer")
	}
	var got error
	func() {
		defer guard(&got)
		must(false, errPlanBudget)
	}()
	if !errors.Is(got, errPlanBudget) {
		t.Errorf("%v", got)
	}
}

// Each malformed class is refused for its own reason, by the planner and by
// the parser alike (a guard that shifted by one would give another message).
func TestRound10ClassErrorsSayWhy(t *testing.T) {
	for p, want := range map[string]string{
		"[":     "unclosed",
		"a[b":   "unclosed",
		"[]":    "empty class",
		"[!]":   "empty class",
		"[z-a]": "reversed range",
	} {
		_, cerr := compileGlob(p)
		perr := workflow.CheckFilter([]string{p}, false)
		for who, err := range map[string]error{"compile": cerr, "parser": perr} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s %q: %v, want %q", who, p, err, want)
			}
		}
	}
}

// The parser's check and the planner's compile agree on every pattern: what
// one refuses the other refuses.
func TestRound10ParserCheckAgreesWithCompile(t *testing.T) {
	for _, p := range []string{
		"", "a", "*", "**", "a*b", "[a-z]", "[!a-z]", "[", "[]", "[!]", "[z-a]", "[a-]", "[-a]", "a[", "a]", `\`, `\[`, `\[a`, "[a\\]", "[[]", "[]]", "[a-c-e]",
		"a?", "a+", "?", "+", strings.Repeat("a", MaxPattern), strings.Repeat("a", MaxPattern+1), strings.Repeat("[a-z]", 200),
	} {
		_, cerr := compileGlob(p)
		perr := workflow.CheckFilter([]string{p}, false)
		if (cerr != nil) != (perr != nil) {
			t.Errorf("%q: compile %v, parser check %v", p, cerr, perr)
		}
	}
}
