package workflow

import (
	"fmt"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// guarded turns a crash into a failed assertion, so that a mutant that
// removes a guard is reported by a test and not by a dead binary.
func guarded(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("%s: crashed instead of answering", what)
		}
	}()
	f()
}

// every construct the parser knows, once, in its widest form
const wide = `
name: w
on:
  push: {branches: [main], tags-ignore: [x], paths: [p], types: [t]}
  pull_request: ~
  schedule: [{cron: '1 2  3 4 5'}]
  workflow_dispatch:
    inputs:
      a: {description: d, required: true, default: x, type: choice, options: [x, y]}
      b: ~
  workflow_run: {workflows: [ci]}
  workflow_call:
    inputs:
      i: {type: string, required: false, default: d}
    secrets:
      s: {required: true}
    outputs:
      o: {value: x}
env: &e {A: b}
permissions: read-all
concurrency: grp
defaults: {run: {shell: bash, working-directory: d}}
jobs:
  a:
    name: n
    runs-on: {group: g, labels: [l1, l2]}
    needs: []
    if: true
    env: {<<: [*e, {Z: z}], X: y}
    outputs: {o: v}
    timeout-minutes: 5
    continue-on-error: false
    permissions: {contents: read}
    concurrency: {group: g2, cancel-in-progress: true}
    defaults: {run: {shell: sh}}
    environment: {name: prod, url: u}
    container:
      image: i
      credentials: {username: u, password: p}
      env: {E: f}
      ports: [1]
      volumes: [v]
      options: o
    services:
      s: {image: i, ports: [2]}
    strategy:
      fail-fast: true
      max-parallel: 1
      matrix:
        a: [1, 2]
        b: ${{ fromJSON('[1]') }}
        include: [{a: 1, c: {d: [1]}}]
        exclude: [{a: 2}]
    steps:
      - id: s1
        name: n
        if: success()
        uses: x/y@v1
        with: {k: v}
        env: {Q: r}
        continue-on-error: true
        timeout-minutes: 1
      - run: echo
        shell: bash
        working-directory: w
  b:
    uses: ./x.yml
    needs: a
    with: {k: v}
    secrets: {s: t}
`

func parseWide(l Limits) error {
	_, err := Parse([]byte(wide), l)
	return err
}

func countNodes(n *yaml.Node) (nodes, depth, scalar int) {
	var walk func(n *yaml.Node, d int)
	walk = func(n *yaml.Node, d int) {
		nodes++
		depth = max(depth, d)
		if n.Kind == yaml.ScalarNode {
			scalar = max(scalar, len(n.Value))
		}
		for _, c := range n.Content {
			walk(c, d+1)
		}
	}
	walk(n, 1)
	return
}

// A limit lowered one by one: the document parses from its own size up, and
// is refused with an error (never a crash, never a silent pass) below it.
func TestLimitSweep(t *testing.T) {
	if err := parseWide(Limits{}); err != nil {
		t.Fatal(err)
	}
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(wide), &root); err != nil {
		t.Fatal(err)
	}
	nodes, depth, scalar := countNodes(&root)
	sweeps := []struct {
		name string
		set  func(*Limits, int)
		top  int
	}{
		{"MaxNodes", func(l *Limits, k int) { l.MaxNodes = k }, 2*nodes + 10},
		{"MaxDepth", func(l *Limits, k int) { l.MaxDepth = k }, depth + 3},
		{"MaxScalar", func(l *Limits, k int) { l.MaxScalar = k }, scalar + 3},
		{"MaxSteps", func(l *Limits, k int) { l.MaxSteps = k }, 4},
		{"MaxJobs", func(l *Limits, k int) { l.MaxJobs = k }, 4},
		{"MaxMatrixAxes", func(l *Limits, k int) { l.MaxMatrixAxes = k }, 6},
		{"MaxAxisValues", func(l *Limits, k int) { l.MaxAxisValues = k }, 4},
	}
	for _, s := range sweeps {
		first := -1
		for k := 1; k <= s.top; k++ {
			var l Limits
			s.set(&l, k)
			var err error
			guarded(t, fmt.Sprintf("%s=%d", s.name, k), func() { err = parseWide(l) })
			if err == nil && first < 0 {
				first = k
			}
			if err != nil && first >= 0 {
				t.Errorf("%s=%d refused after %d was accepted: %v", s.name, k, first, err)
			}
		}
		if first < 0 {
			t.Errorf("%s: never accepted up to %d", s.name, s.top)
		}
		switch s.name {
		case "MaxNodes":
			if first < nodes {
				t.Errorf("MaxNodes accepted at %d, below the %d nodes of the document", first, nodes)
			}
		case "MaxDepth":
			if first < depth-1 {
				t.Errorf("MaxDepth accepted at %d for a tree %d deep", first, depth)
			}
		case "MaxScalar":
			if first != scalar {
				t.Errorf("MaxScalar accepted at %d, longest scalar is %d", first, scalar)
			}
		}
	}
}

// Every field given the wrong shape is an error.
func TestWrongShapes(t *testing.T) {
	frags := []string{
		"concurrency: [a]", "concurrency: {group: [a]}", "concurrency: {cancel-in-progress: true}", "concurrency: {zz: 1, group: g}",
		"defaults: x", "defaults: {run: x}", "defaults: {run: {shell: [a]}}", "defaults: {zz: 1}", "defaults: {run: {zz: 1}}",
		"environment: [a]", "environment: {name: [a]}",
		"secrets: [a]", "secrets: foo", "secrets: {a: [b]}",
		"runs-on: {group: [a]}", "runs-on: {bogus: 1}", "runs-on: {labels: {a: b}}", "runs-on: [[a]]",
		"container: [a]", "container: {image: i, ports: {a: b}}", "container: {image: i, volumes: {a: b}}", "container: {image: i, env: x}",
		"container: {image: i, credentials: x}", "container: {image: i, options: [a]}", "container: {image: [a]}", "container: {options: o}",
		"container: {image: i, zz: 1}",
		"services: x", "services: {a: [b]}", "services: {a: {options: o}}",
		"strategy: x", "strategy: {matrix: x}", "strategy: {fail-fast: [a]}", "strategy: {max-parallel: [a]}", "strategy: {zz: 1}",
		"needs: [\"a b\"]", "needs: [[x]]", "needs: {a: b}", "needs: [a]",
		"timeout-minutes: [1]", "continue-on-error: [1]", "env: x", "env: {a: [b]}", "outputs: [a]", "with: x", "name: [a]",
		"if: \"1 +\"", "permissions: [a]", "permissions: {a: [b]}", "zz: 1", "steps: [5]", "steps: {a: b}", "steps: [{run: a, uses: b}]",
		"strategy: {matrix: '${{ 1 +'}", "strategy: {matrix: {a: '${{ 1 +'}}", "strategy: {matrix: {include: '${{ 1 +'}}",
		"strategy: {matrix: {include: x}}", "strategy: {matrix: {exclude: x}}", "strategy: {matrix: {a: x}}",
		"strategy: {matrix: {a: [{b: '${{ 1 +'}]}}", "strategy: {matrix: {include: [x]}}", "strategy: {matrix: {include: {a: b}}}",
		"strategy: {matrix: {a: [1], b: [2], c: [3]}, zz: 1}", "name: ${{ 1 +", "timeout-minutes: ${{ ",
		"steps: [{zz: 1}]", "steps: [{run: [a]}]", "steps: [{run: a, if: \"1 +\"}]", "steps: [{run: a, env: x}]", "steps: [{uses: a, with: x}]",
		"steps: [{id: a, run: x}, {id: a, run: y}]", "steps: []",
	}
	for _, f := range frags {
		base := "on: push\njobs:\n  a:\n    runs-on: x\n    steps: [{run: y}]\n"
		src := base + "    " + f + "\n"
		// a fragment that replaces runs-on or steps replaces the base's
		switch {
		case strings.HasPrefix(f, "runs-on"):
			src = "on: push\njobs:\n  a:\n    steps: [{run: y}]\n    " + f + "\n"
		case strings.HasPrefix(f, "steps"):
			src = "on: push\njobs:\n  a:\n    runs-on: x\n    " + f + "\n"
		case strings.HasPrefix(f, "needs: [a]"):
			// a self-dependency
		}
		guarded(t, f, func() {
			if _, err := Parse([]byte(src), Limits{}); err == nil {
				t.Errorf("accepted: %s", f)
			}
		})
	}
}

func TestWrongOn(t *testing.T) {
	forms := []string{
		"[a, '']", "[a, a]", "{schedule: x}", "{schedule: []}", "{schedule: [{cron: a}]}", "{schedule: [{}]}",
		"{schedule: [{cron: '* * * * *', zz: 1}]}", "{schedule: [x]}", "{schedule: [{cron: [a]}]}", "{schedule: [{cron: '* * * *'}]}",
		"{push: {branches: {a: b}}}", "{push: {zz: 1}}", "{push: {inputs: {}}}", "{push: [a]}", "{push: {types: x}, [a]: b}",
		"{workflow_dispatch: {inputs: x}}", "{workflow_dispatch: {inputs: {a: [b]}}}", "{workflow_dispatch: {inputs: {a: {zz: 1}}}}",
		"{workflow_dispatch: {inputs: {a: {options: {b: c}}}}}", "{workflow_dispatch: {inputs: {a: {description: [b]}}}}",
		"{workflow_dispatch: {inputs: {a: {required: [b]}}}}", "{workflow_dispatch: {inputs: {a: {default: [b]}}}}",
		"{workflow_dispatch: {inputs: {a: {type: [b]}}}}", "{workflow_call: {secrets: x}}", "{workflow_call: {outputs: x}}",
		"{push: {branches: [a], branches-ignore: [b]}}", "{push: {tags: [a], tags-ignore: [b]}}", "{push: {paths: [a], paths-ignore: [b]}}",
		"{push: {branches: [[a]]}}", "{push: {types: ['${{ 1 +']}}", "x: y", "[[a]]", "{push: {workflows: x, paths: {a: b}}}",
	}
	for _, f := range forms {
		src := "on: " + f + "\njobs:\n  a: {runs-on: x, steps: [{run: y}]}\n"
		guarded(t, f, func() {
			if _, err := Parse([]byte(src), Limits{}); err == nil {
				t.Errorf("accepted on: %s", f)
			}
		})
	}
}

func TestMatrixNumbers(t *testing.T) {
	w, err := Parse([]byte("on: push\njobs:\n  a:\n    runs-on: x\n    strategy:\n      matrix:\n        n: [0x10, 1_000, 1e999, 0o17, 1.5, 7]\n    steps: [{run: y}]\n"), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	got := w.Jobs["a"].Strategy.Matrix.Axes["n"]
	if len(got) != 6 || got[0] != float64(16) || got[1] != float64(1000) || got[4] != 1.5 || got[5] != float64(7) {
		t.Errorf("%#v", got)
	}
	if s, ok := got[2].(string); !ok || s != "1e999" {
		t.Errorf("an overflowing number stays text, got %#v", got[2])
	}
}

func TestJobBodyNotAMapping(t *testing.T) {
	for _, src := range []string{"on: push\njobs:\n  a: 5\n", "on: push\njobs:\n  a: [x]\n", "on: push\njobs: [a]\n", "on: push\njobs: x\n"} {
		guarded(t, src, func() {
			if _, err := Parse([]byte(src), Limits{}); err == nil {
				t.Errorf("accepted %q", src)
			}
		})
	}
}

func TestBadNeedsID(t *testing.T) {
	src := "on: push\njobs:\n  a: {runs-on: x, steps: [{run: y}]}\n  b: {needs: ['x y'], runs-on: x, steps: [{run: y}]}\n"
	_, err := Parse([]byte(src), Limits{})
	if err == nil || !strings.Contains(err.Error(), "invalid job id") {
		t.Errorf("%v", err)
	}
}
