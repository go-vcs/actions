package expr

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

// within evaluates src, which must be refused (budget or deadline) inside the
// time bound and without allocating past alloc MiB.
func within(t *testing.T, name, src string, env *Env, bound time.Duration, allocMiB uint64) error {
	t.Helper()
	var err error
	withMemLimit(t, func() {
		before := totalAlloc()
		start := time.Now()
		_, err = Evaluate(src, env)
		if err == nil || !strings.Contains(err.Error(), "work budget") {
			t.Errorf("%s: not refused: %v", name, err)
		}
		if d := time.Since(start); d > bound {
			t.Errorf("%s: refused after %v (bound %v)", name, d, bound)
		}
		if used := (totalAlloc() - before) >> 20; used > allocMiB {
			t.Errorf("%s: %d MiB allocated (bound %d)", name, used, allocMiB)
		}
	})
	return err
}

func wideKeys(n, size int) map[string]any {
	m := make(map[string]any, n)
	for i := 0; i < n; i++ {
		m[strings.Repeat("a", size-8)+fmt.Sprintf("%08d", i)] = 1.0
	}
	return m
}

// A case-insensitive scan compares whole keys: it is charged by the byte.
func TestRound3ScanIsChargedPerByte(t *testing.T) {
	keys := wideKeys(6000, 4096) // 24 MiB of key bytes, over the 16 MiB budget
	name := strings.Repeat("A", 4096-8) + "zzzzzzzz"
	env := &Env{Limits: noDeadline, Contexts: map[string]any{"github": map[string]any{"k": keys}}}
	within(t, "scan", "github.k."+name, env, 3*time.Second, 200)
	if _, err := Evaluate("github.k.nope", env); err != nil {
		t.Errorf("a short name over the same keys: %v", err)
	}
}

// m[name] hashes the name: a 1 MiB index string costs a MiB per lookup.
func TestRound3LookupHashIsCharged(t *testing.T) {
	objs := make([]any, 40)
	for i := range objs {
		objs[i] = map[string]any{"x": 1.0}
	}
	env := &Env{Limits: noDeadline, Contexts: map[string]any{"github": map[string]any{"a": objs, "s": strings.Repeat("q", 1<<20)}}}
	within(t, "hash", "github.a.*[github.s]", env, 3*time.Second, 200)
}

// Sorting compares keys: 64 KiB keys are charged by their bytes.
func TestRound3SortIsChargedPerByte(t *testing.T) {
	env := &Env{Limits: noDeadline, Contexts: map[string]any{"github": map[string]any{"m": wideKeys(300, 64<<10)}}}
	within(t, "sort", "github.m.*", env, 3*time.Second, 200)
}

// format refuses before it copies a literal of a size the bound forbids.
func TestRound3FormatRefusesBeforeCopying(t *testing.T) {
	env := &Env{Limits: noDeadline, Contexts: map[string]any{"github": map[string]any{"s": strings.Repeat("x", 64<<20)}}}
	within(t, "format", "format(github.s)", env, 3*time.Second, 8)
}

// A typed context value is charged before it is converted.
func TestRound3NormChargesBeforeAllocating(t *testing.T) {
	big := make([]int32, 20<<20)
	env := &Env{Limits: noDeadline, Contexts: map[string]any{"github": map[string]any{"l": big}}}
	within(t, "norm", "github.l", env, 3*time.Second, 100)
}

// A pointer that points at itself reads as null; it is not a stack overflow.
func TestRound3PointerCycle(t *testing.T) {
	var p any
	p = &p
	env := &Env{Contexts: map[string]any{"github": p}}
	v, err := Evaluate("github.x", env)
	if err != nil || v != nil {
		t.Errorf("%v %v", v, err)
	}
	if norm(p) != nil {
		t.Error("cycle not null")
	}
	// a long chain that ends is still followed up to the bound
	var q any = "end"
	for i := 0; i < maxHops/2-2; i++ { // a pointer and an interface per level
		qq := q
		q = &qq
	}
	if norm(q) != "end" {
		t.Error("chain cut short")
	}
}

// fromJSON charges the bytes before it decodes them.
func TestRound3FromJSONChargesBeforeDecoding(t *testing.T) {
	s := "[" + strings.Repeat("1,", 30000) + "1]"
	env := &Env{Limits: Limits{MaxWork: 100, MaxTime: time.Hour}, Contexts: map[string]any{"github": map[string]any{"s": s}}}
	within(t, "fromJSON", "fromJSON(github.s)", env, 3*time.Second, 1)
}

// The deadline is a second line: with the work budget out of reach, a slow
// expression is still refused within a time bound.
func TestRound3Deadline(t *testing.T) {
	keys := wideKeys(4000, 1000)
	name := strings.Repeat("A", 1000-8) + "zzzzzzzz"
	env := &Env{
		Limits:   Limits{MaxWork: math.MaxInt, MaxTime: 5 * time.Millisecond},
		Contexts: map[string]any{"github": map[string]any{"k": keys}},
	}
	src := strings.Repeat("github.k."+name+" || ", 15) + "1"
	start := time.Now()
	_, err := Evaluate(src, env)
	if err == nil || !strings.Contains(err.Error(), "time limit") {
		t.Fatalf("not refused by the deadline: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("deadline took %v", d)
	}
	// the default deadline exists
	if (Limits{}).withDefaults().MaxTime <= 0 {
		t.Error("no default deadline")
	}
}
