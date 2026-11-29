package plan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func pathsWorkflow(n int, ignore bool) string {
	var sb strings.Builder
	key := "paths"
	if ignore {
		key = "paths-ignore"
	}
	sb.WriteString("on:\n  push:\n    " + key + ":\n")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&sb, "      - 'services/svc%02d/**/*.go'\n", i)
	}
	sb.WriteString("jobs:\n  a: {runs-on: x, steps: [{run: a}]}\n")
	return sb.String()
}

// A legitimate push is matched, whatever its size and the number of patterns:
// the fixed 16M budget refused 3000x5, 1000x20 and 300x50.
func TestRound8LegitLargePushIsMatched(t *testing.T) {
	for _, c := range []struct{ files, patterns int }{{3000, 5}, {1000, 20}, {300, 50}, {3000, 50}, {3000, 1}} {
		files := make([]string, c.files)
		for i := range files {
			files[i] = fmt.Sprintf("frontend/packages/pkg%03d/src/components/Widget%04d.tsx", i%200, i)
		}
		files[len(files)-1] = "services/svc00/x/main.go" // the one that matches the first pattern
		p := New(parse(t, pathsWorkflow(c.patterns, false)), Options{})
		ok, err := p.Matches(Event{Name: "push", Ref: "refs/heads/main", Files: files})
		if err != nil || !ok {
			t.Errorf("%d files x %d patterns: %v %v", c.files, c.patterns, ok, err)
		}
		if err := p.Resolve(); err != nil {
			t.Errorf("%d files x %d patterns: the workflow's own planning was starved: %v", c.files, c.patterns, err)
		}
		// paths-ignore: every file escapes the patterns
		pi := New(parse(t, pathsWorkflow(c.patterns, true)), Options{})
		if ok, err := pi.Matches(Event{Name: "push", Ref: "refs/heads/main", Files: files}); err != nil || !ok {
			t.Errorf("paths-ignore %d x %d: %v %v", c.files, c.patterns, ok, err)
		}
	}
}

// The pusher picks the file names: junk files must not make a real change
// invisible (the answer is true, never a silent false and never an error).
func TestRound8JunkFilesDoNotStarveTheFilter(t *testing.T) {
	w := parse(t, "on:\n  push:\n    paths: ['src/**']\njobs:\n  scan: {runs-on: x, steps: [{run: a}]}\n")
	for _, n := range []int{100, 900, 2999} {
		files := make([]string, 0, n+1)
		for i := 0; i < n; i++ {
			files = append(files, strings.Repeat("d/", 2040)+fmt.Sprintf("%07d", i))
		}
		files = append(files, "src/main.go")
		p := New(w, Options{})
		ok, err := p.Matches(Event{Name: "push", Ref: "refs/heads/main", Files: files})
		if err != nil || !ok {
			t.Errorf("%d junk files + src/main.go: %v %v", n, ok, err)
		}
		if err := p.Resolve(); err != nil {
			t.Errorf("%d junk files: the plan's own work was starved: %v", n, err)
		}
	}
}

// The work of a glob is the dynamic-programming table: len(pattern) x
// len(subject), never more than a constant times it.
func TestRound8GlobWorkIsBoundedByTheTable(t *testing.T) {
	for _, pat := range []string{"**/a", "a*b*c*d", "[abc]*z", "**/**/**/x", "?*?*?*q"} {
		for _, n := range []int{100, 1000, 4000} {
			b := tb()
			subject := strings.Repeat("a/b", n/3)
			if _, err := b.glob(pat, subject); err != nil {
				t.Fatal(err)
			}
			cells := (len(pat) + 1) * (len(subject) + 1)
			if got, max := b.c.used, 128*cells+len(pat)+8; got > max {
				t.Errorf("%q x %d bytes: charged %d, the table has %d cells (bound %d)", pat, len(subject), got, cells, max)
			}
		}
	}
}

// One plan used from many goroutines: the caches and meters are guarded.
// Run with -race; without it, a concurrent map write is a fatal error anyway.
func TestRound8ConcurrentUse(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("on:\n  push:\n    paths: ['src/**']\njobs:\n")
	for i := 0; i < 64; i++ {
		fmt.Fprintf(&sb, "  j%d: {if: \"github.ref == 'r%d'\", runs-on: x, steps: [{run: a}]}\n", i, i)
	}
	p, err := Build(parse(t, sb.String()), Options{Contexts: map[string]any{"github": map[string]any{"ref": "r1"}}, Mask: []string{"sekret", "x"}})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, j := range p.Jobs {
		wg.Add(1)
		go func(j *Job) {
			defer wg.Done()
			for k := 0; k < 50; k++ {
				if _, err := j.ShouldRun(nil, nil); err != nil {
					t.Error(err)
					return
				}
				if _, err := p.Matches(Event{Name: "push", Ref: "refs/heads/main", Files: []string{"src/a"}}); err != nil {
					t.Error(err)
					return
				}
				if _, err := p.Glob("a*", "abc"); err != nil {
					t.Error(err)
					return
				}
			}
		}(j)
	}
	wg.Wait()
}

// A masked value is hidden in every form an error can show it in: raw, quoted
// by Go, escaped by JSON. The key of a matrix axis is the secret, and the error
// that names the axis must not leak it.
func TestRound8MaskSurvivesEveryEscapeClass(t *testing.T) {
	secrets := map[string]string{
		"quote":     `pa"ss`,
		"backslash": `pa\ss`,
		"newline":   "pa\nss",
		"tab":       "pa\tss",
		"unicode":   "pa\u00e9\u4e16ss",
		"control":   "pa\x01\x1fss",
		"mixed":     "pa\"s\\s\nword\t\u00e9\x07",
		"plain":     "plainsecretvalue",
	}
	src := "on: push\njobs:\n  a:\n    runs-on: x\n    strategy:\n      matrix: ${{ fromJSON(format('{{{0}:1}}', toJSON(github.token))) }}\n    steps: [{run: a}]\n"
	w := parse(t, src)
	for name, secret := range secrets {
		_, err := Build(w, Options{Contexts: map[string]any{"github": map[string]any{"token": secret}}, Mask: []string{secret}})
		if err == nil {
			t.Errorf("%s: expected the axis error", name)
			continue
		}
		js, _ := json.Marshal(secret)
		forms := map[string]string{
			"raw":    secret,
			"quoted": strings.Trim(strconv.Quote(secret), `"`),
			"json":   strings.Trim(string(js), `"`),
			"ascii":  strings.Trim(strconv.QuoteToASCII(secret), `"`),
		}
		for form, f := range forms {
			if strings.Contains(err.Error(), f) {
				t.Errorf("%s: the %s form of the secret is in the error: %v", name, form, err)
			}
		}
	}
}

// What an accepted plan retains is bounded: the budget is time, not memory.
func TestRound8RetainedBytesAreBounded(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("on: push\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n  b:\n    runs-on: x\n    needs: [")
	for i := 0; i < 250; i++ {
		sb.WriteString("a,")
	}
	sb.WriteString("a]\n    strategy:\n      matrix:\n        v: [1,2,3,4,5,6,7,8,9,10,11,12,13]\n        w: [1,2,3,4,5,6,7,8,9,10,11,12]\n    steps: [{run: a}]\n")
	w := parse(t, sb.String())
	if _, err := Build(w, Options{}); err != nil {
		t.Fatalf("the default bound refused an ordinary plan: %v", err)
	}
	_, err := Build(w, Options{Limits: Limits{MaxRetained: 256 << 10}})
	if !errors.Is(err, ErrBudget) || !strings.Contains(err.Error(), "retain") {
		t.Fatalf("not refused by the retained-bytes bound: %v", err)
	}
}

// The plan's own deadline: an expired one is an error, never a quiet false.
func TestRound8DeadlineIsAnError(t *testing.T) {
	w := parse(t, "on:\n  push:\n    paths: ['src/**']\njobs:\n  a: {runs-on: x, steps: [{run: a}]}\n")
	// a deadline already in the past: expired at once, whatever the resolution of
	// the platform's timers (a 1 ns timeout and a sleep were late on windows)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	p := New(w, Options{Context: ctx})
	if ok, err := p.Matches(Event{Name: "push", Ref: "refs/heads/main", Files: []string{"src/a"}}); ok || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Matches: %v %v", ok, err)
	}
	if err := p.Resolve(); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Resolve: %v", err)
	}
}
