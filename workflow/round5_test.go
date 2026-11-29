package workflow

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// An aliased scalar is charged at every alias: a document of a few hundred
// kilobytes cannot make the parser read gigabytes.
func TestRound5AliasedScalarIsChargedPerAlias(t *testing.T) {
	var b strings.Builder
	b.WriteString("on: push\njobs:\n  a:\n    runs-on: x\n    steps: [{run: y}]\n    env:\n      K: &s \"")
	b.WriteString(strings.Repeat("a", 100<<10))
	b.WriteString("\"\n")
	for i := 0; i < 1000; i++ {
		fmt.Fprintf(&b, "      k%d: *s\n", i)
	}
	start := time.Now()
	_, err := Parse([]byte(b.String()), Limits{})
	if err == nil || !strings.Contains(err.Error(), "after alias expansion") {
		t.Fatalf("not refused by the expanded-bytes bound: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %v", d)
	}
	// a few aliases of a small scalar are fine
	ok := "on: push\njobs:\n  a:\n    runs-on: x\n    steps: [{run: y}]\n    env: {A: &s hello, B: *s, C: *s}\n"
	if _, err := Parse([]byte(ok), Limits{}); err != nil {
		t.Error(err)
	}
	// and the bound is a Limits field
	if _, err := Parse([]byte(ok), Limits{MaxExpandedBytes: 8}); err == nil || !strings.Contains(err.Error(), "after alias expansion") {
		t.Errorf("MaxExpandedBytes ignored: %v", err)
	}
}

// The input is capped before the YAML decoder allocates for it.
func TestRound5InputIsCappedFirst(t *testing.T) {
	big := "on: push\n# " + strings.Repeat("x", 300<<10) + "\n"
	if _, err := Parse([]byte(big), Limits{}); err == nil || !strings.Contains(err.Error(), "document larger than") {
		t.Errorf("%v", err)
	}
	if DefaultLimits().MaxBytes != 256<<10 {
		t.Errorf("default MaxBytes %d", DefaultLimits().MaxBytes)
	}
}

// An unknown anchor does not echo the document back.
func TestRound5YAMLErrorIsTruncated(t *testing.T) {
	name := strings.Repeat("Z", 50<<10)
	_, err := Parse([]byte("on: push\njobs:\n  a:\n    runs-on: *"+name+"\n"), Limits{})
	if err == nil {
		t.Fatal("accepted")
	}
	if len(err.Error()) > 400 || strings.Contains(err.Error(), strings.Repeat("Z", 200)) {
		t.Errorf("error is %d bytes long", len(err.Error()))
	}
}

// NaN and infinities are not matrix values.
func TestRound5MatrixRefusesNonFinite(t *testing.T) {
	for _, v := range []string{".nan", ".NaN", ".inf", "-.inf", ".Inf", "+.inf"} {
		y := "on: push\njobs:\n  a:\n    runs-on: x\n    steps: [{run: y}]\n    strategy:\n      matrix:\n        n: [" + v + "]\n"
		if _, err := Parse([]byte(y), Limits{}); err == nil {
			t.Errorf("%s accepted as a matrix value", v)
		}
	}
	ok := "on: push\njobs:\n  a:\n    runs-on: x\n    steps: [{run: y}]\n    strategy:\n      matrix:\n        n: [1, 2.5, 1e3]\n"
	if _, err := Parse([]byte(ok), Limits{}); err != nil {
		t.Error(err)
	}
}
