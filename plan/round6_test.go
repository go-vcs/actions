package plan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/actions/workflow"
)

// within fails the test when f takes longer than d: a refusal is a fast answer.
func within(t *testing.T, d time.Duration, what string, f func()) {
	t.Helper()
	start := time.Now()
	f()
	if took := time.Since(start); took > d {
		t.Errorf("%s took %v, want under %v", what, took, d)
	}
}

// The budget has ONE constructor: newBudget is defined once and called once,
// in New. A second call site is a fresh budget, which is how a caller used to
// get unlimited work by asking again.
func TestRound6OneConstructorOfTheBudget(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		calls += strings.Count(string(src), "newBudget(")
		if strings.Contains(string(src), "newMatcher(") || strings.Contains(string(src), "MaxFilterWork") {
			t.Errorf("%s: a private budget for the filters is back", f)
		}
	}
	if calls != 2 { // the definition and New
		t.Errorf("newBudget appears %d times in the sources, want 2 (definition + New)", calls)
	}
}

// Every entry point draws on the plan's budget: its work shows in used.
func TestRound6EveryEntryPointSpendsThePlansBudget(t *testing.T) {
	w := parse(t, "on:\n  push:\n    paths: ['src/**']\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n  b: {needs: a, if: always(), runs-on: x, steps: [{run: a}]}\n")
	p := New(w, Options{})
	spent := func(what string, f func()) {
		t.Helper()
		before := p.b.spent()
		f()
		if p.b.spent() <= before {
			t.Errorf("%s spent nothing from the plan's budget", what)
		}
	}
	spent("Matches", func() { _, _ = p.Matches(Event{Name: "push", Ref: "refs/heads/main", Files: []string{"src/a"}}) })
	spent("Glob", func() { _, _ = p.Glob("a*", "abc") })
	spent("Filter", func() { _, _ = p.Filter([]string{"a*"}, "abc") })
	spent("Resolve", func() {
		if err := p.Resolve(); err != nil {
			t.Fatal(err)
		}
	})
	spent("Expand", func() { _, _ = p.Expand("a", nil) })
	spent("ShouldRun", func() { _, _ = p.Jobs[1].ShouldRun(map[string]Result{"a": Success}, nil) })
}

// A budget that is spent refuses ShouldRun too: 4096 instances under MaxWork 1
// used to take 17 s, each with a budget of its own.
func TestRound6ShouldRunIsBoundedByThePlan(t *testing.T) {
	w := parse(t, "on: push\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n  b: {needs: a, if: \"github.ref == 'x' || always()\", runs-on: x, steps: [{run: a}]}\n")
	p := New(w, Options{})
	if err := p.Resolve(); err != nil {
		t.Fatal(err)
	}
	p.b.lim.MaxWork = p.b.c.used + 400 // what is left for conditions
	refused := -1
	within(t, 5*time.Second, "conditions of a spent plan", func() {
		for i := 0; i < 100000; i++ {
			if _, err := p.Jobs[1].ShouldRun(map[string]Result{"a": Success}, nil); err != nil {
				if !errors.Is(err, ErrBudget) {
					t.Fatal(err)
				}
				refused = i
				return
			}
		}
	})
	if refused < 0 || refused > 400 {
		t.Errorf("refused after %d calls, want within the 400 units left", refused)
	}
	// and a job no plan made has nothing to draw from
	if _, err := (&Job{ID: "z", If: "true"}).ShouldRun(nil, nil); err == nil {
		t.Error("a job with no plan was evaluated")
	}
}

// A refusal is not a match: Matches used to return true with the budget error
// (the named result was reused by a := in the body).
func TestRound6MatchesNeverTrueWithAnError(t *testing.T) {
	w := parse(t, "on:\n  push:\n    paths: ['**']\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n")
	for _, work := range []int{1, 5, 20, 40, 80} {
		p := New(w, Options{Limits: Limits{MaxWork: work}})
		ok, err := p.Matches(Event{Name: "push", Ref: "refs/heads/main", Files: []string{"a/b/c/d"}})
		if err != nil && ok {
			t.Errorf("MaxWork %d: true together with %v", work, err)
		}
	}
	// an event over the byte cap is an error, never a silent false or true
	p := New(w, Options{})
	big := []string{strings.Repeat("a", MaxEventBytes/2), strings.Repeat("a", MaxEventBytes/2), "a"}
	if ok, err := p.Matches(Event{Name: "push", Ref: "refs/heads/main", Files: big}); ok || err == nil {
		t.Errorf("oversized event: %v %v", ok, err)
	}
	// a cancelled context stops the filters with an error, never with false
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	pc := New(w, Options{Context: ctx})
	files := make([]string, 200)
	for i := range files {
		files[i] = strings.Repeat("a/", 500)
	}
	if ok, err := pc.Matches(Event{Name: "push", Ref: "refs/heads/main", Files: files}); ok || !errors.Is(err, context.Canceled) {
		t.Errorf("Matches: %v %v", ok, err)
	}
	if ok, err := pc.Glob("**/b", strings.Repeat("a/", 500)); ok || !errors.Is(err, context.Canceled) {
		t.Errorf("Glob: %v %v", ok, err)
	}
	if ok, err := pc.Filter([]string{"**/b"}, strings.Repeat("a/", 500)); ok || !errors.Is(err, context.Canceled) {
		t.Errorf("Filter: %v %v", ok, err)
	}
}

// A character class costs one test per range for every cell, and it is charged
// so: 3000 changed files of 4 KB against a class pattern used to cost 625 times
// what was charged.
func TestRound6ClassAtomsAreChargedByRanges(t *testing.T) {
	skipTiming(t)
	skipBig(t)
	class := "[" + strings.Repeat("abcdefghij", 10) + "]" // 100 ranges
	if got := (atom{kind: 'c', set: make([]byte, 200)}).weight(); got != 1 {
		t.Errorf("a class of 100 ranges weighs %d: a compiled class is one lookup", got)
	}
	pat := strings.Repeat(class+"+", 9) + "[z]+" // no name of 'a's matches
	w := parse(t, "on:\n  push:\n    paths: ['"+pat+"']\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n")
	files := make([]string, 100)
	for i := range files {
		files[i] = strings.Repeat("a", MaxSubject)
	}
	p := New(w, Options{})
	// a class under a repetition is matched by the table: ten rows of one lookup
	// a byte, however many ranges the class was written with. 100 names of 4 KB
	// are 4M units, under what the event is given, and are decided in full
	within(t, 30*time.Second, "100 class matches", func() {
		ok, err := p.Matches(Event{Name: "push", Ref: "refs/heads/main", Files: files})
		if ok || err != nil {
			t.Errorf("%v %v, want false and no error", ok, err)
		}
	})
	// the charge is the work: one match is atoms * cells, and a class of 100
	// ranges costs what a class of one does
	cost := func(c string) int {
		b := tb()
		before := b.c.used
		if _, err := b.glob(strings.Repeat(c+"+", 9)+"[z]+", strings.Repeat("a", 1000)); err != nil {
			t.Fatal(err)
		}
		return b.c.used - before
	}
	wide, narrow := cost(class), cost("[a]")
	if want := 10 * 1001; wide < want || wide-narrow != len(class)*9-len("[a]")*9 {
		t.Errorf("a wide class match was charged %d, a narrow one %d: the difference must be the source bytes only (want at least %d)", wide, narrow, want)
	}
}

// same compares structurally and charges what it reads.
func TestRound6SameIsChargedAndBounded(t *testing.T) {
	b := tb()
	long := strings.Repeat("x", 100000)
	before := b.c.used
	if !b.same(long, long+"") {
		t.Fatal("equal strings differ")
	}
	if b.c.used-before < len(long) {
		t.Errorf("comparing %d bytes was charged %d", len(long), b.c.used-before)
	}
	deep := func(n int) any {
		var v any = "x"
		for i := 0; i < n; i++ {
			v = []any{v}
		}
		return v
	}
	if err := catch(func() { b.same(deep(maxDepth+10), deep(maxDepth+10)) }); err == nil {
		t.Error("a value nested past maxDepth was compared")
	}
	for _, c := range []struct {
		a, b any
		want bool
	}{
		{nil, nil, true}, {nil, "x", false}, {1.0, 1.0, true}, {1.0, "1", false}, {true, true, true}, {true, false, false},
		{[]any{1.0, "a"}, []any{1.0, "a"}, true}, {[]any{1.0}, []any{1.0, 2.0}, false},
		{map[string]any{"a": 1.0}, map[string]any{"a": 1.0}, true}, {map[string]any{"a": 1.0}, map[string]any{"b": 1.0}, false},
		{map[string]any{"a": []any{"x"}}, map[string]any{"a": []any{"y"}}, false},
	} {
		if got := tb().same(c.a, c.b); got != c.want {
			t.Errorf("same(%v, %v) = %v", c.a, c.b, got)
		}
	}
}

// Large excludes and includes cost what they read: the whole matrix is refused
// quickly, charged by bytes compared and not by entries.
func TestRound6ExcludeIncludeAreChargedByBytes(t *testing.T) {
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
	sb.WriteString("        include:\n")
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&sb, "          - {v: %q, k: 1}\n", big+"y")
	}
	sb.WriteString("    steps: [{run: a}]\n")
	w := parse(t, sb.String())
	p := New(w, Options{Limits: Limits{MaxWork: 1 << 20}})
	within(t, 3*time.Second, "excludes of 4 KB", func() {
		err := p.Resolve()
		if !errors.Is(err, ErrBudget) {
			t.Errorf("not refused: %v (used %d)", err, p.b.c.used)
		}
	})
}

// A masked number or flag does not survive as a number.
func TestRound6NumbersAndFlagsAreMasked(t *testing.T) {
	w := parse(t, "on: push\njobs:\n  a:\n    runs-on: x\n    strategy:\n      matrix:\n        n: [12345, 2.5]\n        f: [true]\n    steps: [{run: a}]\n")
	p, err := Build(w, Options{Mask: []string{"123", "2.5", "true"}})
	if err != nil {
		t.Fatal(err)
	}
	js, _ := json.Marshal([]any{p.Jobs[0].Matrix, p.Jobs[1].Matrix, p.Jobs[0].Name, p.Jobs[1].Name, p.Jobs[0].Key})
	for _, s := range []string{string(js)} {
		for _, leak := range []string{"12345", "2.5", "true"} {
			if strings.Contains(s, leak) {
				t.Errorf("%q leaks: %s", leak, s)
			}
		}
	}
	if v := p.Jobs[0].Matrix["n"]; v != "***45" {
		t.Errorf("n = %#v", v)
	}
	if v := p.Jobs[0].Matrix["f"]; v != "***" {
		t.Errorf("f = %#v", v)
	}
	// a value that holds nothing masked keeps its type
	p, err = Build(w, Options{Mask: []string{"sekret"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.Jobs[0].Matrix["n"].(float64); !ok {
		t.Errorf("n = %#v", p.Jobs[0].Matrix["n"])
	}
}

// naiveMask is the algorithm the automaton replaced: the oracle of its tests.
func naiveMask(masks []string, s string) string {
	covered := make([]bool, len(s))
	any := false
	for _, m := range masks {
		if m == "" {
			continue
		}
		for i := 0; i+len(m) <= len(s); i++ {
			if s[i:i+len(m)] == m {
				for k := i; k < i+len(m); k++ {
					covered[k] = true
				}
				any = true
			}
		}
	}
	if !any {
		return s
	}
	var sb strings.Builder
	for i := 0; i < len(s); {
		if covered[i] {
			sb.WriteString(masked)
			for i < len(s) && covered[i] {
				i++
			}
			continue
		}
		sb.WriteByte(s[i])
		i++
	}
	return sb.String()
}

func TestRound6AutomatonAgreesWithTheNaiveMask(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	word := func(max int) string {
		b := make([]byte, 1+rng.Intn(max))
		for i := range b {
			b[i] = "abc"[rng.Intn(3)]
		}
		return string(b)
	}
	for i := 0; i < 20000; i++ {
		masks := make([]string, 1+rng.Intn(4))
		for j := range masks {
			masks[j] = word(5)
		}
		s := word(30)
		if got, want := maskString(masks, s), naiveMask(masks, s); got != want {
			t.Fatalf("masks %q in %q: %q, want %q", masks, s, got, want)
		}
	}
}

// Masking is linear: a long value of a long mask used to take 193 ms a call.
func TestRound6MaskIsLinear(t *testing.T) {
	text := strings.Repeat("a", 200000)
	b := New(&workflow.Workflow{}, Options{Mask: []string{strings.Repeat("a", 1000), "b", strings.Repeat("a", 999) + "b"}}).b
	within(t, time.Second, "mask of 200 KB", func() {
		if got := b.mask(text); got != "***" {
			t.Errorf("%d bytes left", len(got))
		}
	})
	if b.c.used < len(text) {
		t.Errorf("a scan of %d bytes was charged %d", len(text), b.c.used)
	}
	// the charge refuses a text the plan cannot afford, before scanning it
	small := New(&workflow.Workflow{}, Options{Mask: []string{"a"}, Limits: Limits{MaxWork: 1000}}).b
	if err := catch(func() { small.mask(text) }); !errors.Is(err, ErrBudget) {
		t.Errorf("%v", err)
	}
}

// Keys that mask alike collapse the same way every time.
func TestRound6MaskedKeysAreDeterministic(t *testing.T) {
	for i := 0; i < 100; i++ {
		b := New(&workflow.Workflow{}, Options{Mask: []string{"a", "b"}}).b
		got := b.maskValue(map[string]any{"aX": 1.0, "bX": 2.0, "cX": 3.0}).(map[string]any)
		if len(got) != 2 || got["***X"] != 2.0 || got["cX"] != 3.0 {
			t.Fatalf("round %d: %v", i, got)
		}
	}
	// the order of keys is by the masked form
	b := New(&workflow.Workflow{}, Options{Mask: []string{"zz"}}).b
	if got := strings.Join(b.sortedKeys(map[string]any{"zz1": 0, "b": 0, "a": 0}), ","); got != "a,b,zz1" && got != "zz1,a,b" {
		t.Errorf("%s", got)
	} else if got != "zz1,a,b" {
		t.Errorf("sorted by the raw key: %s", got)
	}
}
