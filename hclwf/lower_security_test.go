package hclwf

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2"
)

var rangeZero = hcl.Range{}

func lowerDoc(cond string) []byte {
	return []byte("workflow \"w\" {\n  on \"push\" {}\n  job \"a\" {\n    runs_on = \"x\"\n    if = " + cond + "\n    step { run = \"true\" }\n  }\n}\n")
}

// A literal index is bounded before it is formatted: Text('f') of 1e30000000
// is a 30 MB string (126 byte document: 1.3 GiB and 70 s before the fix).
func TestIndexNumberBombIsRefusedCheaply(t *testing.T) {
	for _, exp := range []string{"1e2000000", "1e30000000", "1.5", "2147483648", "1e-30000000"} {
		t.Run(exp, func(t *testing.T) {
			data := lowerDoc("needs.a[" + exp + "] == 1")
			var a, b runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&a)
			t0 := time.Now()
			_, err := Parse(data, Limits{})
			dur := time.Since(t0)
			runtime.ReadMemStats(&b)
			if err == nil {
				t.Fatal("accepted")
			}
			if alloc := b.TotalAlloc - a.TotalAlloc; alloc > 1<<20 {
				t.Errorf("allocated %d KiB before the refusal", alloc>>10)
			}
			if dur > 500*time.Millisecond {
				t.Errorf("took %v before the refusal", dur)
			}
		})
	}
}

func TestIndexNumberEdges(t *testing.T) {
	for _, c := range []struct {
		idx string
		ok  bool
	}{{"0", true}, {"2147483647", true}, {"2147483648", false}, {"1e3", true}, {"0.5", false}} {
		_, err := Parse(lowerDoc("needs.a["+c.idx+"] == 1"), Limits{})
		if (err == nil) != c.ok {
			t.Errorf("index %s: err=%v, want ok=%v", c.idx, err, c.ok)
		}
	}
}

// A step after a parenthesised or non-path expression must keep HCL's tree:
// (!a).b is prop(not(a), b), and the text "!(a).b" is not(prop(a, b)).
func TestLoweringKeepsTheTree(t *testing.T) {
	for _, c := range []struct{ hcl, want string }{
		{"(!github.x).y", ""},    // a step after a unary: refused
		{"(!github.x)[0]", ""},   // same
		{"(1).e5 == 100000", ""}, // a step after a literal: refused
		{"(a == b).c", ""},
		{"\"x${a}\".c", ""},
		{"(a[*].b).c", ""},     // a property of a splat result: HCL errors, expr maps
		{"a[*].b[0] == 1", ""}, // per-item index in HCL, filtered index in expr
		{"a.*.b.0 == 1", ""},   // the legacy spelling of the same
		{"(github.x).y", "(github.x).y"},
		{"(a[*].b)[0]", "(a.*.b)[0]"},
		{"fromJSON(a).b[0]", "fromJSON(a).b[0]"},
	} {
		w, err := Parse(lowerDoc(c.hcl), Limits{})
		if c.want == "" {
			if err == nil {
				t.Errorf("%s accepted as %q", c.hcl, w.Jobs["a"].If)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s refused: %v", c.hcl, err)
			continue
		}
		if got := w.Jobs["a"].If; !strings.Contains(got, c.want) {
			t.Errorf("%s lowered to %q, want it to hold %q", c.hcl, got, c.want)
		}
	}
}

// The text handed to expr.Parse is charged to the document budget and read with
// a length bound of what is left, never on fresh limits.
func TestCheckedChargesTheBudget(t *testing.T) {
	b := &builder{bud: newBudget(10, time.Minute, nil)}
	before := b.bud.left
	func() {
		defer func() { recover() }()
		b.checked("a.b", rangeZero)
	}()
	if b.bud.left != before-3 {
		t.Errorf("charged %d, want 3", before-b.bud.left)
	}
	// exactly the text's length left: the length bound of expr is 0 left, and a
	// zero would mean its default of 21000
	b.bud.left = 3
	func() {
		defer func() { recover() }()
		b.checked("a.b", rangeZero)
	}()
	b.bud.left = 3
	refusedExact := false
	func() {
		defer func() { refusedExact = recover() != nil }()
		b.checked("a.b", rangeZero)
	}()
	if !refusedExact {
		t.Error("a text that spends the whole budget was read on expr's default length")
	}
	b.bud.left = 2
	refused := false
	func() {
		defer func() { refused = recover() != nil }()
		b.checked("a.b", rangeZero)
	}()
	if !refused {
		t.Error("a text past the budget was read")
	}
}
