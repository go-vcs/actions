package expr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"math/bits"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// HashFiler computes hashFiles(patterns...). The library has no file
// system; the caller supplies one (or none, and the call is an error).
//
// HashFiles MUST honour ctx: it is cancelled when the evaluation's time is
// spent, and a call that ignores it keeps running after the evaluation has
// given up on it (it is then "abandoned" until it returns).
//
// The limits are counted per Env.Tenant (Envs with no Tenant share one):
// once a tenant has maxAbandoned (16) abandoned calls, its next hashFiles is
// refused as saturated until some return; a tenant never has more than
// maxTenantInflight (64) calls in flight, so never more than 64 abandoned
// (calls admitted before any of them timed out can all be abandoned). Another
// tenant is not affected by either cap, but a hard backstop of maxInflight (256)
// calls in flight process-wide, over all tenants, bounds goroutines and memory,
// and is shared: 4 tenants with 64 calls each exhaust it for every other one.
// A Tenant that does not equal itself (NaN) or is uncomparable is the shared
// tenant.
// A slot is reserved before the call starts and released when it returns.
type HashFiler interface {
	HashFiles(ctx context.Context, patterns []string) (string, error)
}

const (
	maxAbandoned      = 16 // per tenant: refuse new calls at this many abandoned ones
	maxTenantInflight = 64 // per tenant: calls in flight, so abandoned, at most
)

// maxInflight is the process-wide hard cap; a variable only so that a test can
// lower it.
var maxInflight int32 = 256

// inflight counts the reserved slots: calls started and not yet returned.
// abandoned counts those among them that timed out and are still running.
// Both are process-wide totals, kept under slots.mu with the per-tenant counts.
var inflight, abandoned atomic.Int32

// slots holds the per-tenant counts; an entry exists while any is non-zero.
var slots struct {
	mu sync.Mutex
	m  map[any]*tenantSlots
}

type tenantSlots struct{ inflight, abandoned int32 }

// tenantKey is the map key of an Env.Tenant: an uncomparable one is the shared
// tenant (nil) rather than a panic.
func tenantKey(t any) (k any) {
	defer func() {
		if recover() != nil {
			k = nil
		}
	}()
	if t != nil && reflect.TypeOf(t).Comparable() {
		_ = map[any]struct{}{t: {}} // panics if a field of an interface is not hashable
		if t != t {                 //nolint:gocritic // NaN: never equals itself, so its entry is never found or deleted
			return nil
		}
		return t
	}
	return nil
}

// reserve takes a slot for tenant, or refuses with errSaturated.
func reserve(key any) (*tenantSlots, error) {
	slots.mu.Lock()
	defer slots.mu.Unlock()
	ts := slots.m[key]
	if ts == nil {
		ts = &tenantSlots{}
	}
	if ts.abandoned >= maxAbandoned || ts.inflight >= maxTenantInflight || inflight.Load() >= maxInflight {
		return &tenantSlots{}, errSaturated // never nil: a caller that ignored the refusal must not crash
	}
	if slots.m == nil {
		slots.m = map[any]*tenantSlots{}
	}
	slots.m[key] = ts
	ts.inflight++
	inflight.Add(1)
	return ts, nil
}

// release gives the slot back; abandon marks a call, still running after its
// cancellation, as abandoned (only the first time, and not after release).
func release(key any, ts *tenantSlots, state *int) {
	slots.mu.Lock()
	defer slots.mu.Unlock()
	if *state == 1 {
		ts.abandoned--
		abandoned.Add(-1)
	}
	*state = 2
	ts.inflight--
	inflight.Add(-1)
	if ts.inflight == 0 && ts.abandoned == 0 {
		delete(slots.m, key)
	}
}

func abandon(ts *tenantSlots, state *int) {
	slots.mu.Lock()
	defer slots.mu.Unlock()
	if *state == 0 {
		*state = 1
		ts.abandoned++
		abandoned.Add(1)
	}
}

// errSaturated is the refusal of a hashFiles call when every slot is taken.
var errSaturated = errAt(-1, "hashFiles is saturated: too many calls in flight")

// Status answers the status-check functions. always() needs no answer.
type Status interface {
	Success() bool
	Failure() bool
	Cancelled() bool
}

// StaticStatus is a Status with fixed answers.
type StaticStatus struct{ Succeeded, Failed, Canceled bool }

func (s StaticStatus) Success() bool   { return s.Succeeded }
func (s StaticStatus) Failure() bool   { return s.Failed }
func (s StaticStatus) Cancelled() bool { return s.Canceled }

// knownContexts are the names an expression may use as a context. One that is
// listed but absent from Env.Contexts evaluates to null; any other name is an
// error ("unavailable context").
var knownContexts = map[string]bool{
	"github": true, "env": true, "vars": true, "job": true, "jobs": true,
	"steps": true, "runner": true, "secrets": true, "strategy": true,
	"matrix": true, "needs": true, "inputs": true,
}

// Env is what an evaluation reads. Contexts maps a context name (matched
// case-insensitively) to its value.
type Env struct {
	Contexts map[string]any
	Status   Status    // nil: success() is true, failure() and cancelled() false
	Files    HashFiler // nil: hashFiles is an error
	Limits   Limits
	// Tenant names who is evaluating (a comparable value: an account, a
	// repository). The limits on abandoned hashFiles calls are counted per
	// Tenant, so one tenant's stalled filer cannot refuse another's calls.
	Tenant any
	// Work, when set, receives the work each evaluation spent (also one that
	// was refused), ADDED to it. With Limits.MaxWork set to what is left, a
	// caller makes one budget out of many evaluations.
	Work *int
}

// spent adds an evaluation's work to env.Work, saturating.
func (e *Env) spent(w int) {
	if e.Work == nil || w <= 0 {
		return
	}
	if w > math.MaxInt-*e.Work || *e.Work < 0 {
		*e.Work = math.MaxInt
		return
	}
	*e.Work += w
}

// context finds a context by name, ASCII case-insensitively. The table is
// built once per evaluation (never stored in the Env, so a replaced Contexts
// map or a shared Env cannot go stale or race). When two keys differ only by
// case, the smallest key wins. Each value is normalised once, on first use.
func (ev *evaluator) context(name string) (any, bool, error) {
	if ev.ctx == nil {
		ev.ctx = make(map[string]any, len(ev.env.Contexts))
		for _, k := range sortedKeys(ev.env.Contexts) {
			lk := asciiLower(k)
			if _, dup := ev.ctx[lk]; !dup {
				ev.ctx[lk] = ev.env.Contexts[k]
			}
		}
		ev.normed = make(map[string]bool, len(ev.ctx))
	}
	lk := asciiLower(name)
	v, ok := ev.ctx[lk]
	if ok && !ev.normed[lk] {
		d, _, err := ev.deep(v, ev.lim.MaxJSONDepth*4)
		if err != nil {
			return nil, false, err
		}
		v = d
		ev.ctx[lk] = v
		ev.normed[lk] = true
	}
	return v, ok, nil
}

// deep converts a context value, once per evaluation, to the JSON-shaped
// types ([]any, map[string]any, string, float64, bool, nil) all the way down,
// so that no later access converts (copies) anything again. Every node costs
// one unit, which is what bounds a huge, shared or cyclic value; deeper than
// depth is null. A subtree that needs no conversion is returned as it is.
func (ev *evaluator) deep(v any, depth int) (any, bool, error) {
	if err := ev.charge(1); err != nil {
		return nil, false, err
	}
	if depth < 0 {
		return nil, true, nil
	}
	switch x := v.(type) {
	case nil, bool, string, float64:
		return v, false, nil
	case []any:
		var out []any
		for i, e := range x {
			c, changed, err := ev.deep(e, depth-1)
			if err != nil {
				return nil, false, err
			}
			if changed && out == nil {
				if err := ev.charge(len(x)); err != nil { // the copy is charged before it is made
					return nil, false, err
				}
				out = append([]any(nil), x...)
			}
			if out != nil {
				out[i] = c
			}
		}
		if out != nil {
			return out, true, nil
		}
		return v, false, nil
	case map[string]any:
		var out map[string]any
		for k, e := range x {
			c, changed, err := ev.deep(e, depth-1)
			if err != nil {
				return nil, false, err
			}
			if changed && out == nil {
				// the copy hashes every key again: one unit an entry and the key
				// bytes, charged before it is made
				units := uint64(len(x))
				for k2 := range x {
					units += uint64(len(k2))
				}
				if units > uint64(math.MaxInt) {
					units = uint64(math.MaxInt)
				}
				if err := ev.charge(int(units)); err != nil {
					return nil, false, err
				}
				out = make(map[string]any, len(x))
				for k2, e2 := range x {
					out[k2] = e2
				}
			}
			if out != nil {
				out[k] = c
			}
		}
		if out != nil {
			return out, true, nil
		}
		return v, false, nil
	}
	// the value a pointer leads to is what norm will copy, so it is what is
	// charged, through the same bound on hops
	if rv, ok := deref(reflect.ValueOf(v)); ok {
		if rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array || rv.Kind() == reflect.Map {
			// the bytes norm will copy (Interface() copies every element by value,
			// whatever its size), charged before the walk
			if err := ev.charge(typedBytes(rv)); err != nil {
				return nil, false, err
			}
			if rv.Kind() == reflect.Map && rv.Type().Key().Kind() == reflect.String {
				// hashing a key reads every byte of it: charged as it is walked,
				// so a refusal comes before the walk has read what is not paid for
				for it := rv.MapRange(); it.Next(); {
					if err := ev.charge(it.Key().Len()); err != nil {
						return nil, false, err
					}
				}
			}
		}
	}
	n := norm(v) // one level, of a typed value: its elements are visited below
	switch n.(type) {
	case []any, map[string]any:
		d, _, err := ev.deep(n, depth)
		return d, true, err
	}
	return n, true, nil
}

// typedBytes is what converting a typed slice, array or map to []any or
// map[string]any copies: every element by value (and every key), in bytes (the
// visit of each element costs one unit more, which covers the interface slot).
// Saturating, never negative.
func typedBytes(rv reflect.Value) int {
	per := uint64(rv.Type().Elem().Size())
	if rv.Kind() == reflect.Map {
		per += uint64(rv.Type().Key().Size())
	}
	if per < ifaceSlot {
		per = ifaceSlot // norm allocates one interface slot per element, whatever its type
	}
	return mulSat(uint64(rv.Len()), per)
}

// ifaceSlot is the size of an interface value, which norm allocates for every
// element it converts (a struct{} element is zero host bytes, 16 here).
const ifaceSlot = 16

// mulSat is n*per clamped to the top of an int, never wrapped.
func mulSat(n, per uint64) int {
	hi, lo := bits.Mul64(n, per)
	if hi != 0 || lo > uint64(math.MaxInt) {
		return math.MaxInt
	}
	return int(lo)
}

// sorted returns a map's keys in order, charging what sorting them costs.
func (ev *evaluator) sorted(m map[string]any) ([]string, error) { return ev.sortedPlus(m, 0) }

// sortedPlus is sorted with extra units of work charged in the same charge,
// BEFORE the keys are collected and sorted (the allocation it guards).
func (ev *evaluator) sortedPlus(m map[string]any, extra int) ([]string, error) {
	var size uint64
	for k := range m {
		size += uint64(len(k)) + 1 // a comparison reads up to a whole key
	}
	cost := uint64(sortCost(size, len(m))) + uint64(extra)
	if cost > uint64(math.MaxInt) {
		cost = uint64(math.MaxInt)
	}
	if err := ev.charge(int(cost)); err != nil {
		return nil, err
	}
	return sortedKeys(m), nil
}

// sortCost is the work of sorting n keys of size bytes in all. Saturating: the
// product is made in 64 bits (a size is far below 2^58) and clamped to what an
// int holds, which on a 32-bit platform it can pass.
func sortCost(size uint64, n int) int {
	cost := size * uint64(1+bits.Len(uint(n)))
	if cost > uint64(math.MaxInt) {
		cost = uint64(math.MaxInt)
	}
	return int(cost)
}

// errBudget is the refusal of an evaluation that has done too much work. It
// holds no value.
var errBudget = errAt(-1, "evaluation exceeds its work budget")

// charge adds n units of work and refuses once the budget is spent.
func (ev *evaluator) charge(n int) error {
	if n < 0 || n > math.MaxInt-ev.work { // saturating: a sum never wraps
		return errBudget
	}
	ev.work += n
	if ev.work > ev.lim.MaxWork {
		return errBudget
	}
	// the deadline, read at every 16th charge point
	if ev.ticks++; ev.ticks == 1 {
		ev.start = time.Now()
	} else if ev.ticks&15 == 0 && time.Since(ev.start) > ev.lim.MaxTime {
		return errDeadline
	}
	return nil
}

var errDeadline = errAt(-1, "evaluation exceeds its time limit")

// asciiLower folds A-Z only: one ordinal mapping for ==, <, contains,
// startsWith, endsWith and property names (no Unicode special cases).
func asciiLower(s string) string {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= 'A' && c <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if b[j] >= 'A' && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}

func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if x >= 'A' && x <= 'Z' {
			x += 'a' - 'A'
		}
		if y >= 'A' && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

// Evaluate parses and evaluates src.
func Evaluate(src string, env *Env) (any, error) {
	if env == nil {
		env = &Env{}
	}
	n, err := Parse(src, env.Limits)
	if err != nil {
		return nil, err
	}
	return Eval(n, env)
}

// Eval evaluates a parsed expression. The result is a JSON-shaped value.
func Eval(n Node, env *Env) (any, error) {
	if env == nil {
		env = &Env{}
	}
	ev := evaluator{env: env, lim: env.Limits.withDefaults()}
	v, err := ev.eval(n)
	env.spent(ev.work)
	if err != nil {
		return nil, err
	}
	return norm(v), nil
}

type evaluator struct {
	env    *Env
	lim    Limits
	work   int
	ticks  int
	start  time.Time
	ctx    map[string]any
	normed map[string]bool
}

// weight is what comparing or copying a value costs: its length for a string.
func weight(v any) int {
	if s, ok := v.(string); ok {
		return 1 + len(s)
	}
	return 1
}

func (ev *evaluator) eval(n Node) (any, error) {
	if err := ev.charge(1); err != nil {
		return nil, err
	}
	switch n := n.(type) {
	case litNode:
		return n.v, nil
	case varNode:
		v, ok, err := ev.context(n.name)
		if err != nil {
			return nil, err
		}
		if ok {
			return v, nil
		}
		if knownContexts[asciiLower(n.name)] {
			return nil, nil
		}
		return nil, errAt(n.pos, "unavailable context %q", n.name)
	case propNode:
		r, err := ev.eval(n.recv)
		if err != nil {
			return nil, err
		}
		return ev.property(normTop(r), n.name)
	case indexNode:
		r, err := ev.eval(n.recv)
		if err != nil {
			return nil, err
		}
		i, err := ev.eval(n.idx)
		if err != nil {
			return nil, err
		}
		return ev.index(normTop(r), i)
	case starNode:
		r, err := ev.eval(n.recv)
		if err != nil {
			return nil, err
		}
		if f, ok := r.(filtered); ok { // .*.* flattens one more level
			out := filtered{}
			if err := ev.charge(len(f)); err != nil {
				return nil, err
			}
			for _, e := range f {
				switch y := norm(e).(type) {
				case []any:
					// 16 bytes an element, and the growth of out doubles them:
					// charged as the bytes they are, 4 units an element
					if err := ev.charge(4 * len(y)); err != nil {
						return nil, err
					}
					out = append(out, y...)
				case map[string]any:
					// the gather costs 4 units an element, charged WITH the sort in
					// one charge (a one-entry map {"": x} sorts for 2 units only)
					ks, err := ev.sortedPlus(y, 4*len(y))
					if err != nil {
						return nil, err
					}
					for _, k := range ks {
						out = append(out, y[k])
					}
				}
			}
			return out, nil
		}
		switch x := norm(r).(type) {
		case []any:
			return filtered(x), nil
		case map[string]any:
			ks, err := ev.sorted(x)
			if err != nil {
				return nil, err
			}
			out := make(filtered, 0, len(x))
			for _, k := range ks {
				out = append(out, x[k])
			}
			return out, nil
		}
		return filtered{}, nil
	case notNode:
		x, err := ev.eval(n.x)
		if err != nil {
			return nil, err
		}
		return !Truthy(x), nil
	case cmpNode:
		l, err := ev.eval(n.l)
		if err != nil {
			return nil, err
		}
		r, err := ev.eval(n.r)
		if err != nil {
			return nil, err
		}
		if err := ev.charge(weight(norm(l)) + weight(norm(r))); err != nil { // comparing strings reads them
			return nil, err
		}
		return compare(n.op, l, r), nil
	case logicNode:
		var last any
		for _, o := range n.ops {
			v, err := ev.eval(o)
			if err != nil {
				return nil, err
			}
			last = v
			if Truthy(v) != n.and { // && stops at a falsy value, || at a truthy one
				return v, nil
			}
		}
		return last, nil
	case callNode:
		return ev.call(n)
	}
	return nil, errAt(-1, "unknown node")
}

func sortedKeys(m map[string]any) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

func compare(op string, l, r any) bool {
	switch op {
	case "==":
		return Equal(l, r)
	case "!=":
		return !Equal(l, r)
	}
	c, ok := compareOrdered(l, r)
	if !ok {
		return false
	}
	switch op {
	case "<":
		return c < 0
	case "<=":
		return c <= 0
	case ">":
		return c > 0
	}
	return c >= 0
}

// property reads recv.name: objects case-insensitively, a filtered array maps
// over its elements, anything else is null.
func (ev *evaluator) property(recv any, name string) (any, error) {
	if f, ok := recv.(filtered); ok { // each element is charged by its own lookup
		if err := ev.charge(len(f)); err != nil { // the result's slots, before they are made
			return nil, err
		}
		out := make(filtered, 0, len(f))
		for _, e := range f {
			v, err := ev.property(norm(e), name)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	}
	m, _ := norm(recv).(map[string]any)              // a nil map reads as empty
	if err := ev.charge(1 + len(name)); err != nil { // hashing the name reads it
		return nil, err
	}
	if v, ok := m[name]; ok {
		return v, nil
	}
	// No exact key: the ASCII case-insensitive matches are ranked by key and
	// the smallest wins, so the answer never depends on map order. Each key
	// costs one unit, and the length of the name when a comparison reads it.
	var best string
	var val any
	found := false
	for k, v := range m {
		c := 1
		if len(k) == len(name) {
			c += len(name)
		}
		if err := ev.charge(c); err != nil {
			return nil, err
		}
		if asciiEqualFold(k, name) && (!found || k < best) {
			best, val, found = k, v, true
		}
	}
	return val, nil
}

// normTop normalises a receiver, leaving the `.*` filter result as it is.
func normTop(r any) any {
	if f, ok := r.(filtered); ok {
		return f
	}
	return norm(r)
}

func (ev *evaluator) index(recv, idx any) (any, error) {
	switch i := norm(idx).(type) {
	case string:
		return ev.property(recv, i)
	case float64:
		var arr []any
		switch r := recv.(type) {
		case filtered:
			arr = r
		default:
			arr, _ = norm(recv).([]any)
		}
		if arr == nil || math.IsNaN(i) || i < 0 || i >= float64(len(arr)) {
			return nil, nil
		}
		return arr[int(i)], nil
	}
	return nil, nil
}

func (ev *evaluator) call(n callNode) (any, error) {
	args := make([]any, len(n.args))
	for i, a := range n.args {
		v, err := ev.eval(a)
		if err != nil {
			return nil, err
		}
		args[i] = v
	}
	switch n.name {
	case "success":
		if ev.env.Status == nil {
			return true, nil
		}
		return ev.env.Status.Success(), nil
	case "failure":
		return ev.env.Status != nil && ev.env.Status.Failure(), nil
	case "cancelled":
		return ev.env.Status != nil && ev.env.Status.Cancelled(), nil
	case "always":
		return true, nil
	case "contains":
		return ev.contains(args[0], args[1])
	case "startswith", "endswith":
		if !isScalar(args[0]) || !isScalar(args[1]) {
			return false, nil
		}
		a, b := ToString(args[0]), ToString(args[1])
		if err := ev.charge(len(a) + len(b) + 1); err != nil { // the two lower-cased copies
			return nil, err
		}
		if n.name == "startswith" {
			return strings.HasPrefix(asciiLower(a), asciiLower(b)), nil
		}
		return strings.HasSuffix(asciiLower(a), asciiLower(b)), nil
	case "format":
		return ev.format(n, args)
	case "join":
		return ev.join(n, args)
	case "tojson":
		return ev.toJSON(n, args[0])
	case "fromjson":
		return ev.fromJSON(n, args[0])
	case "hashfiles":
		if ev.env.Files == nil {
			return nil, errAt(n.pos, "hashFiles is not available")
		}
		pats := make([]string, len(args))
		for i, a := range args {
			s, ok := norm(a).(string)
			if !ok {
				return nil, errAt(n.pos, "hashFiles takes string patterns")
			}
			pats[i] = s
		}
		h, err := ev.hashFiles(pats)
		if err == errDeadline || err == errBudget || err == errSaturated {
			return nil, err
		}
		if err != nil {
			return nil, errAt(n.pos, "hashFiles failed")
		}
		return h, nil
	}
	return nil, errAt(n.pos, "unknown function %q", n.name)
}

// since is the clock hashFiles reads; a test replaces it, because a coarse
// clock (Windows) can read zero elapsed time after a one-nanosecond limit.
var since = time.Since

// hashFiles runs the caller's HashFiler under the evaluation's deadline: it
// is the one call the evaluator cannot interrupt, so it runs on its own
// goroutine and is abandoned (at most once per evaluation, which then ends)
// when the time is spent. The call and its result are charged.
func (ev *evaluator) hashFiles(pats []string) (string, error) {
	if err := ev.charge(1 + len(pats)); err != nil {
		return "", err
	}
	left := ev.lim.MaxTime - since(ev.start)
	if left <= 0 {
		return "", errDeadline
	}
	// Reserve the slot atomically BEFORE spawning: a check followed by an
	// increment lets any number of concurrent calls pass the check.
	key := tenantKey(ev.env.Tenant)
	ts, err := reserve(key)
	if err != nil {
		return "", err
	}
	state := 0 // 0 running, 1 abandoned (counted), 2 returned; under slots.mu
	type result struct {
		h   string
		err error
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := make(chan result, 1) // buffered: an abandoned call can still finish
	go func() {
		// the slot is released only when the call has returned
		defer release(key, ts, &state) // an abandoned call stops counting here
		defer func() {                 // a panic on this goroutine would end the process
			if recover() != nil {
				ch <- result{"", errors.New("hashFiles panicked")}
			}
		}()
		h, err := ev.env.Files.HashFiles(ctx, pats)
		ch <- result{h, err}
	}()
	t := time.NewTimer(left)
	defer t.Stop()
	select {
	case r := <-ch:
		if r.err != nil {
			return "", r.err
		}
		if err := ev.charge(len(r.h)); err != nil {
			return "", err
		}
		return r.h, nil
	case <-t.C:
		cancel()
		// The call is abandoned (still running after its cancellation): count
		// it, until it returns. Admission refuses the tenant's new calls past
		// maxAbandoned of these, and maxTenantInflight bounds them however many
		// race here.
		abandon(ts, &state)
		return "", errDeadline
	}
}

func (ev *evaluator) contains(search, item any) (any, error) {
	switch s := norm(search).(type) {
	case []any:
		ci := weight(norm(item))
		for _, e := range s {
			if err := ev.charge(weight(norm(e)) + ci); err != nil {
				return nil, err
			}
			if Equal(e, item) {
				return true, nil
			}
		}
		return false, nil
	case map[string]any:
		return false, nil
	}
	if !isScalar(search) || !isScalar(item) {
		return false, nil
	}
	a, b := ToString(search), ToString(item)
	if err := ev.charge(len(a) + len(b) + 1); err != nil { // the two lower-cased copies
		return nil, err
	}
	return strings.Contains(asciiLower(a), asciiLower(b)), nil
}

// isScalar is true for null, booleans, numbers and strings: the values the
// string functions compare as text. Arrays and objects are never text.
func isScalar(v any) bool {
	switch norm(v).(type) {
	case nil, bool, float64, string:
		return true
	}
	return false
}

func (ev *evaluator) tooBig(n callNode, size int) error {
	if size > ev.lim.MaxResult {
		return errAt(n.pos, "%s result larger than %d bytes", n.name, ev.lim.MaxResult)
	}
	return nil
}

func (ev *evaluator) format(n callNode, args []any) (any, error) {
	f := ToString(args[0])
	rest := args[1:]
	if err := ev.charge(len(f)); err != nil { // the scan, before any copy of it
		return nil, err
	}
	var sb strings.Builder
	for i := 0; i < len(f); i++ {
		if err := ev.tooBig(n, sb.Len()); err != nil { // the literal text counts, before it is copied further
			return nil, err
		}
		switch c := f[i]; c {
		case '{':
			if i+1 < len(f) && f[i+1] == '{' {
				sb.WriteByte('{')
				i++
				continue
			}
			j := strings.IndexByte(f[i:], '}')
			if j < 0 {
				return nil, errAt(n.pos, "format: unclosed '{'")
			}
			// Only the digits 0-9 make an index; the text between the braces
			// can come from a secret, so no error ever repeats it.
			ph := f[i+1 : i+j]
			idx, err := strconv.Atoi(ph)
			if err != nil || ph == "" || strings.Trim(ph, "0123456789") != "" || len(ph) > 1 && ph[0] == '0' {
				return nil, errAt(n.pos, "format: invalid placeholder")
			}
			if idx >= len(rest) {
				return nil, errAt(n.pos, "format: a placeholder has no argument")
			}
			s := ToString(rest[idx])
			if err := ev.tooBig(n, sb.Len()+len(s)); err != nil { // before the copy
				return nil, err
			}
			sb.WriteString(s)
			i += j
		case '}':
			if i+1 < len(f) && f[i+1] == '}' {
				sb.WriteByte('}')
				i++
				continue
			}
			return nil, errAt(n.pos, "format: '}' without '{'")
		default:
			sb.WriteByte(c)
		}
	}
	if err := ev.tooBig(n, sb.Len()); err != nil { // the literal text counts too
		return nil, err
	}
	if err := ev.charge(sb.Len()); err != nil { // the result
		return nil, err
	}
	return sb.String(), nil
}

func (ev *evaluator) join(n callNode, args []any) (any, error) {
	sep := ","
	if len(args) == 2 {
		sep = ToString(args[1])
	}
	arr, ok := norm(args[0]).([]any)
	if !ok {
		return ToString(args[0]), nil
	}
	var sb strings.Builder
	for i, e := range arr {
		s := ToString(e)
		add := len(s)
		if i > 0 {
			add += len(sep)
		}
		if err := ev.tooBig(n, sb.Len()+add); err != nil { // before the copy
			return nil, err
		}
		if err := ev.charge(add + 1); err != nil { // the element and its separator
			return nil, err
		}
		if i > 0 {
			sb.WriteString(sep)
		}
		sb.WriteString(s)
	}
	return sb.String(), nil
}

func (ev *evaluator) toJSON(n callNode, v any) (any, error) {
	// The output is written as the value is walked and the walk stops at the
	// first byte over the bound, so the work is bounded by MaxResult whatever
	// the value (shared sub-values included) looks like.
	w := &jsonWriter{max: ev.lim.MaxResult, keys: ev.sorted}
	w.value(v, ev.lim.MaxJSONDepth*4, 0)
	if w.err != nil {
		return nil, w.err
	}
	if w.failed {
		return nil, errAt(n.pos, "toJSON: value too large or not encodable")
	}
	if err := ev.charge(w.buf.Len()); err != nil {
		return nil, err
	}
	return w.buf.String(), nil
}

func (ev *evaluator) fromJSON(n callNode, v any) (any, error) {
	s, ok := norm(v).(string)
	if !ok {
		return nil, errAt(n.pos, "fromJSON takes a string")
	}
	if err := ev.charge(len(s)); err != nil { // one unit per byte, before it is read
		return nil, err
	}
	out, err := DecodeJSON([]byte(s), ev.lim) // reads at most the decoder's own bound
	if err != nil {
		return nil, errAt(n.pos, "fromJSON: %s", err.Error())
	}
	if _, _, err := ev.deep(out, ev.lim.MaxJSONDepth*4); err != nil { // one unit per decoded node
		return nil, err
	}
	return out, nil
}

// DecodeJSON decodes untrusted JSON under the size, depth and node bounds of
// lim. Its errors never contain the input.
func DecodeJSON(b []byte, lim Limits) (any, error) {
	lim = lim.withDefaults()
	if len(b) > lim.MaxJSONBytes {
		return nil, &jsonErr{"input larger than " + strconv.Itoa(lim.MaxJSONBytes) + " bytes"}
	}
	// Pre-scan: depth and node count, before anything is allocated.
	dec := json.NewDecoder(bytes.NewReader(b))
	depth, nodes := 0, 0
	for {
		t, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, &jsonErr{"invalid JSON"}
		}
		nodes++
		if nodes > lim.MaxJSONNodes {
			return nil, &jsonErr{"more than " + strconv.Itoa(lim.MaxJSONNodes) + " values"}
		}
		if d, ok := t.(json.Delim); ok {
			if d == '[' || d == '{' {
				depth++
				if depth > lim.MaxJSONDepth {
					return nil, &jsonErr{"nested deeper than " + strconv.Itoa(lim.MaxJSONDepth)}
				}
			} else {
				depth--
			}
		}
	}
	var out any
	d := json.NewDecoder(bytes.NewReader(b))
	if err := d.Decode(&out); err != nil {
		return nil, &jsonErr{"invalid JSON"}
	}
	if d.More() {
		return nil, &jsonErr{"invalid JSON"}
	}
	return out, nil
}

type jsonErr struct{ m string }

func (e *jsonErr) Error() string { return e.m }
