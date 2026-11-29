package expr

import (
	"context"
	"math"
	"reflect"
	"testing"
	"time"
	"unsafe"
)

// S1: an element of any type costs at least the 16 B interface slot norm
// allocates for it, and is refused BEFORE that allocation.
func TestRound8SmallElementsAreChargedBeforeTheyAllocate(t *testing.T) {
	for _, c := range []struct {
		name string
		v    any
		work int
	}{
		{"[]struct{} of 16M", make([]struct{}, 1<<24), 1000},
		{"[]byte of 8 MiB, default budget", make([]byte, 8<<20), 0},
	} {
		env := &Env{Limits: Limits{MaxWork: c.work, MaxTime: time.Hour}, Contexts: map[string]any{"github": map[string]any{"l": c.v}}}
		withMemLimit(t, func() {
			before := totalAlloc()
			_, err := Evaluate("github.l", env)
			if err == nil {
				t.Errorf("%s: not refused", c.name)
			}
			if used := (totalAlloc() - before) >> 20; used > 0 {
				t.Errorf("%s: %d MiB allocated before the refusal", c.name, used)
			}
		})
	}
	if got := typedBytes(reflect.ValueOf(make([]struct{}, 10))); got != 160 {
		t.Errorf("typedBytes([]struct{} x10) = %d, want 160", got)
	}
}

// S2: a tenant that does not equal itself is the shared tenant, so its entry
// is neither leaked nor uncapped.
func TestRound8NaNTenantIsTheSharedTenant(t *testing.T) {
	type acct struct {
		id    string
		quota float64
	}
	for name, v := range map[string]any{"float": math.NaN(), "struct": acct{"a", math.NaN()}} {
		if k := tenantKey(v); k != nil {
			t.Errorf("%s: tenantKey = %v, want the shared tenant", name, k)
		}
		settle(t)
		slots.mu.Lock()
		slots.m = nil
		slots.mu.Unlock()
		for i := 0; i < 100; i++ {
			if _, err := Evaluate("hashFiles('a')", &Env{Tenant: v, Files: okFiler{}}); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		settle(t) // the last call may still be releasing its slot after Evaluate returned
		slots.mu.Lock()
		n := len(slots.m)
		slots.mu.Unlock()
		if n != 0 {
			t.Errorf("%s: %d entries left", name, n)
		}
	}
}

type okFiler struct{}

func (okFiler) HashFiles(_ context.Context, _ []string) (string, error) {
	return "h", nil
}

// Mutant: the map key size is part of typedBytes.
func TestRound8TypedBytesCountsMapKeys(t *testing.T) {
	m := map[string][4]int64{"a": {}, "b": {}}
	want := 2 * (32 + int(unsafe.Sizeof(""))) // a string is 8 bytes on 32-bit
	if got := typedBytes(reflect.ValueOf(m)); got != want {
		t.Errorf("typedBytes = %d, want %d", got, want)
	}
}

// Mutant: the flatten gather of a map is charged WITH its sort, before the
// keys are collected: a budget 2 units a key short of the whole refuses there.
func TestRound8FlattenGatherIsChargedBeforeSorting(t *testing.T) {
	const n = 1 << 16
	m := make(map[string]any, n)
	for i := 0; i < n; i++ {
		m[string(rune('a'+i%26))+string(rune(0x100+i))] = 1
	}
	mk := func(work int) *Env {
		return &Env{Limits: Limits{MaxWork: work, MaxTime: time.Hour}, Contexts: map[string]any{"github": map[string]any{"a": []any{m}}}}
	}
	node, err := Parse("github.a.*.*", Limits{})
	if err != nil {
		t.Fatal(err)
	}
	env := mk(1 << 30)
	ev := evaluator{env: env, lim: env.Limits.withDefaults()}
	if _, err := ev.eval(node); err != nil {
		t.Fatal(err)
	}
	// one unit short of the whole: refused at the latest charge; without the
	// gather in the sort's charge it would be 4 units a key later
	env = mk(ev.work - 1)
	ev = evaluator{env: env, lim: env.Limits.withDefaults()}
	if _, err := ev.eval(node); err != errBudget {
		t.Errorf("err = %v, want the budget refusal", err)
	}
}

// Mutant: the per-tenant in-flight cap is a check, not only a constant.
func TestRound8TenantInflightCapIsEnforced(t *testing.T) {
	settle(t)
	key := tenantKey("round8-tenant")
	var held []*tenantSlots
	var states []*int
	for i := 0; i < maxTenantInflight; i++ {
		ts, err := reserve(key)
		if err != nil {
			t.Fatalf("slot %d: %v", i, err)
		}
		s := new(int)
		held, states = append(held, ts), append(states, s)
	}
	if _, err := reserve(key); err != errSaturated {
		t.Errorf("slot %d: err = %v, want errSaturated", maxTenantInflight+1, err)
	}
	for i, ts := range held {
		release(key, ts, states[i])
	}
	if _, err := reserve(key); err != nil {
		t.Errorf("after release: %v", err)
	}
	settleReserve(key)
}

func settleReserve(key any) {
	slots.mu.Lock()
	defer slots.mu.Unlock()
	if ts := slots.m[key]; ts != nil {
		inflight.Add(-ts.inflight)
		delete(slots.m, key)
	}
}
