package hclwf

// Security regressions of the stacked reviews of the HCL front end. Every bomb
// asserts a REFUSAL that costs little: an input refused only after the stack or
// the memory was spent fails here. The shapes run in a child process under
// GOMEMLIMIT with a time bound, because a stack overflow is a fatal error no
// recover sees. Shapes 1-14 are the ones the two deny-list scans let through or
// were beaten by; the allow-list (scan.go) refuses every one of them by name.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/actions/workflow"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"gopkg.in/yaml.v3"
)

func secDoc(cond string) []byte {
	return []byte("workflow \"w\" {\n  on \"push\" {}\n  job \"a\" {\n    runs_on = \"x\"\n    if = " + cond + "\n    step { run = \"true\" }\n  }\n}\n")
}

// secShape is the document of one bomb, at most the 256 KiB default cap.
func secShape(which string) []byte {
	const n = 120000
	switch which {
	case "unary":
		return secDoc(strings.Repeat("!", n) + "x")
	case "unary-minus":
		return secDoc(strings.Repeat("-", n) + "1")
	case "unary-then-index":
		return secDoc(strings.Repeat("!!!!!!!!(x)[", n/12) + "x")
	case "ternary":
		return secDoc(strings.Repeat("x?x:", n/4) + "x")
	case "ternary-true-branch":
		return secDoc(strings.Repeat("x?", n/2) + "x")
	case "ternary-across-newlines":
		return secDoc("[" + strings.Repeat("x ?\n", n/4) + "x")
	case "heredoc-unicode-tag":
		var sb strings.Builder
		for i := 0; i < 400; i++ {
			sb.WriteString(strings.Repeat("[", 60))
			sb.WriteString("<<É\n" + strings.Repeat("]", 60) + "\nÉ\n,")
		}
		return secDoc(sb.String())
	case "string-newline":
		return secDoc("\"\n\" " + strings.Repeat("[", n))
	case "template-if":
		return secDoc("\"" + strings.Repeat("%{if x}", n/8) + "\"")
	case "template-for":
		return secDoc("\"" + strings.Repeat("%{~ for x in y}", n/16) + "\"")
	case "paren":
		return secDoc(strings.Repeat("(", n))
	case "call":
		return secDoc(strings.Repeat("f(", n/2))
	case "object":
		return secDoc(strings.Repeat("{a=", n/3))
	// round 2: shapes the first allow-nothing deny-list let through
	case "for-brace-unary":
		return secDoc("{for k in x : k => " + strings.Repeat("!\n", 120000) + "a}")
	case "for-brace-ternary":
		return secDoc("{for k in x : k => " + strings.Repeat("x?x:\n", 50000) + "x}")
	case "splat-chain":
		return secDoc("a" + strings.Repeat("[*]", 85000))
	case "heredoc-lines":
		return secDoc("<<EOT\n" + strings.Repeat("a\n", 125000) + "EOT")
	case "binary-chain":
		return secDoc("a" + strings.Repeat("+a", 125000))
	case "interp":
		return secDoc("\"" + strings.Repeat("${", 126000) + "\"")
	case "interp-seq":
		return secDoc("\"" + strings.Repeat("${a}", 62000) + "\"")
	case "and-chain":
		return secDoc("a" + strings.Repeat("&&a", 80000))
	case "index-chain":
		return secDoc("a" + strings.Repeat("[a]", 80000))
	case "dot-chain":
		return secDoc("f(a)" + strings.Repeat(".a[a]", 40000))
	case "blocks":
		return secDoc(strings.Repeat("a{", 120000))
	case "heredoc-lines-attr":
		// the same quadratic shape as a block attribute value, many short lines
		return []byte("workflow \"w\" {\n  on \"push\" {}\n  job \"a\" {\n    runs_on = \"x\"\n    step {\n      run = <<EOT\n" +
			strings.Repeat("a\n", 125000) + "EOT\n    }\n  }\n}\n")
	}
	return nil
}

var secShapes = []string{
	"unary", "unary-minus", "unary-then-index", "ternary", "ternary-true-branch",
	"ternary-across-newlines", "heredoc-unicode-tag", "string-newline",
	"template-if", "template-for", "paren", "call", "object",
	"for-brace-unary", "for-brace-ternary", "splat-chain", "heredoc-lines",
	"binary-chain", "interp", "interp-seq", "and-chain", "index-chain",
	"dot-chain", "blocks", "heredoc-lines-attr",
}

// secMeasure runs Parse on its own goroutine and returns the error, the bytes
// allocated and the stack the goroutine grew.
func secMeasure(data []byte) (err error, alloc uint64, stack uint64, dur time.Duration) {
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	t0 := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		// the cap raised past the shapes: a bomb reaches the scan whole, which
		// is the worst case for a caller that raises the default
		_, err = Parse(data, Limits{MaxBytes: secCap})
		var m runtime.MemStats
		runtime.ReadMemStats(&m) // still on the grown stack
		stack = m.StackInuse
	}()
	<-done
	dur = time.Since(t0)
	runtime.ReadMemStats(&b)
	if stack > a.StackInuse {
		stack -= a.StackInuse
	} else {
		stack = 0
	}
	return err, b.TotalAlloc - a.TotalAlloc, stack, dur
}

func TestSecHelper(t *testing.T) {
	which := os.Getenv("HCLWF_SEC_HELPER")
	if which == "" {
		t.Skip("helper of the bomb tests")
	}
	data := secShape(which)
	if os.Getenv("HCLWF_SEC_STACK32") != "" {
		debug.SetMaxStack(250000000) // Go's goroutine stack limit on a 32-bit host
	}
	err, alloc, stack, dur := secMeasure(data)
	msg := fmt.Sprint(err)
	if len(msg) > 90 {
		msg = msg[:90]
	}
	fmt.Printf("SEC-RESULT refused=%v bytes=%d stackKiB=%d allocMiB=%d allocPerByte=%d timeMs=%d err=%s\n",
		err != nil, len(data), stack>>10, alloc>>20, alloc/uint64(len(data)), dur.Milliseconds(), msg)
}

// Bounds the bombs must stay under: no recursion of the parser (a refusal before
// hclsyntax runs grows no stack), memory in the lexer's linear cost for a 256
// KiB text, and a bound on the bytes allocated per input byte: the lexer alone
// allocates ~0.5 KiB a byte on a text of one token a byte (measured 605 for
// "${" repeated), and it must run to count its tokens, so the bound is the
// lexer's, ~1 KiB, which the 128 KiB default cap turns into 128 MiB.
const (
	secCap          = 256 << 10
	secMaxStackKiB  = 1024
	secMaxAllocMiB  = 256
	secMaxPerByte   = 1024
	secMaxTime      = 5 * time.Second
	secChildTimeout = 60 * time.Second
)

func secChild(t *testing.T, which string, env ...string) (line string, cerr error) {
	ctx, cancel := context.WithTimeout(context.Background(), secChildTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSecHelper$", "-test.v")
	cmd.Env = append(os.Environ(), append([]string{"HCLWF_SEC_HELPER=" + which, "GOMEMLIMIT=512MiB"}, env...)...)
	outb, cerr := cmd.CombinedOutput()
	out := string(outb)
	if i := strings.Index(out, "SEC-RESULT"); i >= 0 {
		line = strings.SplitN(out[i:], "\n", 2)[0]
	} else if i := strings.Index(out, "goroutine stack exceeds"); i >= 0 {
		line = strings.SplitN(out[i:], "\n", 2)[0]
	}
	return line, cerr
}

func TestBombsAreRefusedCheaply(t *testing.T) {
	for _, which := range secShapes {
		t.Run(which, func(t *testing.T) {
			data := secShape(which)
			if len(data) > secCap {
				t.Fatalf("shape of %d bytes is over the cap: the test would measure nothing", len(data))
			}
			line, cerr := secChild(t, which)
			t.Logf("%d bytes: %s", len(data), line)
			if cerr != nil || !strings.Contains(line, "refused=true") {
				t.Fatalf("the process died or did not refuse (%v): %s", cerr, line)
			}
			var bytes, kib, mib, per, ms int
			var refused bool
			fmt.Sscanf(line, "SEC-RESULT refused=%t bytes=%d stackKiB=%d allocMiB=%d allocPerByte=%d timeMs=%d",
				&refused, &bytes, &kib, &mib, &per, &ms)
			if kib > secMaxStackKiB {
				t.Errorf("stack grew %d KiB (bound %d) before the refusal", kib, secMaxStackKiB)
			}
			if mib > secMaxAllocMiB {
				t.Errorf("allocated %d MiB (bound %d) before the refusal", mib, secMaxAllocMiB)
			}
			if per > secMaxPerByte {
				t.Errorf("allocated %d bytes per input byte (bound %d)", per, secMaxPerByte)
			}
			if time.Duration(ms)*time.Millisecond > secMaxTime {
				t.Errorf("took %d ms (bound %v)", ms, secMaxTime)
			}
		})
	}
}

// The token cap refuses most bombs first (one token a byte). Lifted, the
// allow-list itself must still refuse every shape but the flat one, by name.
func TestAllowListRefusesTheBombsOnItsOwn(t *testing.T) {
	old := maxTokens
	maxTokens = 1 << 30
	defer func() { maxTokens = old }()
	for _, which := range secShapes {
		_, why := scan(secShape(which), DefaultLimits().MaxNesting, nil)
		switch {
		case which == "interp-seq": // flat and legal: 62000 interpolations; the token cap and the budget refuse it
			if why != "" {
				t.Errorf("%s: %s", which, why)
			}
		case why == "":
			t.Errorf("%s: accepted by the allow-list", which)
		}
	}
}

// With the goroutine stack limit of a 32-bit host (250 MB, runtime/proc.go) the
// document that recursed the parser was a fatal error no recover sees.
func TestForBraceUnaryDoesNotDieAtThe32BitStackLimit(t *testing.T) {
	line, cerr := secChild(t, "for-brace-unary", "HCLWF_SEC_STACK32=1")
	if strings.Contains(line, "goroutine stack exceeds") || cerr != nil {
		t.Fatalf("the process died (%v): %s", cerr, line)
	}
	if !strings.Contains(line, "refused=true") {
		t.Fatalf("not refused: %s", line)
	}
}

// The growth of meldConsecutiveStringLiterals, on allocation counts (exact under
// load): doubling the lines of a heredoc must not quadruple the bytes, because
// the scan charges the joins before hclsyntax runs (and refuses past 32 MiB).
func TestHeredocLinesAreNotQuadratic(t *testing.T) {
	var prev uint64
	for _, n := range []int{8000, 16000, 32000} {
		data := []byte("workflow \"w\" {\n  on \"push\" {}\n  job \"a\" {\n    runs_on = \"x\"\n    step {\n      run = <<EOT\n" +
			strings.Repeat("a\n", n) + "EOT\n    }\n  }\n}\n")
		err, alloc, _, dur := secMeasure(data)
		t.Logf("%d lines, %d bytes: err=%v alloc=%d MiB time=%v", n, len(data), err, alloc>>20, dur)
		if prev > 0 && alloc > 3*prev {
			t.Errorf("%d lines: allocation x%.1f for input x2 (quadratic work inside hclsyntax)", n, float64(alloc)/float64(prev))
		}
		prev = alloc
	}
}

// The bound must not refuse documents a person writes: long chains and many
// items at one level are not nesting.
func TestAllowListAcceptsFlatDocuments(t *testing.T) {
	flat := map[string]string{
		"tuple":            "[" + strings.Repeat("a == b, ", 300) + "a]",
		"negative numbers": "[" + strings.Repeat("-1, ", 300) + "-1]",
		"call":             "f(" + strings.Repeat("a, ", 300) + "a)",
		"object":           "{\n" + strings.Repeat("k = a\n", 300) + "}",
		"interps":          `"` + strings.Repeat("a${b}", 300) + `"`,
		"escapes":          `"` + strings.Repeat("$${a} %%{b}", 300) + `"`,
	}
	// a chain of "&&" is as deep as it is long in the tree HCL builds, so a
	// chain past the bound is refused (TestAllowListDepth): the bound is on the
	// tree, not on the line
	for name, src := range flat {
		if _, why := scan([]byte("x = "+src+"\n"), DefaultLimits().MaxNesting, nil); why != "" {
			t.Errorf("%s refused: %s", name, why)
		}
	}
}

func TestAllowListAcceptsTheSchemaExample(t *testing.T) {
	for _, name := range []string{"full.hcl", "minimal.hcl"} {
		b, err := readFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if pos, why := scan(b, DefaultLimits().MaxNesting, nil); why != "" {
			t.Errorf("%s refused at byte %d: %s", name, pos, why)
		}
	}
}

// What the allow-list refuses, one case per construct, with the reason it gives.
func TestAllowListRefuses(t *testing.T) {
	for name, c := range map[string]struct{ src, why string }{
		"for list":           {"x = [for a in b : a]", "for expression"},
		"for object":         {"x = {for a in b : a => a}", "for expression"},
		"for after newline":  {"x = [\n for a in b : a]", "for expression"},
		"splat":              {"x = a[*]", "splat"},
		"directive if":       {`x = "%{if a}b%{endif}"`, "directive"},
		"directive for":      {`x = "%{for a in b}c%{endfor}"`, "directive"},
		"plus":               {"x = a + b", "arithmetic"},
		"minus":              {"x = a - b", "arithmetic"},
		"minus on a call":    {"x = f(a) - 1", "arithmetic"},
		"times":              {"x = a * b", "splat"},
		"divide":             {"x = a / b", "arithmetic"},
		"percent":            {"x = a % b", "arithmetic"},
		"conditional":        {"x = a ? b : c", "conditional"},
		"ellipsis":           {"x = f(a...)", "..."},
		"namespace":          {"x = a::b()", "::"},
		"double bang":        {"x = !!a", "unary"},
		"bang minus":         {"x = !-1", "unary"},
		"minus a name":       {"x = -a", "unary minus"},
		"double minus":       {"x = --1", "unary"},
		"nested heredoc":     {"x = \"${<<EOT\na\nEOT\n}\"", "heredoc"},
		"heredoc in a tuple": {"x = [<<EOT\na\nEOT\n]", "heredoc"},
		"heredoc in object":  {"x = { a = <<EOT\na\nEOT\n }", "heredoc"},
		"unbalanced closer":  {"x = a)", "unbalanced"},
		"mismatched closer":  {"x = [a)", "unbalanced"},
		"unterminated":       {"x = [a", "unterminated"},
		"unterminated brace": {"a {", "unterminated"},
		"fat arrow":          {"x = { a => b }", "=>"},
		"colon":              {"x = { a : b }", "\":\""},
		"too many blocks":    {strings.Repeat("a {", 8) + strings.Repeat("}", 8), "blocks nested"},
		"too many strings":   {`x = "${"${"${"${"${a}"}"}"}"}"`, "strings nested"},
		"too deep":           {"x = " + strings.Repeat("(", 40), "nested deeper"},
		"invalid utf-8 tag":  {"x = \xff", "token"},
	} {
		pos, why := scan([]byte(c.src), 32, nil)
		if why == "" || !strings.Contains(why, c.why) {
			t.Errorf("%s: refusal = %q, want one naming %q", name, why, c.why)
		}
		if pos < 0 || pos > len(c.src) {
			t.Errorf("%s: position %d outside the text", name, pos)
		}
	}
}

// What the weight counts, one case per construct that makes the parser recurse.
func TestAllowListDepth(t *testing.T) {
	cases := []struct {
		name string
		src  string
		max  int
		deep bool
	}{
		{"parens at the bound", "x = ((a))", 2, false},
		{"parens past the bound", "x = (((a)))", 2, true},
		{"and chain", "x = a && b && c && d", 2, true},
		{"and chain at the bound", "x = a && b && c", 2, false},
		{"and chain restarts at a comma", "x = [a && b, a && b, a && b]", 3, false},
		{"and chain across a newline in a tuple", "x = [a &&\nb &&\nc &&\nd]", 3, true},
		{"newline ends the chain in a body", "{\nk = a && b\nk = a && b\nk = a && b\n}", 3, false},
		{"index chain", "x = a[b][c][d]", 3, true},
		{"call chain", "x = f(a).b.c", 3, false},
		{"steps after a paren are one traversal", "x = (a).b.c.d.e", 3, false},
		{"an index after a call, three times", "x = f(a)[0][1][2]", 3, true},
		{"bang", "x = !(a)", 2, false},
		{"splat", "x = a.*.b", 2, false},
		{"string in string", `x = "${"${a}"}"`, 4, false},
		{"string in string past", `x = "${"${a}"}"`, 3, true},
		{"comment between operands", "x = [a /*c*/ && a /*c*/ && a /*c*/ && a]", 3, true},
		{"mismatched closers close nothing", "x = [(]]]]]]]((((", 4, true},
		{"newline inside a string is not a delimiter", "x = \"\n\" [[[[", 3, true},
	}
	for _, c := range cases {
		if got := refusal(c.src, c.max) != ""; got != c.deep {
			t.Errorf("%s: refused = %v (%q), want %v", c.name, got, refusal(c.src, c.max), c.deep)
		}
	}
}

// A closer closes the frame of its own kind and no other.
func TestClosesMatchesOnlyItsOwnOpener(t *testing.T) {
	pairs := map[hclsyntax.TokenType][]fkind{
		hclsyntax.TokenCBrace:         {fBlock, fObject},
		hclsyntax.TokenCBrack:         {fTuple, fIndex},
		hclsyntax.TokenCParen:         {fParen},
		hclsyntax.TokenCQuote:         {fQuote},
		hclsyntax.TokenCHeredoc:       {fHeredoc},
		hclsyntax.TokenTemplateSeqEnd: {fInterp},
	}
	kinds := []fkind{fRoot, fBlock, fObject, fTuple, fIndex, fParen, fQuote, fHeredoc, fInterp}
	for closer, want := range pairs {
		for _, k := range kinds {
			exp := false
			for _, w := range want {
				exp = exp || w == k
			}
			if got := closes(k, closer); got != exp {
				t.Errorf("closes(%d, %q) = %v", k, closer, got)
			}
		}
	}
	if closes(fBlock, hclsyntax.TokenComma) {
		t.Error("a comma closes a brace")
	}
}

// What the allow-list lets through, hclsyntax parses on a goroutine stack capped
// at 1 MiB, for each shape of the table above at the largest size that passes.
func TestAcceptedShapesParseOnASmallStack(t *testing.T) {
	old := debug.SetMaxStack(1 << 20)
	defer debug.SetMaxStack(old)
	max := DefaultLimits().MaxNesting
	for name, src := range map[string]string{
		"parens":  strings.Repeat("(", max-1) + "a" + strings.Repeat(")", max-1),
		"tuples":  strings.Repeat("[", max-1) + "a" + strings.Repeat("]", max-1),
		"index":   "a" + strings.Repeat("[a]", max/2-1),
		"and":     "a" + strings.Repeat(" && a", max-2),
		"calls":   strings.Repeat("f(", max-1) + "a" + strings.Repeat(")", max-1),
		"objects": strings.Repeat("{a=", max-1) + "a" + strings.Repeat("}", max-1),
	} {
		data := []byte("x = " + src + "\n")
		if why := refusal(string(data), max); why != "" {
			t.Errorf("%s: refused: %s", name, why)
			continue
		}
		hclsyntax.ParseConfig(data, "f.hcl", hcl.InitialPos)
	}
}

// child returns the FIRST of two equal keys, as the scan it replaces did.
func TestChildReturnsTheFirstOfEqualKeys(t *testing.T) {
	m := &yaml.Node{Kind: yaml.MappingNode}
	first, second := &yaml.Node{Value: "1"}, &yaml.Node{Value: "2"}
	m.Content = []*yaml.Node{{Value: "k"}, first, {Value: "k"}, second}
	b := &builder{bud: newBudget(0, time.Minute, nil)}
	if got := b.child(m, "k", false, hcl.Range{}); got != first {
		t.Fatalf("child returned %q, want the first", got.Value)
	}
	// a key made by child is found by the next call, not made twice
	n := b.child(m, "new", true, hcl.Range{})
	if n.Kind != yaml.SequenceNode || b.child(m, "new", false, hcl.Range{}) != n || len(m.Content) != 6 {
		t.Fatalf("child did not remember what it made (content %d)", len(m.Content))
	}
}

// The tokens of the lexer are charged to the one document budget.
func TestScanChargesTheBudget(t *testing.T) {
	src := []byte("x = [" + strings.Repeat("a, ", 5000) + "a]\n")
	bud := newBudget(len(src), time.Minute, nil)
	before := bud.spent
	scan(src, 64, bud)
	if bud.spent-before < 20000 {
		t.Fatalf("scan charged %d units for ~10000 tokens lexed twice", bud.spent-before)
	}
	bud = newBudget(len(src), time.Minute, nil)
	bud.left = 100
	defer func() {
		if recover() == nil {
			t.Fatal("scan finished on a budget that could not pay for its tokens")
		}
	}()
	scan(src, 64, bud)
}

// The joins of a heredoc are charged to the budget, and a heredoc whose joins
// pass maxMeld is refused by name.
func TestScanChargesTheMeld(t *testing.T) {
	small := []byte("a {\nx = <<EOT\n" + strings.Repeat("a\n", 100) + "EOT\n}\n")
	big := []byte("a {\nx = <<EOT\n" + strings.Repeat("a\n", 400) + "EOT\n}\n")
	spent := func(src []byte) int64 {
		bud := newBudget(len(src), time.Minute, nil)
		if _, why := scan(src, 32, bud); why != "" {
			t.Fatalf("refused: %s", why)
		}
		return bud.spent
	}
	// 4x the lines must cost far more than 4x the units: the joins are quadratic
	if s, b := spent(small), spent(big); b < 8*s {
		t.Errorf("meld not charged quadratically: %d units for 100 lines, %d for 400", s, b)
	}
	huge := []byte("a {\nx = <<EOT\n" + strings.Repeat("a\n", 20000) + "EOT\n}\n")
	if _, why := scan(huge, 32, nil); !strings.Contains(why, "too costly") {
		t.Errorf("a heredoc of 20000 lines: %q", why)
	}
}

// workflow.ParseNode ran on limits of its own; what is left of the document
// budget bounds them now, and a limit the caller set lower stays lower.
func TestClampBoundsTheModelByTheBudget(t *testing.T) {
	b := newBudget(0, time.Minute, nil)
	b.left = 1000
	got := b.clamp(workflow.Limits{})
	if got.MaxNodes != 1000 || got.MaxExpandedBytes != 1000 {
		t.Fatalf("clamp = %d nodes, %d bytes; want the 1000 units left", got.MaxNodes, got.MaxExpandedBytes)
	}
	got = b.clamp(workflow.Limits{MaxNodes: 10, MaxExpandedBytes: 20})
	if got.MaxNodes != 10 || got.MaxExpandedBytes != 20 {
		t.Fatalf("a lower caller limit was raised: %+v", got)
	}
	b.left = 1 << 40
	if got := b.clamp(workflow.Limits{}); got.MaxNodes != workflow.DefaultLimits().MaxNodes {
		t.Fatalf("a large budget raised the default: %d", got.MaxNodes)
	}
	b.left = 0
	if got := b.clamp(workflow.Limits{}); got.MaxNodes != 0 {
		t.Fatalf("no budget left, nodes = %d", got.MaxNodes)
	}
}

// build.go child(): a linear scan per block was not charged. Many blocks of the
// same kind under one parent must cost a bounded number of key comparisons: the
// test counts them (deterministic, under -race too) instead of timing them.
func TestChildLookupIsIndexedAndCharged(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("workflow \"w\" {\n  on \"push\" {}\n  job \"a\" {\n    runs_on = \"x\"\n")
	for i := 0; i < 11000; i++ {
		sb.WriteString("defaults{}\n")
	}
	for i := 0; i < 18000; i++ {
		sb.WriteString("step{}\n")
	}
	sb.WriteString("  }\n}\n")
	data := []byte(sb.String())
	_, bud, err := run(data, Limits{MaxTime: time.Hour})
	t.Logf("%d bytes: err=%v spent=%d units", len(data), err, bud.spent)
	if bud.spent > int64(4*len(data)) {
		t.Errorf("%d units charged for %d bytes: the lookup is charged by the scan again", bud.spent, len(data))
	}
	// a scan per block is ~29000^2/2 comparisons; an index is one per key
	if bud.probes > bud.spent {
		t.Errorf("%d key comparisons for %d units charged: work that is not charged", bud.probes, bud.spent)
	}
}
