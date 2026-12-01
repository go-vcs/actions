package hclwf

// Follow-ups of the security review of #17: the exact edges of the nesting
// bound, the refusal of a name that quotes the clamp wording, and the builder's
// own fence.

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/actions/workflow"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

func f2Doc(cond string) []byte {
	return []byte("workflow \"w\" {\n  on \"push\" {}\n  job \"a\" {\n    runs_on = \"x\"\n    if = " + cond + "\n    step { run = \"true\" }\n  }\n}\n")
}

func f2Job(body string) []byte {
	return []byte("workflow \"w\" {\n  on \"push\" {}\n  job \"a\" {\n    runs_on = \"x\"\n" + body + "\n    step { run = \"true\" }\n  }\n}\n")
}

func f2Rep(s string, n int) string { return strings.Repeat(s, n) }

// The exact edges: 32 accepted, 33 refused, for operators and parentheses, and
// the comment spellings that must or must not end an item. Two mutants of
// scan.go's comment case survive without it: a comment ending in any frame, and
// a block comment.
func TestNestingBoundaries(t *testing.T) {
	ops32 := "a" + f2Rep("&&a", 32)
	const deeper = "an expression nested deeper than 32"
	for _, c := range []struct {
		name string
		data []byte
		want string // "" = accepted
	}{
		{"32 operators", f2Doc("a" + f2Rep(" && a", 32)), ""},
		{"33 operators", f2Doc("a" + f2Rep(" && a", 33)), deeper},
		{"32 parentheses", f2Doc(f2Rep("(", 32) + "a" + f2Rep(")", 32)), ""},
		{"33 parentheses", f2Doc(f2Rep("(", 33) + "a" + f2Rep(")", 33)), deeper},
		// an object is one frame: 31 operators fit in it, on every line
		{"31 operators, # after each line of an object", f2Job("    env = {\n k = a" + f2Rep("&&a", 31) + " # c\n j = a" + f2Rep("&&a", 31) + " # c\n }"), ""},
		{"32 operators before a # comment in an object", f2Job("    env = {\n k = " + ops32 + " # c\n }"), deeper},
		{"32 operators, # after each attribute of a block", f2Job("    name = " + ops32 + " # c\n    if = " + ops32 + " // c"), ""},
		{"/* */ does not end the item", f2Doc("a" + f2Rep(" /* c */ && a", 33)), deeper},
		{"/* with a newline */ does not end the item", f2Job("    env = {\n k = a" + f2Rep(" == a /* c\n */", 33) + "\n }"), deeper},
		{"# inside ( ) does not end the item", f2Doc("(a" + f2Rep(" && # c\n a", 33) + ")"), deeper},
		{"# inside [ ] does not end the item", f2Job("    needs = [a" + f2Rep(" == # c\n a", 33) + "]"), deeper},
		{"# inside ${ } does not end the item", f2Doc("\"${a" + f2Rep(" && # c\n a", 33) + "}\""), deeper},
		{"# inside f( ) does not end the item", f2Doc("f(a" + f2Rep(" && # c\n a", 33) + ")"), deeper},
		{"6 blocks", []byte("workflow \"w\" {\n a {\n b {\n c {\n d {\n e {\n" + f2Rep("}\n", 6)), "unknown block"},
		{"7 blocks", []byte("workflow \"w\" {\n a {\n b {\n c {\n d {\n e {\n f {\n" + f2Rep("}\n", 7)), "blocks nested deeper than 6"},
		{"32 parentheses in credentials", f2Job("    service \"s\" {\n image = \"i\"\n credentials {\n username = " + f2Rep("(", 32) + "a" + f2Rep(")", 32) + "\n password = \"p\"\n }\n }"), ""},
		{"33 parentheses in credentials", f2Job("    service \"s\" {\n image = \"i\"\n credentials {\n username = " + f2Rep("(", 33) + "a" + f2Rep(")", 33) + "\n password = \"p\"\n }\n }"), deeper},
	} {
		_, err := Parse(c.data, Limits{})
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: got %v, want %q", c.name, err, c.want)
		}
	}
}

// A name of the document that holds the words of the YAML layer's limits must
// not turn its own refusal into "work budget exhausted".
func TestClampWordingIsNotSpoofedByAName(t *testing.T) {
	for _, c := range []struct{ name, src string }{
		{"job id", "workflow \"w\" {\n  on \"push\" {}\n  job \"bytes of scalars after alias expansion\" {\n    runs_on = \"x\"\n    step { run = \"true\" }\n  }\n}\n"},
		{"needs", string(f2Job("    needs = [\"YAML nodes after alias expansion\"]"))},
		{"permission", "workflow \"w\" {\n  on \"push\" {}\n  permissions = { \"bytes of scalars after alias expansion\" = \"bogus\" }\n  job \"a\" {\n    runs_on = \"x\"\n    step { run = \"true\" }\n  }\n}\n"},
	} {
		_, err := Parse([]byte(c.src), Limits{})
		if err == nil {
			t.Errorf("%s: accepted", c.name)
			continue
		}
		if strings.Contains(err.Error(), "work budget exhausted") {
			t.Errorf("%s: refusal relabelled as an exhausted budget: %v", c.name, err)
		}
	}
}

// stoppedByClamp reads the sentinel the workflow layer set where its limit
// tripped, never the text: an error that only SAYS it is one is not one.
func TestStoppedByClampReadsTheSentinel(t *testing.T) {
	low := workflow.Limits{MaxNodes: 10, MaxExpandedBytes: 10}
	said := &workflow.Error{Msg: "more than 7 YAML nodes after alias expansion"}
	if stoppedByClamp(said, workflow.Limits{}, low) {
		t.Error("an error that only quotes the wording was taken for the limit")
	}
	wrapped := fmt.Errorf("context: %w", realLimitError(t, workflow.Limits{MaxNodes: 2}, workflow.ErrNodeLimit))
	if !stoppedByClamp(wrapped, workflow.Limits{}, low) {
		t.Error("the real node-limit refusal, wrapped, was not recognised")
	}
}

// realLimitError makes the workflow layer trip the limit lim, and returns its error.
func realLimitError(t *testing.T, lim workflow.Limits, want error) error {
	t.Helper()
	_, err := workflow.Parse([]byte("name: a\non: push\njobs:\n  a:\n    runs-on: x\n    steps:\n      - run: y\n"), lim)
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
	return err
}

// The builder's fence is the second line of defence behind the scan: it is
// sized from the limits, and it refuses a tree deeper than it allows.
func TestBuilderFence(t *testing.T) {
	lim := DefaultLimits()
	b := newBuilder(nil, newBudget(0, time.Minute, time.Now), lim)
	if want := lim.MaxNesting + maxBlocks; b.maxDepth != want {
		t.Fatalf("maxDepth = %d, want MaxNesting+maxBlocks = %d", b.maxDepth, want)
	}
	// a document the scan would never admit, handed straight to a builder with a
	// small fence: the walk itself must refuse it
	data := f2Doc(f2Rep("(", 20) + "a" + f2Rep(")", 20))
	file, diags := hclsyntax.ParseConfig(data, "w.hcl", hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	b = newBuilder(data, newBudget(len(data), time.Minute, time.Now), lim)
	b.maxDepth = 8
	var got any
	func() {
		defer func() { got = recover() }()
		b.document(file.Body.(*hclsyntax.Body))
	}()
	e, ok := got.(*Error)
	if !ok || !strings.Contains(e.Error(), "nested deeper than 8") {
		t.Fatalf("the fence did not refuse: %v", got)
	}
	// the boundary is exact: this document reaches depth 23, so a fence of 23
	// admits it and a fence of 22 refuses it (kills a > / >= mutant)
	walk := func(max int) any {
		b := newBuilder(data, newBudget(len(data), time.Minute, time.Now), lim)
		b.maxDepth = max
		var got any
		func() {
			defer func() { got = recover() }()
			b.document(file.Body.(*hclsyntax.Body))
		}()
		return got
	}
	if got := walk(23); got != nil {
		t.Fatalf("a fence of exactly the document's depth refused it: %v", got)
	}
	if e, ok := walk(22).(*Error); !ok || !strings.Contains(e.Error(), "nested deeper than 22") {
		t.Fatalf("a fence one below the document's depth admitted it: %v", e)
	}
	// and with the real fence the same walk passes
	b = newBuilder(data, newBudget(len(data), time.Minute, time.Now), lim)
	if _, err := b.document(file.Body.(*hclsyntax.Body)); err != nil {
		t.Fatalf("the real fence refused 20 parentheses: %v", err)
	}
}
