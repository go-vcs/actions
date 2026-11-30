package hclwf

import (
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

// refused asserts src is refused with a message the walk wrote itself: an
// "internal error" is a recovered panic, a refusal by accident.
func refused(t *testing.T, src string) {
	t.Helper()
	// "matrix.x" stands for an expression in the position; it is replaced by
	// one that is refused wherever it is read (expressions are lowered at
	// every position, lower_test.go), so a refusal here is the position's
	w, err := Parse([]byte(ml(strings.ReplaceAll(src, "matrix.x", "a ? b : c"))), Limits{})
	if err == nil {
		t.Fatalf("accepted: %#v", w)
	}
	if strings.Contains(err.Error(), "internal error") {
		t.Fatalf("refused by a panic, not by a check: %v", err)
	}
	if strings.Contains(err.Error(), "invalid HCL") {
		t.Fatalf("refused by the HCL syntax, not by the schema: %v", err)
	}
	// the refusal must be the one written for the position, not a later one
	// that happens to catch the same document
	for marker, want := range map[string]string{
		"matrix.x":    "outside the allowed subset", // the scan refuses ?: before any position is read
		"(a) =":       "object key",
		"a${b}":       "object key",
		"[[matrix.x]": "outside the allowed subset",
		"$${{ v }}":   "would be read as an expression",
	} {
		if strings.Contains(src, marker) && !strings.Contains(err.Error(), want) {
			t.Fatalf("a document with %q is refused with %q, want a message with %q", marker, err, want)
		}
	}
}

// ml lets a test write one-line blocks: HCL wants a block with several
// attributes on several lines, so "{ " opens a line and " }" closes one, except
// inside "${{ ... }}" text, and " ; " is a newline.
func ml(s string) string {
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		switch {
		case strings.HasPrefix(s[i:], " ; "):
			sb.WriteByte('\n')
			i += 2
		case strings.HasPrefix(s[i:], "{ ") && (i == 0 || (s[i-1] != '{' && s[i-1] != '$')):
			sb.WriteString("{\n")
			i++
		case strings.HasPrefix(s[i:], " }") && (i+2 >= len(s) || s[i+2] != '}'):
			sb.WriteString("\n}")
			i++
		default:
			sb.WriteByte(s[i])
		}
	}
	return sb.String()
}

func inWorkflow(body string) string {
	return "workflow \"w\" {\n on \"push\" {}\n job \"j\" {\n runs_on = \"x\"\n step { run = \"x\" }\n" + body + "\n }\n}"
}

// TestEveryPositionRefuses puts a refusal in every block and attribute kind of
// the schema, so that an error is checked at every level it can come from.
func TestEveryPositionRefuses(t *testing.T) {
	// the rest of the workflow is valid, so a refusal comes from body alone
	wf := func(body string) string {
		return "workflow \"w\" {\n" + body + "\n on \"push\" {}\n job \"base\" {\n runs_on = \"x\"\n step { run = \"x\" }\n }\n}"
	}
	valid := wf("")
	cases := map[string]string{
		// not a workflow block
		"other block":            `job "x" {}`,
		"two workflows":          valid + "\n" + valid,
		"not workflow":           strings.Replace(valid, "workflow", "wf", 1),
		"no label":               strings.Replace(valid, ` "w"`, "", 1),
		"two labels":             strings.Replace(valid, `"w"`, `"w" "v"`, 1),
		"label with ${{":         strings.Replace(valid, `"w"`, `"$${{ x }}"`, 1),
		"workflow unknown":       wf(`nope = 1`),
		"workflow nonlit":        wf(`run_name = matrix.x`),
		"workflow env":           wf(`env = { A = matrix.x }`),
		"workflow env type":      wf(`env = "x"`),
		"workflow perms":         wf(`permissions = { contents = matrix.x }`),
		"workflow unknown block": wf(`nope {}`),
		// on
		"on two labels":     wf(`on "a" "b" {}`),
		"on unknown attr":   wf(`on "push" { nope = 1 }`),
		"on unknown block":  wf(`on "push" { nope {} }`),
		"on bad list":       wf(`on "push" { branches = [matrix.x] }`),
		"on label ${{":      wf(`on "$${{ x }}" {}`),
		"cron not list":     wf(`on "schedule" { cron = "x" }`),
		"cron bad item":     wf(`on "schedule" { cron = [matrix.x] }`),
		"cron on push":      wf(`on "push" { cron = ["* * * * *"] }`),
		"cron and branches": wf(`on "schedule" { cron = ["* * * * *"]` + "\n" + `branches = ["a"] }`),
		"input no label":    wf(`on "workflow_dispatch" { input {} }`),
		"input two labels":  wf(`on "workflow_dispatch" { input "a" "b" {} }`),
		"input unknown":     wf(`on "workflow_dispatch" { input "a" { nope = 1 } }`),
		"input unknown blk": wf(`on "workflow_dispatch" { input "a" { nope {} } }`),
		"input nonlit":      wf(`on "workflow_dispatch" { input "a" { default = matrix.x } }`),
		"input label ${{":   wf(`on "workflow_dispatch" { input "$${{ x }}" {} }`),
		// concurrency, defaults
		"concurrency label":  wf(`concurrency "x" { group = "g" }`),
		"concurrency attr":   wf(`concurrency { nope = 1 }`),
		"concurrency nonlit": wf(`concurrency { group = matrix.x }`),
		"concurrency block":  wf(`concurrency { nope {} }`),
		"defaults label":     wf(`defaults "x" {}`),
		"defaults attr":      wf(`defaults { nope = 1 }`),
		"defaults nonlit":    wf(`defaults { shell = matrix.x }`),
		// job
		"job no label":      wf(`job {}`),
		"job two labels":    wf(`job "a" "b" {}`),
		"job label ${{":     wf(`job "$${{ x }}" {}`),
		"job nonlit":        inWorkflow(`name = matrix.x`),
		"job runs_on obj":   wf(`job "j" { runs_on = { group = matrix.x } }`),
		"job needs":         inWorkflow(`needs = [matrix.x]`),
		"job if string":     inWorkflow(`if = "x"`),
		"job if null":       inWorkflow(`if = null`),
		"job env":           inWorkflow(`env = { A = matrix.x }`),
		"job env not obj":   inWorkflow(`env = ["a"]`),
		"job with":          inWorkflow(`with = { A = matrix.x }`),
		"job secrets":       inWorkflow(`secrets = { A = matrix.x }`),
		"job permissions":   inWorkflow(`permissions = { A = matrix.x }`),
		"job unknown attr":  inWorkflow(`nope = 1`),
		"job unknown block": inWorkflow(`nope {}`),
		// strategy
		"strategy label":     inWorkflow(`strategy "x" {}`),
		"strategy attr":      inWorkflow(`strategy { nope = 1 }`),
		"strategy matrix":    inWorkflow(`strategy { matrix = { os = [matrix.x] } }`),
		"strategy key":       inWorkflow(`strategy { matrix = { (a) = 1 } }`),
		"strategy key ${{":   inWorkflow(`strategy { matrix = { "$${{x}}" = 1 } }`),
		"strategy key tmpl":  inWorkflow(`strategy { matrix = { "a${b}" = 1 } }`),
		"strategy nested":    inWorkflow(`strategy { matrix = [[matrix.x]] }`),
		"strategy fail_fast": inWorkflow(`strategy { fail_fast = matrix.x }`),
		// step
		"cron item ${{":      wf(`on "schedule" { cron = ["$${{ v }}"] }`),
		"list item ${{":      wf(`on "workflow_dispatch" { input "i" { options = ["a", "$${{ v }}"] } }`),
		"map value ${{":      inWorkflow(`env = { A = "$${{ v }}" }`),
		"matrix value ${{":   inWorkflow(`strategy { matrix = { os = ["a"], x = ["$${{ v }}"] } }`),
		"matrix nested ${{":  inWorkflow(`strategy { matrix = { x = { y = "$${{ v }}" } } }`),
		"template ${{ mixed": inWorkflow(`step { run = "$${{ v }} ${github.ref}" }`),
		"step labels":        inWorkflow(`step "a" "b" { run = "x" }`),
		"step label ${{":     inWorkflow(`step "$${{ x }}" { run = "x" }`),
		"step nonlit":        inWorkflow(`step { run = matrix.x }`),
		"step ${{":           inWorkflow(`step { run = "echo $${{ x }}" }`),
		"step unknown":       inWorkflow(`step { nope = 1 }`),
		"step unknown block": inWorkflow(`step { nope {} }`),
		"step if":            inWorkflow(`step { run = "x" ; if = matrix.x }`),
		"step env":           inWorkflow(`step { run = "x" ; env = { A = matrix.x } }`),
		"step with":          inWorkflow(`step { run = "x" ; with = { A = matrix.x } }`),
		"step negate":        inWorkflow(`step { run = "x" ; timeout_minutes = !matrix.x }`),
		// container, service, credentials
		"container label":    inWorkflow(`container "x" { image = "i" }`),
		"container attr":     inWorkflow(`container { nope = 1 }`),
		"container nonlit":   inWorkflow(`container { image = matrix.x }`),
		"container block":    inWorkflow(`container { nope {} }`),
		"credentials label":  inWorkflow(`container { image = "i"` + "\n" + `credentials "x" {} }`),
		"credentials attr":   inWorkflow(`container { image = "i"` + "\n" + `credentials { nope = 1 } }`),
		"credentials nonlit": inWorkflow(`container { image = "i"` + "\n" + `credentials { username = matrix.x } }`),
		"service no label":   inWorkflow(`service { image = "i" }`),
		"service label ${{":  inWorkflow(`service "$${{ x }}" { image = "i" }`),
		"service nonlit":     inWorkflow(`service "s" { image = matrix.x }`),
		"service ports":      inWorkflow(`service "s" { image = "i"` + "\n" + `ports = [matrix.x] }`),
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) { refused(t, src) })
	}
}

// TestPositionsThatAccept is the other side of the refusals above: the same
// positions with an acceptable value.
func TestPositionsThatAccept(t *testing.T) {
	cases := map[string]string{
		"if true":       inWorkflow(`if = true`),
		"if false":      inWorkflow(`if = false`),
		"step if false": inWorkflow(`step { run = "x" ; if = false }`),
		"runs_on group": `workflow "w" {
 on "push" {}
 job "j" { runs_on = { group = "g", labels = ["a", "b"] }
 step { run = "x" } }
}`,
		"quoted key": inWorkflow(`env = { "A-B" = "x", C-D = "y" }`),
		"container":  inWorkflow(`container { image = "i"` + "\n" + `credentials { username = "u" ; password = "p" } }`),
		"service":    inWorkflow(`service "s" { image = "i" }`),
		"strategy":   inWorkflow(`strategy { matrix = { os = ["a", "b"], n = [1, 2] } ; fail_fast = false }`),
		"input": `workflow "w" {
 on "workflow_dispatch" { input "i" { default = "d" } }
 job "j" { runs_on = "x"
 step { run = "x" } }
}`,
		"cron": `workflow "w" {
 on "schedule" { cron = ["* * * * *"] }
 job "j" { runs_on = "x"
 step { run = "x" } }
}`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(ml(src)), Limits{}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestConditionIsABoolNode(t *testing.T) {
	w, err := Parse([]byte(ml(inWorkflow(`if = false`))), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if got := w.Jobs["j"].If; got != "false" {
		t.Fatalf("if = %q", got)
	}
}

// TestWalkDepthIsBoundedToo drives the walk's own depth fence, which the
// pre-scan makes unreachable through Parse: the fence is there for the day the
// two disagree.
func TestWalkDepthIsBoundedToo(t *testing.T) {
	src := []byte(ml(`workflow "w" { on "push" {} ; job "j" { runs_on = "x" ; strategy { matrix = { a = { b = ["c"] } } } } }`))
	file, diags := hclsyntax.ParseConfig(src, "t", hcl.InitialPos)
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	body := file.Body.(*hclsyntax.Body)
	walk := func(max int) (err error) {
		b := &builder{src: src, bud: newBudget(len(src), time.Minute, nil), maxDepth: max}
		defer func() {
			if r := recover(); r != nil {
				err = r.(*Error)
			}
		}()
		_, err = b.document(body)
		if b.depth != 0 {
			t.Fatalf("depth %d left after the walk", b.depth)
		}
		return err
	}
	if err := walk(6); err != nil {
		t.Fatal(err)
	}
	for max := 1; max < 6; max++ {
		err := walk(max)
		if err == nil || !strings.Contains(err.Error(), "nested deeper") {
			t.Fatalf("max %d: err = %v", max, err)
		}
	}
}

func TestBudgetOverrunUnwindsTheWalk(t *testing.T) {
	src := []byte(read(t, "full.hcl"))
	_, bud, err := run(src, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	// every smaller budget must be refused, wherever it runs out
	file, _ := hclsyntax.ParseConfig(src, "t", hcl.InitialPos)
	body := file.Body.(*hclsyntax.Body)
	pre := newBudget(len(src), time.Minute, nil) // what the scan charged before the walk
	scan(src, DefaultLimits().MaxNesting, pre)
	for left := int64(0); left < bud.spent-int64(len(src))-pre.spent; left += 7 {
		b := &builder{src: src, bud: newBudget(len(src), time.Minute, nil), maxDepth: 64}
		b.bud.left = left
		func() {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("left %d: the walk finished on a budget it could not pay", left)
				}
			}()
			b.document(body)
		}()
	}
}

// ---- budget ----

func TestClockIsReadEveryClockEveryCharges(t *testing.T) {
	calls := 0
	clk := func() time.Time {
		if calls++; calls > 1 {
			return time.Unix(0, 0).Add(time.Hour)
		}
		return time.Unix(0, 0)
	}
	b := newBudget(0, time.Second, clk)
	for i := 1; i < clockEvery; i++ {
		if err := b.charge(1); err != nil {
			t.Fatalf("charge %d: %v", i, err)
		}
	}
	if calls != 1 {
		t.Fatalf("the clock was read %d times before charge %d", calls, clockEvery)
	}
	if err := b.charge(1); err == nil || !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("charge %d: %v", clockEvery, err)
	}
}

// TestFinishCatchesWhatTheClockEveryMissed: a small document makes fewer than
// clockEvery charges, so only the last check can see the deadline pass.
func TestFinishCatchesWhatTheClockEveryMissed(t *testing.T) {
	src := read(t, "minimal.hcl")
	_, bud, err := run(src, Limits{MaxTime: time.Second, Now: fakeClock()})
	if err == nil || !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("err = %v", err)
	}
	if bud.charges >= clockEvery {
		t.Fatalf("%d charges: this document does not isolate finish", bud.charges)
	}
}

func TestInvalidWorkflowIsRefusedByTheModel(t *testing.T) {
	src := `workflow "w" {
 on "push" {}
 job "j" { runs_on = "x" }
}`
	w, err := Parse([]byte(src), Limits{})
	if err == nil || w != nil {
		t.Fatalf("a job without steps: %v, %v", w, err)
	}
}

func TestErrorText(t *testing.T) {
	if got := (&Error{Line: 3, Msg: "m"}).Error(); got != "hclwf: line 3: m" {
		t.Fatal(got)
	}
	if got := (&Error{Msg: "m"}).Error(); got != "hclwf: m" {
		t.Fatal(got)
	}
}

// ---- the allow-list scan ----

func TestScanEdges(t *testing.T) {
	cases := []struct {
		name string
		src  string
		deep bool
	}{
		{"brackets after a closed comment", "x = /* x */ [ [ [ [", true},
		{"brackets inside a comment", "x = /* [ [ [ [ [ */ [", true}, // the one real "[" is unterminated
		{"brackets inside a comment, closed", "x = /* [ [ [ [ [ */ [a]", false},
		// hclsyntax's own lexer resumes after an unterminated comment; the
		// scan reads its tokens, so it sees what the parser would see
		{"unterminated comment: hclsyntax lexes the rest", "x = [ [ [ [ /* [ [", true},
		{"single < is not a heredoc", "x = <abc\n[[[[[[", true},
		{"<< without a tag", "x = <<\n[[[[[[", true},
		{"<<- without a tag", "x = <<-\n[[[[[[", true},
		{"a heredoc hides brackets", "a {\nx = <<EOT\n[[[[[[\nEOT\n}\n", false},
		{"<< then a space", "a = << b\n[[[[[[", true},
	}
	for _, c := range cases {
		if got := refusal(c.src, 3) != ""; got != c.deep {
			t.Errorf("%s: refused = %v (%q)", c.name, got, refusal(c.src, 3))
		}
	}
}
