package hclwf

// Round-3 review findings, as committed tests: what a plain workflow was
// refused for, the layer a refusal is worded in, and the spelling of a number.

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-vcs/actions/workflow"
)

func r3Doc(cond string) []byte {
	return []byte("workflow \"w\" {\n  on \"push\" {}\n  job \"a\" {\n    runs_on = \"x\"\n    if = " + cond + "\n    step { run = \"true\" }\n  }\n}\n")
}

func r3Job(body string) []byte {
	return []byte("workflow \"w\" {\n  on \"push\" {}\n  job \"a\" {\n    runs_on = \"x\"\n" + body + "\n    step { run = \"true\" }\n  }\n}\n")
}

// A # or // comment ends its line: 32 and more env lines, each with a trailing
// comment, are not "nested".
func TestTrailingCommentEndsTheItem(t *testing.T) {
	envObj := func(n int, tail string) []byte {
		var sb strings.Builder
		sb.WriteString("    env = {\n")
		for i := 0; i < n; i++ {
			fmt.Fprintf(&sb, "      K%d = a == b%s\n", i, tail)
		}
		sb.WriteString("    }")
		return r3Job(sb.String())
	}
	for _, tail := range []string{"", " # why", " // why", " /* why */"} {
		for _, n := range []int{1, 32, 33, 40, 200} {
			if _, err := Parse(envObj(n, tail), Limits{}); err != nil {
				t.Errorf("%d env lines, tail %q: refused: %v", n, tail, err)
			}
		}
	}
}

// The comparison operators of one condition are what MaxNesting counts, not the
// blocks of the workflow around it.
func TestConditionDepthIsNotTheBlockDepth(t *testing.T) {
	for _, n := range []int{1, 20, 29, 30, 31} {
		if _, err := Parse(r3Doc("a"+strings.Repeat(" && a", n)), Limits{}); err != nil {
			t.Errorf("a condition of %d operators: refused: %v", n, err)
		}
	}
	// still bounded, and the message says what was counted
	_, err := Parse(r3Doc("a"+strings.Repeat(" && a", 40)), Limits{})
	if err == nil || !strings.Contains(err.Error(), "an expression nested deeper than 32") {
		t.Errorf("40 operators: %v", err)
	}
	// blocks keep their own bound
	deep := "x { " + strings.Repeat("x { ", 7) + strings.Repeat("} ", 7) + "}"
	_, err = Parse([]byte("workflow \"w\" {\n  on \"push\" {}\n  "+deep+"\n}\n"), Limits{})
	if err == nil || !strings.Contains(err.Error(), "blocks nested deeper than") {
		t.Errorf("deep blocks: %v", err)
	}
}

// A heredoc that costs more than the document's budget is refused in the words
// of this package, never in those of the YAML layer ("scalars after alias
// expansion": HCL has no aliases).
func TestHeredocCostIsReportedAsTheHCLBound(t *testing.T) {
	refused := 0
	for _, n := range []int{300, 600, 1100, 2000, 4000, 8000} {
		data := r3Doc("<<EOT\n" + strings.Repeat("a\n", n) + "EOT")
		_, err := Parse(data, Limits{})
		if err == nil {
			continue
		}
		refused++
		if strings.Contains(err.Error(), "alias") || strings.Contains(err.Error(), "YAML") {
			t.Errorf("%d lines: %v", n, err)
		}
	}
	if refused == 0 {
		t.Errorf("no size was refused: the test measured nothing")
	}
}

// 775 lines of 7 bytes pass the scan and are stopped by the budget clamp of the
// YAML layer: the one place the old wording came from.
func TestHeredocStoppedByTheClampIsWordedByHCL(t *testing.T) {
	data := r3Job("    name = <<EOT\n" + strings.Repeat("aaaaaaa\n", 775) + "EOT\n")
	_, err := Parse(data, Limits{})
	if err == nil || !strings.Contains(err.Error(), "work budget exhausted") || strings.Contains(err.Error(), "alias") {
		t.Fatalf("got %v", err)
	}
	// a bound the CALLER set is the YAML layer's, and keeps its words
	_, err = Parse(r3Job("    name = \"a long enough name\""), Limits{Workflow: workflow.Limits{MaxExpandedBytes: 8}})
	if err == nil || !strings.Contains(err.Error(), "after alias expansion") {
		t.Fatalf("a caller's MaxExpandedBytes: %v", err)
	}
}

func TestStoppedByClamp(t *testing.T) {
	yamlNodes := realLimitError(t, workflow.Limits{MaxNodes: 2}, workflow.ErrNodeLimit)
	yamlBytes := realLimitError(t, workflow.Limits{MaxExpandedBytes: 2}, workflow.ErrExpandedBytesLimit)
	d := workflow.DefaultLimits()
	low := workflow.Limits{MaxNodes: 10, MaxExpandedBytes: 10}
	cases := []struct {
		name         string
		err          error
		asked, clamp workflow.Limits
		want         bool
	}{
		{"nodes clamped", yamlNodes, workflow.Limits{}, low, true},
		{"nodes asked low", yamlNodes, low, low, false},
		{"bytes clamped", yamlBytes, workflow.Limits{}, low, true},
		{"bytes asked low", yamlBytes, low, low, false},
		{"bytes error, only nodes clamped", yamlBytes, workflow.Limits{}, workflow.Limits{MaxNodes: 10, MaxExpandedBytes: d.MaxExpandedBytes}, false},
		{"nodes error, only bytes clamped", yamlNodes, workflow.Limits{}, workflow.Limits{MaxNodes: d.MaxNodes, MaxExpandedBytes: 10}, false},
		{"another error", fmt.Errorf("line 1: unknown key"), workflow.Limits{}, low, false},
	}
	for _, c := range cases {
		if got := stoppedByClamp(c.err, c.asked, c.clamp); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// HCL reads 010 as the decimal ten; the model and the matrix must agree.
func TestNumberSpelling(t *testing.T) {
	w, err := Parse(r3Job("    timeout_minutes = 010\n    strategy {\n      matrix = {\n        v = [010, 1e2, 1.10]\n      }\n    }"), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	j := w.Jobs["a"]
	if j.TimeoutMinutes != "10" {
		t.Errorf("timeout_minutes = 010 is read as %q, want 10", j.TimeoutMinutes)
	}
	if got := fmt.Sprint(j.Strategy.Matrix.Axes["v"]); !strings.Contains(got, "10") || strings.Contains(got, "010") {
		t.Errorf("matrix v reads %s", got)
	}
	for src, want := range map[string]string{"0": "0", "00": "0", "0.5": "0.5", "00.5": "0.5", "1.10": "1.10", "100": "100", "007": "7"} {
		w, err := Parse(r3Job("    timeout_minutes = "+src), Limits{})
		if err != nil {
			t.Errorf("%s: %v", src, err)
			continue
		}
		if got := fmt.Sprint(w.Jobs["a"].TimeoutMinutes); got != want {
			t.Errorf("timeout_minutes = %s is read as %q, want %q", src, got, want)
		}
	}
}
