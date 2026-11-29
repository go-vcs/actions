package plan

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/actions/workflow"
)

func parse(t *testing.T, src string) *workflow.Workflow {
	t.Helper()
	w, err := workflow.Parse([]byte(src), workflow.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestGlob(t *testing.T) {
	cases := []struct {
		p, s string
		want bool
	}{
		{"main", "main", true},
		{"main", "mainx", false},
		{"feature/*", "feature/a", true},
		{"feature/*", "feature/a/b", false},
		{"feature/**", "feature/a/b", true},
		{"**", "a/b/c", true},
		{"*", "a/b", false},
		{"v[0-9]+", "v123", true},
		{"v[0-9]+", "v", false},
		{"v[!0-9]", "va", true},
		{"v[!0-9]", "v1", false},
		{"colou?r", "color", true},
		{"colou?r", "colour", true},
		{"colou?r", "colouur", false},
		{"a\\*b", "a*b", true},
		{"a\\*b", "aXb", false},
		{"", "", true},
		{"", "a", false},
		{"*.md", "README.md", true},
		{"**/*.go", "a/b/c.go", true},
		{"**.md", "a/b.md", true},
	}
	for _, c := range cases {
		got, err := Glob(c.p, c.s)
		if err != nil || got != c.want {
			t.Errorf("Glob(%q,%q) = %v, %v; want %v", c.p, c.s, got, err, c.want)
		}
	}
}

func TestGlobBounds(t *testing.T) {
	if _, err := Glob(strings.Repeat("a", MaxPattern+1), "a"); err == nil {
		t.Error("long pattern accepted")
	}
	if _, err := Glob("a", strings.Repeat("a", MaxSubject+1)); err == nil {
		t.Error("long subject accepted")
	}
	for _, p := range []string{"[", "[]", "[!]", "[z-a]"} {
		if _, err := Glob(p, "a"); err == nil {
			t.Errorf("pattern %q accepted", p)
		}
	}
	// pathological: must be linear, not exponential
	start := time.Now()
	p := strings.Repeat("a*", 500) + "b"
	if ok, err := Glob(p, strings.Repeat("a", MaxSubject)); err != nil || ok {
		t.Errorf("pathological: %v %v", ok, err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("glob took %v", d)
	}
}

func TestFilter(t *testing.T) {
	got, err := Filter([]string{"**", "!docs/**", "docs/keep"}, "docs/keep")
	if err != nil || !got {
		t.Errorf("last match must win: %v %v", got, err)
	}
	got, _ = Filter([]string{"**", "!docs/**"}, "docs/x")
	if got {
		t.Error("negation ignored")
	}
	if _, err := Filter([]string{"!a"}, "a"); err == nil {
		t.Error("negation-only list accepted")
	}
	if got, err := Filter(nil, "a"); err != nil || got {
		t.Errorf("empty filter: %v %v", got, err)
	}
	if _, err := Filter([]string{"a", strings.Repeat("x", MaxPattern+1)}, "a"); err == nil {
		t.Error("bound not applied in filter")
	}
}

const trig = `
name: t
on:
  push:
    branches: [main, 'release/**']
    tags: ['v*']
    paths: ['src/**', '!src/gen/**']
  pull_request:
    branches: [main]
    types: [labeled]
  schedule:
    - cron: '0  5 * * 1'
  workflow_dispatch:
jobs:
  a:
    runs-on: ubuntu-latest
    steps:
      - run: echo
`

func TestMatches(t *testing.T) {
	w := parse(t, trig)
	cases := []struct {
		name string
		ev   Event
		want bool
	}{
		{"push main", Event{Name: "push", Ref: "refs/heads/main", Files: []string{"src/a.go"}}, true},
		{"push release", Event{Name: "push", Ref: "refs/heads/release/1.0", Files: []string{"src/a.go"}}, true},
		{"push other branch", Event{Name: "push", Ref: "refs/heads/dev", Files: []string{"src/a.go"}}, false},
		{"push paths miss", Event{Name: "push", Ref: "refs/heads/main", Files: []string{"doc/a.md"}}, false},
		{"push paths negated", Event{Name: "push", Ref: "refs/heads/main", Files: []string{"src/gen/x.go"}}, false},
		{"push paths unknown", Event{Name: "push", Ref: "refs/heads/main"}, true},
		{"push paths empty list", Event{Name: "push", Ref: "refs/heads/main", Files: []string{}}, false},
		{"push tag", Event{Name: "push", Ref: "refs/tags/v1.2", Files: []string{"zzz"}}, true},
		{"push tag miss", Event{Name: "push", Ref: "refs/tags/x1"}, false},
		{"pr wrong type", Event{Name: "pull_request", BaseRef: "main", Action: "opened"}, false},
		{"pr type", Event{Name: "pull_request", BaseRef: "main", Action: "labeled"}, true},
		{"pr base", Event{Name: "pull_request", BaseRef: "dev", Action: "labeled"}, false},
		{"schedule", Event{Name: "schedule", Cron: "0 5 * * 1"}, true},
		{"schedule other", Event{Name: "schedule", Cron: "1 5 * * 1"}, false},
		{"dispatch", Event{Name: "workflow_dispatch"}, true},
		{"unknown event", Event{Name: "issues"}, false},
	}
	for _, c := range cases {
		got, err := Matches(w, c.ev)
		if err != nil || got != c.want {
			t.Errorf("%s: %v, %v; want %v", c.name, got, err, c.want)
		}
	}
}

func TestMatchesDefaultsAndIgnore(t *testing.T) {
	w := parse(t, `
on:
  pull_request:
    paths-ignore: ['docs/**']
  push:
    branches-ignore: ['wip/**']
jobs:
  a: {runs-on: x, steps: [{run: a}]}
`)
	chk := func(ev Event, want bool) {
		t.Helper()
		if got, err := Matches(w, ev); err != nil || got != want {
			t.Errorf("%+v: %v %v; want %v", ev, got, err, want)
		}
	}
	chk(Event{Name: "pull_request", Action: "opened", Files: []string{"a"}}, true)
	chk(Event{Name: "pull_request", Action: "closed", Files: []string{"a"}}, false)
	chk(Event{Name: "pull_request", Action: "synchronize", Files: []string{"docs/a", "docs/b"}}, false)
	chk(Event{Name: "pull_request", Action: "synchronize", Files: []string{"docs/a", "x"}}, true)
	chk(Event{Name: "push", Ref: "refs/heads/wip/x"}, false)
	chk(Event{Name: "push", Ref: "refs/heads/main"}, true)
	chk(Event{Name: "push", Ref: "refs/tags/v1"}, false) // only branches are filtered: tags do not run
	big := make([]string, MaxFiles+1)
	// above the 3,000 files GitHub documents, the filter is taken as matched
	if ok, err := Matches(w, Event{Name: "pull_request", Action: "opened", Files: big}); err != nil || !ok {
		t.Errorf("file list above the bound: %v %v, want the workflow to run", ok, err)
	}
}

func TestResolveInputs(t *testing.T) {
	w := parse(t, `
on:
  workflow_dispatch:
    inputs:
      who: {required: true, type: string}
      n: {type: number, default: '3'}
      flag: {type: boolean}
      env: {type: choice, options: [dev, prod], default: dev}
jobs:
  a: {runs-on: x, steps: [{run: a}]}
`)
	out, err := ResolveInputs(w, map[string]string{"who": "me"})
	if err != nil || out["n"] != "3" || out["flag"] != "false" || out["env"] != "dev" || out["who"] != "me" {
		t.Fatalf("%v %v", out, err)
	}
	bad := []map[string]string{
		{},
		{"who": "a", "zz": "1"},
		{"who": "a", "n": "x"},
		{"who": "a", "flag": "yes"},
		{"who": "a", "env": "qa"},
		{"who": strings.Repeat("a", MaxInputValue+1)},
	}
	for _, g := range bad {
		if _, err := ResolveInputs(w, g); err == nil {
			t.Errorf("accepted %v", len(g))
		}
	}
	_, err = ResolveInputs(w, map[string]string{"who": "a", "env": "SECRETVALUE"})
	if err == nil || strings.Contains(err.Error(), "SECRETVALUE") {
		t.Errorf("error leaks the value: %v", err)
	}
}

func TestMatrix(t *testing.T) {
	w := parse(t, `
on: push
jobs:
  t:
    runs-on: ${{ matrix.os }}
    strategy:
      fail-fast: false
      max-parallel: 2
      matrix:
        os: [linux, mac]
        go: ['1.22', '1.23']
        exclude:
          - {os: mac, go: '1.22'}
        include:
          - {os: linux, extra: x}
          - {os: win, go: '1.23'}
    steps: [{run: a}]
`)
	p, err := Build(w, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, j := range p.Jobs {
		names = append(names, j.Name)
		if j.FailFast || j.MaxParallel != 2 || j.Total != len(p.Jobs) {
			t.Errorf("strategy not carried: %+v", j)
		}
	}
	want := "t (linux, 1.22, x) | t (linux, 1.23, x) | t (mac, 1.23) | t (1.23, win)" // keys of an entry that starts a combination are sorted
	if got := strings.Join(names, " | "); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if p.Jobs[0].RunsOn[0] != "linux" || p.Jobs[3].RunsOn[0] != "win" || p.Jobs[1].Key != "t/1" {
		t.Errorf("%+v", p.Jobs[3])
	}
}

func TestMatrixFromJSON(t *testing.T) {
	w := parse(t, `
on: push
jobs:
  t:
    runs-on: x
    strategy:
      matrix: ${{ fromJSON(inputs.m) }}
    steps: [{run: a}]
  u:
    runs-on: x
    strategy:
      matrix:
        v: ${{ fromJSON('[1,2,3]') }}
    steps: [{run: a}]
`)
	p, err := Build(w, Options{Contexts: map[string]any{"inputs": map[string]any{"m": `{"b":[1,2],"a":["x"]}`}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Jobs) != 5 || p.Jobs[0].Name != "t (x, 1)" {
		t.Errorf("%s", p)
	}
}

func TestMatrixDeferred(t *testing.T) {
	w := parse(t, `
on: push
jobs:
  a: {runs-on: x, steps: [{run: a}]}
  b:
    needs: a
    runs-on: x
    strategy:
      matrix:
        k: ${{ fromJSON(needs.a.outputs.list) }}
    steps: [{run: a}]
`)
	p, err := Build(w, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Jobs) != 2 || !p.Jobs[1].Deferred || p.Jobs[1].Level != 1 {
		t.Fatalf("%s", p)
	}
	js, err := Expand(w, "b", Options{Contexts: map[string]any{"needs": map[string]any{"a": map[string]any{"outputs": map[string]any{"list": "[1,2]"}}}}})
	if err != nil || len(js) != 2 || js[0].Deferred {
		t.Errorf("%v %v", js, err)
	}
}

func TestMatrixBounds(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("on: push\njobs:\n  t:\n    runs-on: x\n    strategy:\n      matrix:\n")
	for _, ax := range []string{"a", "b", "c"} {
		sb.WriteString("        " + ax + ": [1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16]\n")
	}
	sb.WriteString("    steps: [{run: a}]\n")
	w := parse(t, sb.String())
	if _, err := Build(w, Options{}); err == nil {
		t.Error("4096 combinations accepted")
	}
	// exactly 256 passes, 257 fails
	ok := parse(t, "on: push\njobs:\n  t:\n    runs-on: x\n    strategy:\n      matrix:\n        a: [1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16]\n        b: [1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16]\n    steps: [{run: a}]\n")
	if p, err := Build(ok, Options{}); err != nil || len(p.Jobs) != 256 {
		t.Errorf("256: %v", err)
	}
	over := parse(t, "on: push\njobs:\n  t:\n    runs-on: x\n    strategy:\n      matrix:\n        a: [1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16]\n        b: [1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16]\n        include: [{c: 99}]\n    steps: [{run: a}]\n")
	if p, err := Build(over, Options{}); err != nil || len(p.Jobs) != 256 {
		t.Errorf("include that joins every combination: %v", err)
	}
	over = parse(t, "on: push\njobs:\n  t:\n    runs-on: x\n    strategy:\n      matrix:\n        a: [1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16]\n        b: [1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16]\n        include: [{a: 99}]\n    steps: [{run: a}]\n")
	if _, err := Build(over, Options{}); err == nil {
		t.Error("an include that matches nothing is a 257th combination")
	}
	over = parse(t, "on: push\njobs:\n  t:\n    runs-on: x\n    strategy:\n      matrix:\n        a: [1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16]\n        b: [1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16]\n        include: [{a: 99, b: 1}]\n    steps: [{run: a}]\n")
	if _, err := Build(over, Options{}); err == nil {
		t.Error("257 combinations accepted")
	}
	if _, err := Build(ok, Options{Limits: Limits{MaxJobs: 10}}); err == nil {
		t.Error("MaxJobs not applied")
	}
	if _, err := Build(parse(t, "on: push\njobs:\n  t:\n    runs-on: x\n    strategy:\n      matrix:\n        a: ${{ fromJSON('[]') }}\n    steps: [{run: a}]\n"), Options{}); err == nil {
		t.Error("empty axis accepted")
	}
	if _, err := Build(parse(t, "on: push\njobs:\n  t:\n    runs-on: x\n    strategy:\n      matrix: ${{ fromJSON('[1]') }}\n    steps: [{run: a}]\n"), Options{}); err == nil {
		t.Error("non-object matrix accepted")
	}
}

func TestNeedsOrderAndCycle(t *testing.T) {
	w := parse(t, `
on: push
jobs:
  c: {needs: [a, b], runs-on: x, steps: [{run: a}]}
  b: {needs: a, runs-on: x, steps: [{run: a}]}
  a: {runs-on: x, steps: [{run: a}]}
  d: {runs-on: x, steps: [{run: a}]}
`)
	p, err := Build(w, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, j := range p.Jobs {
		ids = append(ids, j.ID)
	}
	if got := strings.Join(ids, ","); got != "a,d,b,c" {
		t.Errorf("order %s", got)
	}
	if p.Jobs[3].Level != 2 {
		t.Errorf("levels %s", p)
	}
	w = &workflow.Workflow{JobOrder: []string{"x", "y"}, Jobs: map[string]*workflow.Job{
		"x": {Needs: []string{"y"}}, "y": {Needs: []string{"x"}}}}
	if _, err := Build(w, Options{}); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Errorf("cycle: %v", err)
	}
}

func TestShouldRun(t *testing.T) {
	w := parse(t, `
on: push
jobs:
  a: {runs-on: x, steps: [{run: a}]}
  b: {needs: a, runs-on: x, steps: [{run: a}]}
  c: {needs: a, if: always(), runs-on: x, steps: [{run: a}]}
  d: {needs: a, if: failure(), runs-on: x, steps: [{run: a}]}
  e: {needs: a, if: "github.ref == 'refs/heads/main'", runs-on: x, steps: [{run: a}]}
`)
	p, err := Build(w, Options{})
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]*Job{}
	for _, j := range p.Jobs {
		by[j.ID] = j
	}
	opt := Options{Contexts: map[string]any{"github": map[string]any{"ref": "refs/heads/main"}}}
	chk := func(id string, r Result, want bool) {
		t.Helper()
		got, err := by[id].ShouldRun(map[string]Result{"a": r}, opt.Contexts)
		if err != nil || got != want {
			t.Errorf("%s after %s: %v %v; want %v", id, r, got, err, want)
		}
	}
	chk("b", Success, true)
	chk("b", Failure, false)
	chk("b", Skipped, false)
	chk("c", Failure, true)
	chk("c", Cancelled, true)
	chk("d", Success, false)
	chk("d", Failure, true)
	chk("e", Success, true)
	chk("e", Failure, false)
	if got, _ := by["b"].ShouldRun(nil, opt.Contexts); got {
		t.Error("missing result must count as skipped")
	}
	if got, err := by["a"].ShouldRun(nil, opt.Contexts); err != nil || !got {
		t.Errorf("no needs: %v %v", got, err)
	}
	bad := &Job{ID: "z", If: "1 +", plan: p}
	if _, err := bad.ShouldRun(nil, opt.Contexts); err == nil {
		t.Error("bad condition accepted")
	}
	if _, err := (&Job{ID: "z"}).ShouldRun(nil, nil); err == nil {
		t.Error("a job no plan made has no budget and must be refused")
	}
}

func TestNoSecretInPlan(t *testing.T) {
	const sec = "s3cr3t-VALUE-9f2"
	const tok = "ghs_TOKENVALUE123"
	w := parse(t, `
name: deploy ${{ github.token }}
on: push
jobs:
  a:
    name: build ${{ secrets.KEY }} ${{ github.token }}
    runs-on: ${{ secrets.KEY }}-${{ matrix.v }}
    strategy:
      matrix:
        v: [one, '${{ github.token }}']
    timeout-minutes: 5
    steps: [{run: a}]
`)
	opt := Options{
		Contexts: map[string]any{
			"secrets": map[string]any{"KEY": sec},
			"github":  map[string]any{"token": tok},
		},
		Mask: []string{tok},
	}
	p, err := Build(w, opt)
	var all []string
	if err != nil {
		all = append(all, err.Error())
	} else {
		all = append(all, p.String())
		b, jerr := json.Marshal(p)
		if jerr != nil {
			t.Fatal(jerr)
		}
		all = append(all, string(b))
	}
	// an error path too
	_, err2 := Build(parse(t, "on: push\njobs:\n  a:\n    runs-on: x\n    strategy:\n      matrix: ${{ fromJSON(github.token) }}\n    steps: [{run: a}]\n"), opt)
	if err2 != nil {
		all = append(all, err2.Error())
	}
	for _, s := range all {
		if strings.Contains(s, sec) || strings.Contains(s, tok) {
			t.Errorf("leak: %s", s)
		}
	}
	if err == nil && !strings.Contains(p.String(), "***") {
		t.Errorf("mask not applied: %s", p)
	}
}

func TestExpandErrors(t *testing.T) {
	if _, err := Expand(&workflow.Workflow{Jobs: map[string]*workflow.Job{}}, "nope", Options{}); err == nil {
		t.Error("unknown job accepted")
	}
	for _, f := range []string{"timeout-minutes: 0", "timeout-minutes: -3", "timeout-minutes: abc"} {
		w := parse(t, "on: push\njobs:\n  a:\n    runs-on: x\n    "+f+"\n    steps: [{run: a}]\n")
		if _, err := Build(w, Options{}); err == nil {
			t.Errorf("%s accepted", f)
		}
	}
	w := parse(t, "on: push\njobs:\n  a:\n    runs-on: x\n    strategy:\n      max-parallel: -1\n      matrix: {v: [1]}\n    steps: [{run: a}]\n")
	if _, err := Build(w, Options{}); err == nil {
		t.Error("negative max-parallel accepted")
	}
}

func FuzzGlob(f *testing.F) {
	f.Add("feature/**", "feature/a/b")
	f.Add("v[0-9]+", "v12")
	f.Add("[", "x")
	f.Fuzz(func(t *testing.T, p, s string) {
		_, _ = Glob(p, s)
		_, _ = Filter([]string{p, "!" + p}, s)
	})
}

func FuzzBuild(f *testing.F) {
	f.Add("on: push\njobs:\n  a:\n    runs-on: x\n    strategy:\n      matrix:\n        v: [1,2]\n    steps: [{run: a}]\n")
	f.Add("on: push\njobs:\n  a:\n    runs-on: x\n    strategy:\n      matrix: ${{ fromJSON('{\"a\":[1]}') }}\n    steps: [{run: a}]\n")
	f.Fuzz(func(t *testing.T, src string) {
		w, err := workflow.Parse([]byte(src), workflow.DefaultLimits())
		if err != nil {
			return
		}
		p, err := Build(w, Options{})
		if err != nil {
			return
		}
		if len(p.Jobs) > (Limits{}).withDefaults().MaxJobs {
			t.Fatalf("%d jobs", len(p.Jobs))
		}
		again, err := Build(w, Options{})
		if err != nil || again.String() != p.String() {
			t.Fatalf("a second build differs: %v", err)
		}
		for _, j := range p.Jobs {
			_, _ = j.ShouldRun(nil, nil)
		}
		_, _ = Matches(w, Event{Name: "push", Ref: "refs/heads/main", Files: []string{"a"}})
	})
}
