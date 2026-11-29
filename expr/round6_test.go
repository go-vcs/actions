package expr

import (
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

type bigRec struct{ pad [1 << 20]byte }

// A typed slice or map of large values is charged by the bytes Interface()
// copies, before it is walked: 64 x 1 MiB under a budget of 1000.
func TestRound6TypedValuesAreChargedByTheirBytes(t *testing.T) {
	recs := make([]bigRec, 64)
	m := make(map[string]bigRec, 64)
	for i := 0; i < 64; i++ {
		m[strconv.Itoa(i)] = bigRec{}
	}
	env := &Env{
		Limits:   Limits{MaxWork: 1000, MaxTime: time.Hour},
		Contexts: map[string]any{"github": map[string]any{"l": recs, "m": m}},
	}
	within(t, "[]struct", "github.l", env, 3*time.Second, 8)
	within(t, "map[string]struct", "github.m", env, 3*time.Second, 8)
	if got := typedBytes(reflect.ValueOf(recs)); got != 64<<20 {
		t.Errorf("typedBytes = %d, want %d", got, 64<<20)
	}
}

// Copying a map[string]any hashes every key again: the key bytes are charged,
// 4 keys of 8 MiB under a budget of 1000 (the entries alone cost 4).
func TestRound6MapOfAnyCopyIsChargedByKeyBytes(t *testing.T) {
	m := make(map[string]any, 4)
	for i := 0; i < 4; i++ {
		m[strings.Repeat(string(rune('a'+i)), 8<<20)] = 1 // an int: the map is rewritten
	}
	env := &Env{
		Limits:   Limits{MaxWork: 1000, MaxTime: time.Hour},
		Contexts: map[string]any{"env": m},
	}
	within(t, "key bytes", "env.x", env, 3*time.Second, 8)
}

// A property over a filtered value is charged before its result is allocated:
// 4M elements, a budget 10 units past the walk that gathers them.
func TestRound6FilteredPropertyIsChargedFirst(t *testing.T) {
	a := make([]any, 4<<20)
	env := &Env{Limits: Limits{MaxWork: 1 << 30, MaxTime: time.Hour}, Contexts: map[string]any{"github": map[string]any{"a": a}}}
	n, err := Parse("github.a.*", Limits{})
	if err != nil {
		t.Fatal(err)
	}
	ev := evaluator{env: env, lim: env.Limits.withDefaults()}
	if _, err := ev.eval(n); err != nil {
		t.Fatal(err)
	}
	env.Limits.MaxWork = ev.work + 10
	within(t, "property over filtered", "github.a.*.x", env, 3*time.Second, 8)
}

// sorted charges before it collects and sorts the keys.
func TestRound6SortedChargesBeforeSorting(t *testing.T) {
	m := make(map[string]any, 1<<20)
	for i := 0; i < 1<<20; i++ {
		m[strconv.Itoa(i)] = nil
	}
	ev := &evaluator{lim: Limits{MaxWork: 1000, MaxTime: time.Hour}}
	withMemLimit(t, func() {
		before := totalAlloc()
		if _, err := ev.sorted(m); err != errBudget {
			t.Errorf("%v", err)
		}
		if used := (totalAlloc() - before) >> 20; used > 1 {
			t.Errorf("%d MiB allocated before the refusal", used)
		}
	})
}

// A byte count saturates: never wraps, never goes negative, on either side of
// the top of an int.
func TestRound6MulSaturates(t *testing.T) {
	if got := mulSat(1<<20, 1<<30); uint64(got) != 1<<50 && got != math.MaxInt {
		t.Errorf("1<<50: %d", got)
	}
	if got := mulSat(1<<40, 1<<40); got != math.MaxInt { // the 128-bit product's high word is set
		t.Errorf("1<<80: %d", got)
	}
	if got := mulSat(math.MaxUint64, 1); got != math.MaxInt { // no high word, but over an int
		t.Errorf("MaxUint64: %d", got)
	}
	if got := mulSat(3, 7); got != 21 {
		t.Errorf("3*7: %d", got)
	}
}

// The caps are the numbers the HashFiler documentation states.
func TestRound6CapsAreThePublishedNumbers(t *testing.T) {
	if maxAbandoned != 16 || maxTenantInflight != 64 || maxInflight != 256 {
		t.Errorf("caps %d %d %d, documented 16 64 256", maxAbandoned, maxTenantInflight, maxInflight)
	}
}

// One tenant's stalled filer saturates that tenant only.
func TestRound6TenantSaturationDoesNotReachAnotherTenant(t *testing.T) {
	settle(t)
	release := make(chan struct{})
	envA := func() *Env {
		return &Env{Tenant: "a", Files: slowFiles{release}, Limits: Limits{MaxTime: 5 * time.Millisecond}}
	}
	for i := 0; i < maxAbandoned; i++ {
		if _, err := Evaluate("hashFiles('a')", envA()); err == nil || !strings.Contains(err.Error(), "time limit") {
			t.Fatalf("evaluation %d: %v", i, err)
		}
	}
	if _, err := Evaluate("hashFiles('a')", envA()); err == nil || !strings.Contains(err.Error(), "saturated") {
		t.Errorf("tenant a past its cap: %v", err)
	}
	for _, tenant := range []any{"b", nil, 7} {
		if v, err := Evaluate("hashFiles('a')", &Env{Tenant: tenant, Files: okFiles{}}); err != nil || v != "h" {
			t.Errorf("tenant %v served: %v %v", tenant, v, err)
		}
	}
	close(release)
	settle(t)
	if v, err := Evaluate("hashFiles('a')", &Env{Tenant: "a", Files: okFiles{}}); err != nil || v != "h" {
		t.Errorf("tenant a after its calls returned: %v %v", v, err)
	}
	// Evaluate returns when the result is sent, before the call's goroutine
	// runs its deferred release: the last call may still hold its slot.
	settle(t)
	slots.mu.Lock()
	defer slots.mu.Unlock()
	if len(slots.m) != 0 {
		t.Errorf("%d tenant entries left", len(slots.m))
	}
}

// An uncomparable tenant is the shared one, not a panic.
func TestRound6UncomparableTenantIsShared(t *testing.T) {
	for _, tenant := range []any{[]int{1}, map[string]int{}, struct{ f any }{f: []int{1}}} {
		if v, err := Evaluate("hashFiles('a')", &Env{Tenant: tenant, Files: okFiles{}}); err != nil || v != "h" {
			t.Errorf("%T: %v %v", tenant, v, err)
		}
	}
}
