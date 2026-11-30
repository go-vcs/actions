package convert

// Security review repros (PR #13). A conversion that is accepted must give a
// workflow that evaluates as the YAML did; a bomb must be refused cheaply.

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/actions/expr"
	"github.com/go-vcs/actions/hclwf"
	"github.com/go-vcs/actions/workflow"
)

func zzYAML(cond, run string) []byte {
	return []byte("on: push\njobs:\n  a:\n    runs-on: x\n    if: " + cond + "\n    steps:\n      - run: " + run + "\n")
}

func zzEnv() *expr.Env {
	return &expr.Env{Contexts: map[string]any{
		"github": map[string]any{"x": map[string]any{"y": "v", "e5": 7.0}, "l": []any{map[string]any{"b": []any{1.0, 2.0}}, map[string]any{"b": []any{3.0}}}, "s": "", "n": 0.0},
	}}
}

// An accepted conversion whose condition evaluates differently is a silent
// change of who runs what.
func TestZZReviewConditionSurvives(t *testing.T) {
	for _, c := range []string{
		"${{ (!github.x).y }}", "${{ (!github.x)[0] }}", "${{ !github.x.y }}",
		"${{ (github.s || github.x).y }}", "${{ (github.n == 0).e5 }}",
		"${{ github.l.*.b[0] }}", "${{ github.l[*].b[0] }}", "${{ (github.l.*.b)[0] }}",
		"${{ 1.e5 == 100000 }}", "${{ github.x['e5'] == 7 }}", "${{ -1 == github.n }}",
		"${{ 'a''b' == 'a''b' }}", "${{ '${' == '%{' }}", "${{ '$${{' != '' }}", "${{ 0x10 == 16 }}", "${{ 010 == 10 }}",
		"${{ NaN != NaN }}", "${{ Infinity > 1 }}", "${{ format('{0}}}', github.x.y) == 'v}' }}",
		"github.x.y == 'v' && !github.s", "${{ github.x.y }}x", "\"${{ github.s }}\"",
	} {
		src := zzYAML(c, "x")
		want, err := workflow.Parse(src, workflow.Limits{})
		if err != nil {
			t.Logf("%s: YAML refused: %v", c, err)
			continue
		}
		out, err := Convert(src)
		if err != nil {
			t.Logf("%s: conversion refused: %v", c, err)
			continue
		}
		got, err := hclwf.Parse(out, hclwf.Limits{})
		if err != nil {
			t.Errorf("%s: Convert returned HCL that hclwf refuses: %v", c, err)
			continue
		}
		a, b := zzCond(want.Jobs["a"].If), zzCond(got.Jobs["a"].If)
		if a != b {
			t.Errorf("%s: YAML evaluates to %s, the HCL (%q) to %s", c, a, got.Jobs["a"].If, b)
		}
	}
}

func zzCond(s string) string {
	t, err := expr.ParseCondition(s, expr.Limits{})
	if err != nil {
		return "parse error: " + err.Error()
	}
	v, err := t.EvalCondition(zzEnv())
	return fmt.Sprint(v, " ", err)
}

// Strings chosen to break out of an HCL string, template or heredoc.
func TestZZReviewStringsSurvive(t *testing.T) {
	for _, s := range []string{
		`${a}`, `%{if x}`, `$${a}`, `%%{a}`, `$$`, `%%`, `a"b\c`, `"}` + "\n" + `job "b" {`,
		"EOT", "\n  EOT\n", "a\nEOT\nb\n", "a\n EOT_\nEOT\n", "<<EOT\nx\nEOT\n", "a\n${x}\n%{y}\n$${z}\n",
		"a\r\nb\n", "a\n\tb\n", "\u2028x\u2029", "e\u0301", "\x00", "a\n\n", "  a\n b\n", "$", "%", "a$", "a%\n{\n",
		"$\n{x}\n", "~}", "${~ x ~}", "\\${x}", "\\\n",
	} {
		q := fmt.Sprintf("%q", s) // a YAML double-quoted scalar for these bytes
		src := []byte("on: push\nname: " + q + "\nenv:\n  " + q + ": " + q + "\njobs:\n  a:\n    runs-on: x\n    name: " + q + "\n    steps:\n      - run: " + q + "\n        with:\n          " + q + ": " + q + "\n")
		want, err := workflow.Parse(src, workflow.Limits{})
		if err != nil {
			t.Logf("%q: YAML refused: %v", s, err)
			continue
		}
		out, err := Convert(src)
		if err != nil {
			t.Logf("%q: conversion refused: %v", s, err)
			continue
		}
		got, err := hclwf.Parse(out, hclwf.Limits{})
		if err != nil {
			t.Errorf("%q: Convert returned HCL that hclwf refuses: %v", s, err)
			continue
		}
		if len(got.Jobs) != 1 || got.Name != want.Name || got.Jobs["a"].Name != want.Jobs["a"].Name ||
			got.Jobs["a"].Steps[0].Run != want.Jobs["a"].Steps[0].Run ||
			fmt.Sprint(got.Env) != fmt.Sprint(want.Env) || fmt.Sprint(got.Jobs["a"].Steps[0].With) != fmt.Sprint(want.Jobs["a"].Steps[0].With) {
			t.Errorf("%q: the HCL workflow differs:\n%s", s, out)
		}
	}
}

// The emitter visits an alias once per use and parses its template each time,
// under its own bounds (maxSteps, maxOut), not under the bounds of the parser.
func TestZZReviewAliasAmplification(t *testing.T) {
	big := strings.Repeat("${{ github.a }} "+strings.Repeat("p", 150), 250) // ~41 KiB
	var sb strings.Builder
	sb.WriteString("on: push\nenv:\n  K0: &a \"" + big + "\"\n")
	for i := 1; i < 3000; i++ {
		fmt.Fprintf(&sb, "  K%d: *a\n", i)
	}
	sb.WriteString("jobs:\n  a:\n    runs-on: x\n    steps:\n      - run: x\n")
	src := []byte(sb.String())
	measure := func(f func() error) (error, uint64, time.Duration) {
		var a, b runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&a)
		t0 := time.Now()
		err := f()
		d := time.Since(t0)
		runtime.ReadMemStats(&b)
		return err, b.TotalAlloc - a.TotalAlloc, d
	}
	perr, palloc, pdur := measure(func() error { _, err := workflow.Parse(src, workflow.Limits{}); return err })
	cerr, calloc, cdur := measure(func() error { _, err := Convert(src); return err })
	t.Logf("%d bytes: workflow.Parse err=%v alloc=%d MiB time=%v", len(src), perr, palloc>>20, pdur)
	t.Logf("%d bytes: Convert        err=%v alloc=%d MiB time=%v", len(src), cerr, calloc>>20, cdur)
	if calloc > 256<<20 || cdur > 2*time.Second {
		t.Errorf("a %d KiB document cost %d MiB and %v in Convert", len(src)>>10, calloc>>20, cdur)
	}
}

// The emitter stops at the size hclwf accepts: an alias that fans a 40 KiB value
// out 20 times is under the YAML parser's bounds and over the HCL reader's, and
// is refused by the emitter, not after 800 KiB of text exist.
func TestEmitterStopsAtTheHCLReadersBound(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("on: push\nenv:\n  K0: &a \"" + strings.Repeat("p", 40<<10) + "\"\n")
	for i := 1; i < 20; i++ {
		fmt.Fprintf(&sb, "  K%d: *a\n", i)
	}
	sb.WriteString("jobs:\n  a:\n    runs-on: x\n    steps:\n      - run: x\n")
	_, err := Convert([]byte(sb.String()))
	want := fmt.Sprintf("longer than %d bytes", hclwf.DefaultLimits().MaxBytes)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want %q", err, want)
	}
}
