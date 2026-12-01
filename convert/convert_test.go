package convert

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-vcs/actions/hclwf"
	"github.com/go-vcs/actions/workflow"
)

func mustConvert(t *testing.T, src string) string {
	t.Helper()
	out, err := Convert([]byte(src))
	if err != nil {
		t.Fatalf("%v\n--- yaml\n%s", err, src)
	}
	return string(out)
}

// TestFixturesConvert: the YAML of each fixture of hclwf converts, and the
// result is the same workflow as the hand-written HCL of the pair.
func TestFixturesConvert(t *testing.T) {
	ymls, err := filepath.Glob("../hclwf/testdata/*.yml")
	if err != nil || len(ymls) == 0 {
		t.Fatalf("no fixtures: %v", err)
	}
	for _, y := range ymls {
		t.Run(filepath.Base(y), func(t *testing.T) {
			src, err := os.ReadFile(y)
			if err != nil {
				t.Fatal(err)
			}
			out := mustConvert(t, string(src))
			hand, err := os.ReadFile(strings.TrimSuffix(y, ".yml") + ".hcl")
			if err != nil {
				t.Fatal(err)
			}
			a, err := hclwf.Parse(out2b(out), hclwf.Limits{})
			if err != nil {
				t.Fatal(err)
			}
			b, err := hclwf.Parse(hand, hclwf.Limits{})
			if err != nil {
				t.Fatal(err)
			}
			if p, differs := firstDifference(dump(a), dump(b)); differs {
				t.Fatalf("the converted HCL differs from the hand-written one at %s\n%s", p, out)
			}
		})
	}
}

func out2b(s string) []byte { return []byte(s) }

func TestConvertShape(t *testing.T) {
	out := mustConvert(t, `
name: CI
on:
  push:
    branches: [main]
  pull_request:
  schedule:
    - cron: '0 3 * * 1'
env:
  GOFLAGS: -mod=readonly
jobs:
  test:
    runs-on: ubuntu-latest
    if: github.ref == 'refs/heads/main' && !cancelled()
    strategy:
      matrix:
        go: ['1.22', '1.23']
        include:
          - go: '1.24'
            experimental: true
    steps:
      - uses: actions/checkout@v4
      - id: build
        name: Build ${{ matrix.go }}
        run: |
          echo "$HOME" ${HOME}
          go build ./...
      - run: echo ${{ steps.build.outputs.x }}
        if: always()
`)
	for _, want := range []string{
		`workflow "CI" {`,
		`on "push" {`,
		`branches = ["main"]`,
		`on "pull_request" {}`,
		`cron = ["0 3 * * 1"]`,
		`GOFLAGS = "-mod=readonly"`,
		`job "test" {`,
		`runs_on = "ubuntu-latest"`,
		`if = ((github.ref == "refs/heads/main") && !(cancelled()))`,
		`step "build" {`,
		`name = "Build ${matrix.go}"`,
		"run = <<EOT\n",
		`echo "$HOME" $${HOME}`,
		`${steps.build.outputs.x}`,
		`if = always()`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in\n%s", want, out)
		}
	}
	if !strings.Contains(out, "$${HOME}") {
		t.Fatalf("a shell ${HOME} was not escaped in\n%s", out)
	}
}

func TestShellAndTemplateOpenersAreEscaped(t *testing.T) {
	out := mustConvert(t, "name: x\non: push\njobs:\n  j:\n    runs-on: x\n    steps:\n      - run: 'echo ${HOME} %{x} \"q\" \\ done'\n")
	if !strings.Contains(out, `$${HOME} %%{x} \"q\" \\ done`) {
		t.Fatalf("not escaped:\n%s", out)
	}
}

func TestExpressionKinds(t *testing.T) {
	cases := map[string]string{
		`${{ github.ref }}`:                                  "github.ref",
		`${{ 'x' }}`:                                         `"${"x"}"`,
		`a-${{ github.run_id }}-b`:                           `"a-${github.run_id}-b"`,
		`${{ format('{0}-{1}', a, b) }}`:                     `format("{0}-{1}", a, b)`,
		`${{ github.event.commits.*.id }}`:                   `github.event.commits.*.id`,
		`${{ needs.build-linux.outputs.matrix }}`:            `needs.build-linux.outputs.matrix`,
		`${{ fromJSON(needs.a.outputs.m)[0] }}`:              `fromjson(needs.a.outputs.m)[0]`,
		`${{ !(a == 'x' || b == 'y') && contains(c, 'z') }}`: ``,
	}
	for in, want := range cases {
		out := mustConvert(t, "name: x\non: push\nenv:\n  A: \""+strings.ReplaceAll(in, `"`, `\"`)+"\"\njobs:\n  j:\n    runs-on: x\n    steps:\n      - run: x\n")
		if want != "" && !strings.Contains(out, want) {
			t.Fatalf("%s: want %q in\n%s", in, want, out)
		}
	}
}

func TestConditions(t *testing.T) {
	for _, c := range []string{
		`success()`, `always()`, `github.event_name == 'push'`, `true`, `${{ failure() }}`,
		`needs.a.result == 'success' || needs.b.result == 'success'`, `!cancelled() && github.ref == 'x'`,
	} {
		mustConvert(t, "name: x\non: push\njobs:\n  j:\n    runs-on: x\n    if: "+yamlQuote(c)+"\n    steps:\n      - run: x\n")
	}
}

func yamlQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func TestNumbersKeepTheirSpelling(t *testing.T) {
	out := mustConvert(t, "name: x\non: push\njobs:\n  j:\n    runs-on: x\n    timeout-minutes: 10\n    strategy:\n      matrix:\n        v: [1.10, 2, -3]\n    steps:\n      - run: x\n")
	for _, want := range []string{"timeout_minutes = 10", "1.10", "-3"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in\n%s", want, out)
		}
	}
}

func TestKeysThatAreNotNames(t *testing.T) {
	out := mustConvert(t, "name: x\non: push\njobs:\n  j:\n    runs-on: x\n    env:\n      'a b': '1'\n      true: '2'\n      ok-name: '3'\n    steps:\n      - run: x\n")
	for _, want := range []string{`"a b" = "1"`, `"true" = "2"`, `ok-name = "3"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in\n%s", want, out)
		}
	}
}

func TestAContainerAsAScalarAndConcurrency(t *testing.T) {
	mustConvert(t, "name: x\non: push\nconcurrency: grp\njobs:\n  j:\n    runs-on: x\n    container: node:20\n    services:\n      db:\n        image: postgres\n        credentials:\n          username: u\n          password: p\n    steps:\n      - run: x\n")
}

// TestRefusals: what HCL cannot say is refused, with the place and the key and
// never a value.
func TestRefusals(t *testing.T) {
	const head = "name: x\non: push\njobs:\n  j:\n    runs-on: x\n"
	cases := []struct{ name, yaml, want string }{
		{"not yaml workflow", "- a\n- b\n", ""},
		{"empty", "", "empty"},
		{"unknown job key", head + "    unknown-key: 1\n    steps:\n      - run: x\n", ""},
		{"workflow_call outputs", "name: x\non:\n  workflow_call:\n    outputs:\n      o:\n        value: v\njobs:\n  j:\n    runs-on: x\n    steps:\n      - run: x\n", "outputs"},
		{"unparsable expression", head + "    steps:\n      - run: echo ${{ a b }}\n", ""},
		{"minus infinity", head + "    steps:\n      - run: echo ${{ -Infinity }}\n", "Infinity"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, err := Convert([]byte(c.yaml))
			if err == nil {
				t.Fatalf("converted:\n%s", out)
			}
			if c.want != "" && !strings.Contains(err.Error(), c.want) {
				t.Fatalf("refused with %q, want a message with %q", err, c.want)
			}
		})
	}
}

func TestRefusalNeverEchoesAValue(t *testing.T) {
	const secret = "hunter2-do-not-print"
	src := "name: x\non: push\njobs:\n  j:\n    runs-on: x\n    container:\n      image: i\n      credentials:\n        username: u\n        password: " + secret + "\n        extra: " + secret + "\n    steps:\n      - run: x\n"
	_, err := Convert([]byte(src))
	if err == nil {
		t.Fatal("converted")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("the refusal echoes a value: %v", err)
	}
}

// TestModelsAreCompared: a converter that dropped a field is caught by the
// comparison, not by luck. The emitter is run, a line is removed from its
// output, and the check refuses it.
func TestModelsAreCompared(t *testing.T) {
	src := "name: x\non: push\njobs:\n  j:\n    runs-on: x\n    env:\n      A: '1'\n    steps:\n      - run: x\n"
	want, err := workflow.Parse([]byte(src), workflow.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	good := mustConvert(t, src)
	bad := strings.Replace(good, `A = "1"`, `A = "2"`, 1)
	if bad == good {
		t.Fatal("the fixture did not change")
	}
	got, err := hclwf.Parse([]byte(bad), hclwf.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	path, differs := firstDifference(dump(want), dump(got))
	if !differs || !strings.Contains(path, "Env") {
		t.Fatalf("difference = %q, %v", path, differs)
	}
	if _, differs := firstDifference(dump(want), dump(want)); differs {
		t.Fatal("a model differs from itself")
	}
}

func TestCanonicalIfAndExpressions(t *testing.T) {
	if a, b := canonIf("a == 'x'"), canonIf("${{ (a=='x') }}"); a != b {
		t.Fatalf("%q != %q", a, b)
	}
	if canonIf("") != "" || canonIf("a b") != "a b" {
		t.Fatal("an if that does not parse is kept as it is")
	}
	if got := canonString("x ${{ a&&(b&&c) }} y"); got != "x ${{ (a && b && c) }} y" {
		t.Fatalf("canonString = %q", got)
	}
	if canonString("plain") != "plain" || canonString("${{ a b }}") != "${{ a b }}" {
		t.Fatal("canonString changed text it cannot parse")
	}
}

func TestHelpers(t *testing.T) {
	for s, want := range map[string]bool{"1": true, "-1": true, "1.5": true, "1e3": true, "1E+3": true, "1.5e-3": true,
		"": false, "-": false, ".5": false, "5.": false, "0x1": false, "1_0": false, "1e": false, "+1": false, ".inf": false} {
		if hclNumber(s) != want {
			t.Fatalf("hclNumber(%q) = %v", s, !want)
		}
	}
	for s, want := range map[string]bool{"a": true, "a-b": true, "_x1": true, "": false, "1a": false, "-a": false,
		"a b": false, "true": false, "null": false, "false": false, "é": false} {
		if ident(s) != want {
			t.Fatalf("ident(%q) = %v", s, !want)
		}
	}
	if got := quote("a\"b\\c\nd\te\x01 ${x} %{y} $z"); got != `"a\"b\\c\nd\te\u0001 $${x} %%{y} $z"` {
		t.Fatalf("quote = %s", got)
	}
	if got := quote("$${"); got != `"$$${"` {
		t.Fatalf("quote = %s", got)
	}
	if got := escapeText("${a} %{b}"); got != "$${a} %%{b}" {
		t.Fatalf("escapeText = %q", got)
	}
	if !canHeredoc("a\nb\n") || canHeredoc("a\n") || canHeredoc("a\nb") || canHeredoc("a\r\nb\n") {
		t.Fatal("canHeredoc")
	}
	if h := heredocOf("a\nEOT\n", "a\nEOT\n"); !strings.HasPrefix(h, "<<EOT_\n") || !strings.HasSuffix(h, "\nEOT_") {
		t.Fatalf("heredocOf = %q", h)
	}
}

func TestErrorText(t *testing.T) {
	if got := (&Error{Line: 3, Col: 4, Msg: "m"}).Error(); got != "line 3:4: m" {
		t.Fatal(got)
	}
	if got := (&Error{Msg: "m"}).Error(); got != "m" {
		t.Fatal(got)
	}
}

func TestOutputIsBounded(t *testing.T) {
	// an alias fan-out is bounded by the workflow parser before the emitter
	// sees it; the emitter's own counters stand behind it
	e := &emitter{steps: maxSteps}
	defer func() {
		if _, ok := recover().(*Error); !ok {
			t.Fatal("a spent step budget did not stop the walk")
		}
	}()
	e.tick(nil)
}

func TestOutputSizeIsBounded(t *testing.T) {
	e := &emitter{buf: make([]byte, maxOut)}
	defer func() {
		if _, ok := recover().(*Error); !ok {
			t.Fatal("an oversized output did not stop the walk")
		}
	}()
	e.write("x")
}
