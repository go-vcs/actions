package hclwf

import (
	"os"
	"strings"
	"testing"
)

// The HCL example of the README is a workflow this package accepts.
func TestReadmeExampleParses(t *testing.T) {
	b, err := os.ReadFile("../README.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(b), "```hcl\n")
	if !ok {
		t.Fatal("the README has no hcl example")
	}
	src, _, ok := strings.Cut(rest, "```")
	if !ok {
		t.Fatal("the hcl example is not closed")
	}
	w, err := Parse([]byte(src), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if w.Name != "ci" || len(w.Jobs["test"].Steps) != 2 {
		t.Fatalf("parsed %q with %d steps", w.Name, len(w.Jobs["test"].Steps))
	}
}
