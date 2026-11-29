package plan

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

var r13Sink int

// r13Ref is the absolute anchor of the timing oracles: ns per byte of a plain
// byte-compare loop (a byte of the name against a byte of a pattern, a counter
// for the differences) over 64 KiB, best of 9, measured in the same run. It
// does not go through the matcher, so a slowdown that reaches every path of the
// matcher alike (which a ratio of one matcher path to another cannot see) moves
// the matcher's ns per unit and not this.
func r13Ref() float64 {
	s := strings.Repeat("a", 1<<16)
	p := "abcdefghijklmnopqrstuvwxyz012345abcdefghijklmnopqrstuvwxyz012345"
	best := 1e18
	for round := 0; round < 9; round++ {
		// at least 20 ms a round: a Windows clock ticks in milliseconds
		start := time.Now()
		n, reps := 0, 0
		for time.Since(start) < 20*time.Millisecond {
			for rep := 0; rep < 4; rep++ {
				for i := 0; i < len(s); i++ {
					if s[i] != p[i&63] {
						n++
					}
				}
			}
			reps += 4
		}
		r13Sink += n
		if d := float64(time.Since(start)) / float64(reps*len(s)); d < best {
			best = d
		}
	}
	return best
}

// r13AnchorK bounds a unit against the reference loop: the star loop is 10 ref
// bytes per unit and the worst shape measured (a range class in a star loop) is
// 15, so 30 leaves room for a loaded runner and still refuses a matcher that
// is 4x slower in every path (about 44 here).
const r13AnchorK = 30

// Every shape's ns per unit against the ABSOLUTE reference loop of this run,
// and against the literal star loop within 3x (the measured worst is 1.5x). The
// ratio alone cannot see a slowdown of every path; the anchor can.
func TestRound13UnitCostIsAnchored(t *testing.T) {
	skipTiming(t)
	b4k := strings.Repeat("b", MaxSubject)
	a4k := strings.Repeat("a", MaxSubject)
	baseline, _ := r12NsPerUnit(t, "*"+strings.Repeat("a", 200)+"b*", a4k)
	ref := r13Ref()
	t.Logf("reference %.3f ns/byte; literal star loop %.2f ns/unit = %.1f ref bytes", ref, baseline, baseline/ref)
	if baseline > r13AnchorK*ref {
		t.Errorf("literal star loop: %.2f ns per unit is %.1f reference bytes (bound %d): the matcher is slower than what it charges",
			baseline, baseline/ref, r13AnchorK)
	}
	for _, c := range []struct{ what, pat, name string }{
		{"** + 1021-range class", r12ClassPat("**", 0), b4k},
		{"* + 1021-range class", r12ClassPat("*", 0), b4k},
		{"** + 16 ranges", "**[" + strings.Repeat("c-d", 5) + "x]", b4k},
		{"negated 1019-range class", "**[!" + strings.Repeat("a", 1018) + "]", a4k},
		{"negated class star", "**[!b]", b4k},
	} {
		ns, units := r12NsPerUnit(t, c.pat, c.name)
		t.Logf("%-26s %9d units %6.2f ns/unit = %.1f ref bytes = %.2fx star loop", c.what, units, ns, ns/ref, ns/baseline)
		if ns > r13AnchorK*ref {
			t.Errorf("%s: %.2f ns per unit is %.1f reference bytes (bound %d)", c.what, ns, ns/ref, r13AnchorK)
		}
	}
}

// r13Calls runs n calls of one pattern against one name through the budget
// path a filter takes, on a meter that cannot run out, and returns the ns per
// charged unit, best of 7.
// r13N calls last tens of ms: a Windows clock ticks in milliseconds.
const r13N = 2000000

func r13Calls(t *testing.T, p *Plan, pat, name string, n int) (nsUnit, nsCall float64, units int64) {
	t.Helper()
	best := time.Duration(1 << 62)
	for round := 0; round < 7; round++ {
		m := &EventMeter{m: &meter{limit: EventCeiling, ctx: context.Background()}, cancel: func() {}}
		bb, done := p.b.withMeter(m.m)
		start := time.Now()
		for i := 0; i < n; i++ {
			if _, err := bb.glob(pat, name); err != nil {
				t.Fatal(err)
			}
		}
		d := time.Since(start)
		done()
		if d < best {
			best = d
		}
		units = m.Spent()
	}
	return float64(best) / float64(units), float64(best) / float64(n), units
}

// The fixed cost of a call (the lookup of the compiled pattern, the charge to
// the meter) is charged: a pattern of ONE atom refused at its first byte used
// to cost 1 unit and 13 ns, so 1000 of them against 3000 names ran at 6.5x the
// cost of a unit.
func TestRound13CallCostIsCharged(t *testing.T) {
	skipTiming(t)
	p := New(parse(t, r12Workflow([]string{"a"})), Options{})
	ref := r13Ref()
	name := strings.Repeat("z", 90)
	for _, c := range []struct{ what, pat string }{
		{"one class atom", "[ab]"},
		{"one literal", "a"},
		{"class with a repetition", "[ab]?"},
		{"short mask", "src/[a-c]*.go"},
	} {
		ns, call, units := r13Calls(t, p, c.pat, name, r13N)
		t.Logf("%-24s %6.1f ns/call, %d units/call, %.2f ns/unit = %.1f ref bytes", c.what, call, units/r13N, ns, ns/ref)
		if ns > r13AnchorK*ref {
			t.Errorf("%s: %.2f ns per unit is %.1f reference bytes (bound %d): the call costs more than it is charged",
				c.what, ns, ns/ref, r13AnchorK)
		}
		// the measured cost of a call is 12 ns, 4 to 5 units of the star loop
		if units/r13N < 5 {
			t.Errorf("%s: %d units per call, want at least 5", c.what, units/r13N)
		}
	}
}

// The event the review found: 1000 one-atom class patterns against 3000 names,
// read through MatchesIn as a push is. Its time per unit is held to the anchor.
func TestRound13ManyOneAtomPatternsEvent(t *testing.T) {
	skipTiming(t)
	var pats []string
	for i := 0; i < 1000; i++ {
		pats = append(pats, fmt.Sprintf("[%c-%c]", 'b'+byte(i%20), 'c'+byte(i%20)))
	}
	files := make([]string, MaxFiles)
	for i := range files {
		files[i] = fmt.Sprintf("docs/x/%04d.md", i)
	}
	ev := Event{Name: "push", Ref: "refs/heads/main", Files: files}
	p := New(parse(t, r12Workflow(pats)), Options{})
	ref := r13Ref()
	best := 1e9
	for round := 0; round < 3; round++ {
		m := NewEventMeter(ev, p)
		start := time.Now()
		_, err := p.MatchesIn(m, ev)
		d := time.Since(start)
		m.Close()
		if err != nil && !strings.Contains(err.Error(), "budget") {
			t.Fatal(err)
		}
		if ns := float64(d) / float64(m.Spent()); ns < best {
			best = ns
		}
	}
	t.Logf("1000 class patterns x %d names: %.2f ns/unit = %.1f reference bytes", MaxFiles, best, best/ref)
	if best > r13AnchorK*ref {
		t.Errorf("%.2f ns per unit is %.1f reference bytes (bound %d)", best, best/ref, r13AnchorK)
	}
}

// The time to spend a whole meter, on shapes that cost the most per unit: the
// figure documented for EventCeiling.
func TestRound13CeilingTime(t *testing.T) {
	skipTiming(t)
	p := New(parse(t, r12Workflow([]string{"a"})), Options{})
	a4k := strings.Repeat("a", MaxSubject)
	ref := r13Ref()
	for _, c := range []struct{ what, pat, name string }{
		{"literal star loop", "*" + strings.Repeat("a", 200) + "b*", a4k},
		{"one class atom, 90-byte name", "[ab]", strings.Repeat("z", 90)},
		{"** + 1021-range class", r12ClassPat("**", 0), strings.Repeat("b", MaxSubject)},
	} {
		// a sixteenth of the ceiling, best of 3: the time of the whole is 16x it
		best := 1e9
		var spent int64
		for round := 0; round < 3; round++ {
			m := &EventMeter{m: &meter{limit: EventCeiling / 16, ctx: context.Background()}, cancel: func() {}}
			bb, done := p.b.withMeter(m.m)
			start := time.Now()
			func() {
				defer func() { _ = recover() }() // stop{errPlanBudget} when the meter is spent
				// ends by itself, by the clock, if the meter stops counting or refusing
				for i := 0; m.Spent() <= EventCeiling/16 && (i&63 != 63 || time.Since(start) < 10*time.Second); i++ {
					bb.glob(c.pat, c.name)
				}
			}()
			d := time.Since(start)
			done()
			spent = m.Spent()
			if ns := float64(d) / float64(spent); ns < best {
				best = ns
			}
		}
		t.Logf("%-30s %.2f ns/unit = %.1f ref bytes: the ceiling (%d units) in %.2f s", c.what, best, best/ref, int64(EventCeiling), best*float64(EventCeiling)/1e9)
		if best > r13AnchorK*ref {
			t.Errorf("%s: %.2f ns per unit is %.1f reference bytes (bound %d)", c.what, best, best/ref, r13AnchorK)
		}
	}
}

// A class holds bytes: a non-ASCII byte in one is an error, not a class that
// silently matches nothing.
func TestRound13NonASCIIClassIsRefused(t *testing.T) {
	p := New(parse(t, r12Workflow([]string{"a"})), Options{})
	m := NewEventMeter(Event{Name: "push"}, p)
	defer m.Close()
	for _, pat := range []string{"[é]", "[!é]", "[a-é]", "x[\x80]", "[\xffa]+"} {
		if _, err := compileGlob(pat); err == nil {
			t.Errorf("compileGlob(%q): no error", pat)
		}
		if ok, err := p.GlobIn(m, pat, "é"); err == nil || ok {
			t.Errorf("GlobIn(%q, é) = %v, %v: a silent no-match", pat, ok, err)
		}
	}
	// the last ASCII byte is still a class
	for _, pat := range []string{"[\x7f]", "[a-\x7f]"} {
		if _, err := compileGlob(pat); err != nil {
			t.Errorf("compileGlob(%q): %v", pat, err)
		}
	}
	// a UTF-8 literal outside a class is still matched byte for byte
	if ok, err := p.GlobIn(m, "é*", "éa"); err != nil || !ok {
		t.Errorf("a UTF-8 literal: %v, %v", ok, err)
	}
}

// A call without the meter of its event is an error, never a panic or a match.
func TestRound13NoMeterIsAnError(t *testing.T) {
	p := New(parse(t, r12Workflow([]string{"a"})), Options{})
	ev := Event{Name: "push", Ref: "refs/heads/main", Files: []string{"a"}}
	for _, m := range []*EventMeter{nil, {}} {
		if ok, err := p.MatchesIn(m, ev); err == nil || ok {
			t.Errorf("MatchesIn(%v): %v, %v", m, ok, err)
		}
		if ok, err := p.GlobIn(m, "a", "a"); err == nil || ok {
			t.Errorf("GlobIn(%v): %v, %v", m, ok, err)
		}
		if ok, err := p.FilterIn(m, []string{"a"}, "a"); err == nil || ok {
			t.Errorf("FilterIn(%v): %v, %v", m, ok, err)
		}
	}
}
