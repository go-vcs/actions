package expr

import (
	"context"
	"fmt"
	"math"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

// A []any that has to be rewritten is charged before it is copied: 4M ints
// (64 MiB) under a budget of 1000 allocate nothing past the refusal.
func TestRound4SliceOfAnyIsChargedBeforeTheCopy(t *testing.T) {
	big := make([]any, 4<<20)
	for i := range big {
		big[i] = i // an int is normalised to float64: the slice is rewritten
	}
	env := &Env{
		Limits:   Limits{MaxWork: 1000, MaxTime: time.Hour},
		Contexts: map[string]any{"github": map[string]any{"l": big}},
	}
	within(t, "[]any", "github.l", env, 3*time.Second, 8)
}

// A typed map is charged by the bytes of its keys, not only by their count.
func TestRound4TypedMapIsChargedByKeyBytes(t *testing.T) {
	m := map[string]int32{}
	for i := 0; i < 4; i++ {
		m[strings.Repeat("k", 4<<20)+strconv.Itoa(i)] = 1
	}
	env := &Env{
		Limits:   Limits{MaxWork: 1 << 20, MaxTime: time.Hour},
		Contexts: map[string]any{"github": map[string]any{"m": m}},
	}
	within(t, "typed map", "github.m", env, 3*time.Second, 8)
	// many keys: the entries (100k at 20 B) pass the budget (4M), the key bytes
	// (6.4M) do not, and the refusal must come before the map is converted
	many := make(map[string]int32, 100000)
	for i := 0; i < 100000; i++ {
		many[strings.Repeat("k", 56)+fmt.Sprintf("%08d", i)] = 1
	}
	env = &Env{
		Limits:   Limits{MaxWork: 4_000_000, MaxTime: time.Hour},
		Contexts: map[string]any{"github": map[string]any{"m": many}},
	}
	within(t, "many keys", "github.m", env, 3*time.Second, 2)
}

// A []any/map that must be rewritten is refused before the copy, for a map too.
func TestRound4MapOfAnyIsChargedBeforeTheCopy(t *testing.T) {
	big := make(map[string]any, 1<<20)
	for i := 0; i < 1<<20; i++ {
		big[strconv.Itoa(i)] = i // an int is normalised: the map is rewritten
	}
	env := &Env{
		Limits:   Limits{MaxWork: 1000, MaxTime: time.Hour},
		Contexts: map[string]any{"github": map[string]any{"m": big}},
	}
	within(t, "map[string]any", "github.m", env, 3*time.Second, 8)
}

// Flattening (`.*`) over a map is charged by the bytes it will allocate, before
// the keys are sorted and the values gathered.
func TestRound4FlattenIsChargedByBytes(t *testing.T) {
	a := make([]any, 200)
	for i := range a {
		inner := make([]any, 500)
		for j := range inner {
			inner[j] = 1.0
		}
		a[i] = inner
	}
	// 100k elements are gathered: 16 B each and the growth of the result
	// doubles them, so the flatten charges 4 units an element (400k in all),
	// above this budget; the walk itself is far below it, so only that charge
	// can refuse
	env := &Env{
		Limits:   Limits{MaxWork: 300000, MaxTime: time.Hour},
		Contexts: map[string]any{"github": map[string]any{"a": a}},
	}
	within(t, "flatten", "github.a.*.*", env, 3*time.Second, 8)
}

// toJSON charges the keys of a map before it sorts them.
func TestRound4ToJSONChargesBeforeSorting(t *testing.T) {
	m := make(map[string]any, 200000)
	for i := 0; i < 200000; i++ {
		m["k"+strconv.Itoa(i)] = 1.0
	}
	env := &Env{
		// enough for the walk and the copy, far too little for the sort (~25M)
		Limits:   Limits{MaxWork: 4_000_000, MaxTime: time.Hour},
		Contexts: map[string]any{"github": map[string]any{"m": m}},
	}
	within(t, "toJSON", "toJSON(github.m)", env, 3*time.Second, 40)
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
	// 3 GiB of key bytes over 1024 keys: 3 GiB * 12 wraps a 32-bit product (and
	// would read as a small cost); it must saturate to the top of an int, on
	// every platform, so the 386 lane sees it too
	if c := sortCost(3<<30, 1024); c < math.MaxInt32 || c < 0 {
		t.Errorf("cost %d wrapped", c)
	}
	// the same on 64 bits: a product past an int saturates, never goes negative
	if c := sortCost(1<<60, 1024); c != math.MaxInt {
		t.Errorf("cost %d, want the top of an int", c)
	}
	if c := sortCost(100, 3); c != 300 {
		t.Errorf("cost %d, want 300", c)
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
	if n := abandoned.Load(); n != 0 {
		t.Fatalf("%d abandoned count never fell", n)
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
	if n := abandoned.Load(); n != maxAbandoned {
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

// peakFiles records how many calls run inside the filer at once.
type peakFiles struct {
	release   chan struct{}
	cur, peak *atomic.Int32
}

func (p peakFiles) HashFiles(context.Context, []string) (string, error) {
	n := p.cur.Add(1)
	for {
		m := p.peak.Load()
		if n <= m || p.peak.CompareAndSwap(m, n) {
			break
		}
	}
	time.Sleep(200 * time.Microsecond) // short: admission keeps hitting the cap
	p.cur.Add(-1)
	return "h", nil
}

// The slot is reserved atomically: 2000 goroutines, five stalling calls each,
// never put more than maxInflight calls inside the filer, measured INSIDE the
// filer (a Load-then-Add reservation lets the peak exceed the cap).
func TestRound4InflightCallsAreBoundedConcurrently(t *testing.T) {
	settle(t)
	old := maxInflight
	maxInflight = 4 // a low cap puts every admission on the boundary
	defer func() { maxInflight = old }()
	release := make(chan struct{})
	var cur, peak atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 2000; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < 50; j++ {
				env := &Env{Files: peakFiles{release, &cur, &peak}, Limits: Limits{MaxTime: 10 * time.Second}}
				Evaluate("hashFiles('a')", env)
			}
		}()
	}
	close(start)
	wg.Wait()
	if n := abandoned.Load(); n > maxInflight {
		t.Errorf("%d abandoned calls, bound %d", n, maxInflight)
	}
	t.Logf("peak %d of cap %d", peak.Load(), maxInflight)
	if p := peak.Load(); p > maxInflight {
		t.Errorf("peak %d calls inside the filer, bound %d", p, maxInflight)
	}
	if p := peak.Load(); p < 2 {
		t.Errorf("peak %d: the test never ran calls concurrently", p)
	}
	close(release)
	settle(t)
}

// Slow but cooperative evaluations are not abandoned calls: however many are
// in flight, an unrelated Env's hashFiles is not refused as saturated.
func TestRound4SlowCooperativeCallsDoNotSaturate(t *testing.T) {
	settle(t)
	var wg sync.WaitGroup
	for i := 0; i < 2*maxAbandoned; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			Evaluate("hashFiles('a')", &Env{Files: ctxFiles{}, Limits: Limits{MaxTime: 300 * time.Millisecond}})
		}()
	}
	time.Sleep(50 * time.Millisecond)
	if _, err := Evaluate("hashFiles('a')", &Env{Files: okFiles{}}); err != nil {
		t.Errorf("unrelated Env refused: %v", err)
	}
	wg.Wait()
	settle(t)
}

type okFiles struct{}

func (okFiles) HashFiles(context.Context, []string) (string, error) { return "h", nil }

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
