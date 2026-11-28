package workflow

import (
	"strings"
	"testing"
)

// The node bound, one node at a time: the number a parse visits is accepted,
// one fewer is refused. Without the refusal the fewer budget would pass.
func TestNodeBoundIsExact(t *testing.T) {
	src := []byte("on: push\njobs:\n  a: {runs-on: x, steps: [{run: y}]}\n")
	var need int
	for k := 1; k < 500; k++ {
		if _, err := Parse(src, Limits{MaxNodes: k}); err == nil {
			need = k
			break
		}
	}
	if need == 0 {
		t.Fatal("never accepted")
	}
	for k := 1; k < need; k++ {
		_, err := Parse(src, Limits{MaxNodes: k})
		if err == nil || !strings.Contains(err.Error(), "YAML nodes") {
			t.Fatalf("bound %d of %d: %v", k, need, err)
		}
	}
	// a bomb of aliases is refused at the bound, not expanded
	bomb := "a: &a [x, x, x, x]\nb: &b [*a, *a, *a, *a]\nc: &c [*b, *b, *b, *b]\nd: [*c, *c, *c, *c]\n"
	_, err := Parse([]byte(bomb), Limits{MaxNodes: 30})
	if err == nil {
		t.Error("alias bomb accepted")
	}
}

// A malformed document names the YAML error, never the empty-document one.
func TestBadYAMLIsNotEmpty(t *testing.T) {
	_, err := Parse([]byte("a: ["), Limits{})
	if err == nil || !strings.Contains(err.Error(), "invalid YAML") || strings.Contains(err.Error(), "empty") {
		t.Errorf("%v", err)
	}
}
