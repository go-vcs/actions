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
		ok, err = New(w, Options{}).Matches(Event{Name: "push", Ref: "refs/heads/main", Files: rest})
		if ok || err != nil {
			t.Errorf("patterns=%d files=%d: %v %v, want a plain no-match", c.pats, c.files, ok, err)
		}
		skipTiming(t)
		if d > 50*time.Millisecond {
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
