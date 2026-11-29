package plan

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"
)

// r12ClassPat is a 1024-byte pattern: a star, then one class of 1021 ranges no
// byte of the name is in. i makes it distinct.
func r12ClassPat(star string, i int) string {
	body := strings.Repeat("a", MaxPattern-len(star)-2-2) + fmt.Sprintf("%c%c", 'c'+i%20, 'c'+(i/20)%20)
	return star + "[" + body + "]"
}

func r12Workflow(pats []string) string {
	var sb strings.Builder
	sb.WriteString("on:\n  push:\n    paths:\n")
	for _, p := range pats {
		sb.WriteString("      - '" + p + "'\n")
	}
	sb.WriteString("jobs:\n  a: {runs-on: x, steps: [{run: a}]}\n")
	return sb.String()
}

// The set a class compiles to is the set its ranges spell, for every byte,
// whatever the ranges and the negation: checked against a plain scan of the
// ranges, which is what the compiled set replaced.
func TestRound12ClassSetEqualsRanges(t *testing.T) {
	rng := rand.New(rand.NewSource(12))
	for i := 0; i < 20000; i++ {
		n := 1 + rng.Intn(6)
		set := make([]byte, 0, 2*n)
		for k := 0; k < n; k++ {
			lo := byte(rng.Intn(256))
			hi := lo + byte(rng.Intn(256-int(lo)))
			if rng.Intn(4) == 0 { // the word edges 63/64, 127/128, 191/192
				lo = byte(60 + 64*rng.Intn(3) + rng.Intn(8))
				hi = lo + byte(rng.Intn(8))
			}
			set = append(set, lo, hi)
		}
		neg := rng.Intn(2) == 0
		a := atom{kind: 'c', set: set, neg: neg, bits: classBits(set, neg)}
		for c := 0; c < 256; c++ {
			in := false
			for k := 0; k < len(set); k += 2 {
				if byte(c) >= set[k] && byte(c) <= set[k+1] {
					in = true
				}
			}
			if a.matches(byte(c)) != (in != neg) {
				t.Fatalf("set %v neg=%v byte %d: compiled %v, ranges %v", set, neg, c, a.matches(byte(c)), in != neg)
			}
		}
	}
}

// nsPerUnit is the best of several timings of one match, per charged unit.
func r12NsPerUnit(t *testing.T, pat, name string) (float64, int64) {
	atoms, err := compileGlob(pat)
	if err != nil {
		t.Fatal(err)
	}
	cp := newCpat(atoms)
	_, units, over := cp.match(name, 1<<40)
	if over {
		t.Fatalf("%.20q: over", pat)
	}
	best := time.Duration(1 << 62)
	for round := 0; round < 7; round++ {
		// each round runs for at least 20 ms: the clock of a Windows runner
		// ticks in milliseconds and a shorter round reads as 0
		reps := 0
		start := time.Now()
		for time.Since(start) < 20*time.Millisecond {
			for i := 0; i < 8; i++ {
				cp.match(name, 1<<40)
			}
			reps += 8
		}
		if d := time.Since(start) / time.Duration(reps); d < best {
			best = d
		}
	}
	return float64(best) / float64(units), units
}

// The charge is a promise about time: what a unit costs must not depend on
// what the pattern holds. This is the oracle that does not count the matcher's
// own iterations (the round-11 oracle copied the loop and so counted what the
// loop counted): it measures the clock of the same run, as a RATIO to a benign
// pattern of the same loop, which load moves in both terms alike. Before the
// classes were compiled to a set, a class of 1021 ranges ran at hundreds of
// times the benign cost per unit.
func TestRound12UnitCostDoesNotDependOnThePattern(t *testing.T) {
	skipTiming(t)
	b4k := strings.Repeat("b", MaxSubject)
	a4k := strings.Repeat("a", MaxSubject)
	baseline, _ := r12NsPerUnit(t, "*"+strings.Repeat("a", 200)+"b*", a4k) // author's worst literal star loop
	for _, c := range []struct{ what, pat, name string }{
		{"** + 1021-range class", r12ClassPat("**", 0), b4k},
		{"* + 1021-range class", r12ClassPat("*", 0), b4k},
		{"340 spans, star loop", "*[" + strings.Repeat("c-d", 339) + "]", b4k},
		{"negated 1019-range class", "**[!" + strings.Repeat("a", 1018) + "]", a4k},
	} {
		ns, units := r12NsPerUnit(t, c.pat, c.name)
		t.Logf("%-28s %9d units %6.2f ns/unit (baseline %.2f)", c.what, units, ns, baseline)
		if ns > 3*baseline { // the measured worst is 1.5x; TestRound13UnitCostIsAnchored holds the absolute figure
			t.Errorf("%s: %.2f ns per unit against %.2f for a literal star loop: a unit is not what it costs", c.what, ns, baseline)
		}
	}
}

// One pattern x 3000 names, then eight: with the class a set, the event is
// decided (accepted or refused on the meter) in a small fraction of the
// deadline instead of running past it.
func TestRound12ClassStarLoopEvent(t *testing.T) {
	skipTiming(t)
	files := longNames(MaxFiles)
	ev := Event{Name: "push", Ref: "refs/heads/main", Files: files}
	for _, np := range []int{1, 8} {
		var pats []string
		for i := 0; i < np; i++ {
			pats = append(pats, r12ClassPat("**", i))
		}
		p := New(parse(t, r12Workflow(pats)), Options{})
		m := NewEventMeter(ev, p)
		start := time.Now()
		_, err := p.MatchesIn(m, ev)
		d := time.Since(start)
		m.Close()
		if err != nil && !strings.Contains(err.Error(), "budget") {
			t.Errorf("%d patterns: %v", np, err)
		}
		t.Logf("%d patterns: %d units in %v (%.1f ns/unit)", np, m.Spent(), d, float64(d)/float64(m.Spent()+1))
		if d > 3*time.Second {
			t.Errorf("%d patterns took %v", np, d)
		}
	}
}

// Every public match takes the meter of the event, and the work of every call
// through it is counted on it.
func TestRound12EveryMatchDrawsOnTheEventMeter(t *testing.T) {
	p := New(parse(t, r12Workflow([]string{"src/**"})), Options{})
	ev := Event{Name: "push", Ref: "refs/heads/main", Files: []string{"src/a.go", "docs/b.md"}}
	m := NewEventMeter(ev, p)
	defer m.Close()
	var last int64
	step := func(what string) {
		if m.Spent() <= last {
			t.Errorf("%s did not draw on the event meter (%d, was %d)", what, m.Spent(), last)
		}
		last = m.Spent()
	}
	if ok, err := p.MatchesIn(m, ev); err != nil || !ok {
		t.Fatal(ok, err)
	}
	step("MatchesIn")
	if ok, err := p.GlobIn(m, "docs/*.md", "docs/b.md"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	step("GlobIn")
	if ok, err := p.FilterIn(m, []string{"**", "!docs/**"}, "docs/b.md"); err != nil || ok {
		t.Fatal(ok, err)
	}
	step("FilterIn")
}

// A meter made for the first plan does not replace the context of another: a
// plan whose own context is done is refused whichever meter it is matched on.
func TestRound12PlansContextSurvivesTheMeter(t *testing.T) {
	ev := Event{Name: "push", Ref: "refs/heads/main", Files: []string{"src/a.go"}}
	w := parse(t, r12Workflow([]string{"src/**"}))
	first := New(w, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	second := New(w, Options{Context: ctx})
	m := NewEventMeter(ev, first, second)
	defer m.Close()
	if ok, err := second.MatchesIn(m, ev); err != nil || !ok {
		t.Fatalf("before cancel: %v %v", ok, err)
	}
	cancel()
	if ok, err := second.MatchesIn(m, ev); err == nil || ok {
		t.Fatalf("after its own context was cancelled: ok=%v err=%v", ok, err)
	}
	if ok, err := first.MatchesIn(m, ev); err != nil || !ok {
		t.Fatalf("the first plan is not affected: %v %v", ok, err)
	}
}

// Above MaxFiles the workflow runs, and the list is validated first: an
// over-long name or a pattern that does not compile is the same error at 3001
// files as at 3000.
func TestRound12OverMaxFilesValidatesFirst(t *testing.T) {
	files := make([]string, MaxFiles+1)
	for i := range files {
		files[i] = "docs/a.md"
	}
	p := New(parse(t, "on:\n  push:\n    paths: ['src/**']\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n"), Options{})
	ev := Event{Name: "push", Ref: "refs/heads/main", Files: files}
	if ok, err := p.Matches(ev); err != nil || !ok {
		t.Errorf("3001 files, none under src/: ok=%v err=%v, want the workflow to run", ok, err)
	}
	files[MaxFiles] = strings.Repeat("x", MaxSubject+1)
	for _, n := range []int{MaxFiles, MaxFiles + 1} {
		ev.Files = files[:n]
		if n == MaxFiles {
			ev.Files = append(append([]string{}, files[:n-1]...), files[MaxFiles])
		}
		if ok, err := p.Matches(ev); err == nil || ok {
			t.Errorf("%d files, one over MaxSubject: ok=%v err=%v, want an error", len(ev.Files), ok, err)
		}
	}
}
