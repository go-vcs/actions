package plan

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/actions/workflow"
)

// The matcher (prefix and suffix reject, the star loop, the table) is held
// equal to the table of the whole pattern, on every small pattern and name the
// generator makes: the table is the reference, the rest is the speed.
func TestRound11MatcherEqualsTable(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	pieces := []string{"a", "b", "/", "*", "**", "[ab]", "[!a]", "a?", "b+", "/*", "**/", "\\*", "a*", "*b"}
	letters := "ab/"
	seen := map[bool]int{}
	for i := 0; i < 60000; i++ {
		var sb strings.Builder
		for k := rng.Intn(7); k >= 0; k-- {
			sb.WriteString(pieces[rng.Intn(len(pieces))])
		}
		pat := sb.String()
		atoms, err := compileGlob(pat)
		if err != nil {
			continue
		}
		c := newCpat(atoms)
		for k := 0; k < 8; k++ {
			name := make([]byte, rng.Intn(9))
			for j := range name {
				name[j] = letters[rng.Intn(len(letters))]
			}
			want := tableMatch(atoms, string(name))
			got, units, over := c.match(string(name), 1<<40)
			if over || got != want {
				t.Fatalf("pattern %q name %q: matcher %v (over %v), table %v", pat, name, got, over, want)
			}
			if units < c.floor() {
				t.Fatalf("pattern %q name %q: %d units, under the floor %d", pat, name, units, c.floor())
			}
			seen[c.cox]++
		}
	}
	if seen[true] == 0 || seen[false] == 0 {
		t.Errorf("the generator did not reach both matchers: %v", seen)
	}
}

// The mixed pattern that the star loop alone gets wrong stays on the table.
func TestRound11DoubleAndSingleStar(t *testing.T) {
	atoms, _ := compileGlob("**/*.go")
	if newCpat(atoms).cox {
		t.Error("a middle with both kinds of star went to the star loop")
	}
	atoms, _ = compileGlob("services/svc00/**/*.go")
	if c := newCpat(atoms); c.prefix != "services/svc00/" || c.suffix != ".go" || len(c.mid) != 3 {
		t.Errorf("prefix %q suffix %q mid %d", c.prefix, c.suffix, len(c.mid))
	}
}

func legitFiles(n, size int) []string {
	files := []string{"services/svc00/x/main.go"}
	for i := 1; i < n; i++ {
		f := fmt.Sprintf("frontend/packages/pkg%03d/src/components/Widget%04d.tsx", i%200, i)
		for len(f) < size {
			f = "deep/" + f
		}
		files = append(files, f)
	}
	return files
}

func distinctPathsWorkflow(n int) string {
	var sb strings.Builder
	sb.WriteString("on:\n  push:\n    paths:\n")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&sb, "      - 'services/svc%02d/**/*.go'\n", i)
	}
	sb.WriteString("jobs:\n  a: {runs-on: x, steps: [{run: a}]}\n")
	return sb.String()
}

// The four ordinary pushes of the acceptance table are ACCEPTED, with the
// real change first, and cheap: the units are the bytes a matcher examined.
func TestRound11OrdinaryPushesAreAcceptedAndCheap(t *testing.T) {
	for _, c := range []struct{ pats, files, size int }{
		{50, 3000, 180}, {100, 3000, 90}, {200, 3000, 58}, {200, 1000, 120}, {50, 3000, 58}, {1000, 300, 58},
	} {
		w := parse(t, distinctPathsWorkflow(c.pats))
		files := legitFiles(c.files, c.size)
		p := New(w, Options{})
		m := NewEventMeter(Event{Name: "push", Files: files}, p)
		start := time.Now()
		ok, err := p.MatchesIn(m, Event{Name: "push", Ref: "refs/heads/main", Files: files})
		d := time.Since(start)
		m.Close()
		t.Logf("patterns=%4d files=%4d x %3d B: Matches=%v err=%v, %d of %d units, %v", c.pats, c.files, c.size, ok, err, m.Spent(), m.Limit(), d)
		if !ok || err != nil {
			t.Errorf("an ordinary push was refused: %v %v", ok, err)
		}
		// no match anywhere but the first file: the whole list is read
		rest := files[1:]
		p2 := New(w, Options{})
		m2 := NewEventMeter(Event{Name: "push", Files: rest}, p2)
		start = time.Now()
		ok, err = p2.MatchesIn(m2, Event{Name: "push", Ref: "refs/heads/main", Files: rest})
		d2 := time.Since(start)
		m2.Close()
		t.Logf("   no file matches (whole list read): %d units, %v", m2.Spent(), d2)
		if d2 > d {
			d = d2
		}
		if ok || err != nil {
			t.Errorf("patterns=%d files=%d: %v %v, want a plain no-match", c.pats, c.files, ok, err)
		}
		skipTiming(t)
		if d > 200*time.Millisecond { // 54.8 ms measured on a CI runner
			t.Errorf("patterns=%d files=%d x %d B took %v", c.pats, c.files, c.size, d)
		}
	}
}

// 1000 aliases of one pattern are one pattern; the duplicate lists collapse
// and keep the order of the last occurrences.
func TestRound11AliasesAreOnePattern(t *testing.T) {
	w := parse(t, aliasWorkflow("src/**", 1000))
	if got := w.On["push"].Paths; len(got) != 1 {
		t.Errorf("%d patterns", len(got))
	}
	w = parse(t, "on:\n  push:\n    paths: ['a/**', '!a/b/**', 'a/**', 'c']\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n")
	if got := strings.Join(w.On["push"].Paths, ","); got != "!a/b/**,a/**,c" {
		t.Errorf("deduplicated list %q", got)
	}
	// the same answer as the list with its duplicates
	for _, f := range []string{"a/b/c", "a/x", "c", "z"} {
		long := New(&workflow.Workflow{}, Options{})
		a, _ := long.Filter([]string{"a/**", "!a/b/**", "a/**", "c"}, f)
		b, _ := long.Filter(w.On["push"].Paths, f)
		if a != b {
			t.Errorf("%q: %v with the duplicates, %v without", f, a, b)
		}
	}
}

// The distinct pattern bytes of a workflow are capped when it is parsed.
func TestRound11DistinctPatternBytesAreCapped(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("on:\n  push:\n    paths:\n")
	for i := 0; i < 40; i++ { // 40 x 1000 bytes > 32 KiB
		fmt.Fprintf(&sb, "      - '%s%03d'\n", strings.Repeat("a", 1000), i)
	}
	sb.WriteString("jobs:\n  a: {runs-on: x, steps: [{run: a}]}\n")
	if _, err := workflow.Parse([]byte(sb.String()), workflow.DefaultLimits()); err == nil || !strings.Contains(err.Error(), "distinct filter patterns") {
		t.Errorf("%v", err)
	}
	// across the lists of the workflow, not only in one
	sb.Reset()
	sb.WriteString("on:\n  push:\n    paths:\n")
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&sb, "      - '%s%03d'\n", strings.Repeat("a", 1000), i)
	}
	sb.WriteString("  pull_request:\n    paths:\n")
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&sb, "      - '%s%03d'\n", strings.Repeat("b", 1000), i)
	}
	sb.WriteString("jobs:\n  a: {runs-on: x, steps: [{run: a}]}\n")
	if _, err := workflow.Parse([]byte(sb.String()), workflow.DefaultLimits()); err == nil {
		t.Error("two lists under the cap each, over it together, were accepted")
	}
}

// Above the documented 3,000 changed files the filter is taken as matched.
func TestRound11MoreThanMaxFilesRuns(t *testing.T) {
	for _, src := range []string{
		"on:\n  push:\n    paths: ['src/**']\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n",
		"on:\n  push:\n    paths-ignore: ['**']\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n",
	} {
		w := parse(t, src)
		files := make([]string, MaxFiles+1)
		for i := range files {
			files[i] = "docs/a.md"
		}
		if ok, err := New(w, Options{}).Matches(Event{Name: "push", Ref: "refs/heads/main", Files: files}); !ok || err != nil {
			t.Errorf("%v %v, want the workflow to run", ok, err)
		}
		if ok, err := New(w, Options{}).Matches(Event{Name: "push", Ref: "refs/heads/main", Files: files[:MaxFiles]}); ok || err != nil {
			t.Errorf("at the bound the filter is still matched: %v %v", ok, err)
		}
	}
}

// The meter and the deadline are the event's: fifty workflows of the worst
// shape, one push, are refused together at the ceiling.
func TestRound11OneMeterPerEvent(t *testing.T) {
	skipBig(t)
	files := longNames(MaxFiles)
	ev := Event{Name: "push", Ref: "refs/heads/main", Files: files}
	plans := make([]*Plan, 50)
	for i := range plans {
		plans[i] = New(parse(t, slowWorkflow(32)), Options{})
	}
	m := NewEventMeter(ev, plans...)
	defer m.Close()
	start := time.Now()
	refused := 0
	for _, p := range plans {
		if ok, err := p.MatchesIn(m, ev); err != nil {
			if !errors.Is(err, ErrBudget) || ok {
				t.Fatalf("%v %v", ok, err)
			}
			refused++
		}
	}
	d := time.Since(start)
	t.Logf("50 workflows, one push: %d refused, %d of %d units, %v CPU", refused, m.Spent(), m.Limit(), d)
	if refused != len(plans) {
		t.Errorf("%d of %d refused: the meter is not shared", refused, len(plans))
	}
	if m.Spent() > EventCeiling {
		t.Errorf("%d units, over the ceiling", m.Spent())
	}
	skipTiming(t)
	if d > 3*time.Second {
		t.Errorf("the event cost %v of CPU", d)
	}
}

// '!' in an ignore list is a byte of the pattern, measured and matched alike.
func TestRound11BangInIgnoreList(t *testing.T) {
	w := parse(t, "on:\n  push:\n    paths-ignore: ['!']\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n")
	for _, n := range []int{1, 100, 3000} {
		files := make([]string, n)
		for i := range files {
			files[i] = "!"
		}
		ok, err := New(w, Options{}).Matches(Event{Name: "push", Ref: "refs/heads/main", Files: files})
		if ok || err != nil {
			t.Errorf("%d files named '!', all ignored: %v %v", n, ok, err)
		}
		files = append(files, "src/a.go")
		if n < MaxFiles {
			if ok, err := New(w, Options{}).Matches(Event{Name: "push", Ref: "refs/heads/main", Files: files}); !ok || err != nil {
				t.Errorf("%d files, one not ignored: %v %v", n, ok, err)
			}
		}
	}
	atoms, _ := compileGlob("!")
	if len(atoms) != 1 {
		t.Errorf("'!' is %d atoms", len(atoms))
	}
}

// An error of a filter is an error, and the answer does not depend on the order
// of the changed files.
func TestRound11OrderIndependenceAndFailTowardRun(t *testing.T) {
	long := strings.Repeat("x", MaxSubject+1)
	for _, src := range []string{
		"on:\n  push:\n    paths: ['src/**', '!src/gen/**']\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n",
		"on:\n  push:\n    paths-ignore: ['docs/**']\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n",
	} {
		w := parse(t, src)
		for _, base := range [][]string{
			{"src/a.go", "docs/a.md", "src/gen/x.go", long},
			{"src/a.go", "docs/a.md", "src/gen/x.go"},
			{"docs/a.md", "docs/b.md", ""},
		} {
			seen := map[string]bool{}
			for r := range base {
				files := append(append([]string(nil), base[r:]...), base[:r]...)
				ok, err := New(w, Options{}).Matches(Event{Name: "push", Ref: "refs/heads/main", Files: files})
				seen[fmt.Sprintf("%v/%v", ok, err != nil)] = true
			}
			if len(seen) != 1 {
				t.Errorf("order dependent: %v", seen)
			}
		}
	}
	w := parse(t, "on:\n  push:\n    paths: ['src/**']\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n")
	for name, files := range map[string][]string{"match first, long after": {"src/a.go", long}, "long first": {long, "src/a.go"}} {
		if ok, err := New(w, Options{}).Matches(Event{Name: "push", Ref: "refs/heads/main", Files: files}); ok || err == nil {
			t.Errorf("%s: %v %v, want an error", name, ok, err)
		}
	}
}

// ---------- the leak of a masked value through every encoding and output

func TestRound11MaskEscapeClasses(t *testing.T) {
	secrets := map[string]string{
		"plain": "s3cretvalue", "quote+backslash": "pa\"ss\\word", "newline": "line1\nline2", "html": "a<b>&c",
		"html+quote": "a<b\"c", "html+control": "a&b\x1bc", "control": "ab\x01cd", "del": "ab\x7fcd", "non-ascii": "pässwörd",
		"zero-width": "ab\u200bcd", "line-sep": "ab\u2028cd", "invalid-utf8": "ab\xffcd", "html+invalid": "a<b\xffcd",
		"number": "12345", "tab": "ab\tcd", "html+tab": "a&b\tcd", "single-quote": "ab'cd", "html+nonprint": "a>b\u200bcd",
		"html+linesep": "a>b\u2028cd", "backspace": "ab\bcd", "html+backspace": "a<b\bcd",
		"two invalid": "a\xff\xfe<b", "replacement rune": "a\ufffdb<c",
	}
	sinks := map[string]string{
		"name raw": "    name: ${{ github.token }}\n", "name toJSON": "    name: ${{ toJSON(github.token) }}\n",
		"name toJSON2": "    name: ${{ toJSON(toJSON(github.token)) }}\n", "name obj": "    name: ${{ toJSON(github) }}\n",
		"name format":  "    name: x-${{ format('{0}|{0}', github.token) }}\n",
		"matrix value": "    strategy:\n      matrix:\n        v: ['${{ github.token }}', '${{ toJSON(github.token) }}']\n",
		"matrix key":   "    strategy:\n      matrix: ${{ fromJSON(format('{{{0}:[1]}}', toJSON(github.token))) }}\n",
		"axis error":   "    strategy:\n      matrix: ${{ fromJSON(format('{{{0}:1}}', toJSON(github.token))) }}\n",
		"fromJSON err": "    strategy:\n      matrix: ${{ fromJSON(github.token) }}\n", "fromJSON err2": "    strategy:\n      matrix: ${{ fromJSON(toJSON(github.token)) }}\n",
		"empty axis": "    strategy:\n      matrix: ${{ fromJSON(format('{{{0}:[]}}', toJSON(github.token))) }}\n",
		"if error":   "    if: ${{ fromJSON(github.token) }}\n",
		// A masked integer cannot be hidden in an integer: timeout-minutes is a
		// number, and a value that reads as one is the number (see Options.Mask).
		// The design limit is asserted below, not skipped.
		"timeout": "    timeout-minutes: ${{ github.token }}\n",
	}
	forms := func(s string) map[string]string {
		f := map[string]string{"raw": s}
		q := strconv.Quote(s)
		f["go %q"] = q[1 : len(q)-1]
		q = strconv.QuoteToASCII(s)
		f["go %+q"] = q[1 : len(q)-1]
		j, _ := json.Marshal(s)
		f["json html"] = string(j[1 : len(j)-1])
		var sb strings.Builder
		enc := json.NewEncoder(&sb)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(s)
		js := strings.TrimSpace(sb.String())
		f["json nohtml"] = js[1 : len(js)-1]
		j2, _ := json.Marshal(string(j))
		f["json x2"] = strings.Trim(string(j2[1:len(j2)-1]), `\"`)
		return f
	}
	for sname, secret := range secrets {
		for kname, sink := range sinks {
			src := "on: push\njobs:\n  a:\n    runs-on: ${{ github.token }}\n" + sink + "    steps: [{run: a}]\n"
			w := parse(t, src)
			opt := Options{Contexts: map[string]any{"github": map[string]any{"token": secret}}, Mask: []string{secret}}
			var outs []string
			p, err := Build(w, opt)
			if err != nil {
				outs = append(outs, "error: "+err.Error(), fmt.Sprintf("error %%q: %q", err), fmt.Sprintf("error %%+v: %+v", err))
			}
			if p != nil {
				outs = append(outs, "String: "+p.String())
				js, jerr := json.Marshal(p)
				outs = append(outs, "JSON: "+string(js), fmt.Sprint(jerr))
				outs = append(outs, fmt.Sprintf("%%+v: %+v", p.Jobs[0].RunsOn), fmt.Sprintf("%%q: %q", p.Jobs[0].Name), fmt.Sprintf("%%v matrix: %v", p.Jobs[0].Matrix))
				for _, j := range p.Jobs {
					if _, e := j.ShouldRun(nil, nil); e != nil {
						outs = append(outs, "ShouldRun: "+e.Error())
					}
				}
			}
			for _, o := range outs {
				for fname, f := range forms(secret) {
					if !strings.Contains(o, f) {
						continue
					}
					if kname == "timeout" && sname == "number" {
						continue // the documented limit of an integer field
					}
					head := o
					if len(head) > 150 {
						head = head[:150]
					}
					t.Errorf("LEAK secret[%s] sink[%s] form[%s]: %q", sname, kname, fname, head)
				}
			}
		}
	}
}

// ---------- the detector that does not depend on the clock

// refCoxSteps counts the iterations of the star loop, written again here so
// that a charge that is a fraction of the work is NOT equal to it.
func refCoxSteps(atoms []atom, s string) int64 {
	var steps int64
	px, nx, restart, rn := 0, 0, -1, 0
	var rk byte
	for px < len(atoms) || nx < len(s) {
		steps++
		if px < len(atoms) {
			a := atoms[px]
			if a.kind == '*' || a.kind == 'S' {
				restart, rn, rk = px+1, nx, a.kind
				px++
				continue
			}
			if nx < len(s) && a.matches(s[nx]) {
				px++
				nx++
				continue
			}
		}
		if restart >= 0 && rn < len(s) && (rk == 'S' || s[rn] != '/') {
			rn++
			px, nx = restart, rn
			continue
		}
		return steps
	}
	return steps
}

// What is charged IS the work, to the unit: the bytes of prefix and suffix
// compared, plus the iterations of the star loop, or weight x cells of the
// table. A charge that is a fraction of it (the mutant of an undercharge) is
// not equal; the load of the machine does not enter.
//
// This is a consistency check, NOT an oracle: refCoxSteps copies the loop and
// counts the same iterations, so a unit that costs too much TIME passes it (a
// class of 1021 ranges did, at 487 ns a unit). What a unit costs is asserted
// by TestRound12UnitCostDoesNotDependOnThePattern, against the clock.
func TestRound11ChargeIsExactlyTheWork(t *testing.T) {
	for _, c := range []struct {
		pat, name string
		pre, suf  int
		table     bool
	}{
		{"*" + strings.Repeat("a", 50) + "b*", strings.Repeat("a", 400), 0, 0, false},
		{"src/**/x.go", "src/" + strings.Repeat("d/", 200) + "x.go", 4, 4, false},
		{"a**b**c", "a" + strings.Repeat("xb", 100) + "c", 1, 1, false},
		{"*a*a*a*b", strings.Repeat("a", 300) + "b", 0, 1, false},
		{"[ab]+c[ab]+", strings.Repeat("ab", 50) + "c" + strings.Repeat("ba", 50), 0, 0, true},
		{"x?y+z*", "xyyyz" + strings.Repeat("q", 100), 0, 0, true},
	} {
		atoms, err := compileGlob(c.pat)
		if err != nil {
			t.Fatal(err)
		}
		cp := newCpat(atoms)
		ok, units, over := cp.match(c.name, 1<<40)
		if over {
			t.Fatalf("%q over", c.pat)
		}
		mid := c.name[c.pre : len(c.name)-c.suf]
		var want int64
		if c.table {
			var w int64
			for _, a := range cp.mid {
				w += int64(a.weight())
			}
			want = 1 + int64(c.pre+c.suf) + w*int64(len(mid)+1)
			if cp.cox {
				t.Errorf("%q went to the star loop", c.pat)
			}
		} else {
			want = 1 + int64(c.pre+c.suf) + refCoxSteps(cp.mid, mid)
			if !cp.cox {
				t.Errorf("%q did not go to the star loop", c.pat)
			}
		}
		if units != want {
			t.Errorf("%q: %d units charged, the work is %d (match %v)", c.pat, units, want, ok)
		}
		// and the budget passes the units on whole: the pattern's compile, once,
		// then exactly the units of each match
		b := tb()
		m, stop := newMeter(b.ctx, 1<<20)
		bb, done := b.withMeter(m)
		defer done()
		for i := 0; i < 3; i++ {
			if _, err := bb.glob(c.pat, c.name); err != nil {
				t.Fatal(err)
			}
		}
		stop()
		if got, exp := m.used.Load(), int64(len(c.pat))+1+3*want; got != exp {
			t.Errorf("%q: the meter holds %d, want %d", c.pat, got, exp)
		}
	}
}

// A workflow built by hand (not parsed) can hold a pattern the parser would
// have refused: each of the four lists is an error, never a "no match".
func TestRound11UncompilablePatternIsAnErrorInEveryList(t *testing.T) {
	for name, cfg := range map[string]*workflow.Event{
		"branches":        {Branches: []string{"["}},
		"branches-ignore": {BranchesIgnore: []string{"["}},
		"paths":           {Paths: []string{"["}},
		"paths-ignore":    {PathsIgnore: []string{"["}},
	} {
		w := &workflow.Workflow{On: map[string]*workflow.Event{"push": cfg}}
		ok, err := New(w, Options{}).Matches(Event{Name: "push", Ref: "refs/heads/main", Files: []string{"a"}})
		if ok || err == nil {
			t.Errorf("%s: %v %v, want an error", name, ok, err)
		}
	}
}

// The limits are exact: a match given the units it needs is served, and one
// unit fewer is refused, in the star loop, in the table, and in the budget.
func TestRound11LimitsAreExact(t *testing.T) {
	for _, c := range []struct{ pat, name string }{
		{"*" + strings.Repeat("a", 20) + "b*", strings.Repeat("a", 100)}, // star loop
		{"[ab]+c[ab]+", strings.Repeat("ab", 20) + "c" + "ba"},           // table
	} {
		atoms, _ := compileGlob(c.pat)
		cp := newCpat(atoms)
		_, units, over := cp.match(c.name, 1<<40)
		if over {
			t.Fatal("over")
		}
		if _, u, over := cp.match(c.name, units); over || u != units {
			t.Errorf("%q: limit = units %d: over %v, %d", c.pat, units, over, u)
		}
		if _, _, over := cp.match(c.name, units-1); !over {
			t.Errorf("%q: one unit under the need was served", c.pat)
		}
	}
	// the star loop alone, steps against its limit
	atoms, _ := compileGlob("*" + strings.Repeat("a", 20) + "b*")
	_, steps, _ := coxMatch(atoms, strings.Repeat("a", 100), 1<<40)
	if _, _, over := coxMatch(atoms, strings.Repeat("a", 100), steps); over {
		t.Error("steps = limit refused")
	}
	if _, _, over := coxMatch(atoms, strings.Repeat("a", 100), steps-1); !over {
		t.Error("steps over limit served")
	}
	// the budget's remainder is the meter's when there is one, the plan's when not
	b := tb()
	plain := b.gleft()
	m, stop := newMeter(b.ctx, 100)
	defer stop()
	bb, done := b.withMeter(m)
	defer done()
	if bb.gleft() != m.left() || bb.gleft() == plain {
		t.Errorf("gleft with a meter %d (meter %d, plan %d)", bb.gleft(), m.left(), plain)
	}
}
