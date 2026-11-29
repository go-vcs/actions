package workflow

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

const full = `
name: ci
run-name: build ${{ github.ref }}
on:
  push:
    branches: [main, 'release/**']
    paths: ['**.go']
    tags-ignore: ['v*-rc']
  pull_request:
    types: [opened, synchronize]
    branches-ignore: [wip]
  workflow_dispatch:
    inputs:
      level:
        description: how loud
        required: true
        default: info
        type: choice
        options: [info, debug]
      bare:
  schedule:
    - cron: '0 3  * * 1'
env:
  GOWORK: "off"
  N: 3
permissions:
  contents: read
concurrency:
  group: ci-${{ github.ref }}
  cancel-in-progress: true
defaults:
  run:
    shell: bash
    working-directory: src
jobs:
  test:
    name: test (${{ matrix.os }})
    runs-on: ${{ matrix.os }}
    if: github.event_name != 'schedule'
    timeout-minutes: 30
    continue-on-error: ${{ matrix.experimental }}
    strategy:
      fail-fast: false
      max-parallel: 2
      matrix:
        os: [ubuntu-latest, macos-latest]
        go: [1.25, "1.26"]
        include:
          - os: ubuntu-latest
            experimental: true
            extra: {a: [1, 2]}
        exclude:
          - os: macos-latest
            go: 1.25
    env:
      CGO_ENABLED: 0
    container:
      image: golang:1.26
      credentials: {username: bot, password: hunter2}
      options: --cpus 1
      ports: [80]
    services:
      db:
        image: postgres
        env: {POSTGRES_PASSWORD: pw}
    outputs:
      v: ${{ steps.a.outputs.v }}
    steps:
      - uses: actions/checkout@v7
      - id: a
        name: build
        if: success()
        run: echo "v=1" >> $GITHUB_OUTPUT
        shell: bash
        working-directory: .
        env: {X: y}
        timeout-minutes: 5
      - uses: actions/setup-go@v7
        with:
          go-version: ${{ matrix.go }}
          cache: true
  deploy:
    needs: [test]
    runs-on: [self-hosted, linux]
    environment: prod
    steps:
      - run: echo deploy
  call:
    needs: test
    uses: ./.github/workflows/x.yml
    with: {a: b}
    secrets: inherit
`

func mustParse(t *testing.T, y string) *Workflow {
	t.Helper()
	w, err := Parse([]byte(y), Limits{})
	if err != nil {
		t.Fatalf("%v\n%s", err, y)
	}
	return w
}

func TestParseFull(t *testing.T) {
	w := mustParse(t, full)
	if w.Name != "ci" || w.RunName != "build ${{ github.ref }}" {
		t.Errorf("names: %q %q", w.Name, w.RunName)
	}
	if !reflect.DeepEqual(w.OnOrder, []string{"push", "pull_request", "workflow_dispatch", "schedule"}) {
		t.Errorf("on order %v", w.OnOrder)
	}
	push := w.On["push"]
	if !reflect.DeepEqual(push.Branches, []string{"main", "release/**"}) || !reflect.DeepEqual(push.Paths, []string{"**.go"}) ||
		!reflect.DeepEqual(push.TagsIgnore, []string{"v*-rc"}) {
		t.Errorf("push %+v", push)
	}
	if pr := w.On["pull_request"]; !reflect.DeepEqual(pr.Types, []string{"opened", "synchronize"}) || !reflect.DeepEqual(pr.BranchesIgnore, []string{"wip"}) {
		t.Errorf("pr %+v", pr)
	}
	wd := w.On["workflow_dispatch"]
	if in := wd.Inputs["level"]; !in.Required || in.Default != "info" || in.Type != "choice" || len(in.Options) != 2 || !in.HasDefault || in.Description != "how loud" {
		t.Errorf("input %+v", in)
	}
	if in := wd.Inputs["bare"]; in == nil || in.Required || in.HasDefault || !reflect.DeepEqual(wd.InputOrder, []string{"level", "bare"}) {
		t.Errorf("bare input %+v", in)
	}
	if !reflect.DeepEqual(w.On["schedule"].Crons, []string{"0 3 * * 1"}) {
		t.Errorf("cron %v", w.On["schedule"].Crons)
	}
	if w.Env["GOWORK"] != "off" || w.Env["N"] != "3" {
		t.Errorf("env %v", w.Env)
	}
	if w.Permissions.Scopes["contents"] != "read" || w.Concurrency.Group != "ci-${{ github.ref }}" || w.Concurrency.CancelInProgress != "true" {
		t.Errorf("perm/conc %+v %+v", w.Permissions, w.Concurrency)
	}
	if w.Defaults.Shell != "bash" || w.Defaults.WorkingDirectory != "src" {
		t.Errorf("defaults %+v", w.Defaults)
	}
	if !reflect.DeepEqual(w.JobOrder, []string{"test", "deploy", "call"}) {
		t.Errorf("job order %v", w.JobOrder)
	}
	j := w.Jobs["test"]
	if j.Name != "test (${{ matrix.os }})" || j.RunsOn[0] != "${{ matrix.os }}" || j.If != "github.event_name != 'schedule'" ||
		j.TimeoutMinutes != "30" || j.ContinueOnError != "${{ matrix.experimental }}" || j.Env["CGO_ENABLED"] != "0" {
		t.Errorf("job %+v", j)
	}
	m := j.Strategy.Matrix
	if j.Strategy.FailFast != "false" || j.Strategy.MaxParallel != "2" ||
		!reflect.DeepEqual(m.AxisOrder, []string{"os", "go"}) ||
		!reflect.DeepEqual(m.Axes["go"], []any{1.25, "1.26"}) ||
		len(m.Include) != 1 || m.Include[0]["experimental"] != true || len(m.Exclude) != 1 || m.Exclude[0]["go"] != 1.25 {
		t.Errorf("matrix %+v", m)
	}
	if !reflect.DeepEqual(m.Include[0]["extra"], map[string]any{"a": []any{1.0, 2.0}}) {
		t.Errorf("nested include %v", m.Include[0])
	}
	c := j.Container
	if c.Image != "golang:1.26" || c.Options != "--cpus 1" || !reflect.DeepEqual(c.Ports, []string{"80"}) || c.Credentials.Username != "bot" {
		t.Errorf("container %+v", c)
	}
	if j.Services["db"].Image != "postgres" || j.Services["db"].Env["POSTGRES_PASSWORD"] != "pw" || !reflect.DeepEqual(j.ServiceOrder, []string{"db"}) {
		t.Errorf("services %+v", j.Services)
	}
	if j.Outputs["v"] != "${{ steps.a.outputs.v }}" || len(j.Steps) != 3 {
		t.Errorf("outputs/steps %+v", j.Outputs)
	}
	s := j.Steps[1]
	if s.ID != "a" || s.Name != "build" || s.If != "success()" || s.Shell != "bash" || s.WorkingDirectory != "." || s.Env["X"] != "y" || s.TimeoutMinutes != "5" || !strings.HasPrefix(s.Run, "echo") {
		t.Errorf("step %+v", s)
	}
	if j.Steps[2].With["cache"] != "true" || !reflect.DeepEqual(j.Steps[2].WithOrder, []string{"go-version", "cache"}) || j.Steps[0].Uses != "actions/checkout@v7" {
		t.Errorf("with %+v", j.Steps[2])
	}
	d := w.Jobs["deploy"]
	if !reflect.DeepEqual(d.Needs, []string{"test"}) || !reflect.DeepEqual(d.RunsOn, []string{"self-hosted", "linux"}) || d.Environment != "prod" {
		t.Errorf("deploy %+v", d)
	}
	cl := w.Jobs["call"]
	if cl.Uses != "./.github/workflows/x.yml" || !cl.SecretsInherit || cl.With["a"] != "b" || !reflect.DeepEqual(cl.Needs, []string{"test"}) {
		t.Errorf("call %+v", cl)
	}
}

func TestOnForms(t *testing.T) {
	for in, want := range map[string][]string{
		"on: push\njobs:":                                    {"push"},
		"on: [push, pull_request]\njobs:":                    {"push", "pull_request"},
		"on: {push: , release: {types: [published]}}\njobs:": {"push", "release"},
	} {
		w := mustParse(t, in+"\n  a:\n    runs-on: x\n    steps: [{run: y}]\n")
		if !reflect.DeepEqual(w.OnOrder, want) {
			t.Errorf("%q: %v", in, w.OnOrder)
		}
	}
	w := mustParse(t, "on: push\njobs:\n  a:\n    runs-on: {group: g, labels: [l]}\n    steps: [{run: y}]\n")
	if j := w.Jobs["a"]; j.RunsOnGroup != "g" || !reflect.DeepEqual(j.RunsOn, []string{"l"}) {
		t.Errorf("%+v", j)
	}
	w = mustParse(t, "on: push\npermissions: write-all\njobs:\n  a:\n    runs-on: x\n    environment: {name: e, url: u}\n    strategy: {matrix: '${{ fromJSON(needs.x.outputs.m) }}'}\n    steps: [{run: y}]\n")
	if w.Permissions.All != "write-all" || w.Jobs["a"].Environment != "e" || w.Jobs["a"].Strategy.Matrix.Expr == "" {
		t.Errorf("%+v", w)
	}
	w = mustParse(t, "on: push\njobs:\n  a:\n    runs-on: x\n    concurrency: grp\n    permissions: {contents: none}\n    defaults: {run: {shell: sh}}\n    strategy:\n      matrix:\n        os: ${{ fromJSON('[1]') }}\n        include: ${{ fromJSON('[]') }}\n        exclude: ${{ fromJSON('[]') }}\n    steps: [{run: y}]\n")
	m := w.Jobs["a"].Strategy.Matrix
	if w.Jobs["a"].Concurrency.Group != "grp" || m.AxisExprs["os"] == "" || m.IncludeExpr == "" || m.ExcludeExpr == "" || w.Jobs["a"].Defaults.Shell != "sh" {
		t.Errorf("%+v %+v", w.Jobs["a"], m)
	}
}

const okJob = "\njobs:\n  a:\n    runs-on: x\n    steps: [{run: y}]\n"

func TestInvalidDocuments(t *testing.T) {
	for _, c := range []struct{ name, yaml, want string }{
		{"empty", "", "empty document"},
		{"scalar root", "x", "must be a mapping"},
		{"bad yaml", "a: [", "invalid YAML"},
		{"no on", "jobs:\n  a: {runs-on: x, steps: [{run: y}]}", `missing "on"`},
		{"no jobs", "on: push", `missing "jobs"`},
		{"empty jobs", "on: push\njobs: {}", "jobs is empty"},
		{"unknown top key", "on: push\nfoo: 1" + okJob, `unknown key "foo"`},
		{"dup key", "on: push\non: pull_request" + okJob, "duplicate key"},
		{"two docs", "on: push" + okJob + "---\non: push" + okJob, "more than one"},
		{"bad job id", "on: push\njobs:\n  1a: {runs-on: x, steps: [{run: y}]}", "invalid job id"},
		{"unknown need", "on: push\njobs:\n  a: {runs-on: x, needs: z, steps: [{run: y}]}", `unknown job "z"`},
		{"self need", "on: push\njobs:\n  a: {runs-on: x, needs: a, steps: [{run: y}]}", "needs itself"},
		{"no steps", "on: push\njobs:\n  a: {runs-on: x}", "no steps"},
		{"empty steps", "on: push\njobs:\n  a: {runs-on: x, steps: []}", "no steps"},
		{"no runs-on", "on: push\njobs:\n  a: {steps: [{run: y}]}", "no runs-on"},
		{"uses with steps", "on: push\njobs:\n  a: {uses: ./x.yml, steps: [{run: y}]}", "no steps or runs-on"},
		{"step neither", "on: push\njobs:\n  a: {runs-on: x, steps: [{name: n}]}", "exactly one of uses and run"},
		{"step both", "on: push\njobs:\n  a: {runs-on: x, steps: [{run: a, uses: b}]}", "exactly one of uses and run"},
		{"dup step id", "on: push\njobs:\n  a: {runs-on: x, steps: [{id: s, run: a}, {id: s, run: b}]}", "duplicate step id"},
		{"unknown job key", "on: push\njobs:\n  a: {runs-on: x, foo: 1, steps: [{run: y}]}", `unknown key "foo"`},
		{"unknown step key", "on: push\njobs:\n  a: {runs-on: x, steps: [{run: y, foo: 1}]}", `unknown key "foo"`},
		{"unknown event key", "on: {push: {foo: 1}}" + okJob, `unknown key "foo"`},
		{"branches both", "on: {push: {branches: [a], branches-ignore: [b]}}" + okJob, "cannot both be set"},
		{"tags both", "on: {push: {tags: [a], tags-ignore: [b]}}" + okJob, "cannot both be set"},
		{"paths both", "on: {push: {paths: [a], paths-ignore: [b]}}" + okJob, "cannot both be set"},
		{"inputs on push", "on: {push: {inputs: {a: {}}}}" + okJob, "not valid for push"},
		{"bad cron", "on: {schedule: [{cron: 'x y'}]}" + okJob, "five fields"},
		{"empty schedule", "on: {schedule: []}" + okJob, "schedule is empty"},
		{"schedule no cron", "on: {schedule: [{foo: 1}]}" + okJob, "unknown key"},
		{"schedule empty entry", "on: {schedule: [{}]}" + okJob, "needs a cron"},
		{"dup event", "on: [push, push]" + okJob, "listed twice"},
		{"empty event", "on: ['']" + okJob, "empty event"},
		{"bad permission", "on: push\npermissions: {contents: rw}" + okJob, "read, write or none"},
		{"bad permission all", "on: push\npermissions: everything" + okJob, "read-all, write-all"},
		{"concurrency no group", "on: push\nconcurrency: {cancel-in-progress: true}" + okJob, "needs a group"},
		{"bad expression", "on: push\njobs:\n  a: {runs-on: x, steps: [{run: 'echo ${{ @ }}'}]}", "unexpected character"},
		{"bad if", "on: push\njobs:\n  a: {runs-on: x, if: '1 +', steps: [{run: y}]}", "unexpected"},
		{"bad step if", "on: push\njobs:\n  a: {runs-on: x, steps: [{run: y, if: '(('}]}", "unexpected"},
		{"container no image", "on: push\njobs:\n  a: {runs-on: x, container: {options: o}, steps: [{run: y}]}", "needs an image"},
		{"matrix scalar", "on: push\njobs:\n  a: {runs-on: x, strategy: {matrix: plain}, steps: [{run: y}]}", "mapping or an expression"},
		{"axis scalar", "on: push\njobs:\n  a: {runs-on: x, strategy: {matrix: {os: plain}}, steps: [{run: y}]}", "list or an expression"},
		{"include scalar", "on: push\njobs:\n  a: {runs-on: x, strategy: {matrix: {include: plain}}, steps: [{run: y}]}", "list or an expression"},
		{"exclude entry", "on: push\njobs:\n  a: {runs-on: x, strategy: {matrix: {exclude: [1]}}, steps: [{run: y}]}", "must be a mapping"},
		{"strategy unknown", "on: push\njobs:\n  a: {runs-on: x, strategy: {foo: 1}, steps: [{run: y}]}", "unknown key"},
		{"secrets scalar", "on: push\njobs:\n  a: {uses: x, secrets: some}", "mapping or inherit"},
		{"jobs not map", "on: push\njobs: [a]", "must be a mapping"},
		{"steps not seq", "on: push\njobs:\n  a: {runs-on: x, steps: {run: y}}", "must be a sequence"},
		{"key not scalar", "on: push\n? [a]\n: b" + okJob, "keys must be scalars"},
		{"merge not map", "on: push\n<<: 1" + okJob, "merge key needs a mapping"},
		{"map as scalar", "name: {a: b}\non: push" + okJob, "must be a scalar"},
		{"defaults unknown", "on: push\ndefaults: {foo: 1}" + okJob, "unknown key"},
		{"defaults run unknown", "on: push\ndefaults: {run: {foo: 1}}" + okJob, "unknown key"},
		{"input unknown", "on: {workflow_dispatch: {inputs: {a: {foo: 1}}}}" + okJob, "unknown key"},
		{"runs-on unknown", "on: push\njobs:\n  a: {runs-on: {foo: 1}, steps: [{run: y}]}", "unknown key"},
		{"container unknown", "on: push\njobs:\n  a: {runs-on: x, container: {foo: 1}, steps: [{run: y}]}", "unknown key"},
	} {
		_, err := Parse([]byte(c.yaml), Limits{})
		if err == nil {
			t.Errorf("%s: accepted", c.name)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %q does not contain %q", c.name, err, c.want)
		}
	}
}

func TestErrorPositions(t *testing.T) {
	_, err := Parse([]byte("on: push\njobs:\n  a:\n    runs-on: x\n    bogus: 1\n    steps: [{run: y}]\n"), Limits{})
	e, ok := err.(*Error)
	if !ok || e.Line != 5 || !strings.HasPrefix(e.Error(), "workflow: line 5: ") {
		t.Errorf("%#v", err)
	}
	_, err = Parse([]byte("a: ["), Limits{})
	if e, ok := err.(*Error); !ok || e.Line == 0 {
		t.Errorf("yaml error line: %#v", err)
	}
	if got := (&Error{Msg: "m"}).Error(); got != "workflow: m" {
		t.Error(got)
	}
}

func repeatLines(n int, f func(i int) string) string {
	var sb strings.Builder
	for i := 0; i < n; i++ {
		sb.WriteString(f(i))
	}
	return sb.String()
}

// Every bound has a test that proves a refusal and one that proves the value
// just under it is accepted.
func TestBounds(t *testing.T) {
	small := Limits{MaxBytes: 200, MaxDepth: 8, MaxNodes: 60, MaxScalar: 16, MaxJobs: 3, MaxSteps: 2, MaxMatrixAxes: 2, MaxAxisValues: 3}
	cases := []struct {
		name  string
		lim   Limits
		yaml  string
		want  string
		okYml string
	}{
		{"bytes", Limits{MaxBytes: 20}, "on: push" + okJob, "larger than 20", ""},
		{"scalar", Limits{MaxScalar: 8}, "on: push\njobs:\n  a: {runs-on: x, steps: [{run: 'aaaaaaaaaaaaaaaaaaaa'}]}", "scalar larger than 8", ""},
		{"jobs", Limits{MaxJobs: 2}, "on: push\njobs:\n  a: {runs-on: x, steps: [{run: y}]}\n  b: {runs-on: x, steps: [{run: y}]}\n  c: {runs-on: x, steps: [{run: y}]}", "more than 2 jobs", "on: push\njobs:\n  a: {runs-on: x, steps: [{run: y}]}\n  b: {runs-on: x, steps: [{run: y}]}"},
		{"steps", Limits{MaxSteps: 2}, "on: push\njobs:\n  a: {runs-on: x, steps: [{run: a}, {run: b}, {run: c}]}", "more than 2 steps", "on: push\njobs:\n  a: {runs-on: x, steps: [{run: a}, {run: b}]}"},
		{"axes", Limits{MaxMatrixAxes: 2}, "on: push\njobs:\n  a: {runs-on: x, strategy: {matrix: {a: [1], b: [1], c: [1]}}, steps: [{run: y}]}", "more than 2 matrix axes", "on: push\njobs:\n  a: {runs-on: x, strategy: {matrix: {a: [1], b: [1]}}, steps: [{run: y}]}"},
		{"axis values", Limits{MaxAxisValues: 3}, "on: push\njobs:\n  a: {runs-on: x, strategy: {matrix: {a: [1,2,3,4]}}, steps: [{run: y}]}", "more than 3 values", "on: push\njobs:\n  a: {runs-on: x, strategy: {matrix: {a: [1,2,3]}}, steps: [{run: y}]}"},
		{"include entries", Limits{MaxAxisValues: 2}, "on: push\njobs:\n  a: {runs-on: x, strategy: {matrix: {include: [{a: 1}, {a: 2}, {a: 3}]}}, steps: [{run: y}]}", "more than 2 include", "on: push\njobs:\n  a: {runs-on: x, strategy: {matrix: {include: [{a: 1}, {a: 2}]}}, steps: [{run: y}]}"},
		{"event filter entries", Limits{MaxAxisValues: 2}, "on: {push: {branches: [a, b, c]}}" + okJob, "more than 2 entries", "on: {push: {branches: [a, b]}}" + okJob},
		{"inputs", Limits{MaxAxisValues: 1}, "on: {workflow_dispatch: {inputs: {a: , b: }}}" + okJob, "more than 1 inputs", "on: {workflow_dispatch: {inputs: {a: }}}" + okJob},
		{"services", Limits{MaxAxisValues: 1}, "on: push\njobs:\n  a: {runs-on: x, services: {a: i, b: i}, steps: [{run: y}]}", "more than 1 services", "on: push\njobs:\n  a: {runs-on: x, services: {a: i}, steps: [{run: y}]}"},
		{"depth", Limits{MaxDepth: 10}, "on: push\njobs:\n  a: {runs-on: x, strategy: {matrix: {a: [" + strings.Repeat("[", 20) + strings.Repeat("]", 20) + "]}}, steps: [{run: y}]}", "nested deeper than 10", ""},
		{"expression length", Limits{}, "on: push\njobs:\n  a: {runs-on: x, if: '" + strings.Repeat("a || ", 5000) + "a', steps: [{run: y}]}", "longer than", ""},
	}
	_ = small
	for _, c := range cases {
		_, err := Parse([]byte(c.yaml), c.lim)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want refusal %q, got %v", c.name, c.want, err)
		}
		if c.okYml != "" {
			if _, err := Parse([]byte(c.okYml), c.lim); err != nil {
				t.Errorf("%s: just under the bound refused: %v", c.name, err)
			}
		}
	}
	// the default bound on the job count is GitHub's 256
	many := "on: push\njobs:\n" + repeatLines(257, func(i int) string { return fmt.Sprintf("  j%d: {runs-on: x, steps: [{run: y}]}\n", i) })
	if _, err := Parse([]byte(many), Limits{}); err == nil || !strings.Contains(err.Error(), "more than 256 jobs") {
		t.Errorf("default job bound: %v", err)
	}
	if _, err := Parse([]byte(many[:strings.LastIndex(many, "  j256")]), Limits{}); err != nil {
		t.Errorf("256 jobs: %v", err)
	}
}

// YAML anchors and aliases must not expand without bound.
func TestBillionLaughs(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("on: push\njobs:\n  a:\n    runs-on: x\n    steps: [{run: y}]\n    strategy:\n      matrix:\n        v:\n          - &l0 [x, x, x, x, x, x, x, x, x]\n")
	for i := 1; i < 10; i++ {
		fmt.Fprintf(&sb, "          - &l%d [", i)
		for k := 0; k < 9; k++ {
			if k > 0 {
				sb.WriteString(", ")
			}
			fmt.Fprintf(&sb, "*l%d", i-1)
		}
		sb.WriteString("]\n")
	}
	doc := sb.String()
	if len(doc) > 4096 {
		t.Fatalf("the bomb itself must be small: %d bytes", len(doc))
	}
	_, err := Parse([]byte(doc), Limits{})
	if err == nil || !strings.Contains(err.Error(), "YAML nodes after alias expansion") {
		t.Fatalf("billion laughs not refused: %v", err)
	}
}

func TestAliasEdgeCases(t *testing.T) {
	// a cyclic anchor is refused (by the YAML library or by the depth bound)
	cyc := "on: push\njobs:\n  a:\n    runs-on: x\n    steps: [{run: y}]\n    strategy: {matrix: {v: [&a [*a]]}}\n"
	if _, err := Parse([]byte(cyc), Limits{}); err == nil {
		t.Error("cyclic alias accepted")
	}
	// reasonable reuse is fine, including a merge key
	ok := "on: push\nx: 1\n"
	_ = ok
	w := mustParse(t, "on: push\njobs:\n  a: &job\n    runs-on: x\n    steps: [{run: y}]\n  b:\n    <<: *job\n    name: second\n  c: *job\n")
	if w.Jobs["b"].Name != "second" || w.Jobs["b"].RunsOn[0] != "x" || w.Jobs["c"].Steps[0].Run != "y" {
		t.Errorf("%+v %+v", w.Jobs["b"], w.Jobs["c"])
	}
	w = mustParse(t, "on: push\njobs:\n  a: &job\n    runs-on: x\n    name: first\n    steps: [{run: y}]\n  b:\n    <<: *job\n    name: second\n")
	if w.Jobs["b"].Name != "second" {
		t.Errorf("an explicit key wins over a merged one: %q", w.Jobs["b"].Name)
	}
	if _, err := Parse([]byte("on: push\njobs:\n  a: {<<: [{runs-on: x}, {steps: [{run: y}]}]}"), Limits{}); err != nil {
		t.Errorf("merge of a list of maps: %v", err)
	}
	if _, err := Parse([]byte("on: push\njobs:\n  a: &a {<<: {<<: {runs-on: x}}, steps: [{run: y}]}"), Limits{}); err == nil {
		t.Error("nested merge accepted")
	}
}

func TestCredentialsNeverPrinted(t *testing.T) {
	w := mustParse(t, "on: push\njobs:\n  a:\n    runs-on: x\n    container: {image: i, credentials: {username: bot, password: hunter2-SECRET}}\n    steps: [{run: y}]\n")
	creds := w.Jobs["a"].Container.Credentials
	if creds.Password != "hunter2-SECRET" {
		t.Fatal("the data itself is kept")
	}
	b, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]string{
		"%v": fmt.Sprintf("%v", w.Jobs["a"].Container), "%+v": fmt.Sprintf("%+v", creds), "%#v": fmt.Sprintf("%#v", creds),
		"%s": fmt.Sprintf("%s", creds), "json": string(b), "ptr": fmt.Sprint(creds),
	} {
		if strings.Contains(s, "hunter2") {
			t.Errorf("%s leaks the password: %s", name, s)
		}
	}
	if txt, _ := creds.MarshalText(); strings.Contains(string(txt), "hunter2") {
		t.Error("text")
	}
	// errors never quote scalar values from the document either
	_, err = Parse([]byte("on: push\njobs:\n  a:\n    runs-on: x\n    env: {T: 'hunter2-SECRET ${{ @ }}'}\n    steps: [{run: y}]\n"), Limits{})
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("error quotes a value: %v", err)
	}
}

func TestParseRealWorkflow(t *testing.T) {
	b, err := os.ReadFile("../.github/workflows/ci.yml")
	if err != nil {
		t.Skip(err)
	}
	w := mustParse(t, string(b))
	if w.Jobs["test"] == nil || len(w.Jobs["test"].Strategy.Matrix.Axes["os"]) != 3 {
		t.Errorf("%+v", w.Jobs["test"])
	}
}
