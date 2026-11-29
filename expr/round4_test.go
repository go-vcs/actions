package expr

import (
	"context"
	"math"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// A pointer to a typed slice is charged for the slice it leads to, before the
// slice is copied: *[]int32 of 16M elements under a budget of 1000.
func TestRound4PointerToTypedSliceIsChargedFirst(t *testing.T) {
	big := make([]int32, 16<<20)
	p := &big
	var pp any = &p // two hops
	env := &Env{
		Limits:   Limits{MaxWork: 1000, MaxTime: time.Hour},
		Contexts: map[string]any{"github": map[string]any{"l": p, "m": pp}},
	}
	within(t, "pointer", "github.l", env, 3*time.Second, 8)
	within(t, "pointer to pointer", "github.m", env, 3*time.Second, 8)
}

// toJSON charges the keys of a map before it sorts them.
func TestRound4ToJSONChargesBeforeSorting(t *testing.T) {
	m := make(map[string]any, 200000)
	for i := 0; i < 200000; i++ {
		m["k"+strconv.Itoa(i)] = 1.0
	}
	env := &Env{
		Limits:   Limits{MaxWork: 1000, MaxTime: time.Hour},
		Contexts: map[string]any{"github": map[string]any{"m": m}},
	}
	within(t, "toJSON", "toJSON(github.m)", env, 3*time.Second, 2)
}

// A charge never wraps, whatever its size or the sum so far.
func TestRound4ChargeSaturates(t *testing.T) {
	ev := &evaluator{lim: Limits{MaxWork: math.MaxInt, MaxTime: time.Hour}}
	ev.work = math.MaxInt - 1
	if err := ev.charge(5); err != errBudget {
		t.Errorf("sum past the top: %v", err)
	}
	ev = &evaluator{lim: Limits{MaxWork: math.MaxInt, MaxTime: time.Hour}}
	if err := ev.charge(math.MaxInt); err != nil {
		t.Errorf("the whole range is one charge: %v", err)
	}
	if err := ev.charge(1); err != errBudget {
		t.Errorf("one more: %v", err)
	}
	if err := (&evaluator{lim: Limits{MaxWork: 10, MaxTime: time.Hour}}).charge(-1); err != errBudget {
		t.Errorf("negative: %v", err)
	}
}

// The cost of sorting is the same value in 64 bits and in 32: wide keys that
// would wrap a 32-bit product are refused, never read as cheap.
func TestRound4SortedCostDoesNotWrap(t *testing.T) {
	ev := &evaluator{lim: Limits{MaxWork: 1 << 20, MaxTime: time.Hour}}
	m := wideKeys(2, 1<<20) // 2 MiB of key bytes, over the budget of 1 MiB
	if _, err := ev.sorted(m); err != errBudget {
		t.Errorf("%v", err)
	}
	ev = &evaluator{lim: Limits{MaxWork: 1 << 30, MaxTime: time.Hour}}
	ks, err := ev.sorted(map[string]any{"b": 1.0, "a": 2.0})
	if err != nil || strings.Join(ks, "") != "ab" {
		t.Errorf("%v %v", ks, err)
	}
}

type callFiles struct{ called chan struct{} }

func (c callFiles) HashFiles(_ context.Context, _ []string) (string, error) {
	select {
	case c.called <- struct{}{}:
	default:
	}
	return "", nil // an empty result costs nothing: only the charge BEFORE the call can refuse
}

func (c callFiles) wasCalled() bool {
	select {
	case <-c.called:
		return true
	case <-time.After(100 * time.Millisecond): // the call runs on its own goroutine
		return false
	}
}

// hashFiles is charged before it is called, and not called at all once the
// time or the budget is spent.
func TestRound4HashFilesRefusedBeforeTheCall(t *testing.T) {
	// the smallest budget that lets the call through: one less must refuse it,
	// with the budget's own error, before the HashFiler is started
	found := 0
	for w := 1; w < 40 && found == 0; w++ {
		f := callFiles{make(chan struct{}, 1)}
		_, err := Evaluate("hashFiles('a', 'b', 'c')", &Env{Files: f, Limits: Limits{MaxWork: w, MaxTime: time.Hour}})
		if err == nil {
			found = w
			continue
		}
		if called := f.wasCalled(); !strings.Contains(err.Error(), "work budget") || called {
			t.Errorf("budget %d: %v, called: %v", w, err, called)
		}
	}
	if found == 0 {
		t.Fatal("no budget lets the call through")
	}
	// a spent time is refused the same way
	defer func(old func(time.Time) time.Duration) { since = old }(since)
	since = func(time.Time) time.Duration { return time.Hour }
	f := callFiles{make(chan struct{}, 1)}
	_, err := Evaluate("hashFiles('a')", &Env{Files: f, Limits: Limits{MaxTime: time.Second}})
	if called := f.wasCalled(); err == nil || !strings.Contains(err.Error(), "time limit") || called {
		t.Errorf("time: %v, called: %v", err, called)
	}
}

// A refusal from the key sorter stops the JSON walk and is the writer's error.
func TestRound4JSONWriterKeepsTheSorterRefusal(t *testing.T) {
	w := &jsonWriter{max: 1 << 20, keys: func(map[string]any) ([]string, error) { return nil, errBudget }}
	w.value(map[string]any{"a": 1.0}, 8, 0)
	if w.err != errBudget || !w.failed || w.buf.Len() != 0 {
		t.Errorf("%v %v %q", w.err, w.failed, w.buf.String())
	}
}

type slowFiles struct{ release chan struct{} }

func (s slowFiles) HashFiles(context.Context, []string) (string, error) { <-s.release; return "h", nil }

type panicFiles struct{}

func (panicFiles) HashFiles(context.Context, []string) (string, error) { panic("boom") }

// ctxFiles honours its context, as a HashFiler must.
type ctxFiles struct{}

func (ctxFiles) HashFiles(ctx context.Context, _ []string) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

// settle waits for the abandoned count to fall to zero.
func settle(t *testing.T) {
	t.Helper()
	for i := 0; i < 500 && inflight.Load() != 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if n := inflight.Load(); n != 0 {
		t.Fatalf("%d abandoned calls never returned", n)
	}
}

// The deadline cancels the context: a cooperative filer leaves nothing behind,
// however many evaluations time out.
func TestRound4CooperativeFilerLeavesNoGoroutine(t *testing.T) {
	settle(t)
	before := runtime.NumGoroutine()
	for i := 0; i < 200; i++ {
		_, err := Evaluate("hashFiles('a')", &Env{Files: ctxFiles{}, Limits: Limits{MaxTime: time.Millisecond}})
		if err == nil || !strings.Contains(err.Error(), "time limit") {
			t.Fatalf("evaluation %d: %v", i, err)
		}
	}
	settle(t)
	var after int
	for i := 0; i < 500; i++ {
		if after = runtime.NumGoroutine(); after <= before+2 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("goroutines: %d before, %d after 200 timed-out evaluations", before, after)
}

// A filer that ignores its context can hold at most maxAbandoned calls: the
// next hashFiles is refused with the budget error, and runs again once they
// return.
func TestRound4AbandonedCallsAreBounded(t *testing.T) {
	settle(t)
	release := make(chan struct{})
	env := func() *Env {
		return &Env{Files: slowFiles{release}, Limits: Limits{MaxTime: 5 * time.Millisecond}}
	}
	for i := 0; i < maxAbandoned; i++ {
		if _, err := Evaluate("hashFiles('a')", env()); err == nil || !strings.Contains(err.Error(), "time limit") {
			t.Fatalf("evaluation %d: %v", i, err)
		}
	}
	if n := inflight.Load(); n != maxAbandoned {
		t.Fatalf("%d abandoned, want %d", n, maxAbandoned)
	}
	if _, err := Evaluate("hashFiles('a')", env()); err == nil || !strings.Contains(err.Error(), "saturated") {
		t.Errorf("past the bound: %v", err)
	}
	close(release)
	settle(t)
	quick := &Env{Files: slowFiles{release}}
	if v, err := Evaluate("hashFiles('a')", quick); err != nil || v != "h" {
		t.Errorf("after the calls returned: %v %v", v, err)
	}
}

// The slot is reserved atomically: 200 concurrent evaluations with a stalling
// filer leave at most maxAbandoned calls running (and as many goroutines).
func TestRound4AbandonedCallsAreBoundedConcurrently(t *testing.T) {
	settle(t)
	release := make(chan struct{})
	before := runtime.NumGoroutine()
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			env := &Env{Files: slowFiles{release}, Limits: Limits{MaxTime: 20 * time.Millisecond}}
			Evaluate("hashFiles('a')", env)
		}()
	}
	close(start)
	wg.Wait()
	if n := inflight.Load(); n > maxAbandoned {
		t.Errorf("%d abandoned calls, bound %d", n, maxAbandoned)
	}
	// the 200 workers have called Done but may not have exited yet
	var g int
	for i := 0; i < 300; i++ {
		if g = runtime.NumGoroutine(); g <= before+maxAbandoned+2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if g > before+maxAbandoned+2 {
		t.Errorf("%d goroutines, %d before", g, before)
	}
	close(release)
	settle(t)
}

// hashFiles is the one call the evaluator cannot interrupt: it runs under the
// deadline.
func TestRound4HashFilesIsUnderTheDeadline(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	env := &Env{Files: slowFiles{release}, Limits: Limits{MaxTime: 50 * time.Millisecond}}
	start := time.Now()
	_, err := Evaluate("hashFiles('a')", env)
	if err == nil || !strings.Contains(err.Error(), "time limit") {
		t.Errorf("not refused by the deadline: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %v", d)
	}
	// a call that returns in time is unchanged
	quick := make(chan struct{})
	close(quick)
	if v, err := Evaluate("hashFiles('a')", &Env{Files: slowFiles{quick}}); err != nil || v != "h" {
		t.Errorf("%v %v", v, err)
	}
	// a panic in the caller's code is an error, not the end of the process
	if _, err := Evaluate("hashFiles('a')", &Env{Files: panicFiles{}}); err == nil || !strings.Contains(err.Error(), "hashFiles failed") {
		t.Errorf("%v", err)
	}
}
