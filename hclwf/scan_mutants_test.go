package hclwf

import (
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

func tokenCount(src string) int {
	toks, _ := hclsyntax.LexConfig([]byte(src), "workflow.hcl", hcl.InitialPos)
	return len(toks)
}

// The token cap is "more than maxTokens": a document of exactly that many
// tokens is inside it, one more is outside.
func TestTokenCapIsExact(t *testing.T) {
	doc := "a {\nx = 1\n}\n"
	n := tokenCount(doc)
	old := maxTokens
	defer func() { maxTokens = old }()
	maxTokens = n
	if why := refusal(doc, 32); why != "" {
		t.Fatalf("%d tokens under a cap of %d: %q", n, n, why)
	}
	maxTokens = n - 1
	if why := refusal(doc, 32); !strings.Contains(why, "tokens") {
		t.Fatalf("%d tokens under a cap of %d: %q", n, n-1, why)
	}
}

func scanSpent(t *testing.T, src string) (spent int64, toks int) {
	t.Helper()
	bud := newBudget(len(src), time.Minute, nil)
	scan([]byte(src), 32, bud)
	return bud.spent, tokenCount(src)
}

// A literal of one token is joined with nothing: the scan charges the two
// lexes and no more, however long the token.
func TestOneLiteralTokenCostsNoMeld(t *testing.T) {
	src := "a {\nx = <<EOT\n" + strings.Repeat("a", 100000) + "\nEOT\n}\n"
	spent, n := scanSpent(t, src)
	if spent != int64(2*n) {
		t.Fatalf("one literal token: %d units, want exactly %d (the two lexes)", spent, 2*n)
	}
}

// The cost of N literal tokens of L bytes in one string, to the unit: the join
// of the k-th token copies the k*L bytes before it (the first joins nothing),
// and the closing shifts the tail of every removal, 16 bytes a step.
func TestMeldOfALiteralRunIsExact(t *testing.T) {
	const n, l = 400, 2 // "a\n" is one token of 2 bytes
	src := "a {\nx = <<EOT\n" + strings.Repeat("a\n", n) + "EOT\n}\n"
	spent, toks := scanSpent(t, src)
	join := 0
	for k := 2; k <= n; k++ {
		join += k * l
	}
	meld := join + n*(n-1)/2*16
	if want := int64(2*toks + meld>>4); spent != want {
		t.Fatalf("spent %d units, want %d", spent, want)
	}
}

// The joins done before a refusal were done: the refusal pays for them.
func TestARefusalPaysForTheMeldBefore(t *testing.T) {
	src := "a {\nx = <<EOT\n" + strings.Repeat("a\n", 400) + "EOT\ny = a ? b : c\n}\n"
	spent, n := scanSpent(t, src)
	if spent <= int64(2*n)+100 {
		t.Fatalf("refused after 400 joined lines: %d units for %d tokens", spent, n)
	}
}

// A step after a closing bracket or a string wraps the whole operand in HCL's
// tree, so it weighs one more; a step after a name does not.
func TestStepAfterAnOperandWeighs(t *testing.T) {
	wrap := func(v string) string { return "a {\nx = " + v + "\n}\n" }
	for _, c := range []struct {
		name, val string
		heavy     int // the lowest max that accepts it
	}{
		{"paren", "(a).b[0]", 3},
		{"index", "a[0].b[0]", 4},
		{"string", `"q".b[0]`, 3},
		{"names only", "a.b.c[0]", 2},
	} {
		if why := refusal(wrap(c.val), c.heavy); why != "" {
			t.Errorf("%s: refused at %d: %q", c.name, c.heavy, why)
		}
		if why := refusal(wrap(c.val), c.heavy-1); why == "" {
			t.Errorf("%s: accepted at %d, one under its weight", c.name, c.heavy-1)
		}
	}
}

func TestErrorLineCountsNewlines(t *testing.T) {
	_, err := Parse([]byte("a {\n\n\nx = a ? b : c\n}\n"), DefaultLimits())
	e, ok := err.(*Error)
	if !ok || e.Line != 4 {
		t.Fatalf("refusal on the 4th line: %#v", err)
	}
}

func TestDiagErrorSkipsWarningsAndToleratesNoSubject(t *testing.T) {
	got := diagError(hcl.Diagnostics{
		{Severity: hcl.DiagWarning, Summary: "warn", Subject: &hcl.Range{Start: hcl.Pos{Line: 9, Column: 9}}},
		{Severity: hcl.DiagError, Summary: "bad"},
	}).(*Error)
	if got.Msg != "invalid HCL: bad" || got.Line != 0 || got.Col != 0 {
		t.Fatalf("got %+v", got)
	}
	got = diagError(hcl.Diagnostics{
		{Severity: hcl.DiagError, Summary: "bad", Subject: &hcl.Range{Start: hcl.Pos{Line: 3, Column: 5}}},
	}).(*Error)
	if got.Line != 3 || got.Col != 5 {
		t.Fatalf("got %+v", got)
	}
}
