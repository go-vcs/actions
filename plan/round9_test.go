package plan

import (
	"context"
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/actions/workflow"
)

// onPush is a workflow whose push trigger carries the given filters, built
// directly: the parser refuses some of what a caller of the planner can hand it.
func onPush(cfg workflow.Event) *workflow.Workflow {
	return &workflow.Workflow{On: map[string]*workflow.Event{"push": &cfg}}
}

// skipBig skips a test of a push so large that its work does not fit the 31
// bits of a 32-bit platform's counter: there such a push is REFUSED with a
// budget error, by design (TestRound9FilterNeedEdges and
// TestRound9ForFilterRefusesWhatCannotBeCounted hold that refusal everywhere).
func skipBig(t testing.TB) {
	t.Helper()
	if strconv.IntSize == 32 {
		t.Skip("the work of this push does not fit a 32-bit counter: it is refused there")
	}
}

// An error of a filter is returned by every path that can raise one: a pattern
// that does not compile, a subject or a ref that is too long. It is never a
// false or a true.
func TestRound9FilterErrorsReachTheCaller(t *testing.T) {
	long := strings.Repeat("a", MaxSubject+1)
	bad := "[" // an unterminated class
	push := func(files []string) Event {
		return Event{Name: "push", Ref: "refs/heads/main", Files: files}
	}
	cases := []struct {
		name string
		cfg  workflow.Event
		ev   Event
	}{
		{"paths: bad pattern", workflow.Event{Paths: []string{bad}}, push([]string{"a"})},
		{"paths-ignore: bad pattern", workflow.Event{PathsIgnore: []string{bad}}, push([]string{"a"})},
		{"paths: long file", workflow.Event{Paths: []string{"a*"}}, push([]string{long})},
		{"paths-ignore: long file", workflow.Event{PathsIgnore: []string{"b*"}}, push([]string{long})},
		{"branches: bad pattern", workflow.Event{Branches: []string{bad}}, push(nil)},
		{"branches-ignore: bad pattern", workflow.Event{BranchesIgnore: []string{bad}}, push(nil)},
		{"branches-ignore: long ref", workflow.Event{BranchesIgnore: []string{"x*"}}, Event{Name: "push", Ref: "refs/heads/" + long}},
		{"branches: long ref", workflow.Event{Branches: []string{"a*"}}, Event{Name: "push", Ref: "refs/heads/" + long}},
		{"tags: bad pattern", workflow.Event{Tags: []string{bad}}, Event{Name: "push", Ref: "refs/tags/v1"}},
	}
	for _, c := range cases {
		ok, err := New(onPush(c.cfg), Options{}).Matches(c.ev)
		if ok || err == nil {
			t.Errorf("%s: %v %v, want false and an error", c.name, ok, err)
		}
	}
	// the public filters and the budget's own
	if ok, err := New(&workflow.Workflow{}, Options{}).Glob(bad, "a"); ok || err == nil {
		t.Errorf("Glob: %v %v", ok, err)
	}
	if ok, err := New(&workflow.Workflow{}, Options{}).Filter([]string{bad}, "a"); ok || err == nil {
		t.Errorf("Filter: %v %v", ok, err)
	}
	b := tb()
	if _, err := b.forFilter([]string{bad}, []string{"a"}); err == nil {
		t.Error("forFilter accepted a pattern that does not compile")
	}
	if ok, err := b.glob(bad, "a"); ok || err == nil {
		t.Errorf("glob: %v %v", ok, err)
	}
	if ok, err := b.filter([]string{bad}, "a"); ok || err == nil {
		t.Errorf("filter: %v %v", ok, err)
	}
	if ok, err := b.filter([]string{"a", bad}, "a"); ok || err == nil {
		t.Errorf("filter, second pattern: %v %v", ok, err)
	}
}

// The event cap holds for the fixed fields and for the paths, each by itself.
func TestRound9EventCapChecksEachPart(t *testing.T) {
	p := New(onPush(workflow.Event{}), Options{})
	huge := strings.Repeat("a", MaxEventBytes+1)
	for name, ev := range map[string]Event{
		"ref":   {Name: "push", Ref: huge},
		"files": {Name: "push", Ref: "refs/heads/main", Files: []string{huge}},
	} {
		if ok, err := p.Matches(ev); ok || err == nil || !strings.Contains(err.Error(), "larger than") {
			t.Errorf("%s: %v %v", name, ok, err)
		}
	}
	// exactly at the cap is accepted
	at := Event{Name: "push", Ref: "refs/heads/main", Files: []string{strings.Repeat("a", MaxEventBytes-len("push")-len("refs/heads/main"))}}
	if _, err := p.Matches(at); err != nil {
		t.Errorf("an event at the cap: %v", err)
	}
}

// A compiled pattern is not paid for twice.
func TestRound9CompileIsChargedOncePerPlan(t *testing.T) {
	b := tb()
	pat := "a*b*c"
	first := b.c.used
	if _, err := b.glob(pat, "abc"); err != nil {
		t.Fatal(err)
	}
	c1 := b.c.used - first
	second := b.c.used
	if _, err := b.glob(pat, "abc"); err != nil {
		t.Fatal(err)
	}
	c2 := b.c.used - second
	if c1-c2 != len(pat)+1 {
		t.Errorf("first match charged %d, second %d: the compile is %d", c1, c2, len(pat)+1)
	}
}

// The meter of a filter call refuses a size that wrapped or that this platform
// cannot count (checked on a 32-bit limit, whatever the host).
func TestRound9FilterNeedOverflow(t *testing.T) {
	if n, ok := filterNeed(10, 5, 100, 3, math.MaxInt32); !ok || n != filterK*(10+500+3)+1024 {
		t.Errorf("%d %v", n, ok)
	}
	if _, ok := filterNeed(10, 1<<20, 1<<20, 3, math.MaxInt32); ok {
		t.Error("more than a 32-bit platform counts was accepted")
	}
	if _, ok := filterNeed(10, math.MaxInt64/2, 4, 3, math.MaxInt64); ok {
		t.Error("a wrapped need was accepted")
	}
	if n, ok := filterNeed(0, 0, 0, 0, math.MaxInt32); !ok || n != 1024 {
		t.Errorf("%d %v", n, ok)
	}
}

// Each term of the meter is held to the limit by itself and in the sum, and a
// negative term is refused: the wrap the checks exist for.
func TestRound9FilterNeedEdges(t *testing.T) {
	const lim = math.MaxInt32/filterK - 1024
	for _, c := range []struct {
		name                         string
		pbytes, weight, cells, pairs int64
		ok                           bool
	}{
		{"pbytes at the limit", lim, 0, 0, 0, true},
		{"pbytes over", lim + 1, 0, 0, 0, false},
		{"pairs at the limit", 0, 0, 0, lim, true},
		{"pairs over", 0, 0, 0, lim + 1, false},
		{"pbytes and pairs over together", 1, 0, 0, lim, false},
		{"pairs and pbytes over together", lim, 0, 0, 1, false},
		{"product at the limit", 0, lim, 1, 0, true},
		{"product over", 0, lim, 2, 0, false},
		{"product leaves no room", 1, lim, 1, 0, false},
		{"negative pbytes", -5, 1, 1, 1, false},
		{"negative weight", 5, -1, 1, 1, false},
		{"negative cells", 5, 1, -1, 1, false},
		{"negative pairs", 5, 1, 1, -1, false},
	} {
		if _, ok := filterNeed(c.pbytes, c.weight, c.cells, c.pairs, math.MaxInt32); ok != c.ok {
			t.Errorf("%s: %v, want %v", c.name, ok, c.ok)
		}
	}
}

// forFilter answers a need the platform cannot count with a budget refusal.
func TestRound9ForFilterRefusesWhatCannotBeCounted(t *testing.T) {
	old := countLimit
	countLimit = 2048
	defer func() { countLimit = old }()
	if _, err := tb().forFilter([]string{"a*b"}, []string{strings.Repeat("a", 100)}); !errors.Is(err, errPlanBudget) {
		t.Errorf("%v", err)
	}
	countLimit = old
	if _, err := tb().forFilter([]string{"a*b"}, []string{strings.Repeat("a", 100)}); err != nil {
		t.Errorf("%v", err)
	}
}

// The default work of a workflow grows with its size and saturates.
func TestRound9WorkForSaturates(t *testing.T) {
	if got := workFor(100); got != WorkBase+100*WorkPerByte {
		t.Errorf("%d", got)
	}
	if got := workFor(math.MaxInt); got != math.MaxInt {
		t.Errorf("%d", got)
	}
	if got := workFor((math.MaxInt-WorkBase)/WorkPerByte + 1); got != math.MaxInt {
		t.Errorf("just over the limit: %d", got)
	}
	if got := workFor((math.MaxInt - WorkBase) / WorkPerByte); got != WorkBase+WorkPerByte*((math.MaxInt-WorkBase)/WorkPerByte) {
		t.Errorf("at the limit: %d", got)
	}
}

// tick looks at the clock once every 64 charges: never before, never later.
func TestRound9TickChecksTheClockEvery64Charges(t *testing.T) {
	b := tb()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b.ctx = ctx
	for i := 1; i < 64; i++ {
		b.tick() // must not panic: 63 charges
	}
	var got error
	func() {
		defer guard(&got)
		b.tick()
	}()
	if !errors.Is(got, context.Canceled) {
		t.Errorf("the 64th charge did not see the cancelled context: %v", got)
	}
}

// A charge of bigCharge or more looks at the deadline at once, and a match
// looks at it before every row of its table: a stopped plan does not finish
// the match it was in.
func TestRound9StoppedPlanDoesNotFinishAMatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	small := tb()
	small.ctx = ctx
	var got error
	func() {
		defer guard(&got)
		small.charge(bigCharge - 1) // below: only the 64th charge looks
	}()
	if got != nil {
		t.Errorf("a small charge looked at the clock: %v", got)
	}
	func() {
		defer guard(&got)
		small.charge(bigCharge)
	}()
	if !errors.Is(got, context.Canceled) {
		t.Errorf("a big charge did not look at the clock: %v", got)
	}
	// the rows: the charge of the match is small, the rows still look
	rows := tb()
	rows.ctx = ctx
	got = nil
	func() {
		defer guard(&got)
		rows.globMatch([]atom{{kind: 'l', lit: 'a'}}, "a")
	}()
	if !errors.Is(got, context.Canceled) {
		t.Errorf("a match went on after the plan was stopped: %v", got)
	}
}

// A deadline that passes WHILE a filter works stops it with an error, long
// before the work would have ended.
func TestRound9DeadlineStopsWorkInProgress(t *testing.T) {
	skipBig(t)
	class := "[" + strings.Repeat("abcdefghij", 10) + "]"
	w := parse(t, "on:\n  push:\n    paths: ['"+strings.Repeat(class, 9)+"z']\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n")
	files := make([]string, 100) // the most the filter ceiling serves of this pattern
	for i := range files {
		files[i] = strings.Repeat("a", MaxSubject)
	}
	p := New(w, Options{Limits: Limits{Timeout: 50 * time.Millisecond}})
	start := time.Now()
	ok, err := p.Matches(Event{Name: "push", Ref: "refs/heads/main", Files: files})
	if ok || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("%v %v, want false and the deadline", ok, err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("the deadline of 50ms stopped the work after %v", d)
	}
}
