// Package plan decides which workflows an event triggers and turns a parsed
// workflow into an ordered plan of job instances: filter matching, matrix
// expansion, dependency ordering and the job-level conditions. It runs nothing
// and holds no secret: secrets are never evaluated here, and any value the
// caller declares sensitive is masked in everything the plan carries.
package plan

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

// Bounds on glob matching. A pattern or a subject over them is an error, not
// a slow match.
const (
	MaxPattern = 1024
	MaxSubject = 4096
)

type atom struct {
	kind byte      // 'l' literal, 'c' class, '*' any run without '/', 'S' any run (**)
	lit  byte      // 'l'
	set  []byte    // 'c': pairs lo,hi, as written
	neg  bool      // 'c'
	rep  byte      // 0 exactly one, '?' zero or one, '+' one or more
	bits [4]uint64 // 'c': the bytes the class accepts, negation applied
}

// weight is what one cell of the match table costs for this atom: one byte
// test. A class is compiled to a 256-bit set when the pattern is parsed, so
// testing a byte is a single lookup however many ranges it was written with.
func (a atom) weight() int { return 1 }

// classBits builds the 256-bit set of the ranges (lo,hi pairs). Each range is
// four word operations, so the build costs the source bytes of the class.
func classBits(set []byte, neg bool) (b [4]uint64) {
	for i := 0; i+1 < len(set); i += 2 {
		lo, hi := int(set[i]), int(set[i+1])
		for w := 0; w < 4; w++ {
			l, h := max(lo, w*64), min(hi, w*64+63)
			if l > h {
				continue
			}
			// bits l-64w .. h-64w
			n := uint(h - l + 1)
			var mask uint64 = ^uint64(0)
			if n < 64 {
				mask = (uint64(1) << n) - 1
			}
			b[w] |= mask << uint(l-w*64)
		}
	}
	if neg {
		for w := range b {
			b[w] = ^b[w]
		}
	}
	return b
}

func (a atom) matches(c byte) bool {
	switch a.kind {
	case 'l':
		return c == a.lit
	case 'c':
		return a.bits[c>>6]>>(c&63)&1 != 0
	}
	return false
}

func compileGlob(p string) ([]atom, error) {
	if len(p) > MaxPattern {
		return nil, fmt.Errorf("glob pattern longer than %d bytes", MaxPattern)
	}
	var out []atom
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c == '*':
			if i+1 < len(p) && p[i+1] == '*' {
				i++
				out = append(out, atom{kind: 'S'})
			} else {
				out = append(out, atom{kind: '*'})
			}
		case (c == '?' || c == '+') && len(out) > 0 && (out[len(out)-1].kind == 'l' || out[len(out)-1].kind == 'c') && out[len(out)-1].rep == 0:
			out[len(out)-1].rep = c
		case c == '[':
			end := strings.IndexByte(p[i+1:], ']')
			if end < 0 {
				return nil, fmt.Errorf("glob pattern has an unclosed '['")
			}
			body := p[i+1 : i+1+end]
			a := atom{kind: 'c'}
			if strings.HasPrefix(body, "!") {
				a.neg = true
				body = body[1:]
			}
			if body == "" {
				return nil, fmt.Errorf("glob pattern has an empty class")
			}
			// a class holds BYTES, and a name is matched byte by byte: "[é]" would
			// hold the two bytes of é and match neither the letter nor anything
			// else the author means. A silent no-match is a skipped workflow, so a
			// byte above 0x7f is an error here.
			for k := 0; k < len(body); k++ {
				if body[k] >= 0x80 {
					return nil, fmt.Errorf("glob pattern has a non-ASCII byte in a class (classes are ASCII)")
				}
			}
			for k := 0; k < len(body); k++ {
				lo, hi := body[k], body[k]
				if k+2 < len(body) && body[k+1] == '-' {
					hi = body[k+2]
					k += 2
				}
				if lo > hi {
					return nil, fmt.Errorf("glob pattern has a reversed range")
				}
				a.set = append(a.set, lo, hi)
			}
			a.bits = classBits(a.set, a.neg)
			out = append(out, a)
			i += 1 + end
		case c == '\\' && i+1 < len(p):
			i++
			out = append(out, atom{kind: 'l', lit: p[i]})
		default:
			out = append(out, atom{kind: 'l', lit: c})
		}
	}
	return out, nil
}

// cpat is a compiled pattern. Matching it costs what it examines:
//
//  1. a length check, then the literal PREFIX and SUFFIX (the bytes before the
//     first and after the last atom that is not a plain literal) are compared:
//     almost every name that does not match is refused here, after a few bytes;
//  2. what is left (the middle) is matched against the middle of the name by
//     Cox's star-backtracking loop, one restart point per star, which is
//     O(len(name) x len(middle)) in the worst case and linear on ordinary
//     patterns, or, when the middle holds a '?' or '+' repetition (which a
//     single restart cannot serve), by the row-by-row table.
type cpat struct {
	atoms  []atom
	prefix string
	suffix string
	mid    []atom
	cox    bool  // mid has no repetition: the star loop is exact
	midMin int   // bytes the middle needs at least
	one    bool  // mid has a '*' (which does not take a '/')
	fixed  bool  // mid has neither a star nor a repetition: it needs exactly len(mid) bytes
	weight int64 // table cost of one cell row of the middle (fallback only)
}

func newCpat(atoms []atom) *cpat {
	c := &cpat{atoms: atoms}
	i := 0
	var sb strings.Builder
	for i < len(atoms) && atoms[i].kind == 'l' && atoms[i].rep == 0 {
		sb.WriteByte(atoms[i].lit)
		i++
	}
	c.prefix = sb.String()
	j := len(atoms)
	for j > i && atoms[j-1].kind == 'l' && atoms[j-1].rep == 0 {
		j--
	}
	var tail strings.Builder
	for k := j; k < len(atoms); k++ {
		tail.WriteByte(atoms[k].lit)
	}
	c.suffix = tail.String()
	c.mid = atoms[i:j]
	c.cox, c.fixed = true, true
	var one, any bool // a '*' (no '/'), a '**'
	for _, a := range c.mid {
		switch {
		case a.kind == '*' || a.kind == 'S':
			c.fixed = false
			one, any = one || a.kind == '*', any || a.kind == 'S'
		case a.rep == '?':
			c.cox, c.fixed = false, false
		case a.rep == '+':
			c.cox, c.fixed = false, false
			c.midMin++
		default:
			c.midMin++
		}
		c.weight += int64(a.weight())
	}
	// With both kinds of star, a restart at a '*' (which may not take a '/') can
	// no longer give back to the '**' before it what the leftmost match of the
	// text between them took ("**/*.go" against "a/b/c.go"): the table decides.
	if one && any {
		c.cox = false
	}
	c.one = one
	return c
}

// callUnits is the fixed cost of one call, in units: the lookup of the compiled
// pattern (a mutex and a map), the charge to the event's meter (two atomic
// adds) and the tick. Measured at 12 to 13 ns per call whatever the pattern
// (TestRound13CallCostIsCharged) against 2.7 ns for a unit of the star loop
// on the same machine: 5 units, charged as 6.
const callUnits = 6

// floor is the least a match is charged: the fixed cost of the call, and a
// quarter of an atom, so a name that is refused at its first byte still pays
// for the call and for the pattern it was set against.
func (c *cpat) floor() int64 { return callUnits + int64(len(c.atoms)/4) }

// match reports whether s matches, and the units it cost: the bytes it
// examined, never less than floor. It stops, with over set, as soon as it has
// examined more than limit.
func (c *cpat) match(s string, limit int64) (ok bool, units int64, over bool) {
	n := len(s)
	fl := c.floor()
	ex := int64(1)
	done := func(ok bool) (bool, int64, bool) { return ok, max(ex, fl), false }
	need := len(c.prefix) + len(c.suffix) + c.midMin
	if n < need || (c.fixed && n != need) {
		return done(false)
	}
	for i := 0; i < len(c.prefix); i++ {
		ex++
		if s[i] != c.prefix[i] {
			return done(false)
		}
	}
	for i := 0; i < len(c.suffix); i++ {
		ex++
		if s[n-1-i] != c.suffix[len(c.suffix)-1-i] {
			return done(false)
		}
	}
	mid := s[len(c.prefix) : n-len(c.suffix)]
	// A '*' may not take a '/': the leftmost match of the text after it then no
	// longer leaves the most to be matched ("*b[!a]*" against "bb/", where the
	// class takes the '/'), so a name with a '/' goes to the table.
	if c.cox && (!c.one || strings.IndexByte(mid, '/') < 0) {
		ok, steps, over := coxMatch(c.mid, mid, max(limit-ex, 0))
		ex += steps
		return ok, max(ex, fl), over
	}
	cells := int64(len(mid)) + 1
	cost := c.weight * cells // at most 1024 x 513 x 4097
	if cost > limit-ex {
		return false, ex, true
	}
	return tableMatch(c.mid, mid), max(ex+cost, fl), false
}

// coxMatch is the star-backtracking loop of Russ Cox, "Glob Matching Can Be
// Simple And Fast Too": one restart point, the latest star, because a later
// match of what follows a star can only leave more of the name for what comes
// after it. A star that is '*' may not take a '/', so the restart that would
// give it one fails the match, which is exact for the same reason: the
// leftmost match of the text between two stars leaves the most. It is used
// only for a middle with ONE kind of star and no '?' or '+': with both kinds a
// '*' that cannot cross a '/' cannot give back to an earlier '**', and the
// table answers. TestRound11MatcherEqualsTable holds it equal to the table.
// steps counts the iterations; the loop stops, with over, past limit.
func coxMatch(atoms []atom, s string, limit int64) (ok bool, steps int64, over bool) {
	px, nx := 0, 0
	restart := -1 // pattern index after the latest star
	rn := 0       // the name index that star has reached
	var rk byte
	for px < len(atoms) || nx < len(s) {
		steps++
		if steps > limit {
			return false, steps, true
		}
		if px < len(atoms) {
			a := atoms[px]
			switch a.kind {
			case '*', 'S':
				restart, rn, rk = px+1, nx, a.kind
				px++
				continue
			default:
				if nx < len(s) && a.matches(s[nx]) {
					px++
					nx++
					continue
				}
			}
		}
		if restart >= 0 && rn < len(s) && (rk == 'S' || s[rn] != '/') {
			rn++
			px, nx = restart, rn
			continue
		}
		return false, steps, false
	}
	return true, steps, false
}

// tableMatch fills the match table row by row: the reference of the star loop,
// and the matcher of a middle that holds a repetition.
func tableMatch(atoms []atom, s string) bool {
	m := len(s)
	cur := make([]bool, m+1)
	next := make([]bool, m+1)
	cur[0] = true
	for _, a := range atoms {
		for j := range next {
			next[j] = false
		}
		switch a.kind {
		case '*', 'S':
			for j := 0; j <= m; j++ {
				if cur[j] {
					next[j] = true
				}
				if next[j] && j < m && (a.kind == 'S' || s[j] != '/') {
					next[j+1] = true
				}
			}
		default:
			for j := 0; j <= m; j++ {
				if a.rep == '?' && cur[j] {
					next[j] = true
				}
				if j < m && a.matches(s[j]) {
					if cur[j] {
						next[j+1] = true
					}
					if a.rep == '+' && next[j] {
						next[j+1] = true
					}
				}
			}
		}
		cur, next = next, cur
	}
	return cur[m]
}

// Glob reports whether s matches the pattern, with the GitHub filter syntax:
// * any run of characters except '/', ** any run, ? zero or one of the
// preceding character, + one or more of it, [a-z] a class, \ an escape. The
// work is charged to the meter of the event (NewEventMeter): there is no
// spelling of a match that carries a meter of its own.
func (p *Plan) GlobIn(m *EventMeter, pattern, s string) (ok bool, err error) {
	defer func() {
		if err != nil {
			ok = false
		}
	}()
	defer guard(&err)
	if m == nil || m.m == nil {
		return false, errNoMeter
	}
	b, cancel := p.b.view()
	defer cancel()
	bb, done := b.withMeter(m.m)
	defer done()
	return bb.glob(pattern, s)
}

// Filter applies an ordered pattern list to s: a pattern starting with '!'
// removes a previous match, a plain one adds it; the last pattern that
// matches decides. A list of only negations is an error (nothing could ever
// match), as on GitHub.
func (p *Plan) FilterIn(m *EventMeter, patterns []string, s string) (ok bool, err error) {
	defer func() {
		if err != nil {
			ok = false
		}
	}()
	defer guard(&err)
	if m == nil || m.m == nil {
		return false, errNoMeter
	}
	b, cancel := p.b.view()
	defer cancel()
	bb, done := b.withMeter(m.m)
	defer done()
	return bb.filter(patterns, s)
}

// errNoMeter is what a call without the meter of its event answers: an error,
// never a match and never a panic.
var errNoMeter = errors.New("plan: no event meter (use NewEventMeter)")

// The meter of an EVENT. It is created once for the event (NewEventMeter) and
// shared by every workflow and every filter that event is matched against, so
// what a push costs does not grow with the number of workflows it is read by.
//
// It holds Base + PerByte units for each byte of the event and of the
// workflows, up to the Ceiling; a unit is one byte examined by a matcher, at
// most a few nanoseconds. Spending more is an error (errPlanBudget): the
// caller runs the workflow or fails, never skips it.
const (
	EventBase    = 1 << 20
	EventPerByte = 256
	// 2^28 units at 2.9 ns (the star loop, the slowest shape measured: a call is
	// 12 ns for 6 units) is about 0.8 s of one core on the reference machine,
	// whatever the input; 1.5 to 3.4 s measured at a load of 60, a hosted runner
	// is 2 to 4 times slower (TestRound13CeilingTime).
	EventCeiling = 1 << 28
)

// meter counts the units of one event and carries its deadline.
type meter struct {
	used  atomic.Int64
	limit int64
	ctx   context.Context
}

// newMeter is the meter of a stand-alone call: Base + PerByte x bytes, at most the ceiling.
func newMeter(ctx context.Context, bytes int64) (*meter, func()) {
	ctx, cancel := context.WithCancel(ctx)
	return &meter{limit: meterLimit(bytes), ctx: ctx}, cancel
}

func meterLimit(bytes int64) int64 {
	if bytes < 0 || bytes > (EventCeiling-EventBase)/EventPerByte {
		return EventCeiling
	}
	return EventBase + EventPerByte*bytes
}

func (m *meter) spend(n int64) error {
	if n < 0 || n > m.limit-m.used.Load() {
		return errPlanBudget
	}
	if m.used.Add(n) > m.limit {
		return errPlanBudget
	}
	// the deadline is read by the call (gcharge: tick or alive), through a
	// context that joins the plan's own with this meter's
	return nil
}

func (m *meter) left() int64 { return m.limit - m.used.Load() }

// EventMeter is the work meter and the deadline of one event.
type EventMeter struct {
	m      *meter
	cancel context.CancelFunc
}

// NewEventMeter sizes the meter of ev for the plans it will be matched
// against: EventBase + EventPerByte x (bytes of the event + bytes of the
// workflows), at most EventCeiling units. Its deadline is the shortest
// Limits.Timeout of the plans (default 30 s) from now, within the context of
// the first plan. Close it when the event is done.
func NewEventMeter(ev Event, plans ...*Plan) *EventMeter {
	bytes := int64(eventSize(ev))
	parent := context.Background()
	timeout := 30 * time.Second
	for i, p := range plans {
		if p.w != nil {
			bytes += int64(p.w.Size)
		}
		if t := p.b.lim.Timeout; i == 0 || t < timeout {
			timeout = t
		}
		if i == 0 {
			parent = p.b.ctx
		}
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	return &EventMeter{m: &meter{limit: meterLimit(bytes), ctx: ctx}, cancel: cancel}
}

// Close releases the deadline.
func (e *EventMeter) Close() { e.cancel() }

// Spent is the units the event has cost so far.
func (e *EventMeter) Spent() int64 { return e.m.used.Load() }

// Limit is the units the event may cost.
func (e *EventMeter) Limit() int64 { return e.m.limit }

// ---- the budget side

// withMeter is the budget of a filter call: the plan's caches and counters,
// and the event's meter for the work of the filter.
//
// Its deadline is the EARLIER of the plan's own (its context and Timeout, which
// the call's view already holds) and the event's: the plan's context is kept,
// not replaced by the one of the first plan the meter was made for. done must
// be called when the call returns.
func (b *budget) withMeter(m *meter) (*budget, func()) {
	ctx, cancel := context.WithCancelCause(b.ctx)
	// the cause carries the event's own reason (its deadline), not a bare cancel
	release := context.AfterFunc(m.ctx, func() { cancel(context.Cause(m.ctx)) })
	v := *b
	v.fm = m
	v.ctx = ctx
	return &v, func() { release(); cancel(nil) }
}

// cpatOf is the compiled form of pattern, compiled once per plan; the compile
// is charged by its length, once.
func (b *budget) cpatOf(pattern string) (*cpat, error) {
	b.cmu.Lock()
	c, ok := b.globs[pattern]
	b.cmu.Unlock()
	if ok {
		return c, nil
	}
	atoms, err := compileGlob(pattern)
	if err != nil {
		return nil, err
	}
	c = newCpat(atoms)
	b.gcharge(int64(len(pattern)) + 1)
	b.cmu.Lock()
	b.globs[pattern] = c
	b.cmu.Unlock()
	return c, nil
}

// gcharge charges the filter meter of the call (the plan's own when there is
// none) and stops the plan when it refuses.
func (b *budget) gcharge(n int64) {
	if b.fm == nil {
		if n > int64(b.lim.MaxWork) {
			panic(stop{errPlanBudget})
		}
		b.charge(int(n))
		return
	}
	if err := b.fm.spend(n); err != nil {
		panic(stop{err})
	}
	b.total.Add(n)
	if n >= bigCharge {
		b.alive()
	} else {
		b.tick()
	}
}

func (b *budget) gleft() int64 {
	if b.fm != nil {
		return b.fm.left()
	}
	b.c.mu.Lock()
	defer b.c.mu.Unlock()
	return int64(b.lim.MaxWork - b.c.used)
}

// glob matches under the budget: what it examines is what it is charged.
func (b *budget) glob(pattern, s string) (bool, error) {
	if len(s) > MaxSubject {
		return false, fmt.Errorf("glob subject longer than %d bytes", MaxSubject)
	}
	c, err := b.cpatOf(pattern)
	if err != nil {
		return false, err
	}
	ok, units, over := c.match(s, b.gleft())
	if over {
		panic(stop{errPlanBudget})
	}
	b.gcharge(units)
	return ok, nil
}

// globMatch is the reference matcher: the whole table, no shortcut.
func (b *budget) globMatch(atoms []atom, s string) bool {
	for range atoms {
		b.alive()
	}
	return tableMatch(atoms, s)
}

func (m *budget) filter(patterns []string, s string) (bool, error) {
	positive := false
	for _, p := range patterns {
		if !strings.HasPrefix(p, "!") {
			positive = true
		}
	}
	if !positive && len(patterns) > 0 {
		return false, fmt.Errorf("a filter of only negated patterns can never match")
	}
	matched := false
	for _, p := range patterns {
		neg := strings.HasPrefix(p, "!")
		if neg {
			p = p[1:]
		}
		ok, err := m.glob(p, s)
		if err != nil {
			return false, err
		}
		if ok {
			matched = !neg
		}
	}
	return matched, nil
}
