package hclwf

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/actions/expr"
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
		{"(github.x).y", "github.x.y"},
		{"(a.*.b)[0]", "a.*.b[0]"}, // [*] is refused by the scan; .* is the allowed spelling
		{"fromJSON(a).b[0]", "fromjson(a).b[0]"},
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

// The text of a tree is charged to the document budget, and the round trip
// that proves it is read with a length bound of what is left, never on fresh
// limits.
func TestRenderChargesTheBudget(t *testing.T) {
	a, _ := expr.Var("a")
	ab, _ := expr.Prop(a, "b")
	render := func(left int64) (panicked bool, after int64) {
		b := &builder{bud: newBudget(10, time.Minute, nil)}
		b.bud.left = left
		defer func() { panicked = recover() != nil; after = b.bud.left }()
		if got := b.render(ab, rangeZero); got != "a.b" {
			t.Errorf("rendered %q", got)
		}
		return false, 0
	}
	if p, after := render(10); p || after != 7 {
		t.Errorf("10 left: refused=%v, %d left, want 7", p, after)
	}
	if p, after := render(3); p || after != 0 {
		t.Errorf("exactly the text's length left: refused=%v, %d left", p, after)
	}
	// nothing left: the length bound of expr is 0, and a zero would mean its
	// default of 21000
	if p, _ := render(0); !p {
		t.Error("a text read with nothing left of the budget")
	}
	if p, after := render(2); !p || after != 2 {
		t.Errorf("a text past the budget: refused=%v, %d left, want 2 (nothing charged)", p, after)
	}
}
