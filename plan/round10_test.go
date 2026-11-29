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

// F1: an event costs at most EventCeiling units, whatever the input and
// however many workflows read it; what costs more is refused with a budget
// error, never a "no match". The aliases of one pattern are ONE pattern now
// (the parser removes the duplicates) and cost one unit a name.
func TestRound10EventWorkHasAnAbsoluteCeiling(t *testing.T) {
	skipBig(t)
	t.Run("aliases of a 1 KB pattern are one pattern", func(t *testing.T) {
		w := parse(t, aliasWorkflow(strings.Repeat("a", MaxPattern), 1000))
		if n := len(w.On["push"].Paths); n != 1 {
			t.Fatalf("%d patterns after the aliases, want 1", n)
		}
		ok, err := New(w, Options{}).Matches(Event{Name: "push", Ref: "refs/heads/main", Files: longNames(MaxFiles)})
		if ok || err != nil {
			t.Errorf("%v %v, want a plain no-match", ok, err)
		}
	})
	t.Run("a pusher against thirty-two distinct slow patterns", func(t *testing.T) {
		start := time.Now()
		w := parse(t, slowWorkflow(32))
		p := New(w, Options{})
		m := NewEventMeter(Event{Name: "push", Files: longNames(MaxFiles)}, p)
		defer m.Close()
		ok, err := p.MatchesIn(m, Event{Name: "push", Ref: "refs/heads/main", Files: longNames(MaxFiles)})
		if ok || !errors.Is(err, ErrBudget) {
			t.Errorf("%v %v, want false and a budget error", ok, err)
		}
		if m.Spent() > EventCeiling {
			t.Errorf("%d units were spent, more than the ceiling %d", m.Spent(), EventCeiling)
		}
		t.Logf("one slow workflow: refused after %d units in %v", m.Spent(), time.Since(start))
	})
}

// slowWorkflow is a workflow of n DISTINCT 1 KB patterns of the shape that
// makes the star loop do its worst against a name of 'a's: n x 3000 names x
// 4 KB would cost far more than the ceiling.
func slowWorkflow(n int) string {
	var sb strings.Builder
	sb.WriteString("on:\n  push:\n    paths:\n")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&sb, "      - '*%sb*'\n", strings.Repeat("a", 300+i))
	}
	sb.WriteString("jobs:\n  a: {runs-on: x, steps: [{run: a}]}\n")
	return sb.String()
}

// The ceiling is exact: the meter serves what it holds and one unit more is
// refused, with the ceiling as its upper bound whatever the bytes.
func TestRound10EventMeterEdge(t *testing.T) {
	w := parse(t, aliasWorkflow("a*", 1))
	ev := Event{Name: "push", Ref: "refs/heads/main", Files: []string{"a"}}
	m := NewEventMeter(ev, New(w, Options{}))
	defer m.Close()
	if m.Limit() <= EventBase || m.Limit() > EventCeiling {
		t.Errorf("limit %d outside (%d, %d]", m.Limit(), EventBase, EventCeiling)
	}
	if err := m.m.spend(m.Limit()); err != nil {
		t.Errorf("the whole limit: %v", err)
	}
	if err := m.m.spend(1); !errors.Is(err, errPlanBudget) {
		t.Errorf("one more: %v", err)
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
