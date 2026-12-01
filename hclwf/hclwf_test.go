package hclwf

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/go-vcs/actions/workflow"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

// strip zeroes the fields that legitimately differ between two front ends:
// Size (the length of the source text) and Line (a position in it).
func strip(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			strip(v.Elem())
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			f := v.Type().Field(i)
			if f.Name == "Size" || f.Name == "Line" {
				v.Field(i).SetInt(0)
				continue
			}
			if f.IsExported() {
				strip(v.Field(i))
			}
		}
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			strip(v.Index(i))
		}
	case reflect.Map:
		for _, k := range v.MapKeys() {
			e := v.MapIndex(k)
			if e.Kind() == reflect.Pointer {
				strip(e)
			}
		}
	}
}

func read(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestEqualsYAMLModel(t *testing.T) {
	for _, name := range []string{"full", "minimal"} {
		t.Run(name, func(t *testing.T) {
			y, err := workflow.Parse(read(t, name+".yml"), workflow.Limits{})
			if err != nil {
				t.Fatal(err)
			}
			h, err := Parse(read(t, name+".hcl"), Limits{})
			if err != nil {
				t.Fatal(err)
			}
			strip(reflect.ValueOf(y))
			strip(reflect.ValueOf(h))
			if !reflect.DeepEqual(y, h) {
				t.Fatalf("models differ\nyaml: %#v\nhcl:  %#v", y, h)
			}
		})
	}
}

// TestCRLFReadsAsLF: a file checked out with CRLF line breaks is the same
// workflow, as it is for the YAML parser (this failed on Windows in CI).
func TestCRLFReadsAsLF(t *testing.T) {
	lf := read(t, "full.hcl")
	crlf := []byte(strings.ReplaceAll(string(lf), "\n", "\r\n"))
	a, err := Parse(lf, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := Parse(crlf, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	strip(reflect.ValueOf(a))
	strip(reflect.ValueOf(b))
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("models differ\nlf:   %#v\ncrlf: %#v", a, b)
	}
}

func TestShellEscapesAreLiteral(t *testing.T) {
	w, err := Parse(read(t, "full.hcl"), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	run := w.Jobs["build"].Steps[1].Run
	if !strings.Contains(run, "echo ${HOME}") || !strings.Contains(run, `"%{x}"`) {
		t.Fatalf("run = %q", run)
	}
}

func TestRefusals(t *testing.T) {
	wrap := func(job string) string {
		return `workflow "w" {
  on "push" {}
  job "j" {
    runs_on = "x"
` + job + `
  }
}`
	}
	cases := map[string]string{
		"empty":            ``,
		"two workflows":    `workflow "a" {}` + "\n" + `workflow "b" {}`,
		"top attribute":    `x = 1`,
		"no label":         `workflow {}`,
		"unknown attr":     wrap(`step { run = "x" nope = 1 }`),
		"unknown block":    wrap(`nope {}`),
		"conditional":      wrap(`step { run = a ? b : c }`),
		"arithmetic":       wrap(`step { run = 1 + 2 }`),
		"directive":        wrap(`step { run = "%{ if a }x%{ endif }" }`),
		"for":              wrap(`step { run = [for x in y : x] }`),
		"step label twice": wrap(`step "a" "b" { run = "x" }`),
		"no steps":         `workflow "w" {` + "\n" + `on "push" {}` + "\n" + `job "j" { runs_on = "x" } }`,
		"syntax":           `workflow "w" {`,
		"label count":      `workflow "w" { on {} }`,
		"bad key":          wrap(`step { run = "x" env = { (a) = "b" } }`),
		"if string":        wrap(`step { run = "x" if = "true" }`),
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			if w, err := Parse([]byte(src), Limits{}); err == nil {
				t.Fatalf("accepted: %#v", w)
			}
		})
	}
}

func TestErrorsDoNotEchoValues(t *testing.T) {
	_, err := Parse([]byte(`workflow "w" { on "push" {} job "j" { runs_on = "x" step { run = "x" SECRETVALUE = "hunter2" } } }`), Limits{})
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("err = %v", err)
	}
	long := strings.Repeat("é", 1000)
	_, err = Parse([]byte(`workflow "w" { `+long+` = 1 }`), Limits{})
	if err == nil || len(err.Error()) > 200 {
		t.Fatalf("err length %d", len(err.Error()))
	}
}

// ---- bounds ----

func TestSizeCapBeforeParse(t *testing.T) {
	lim := Limits{MaxBytes: 100}
	// not even valid HCL: the cap must answer first
	_, err := Parse([]byte(strings.Repeat("{", 101)), lim)
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("err = %v", err)
	}
}

func TestNestingBeforeParse(t *testing.T) {
	_, err := Parse([]byte(strings.Repeat("[", 65)), Limits{})
	if err == nil || !strings.Contains(err.Error(), "nested deeper") {
		t.Fatalf("err = %v", err)
	}
}

// refusal is the allow-list's answer for one document: "" when it is inside the
// subset.
func refusal(s string, max int) string { _, why := scan([]byte(s), max, nil); return why }

func TestScanSound(t *testing.T) {
	// a string of closers must not hide the brackets that follow
	closers := `"` + strings.Repeat(")", 100) + `"`
	if refusal("x = "+strings.Repeat("[", 30)+closers+strings.Repeat("[", 30), 40) == "" {
		t.Fatal("closers in a string hid 60 real brackets")
	}
	// brackets in strings, comments and heredocs are not nesting
	for _, s := range []string{
		`x = "` + strings.Repeat("(", 200) + `"`,
		"# " + strings.Repeat("(", 200),
		"// " + strings.Repeat("{", 200),
		"/* " + strings.Repeat("[", 200) + " */",
		"a {\nx = <<EOT\n" + strings.Repeat("(", 200) + "\nEOT\n}\n",
	} {
		if why := refusal(s, 32); why != "" {
			t.Fatalf("refused %.20q: %s", s, why)
		}
	}
	// interpolations nest, in strings (a heredoc may not nest at all)
	if refusal(`x = "`+strings.Repeat("${", 70), 64) == "" {
		t.Fatal("interpolation nesting not counted")
	}
	// an escaped quote does not close the string
	if why := refusal(`x = "\"`+strings.Repeat("(", 200)+`"`, 32); why != "" {
		t.Fatalf("escaped quote closed the string: %s", why)
	}
}

func TestOneBudget(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	calls, lits := 0, 0
	for _, p := range pkgs {
		for _, f := range p.Files {
			ast.Inspect(f, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "newBudget" {
						calls++
					}
				case *ast.CompositeLit:
					if id, ok := n.Type.(*ast.Ident); ok && id.Name == "budget" {
						lits++
					}
				}
				return true
			})
		}
	}
	// one call (in run) and one literal (in newBudget): no other way to a budget
	if calls != 1 || lits != 1 {
		t.Fatalf("newBudget called %d times, budget literal built %d times; want 1 and 1", calls, lits)
	}
}

func TestBudgetIsLinearInTheInput(t *testing.T) {
	a, b := newBudget(1000, time.Second, nil), newBudget(2000, time.Second, nil)
	if b.left-a.left != 1000*unitsPerByte {
		t.Fatalf("budget not k x bytes: %d", b.left-a.left)
	}
	// raising a configured limit cannot raise it: no Limits field reaches newBudget
	if got := newBudget(0, time.Second, nil).left; got != unitsFloor {
		t.Fatalf("floor = %d", got)
	}
}

func TestChargeBeforeWorkAndSticky(t *testing.T) {
	b := newBudget(0, time.Second, nil)
	if err := b.charge(unitsFloor); err != nil {
		t.Fatal(err)
	}
	if err := b.charge(1); err == nil {
		t.Fatal("charge past the budget accepted")
	}
	if err := b.charge(0); err == nil {
		t.Fatal("an overrun is not sticky")
	}
	if err := newBudget(0, time.Second, nil).charge(-1); err == nil {
		t.Fatal("negative charge accepted")
	}
}

// fakeClock moves 1 hour at every read after the first: the deadline passes
// while the work runs.
func fakeClock() func() time.Time {
	t := time.Unix(0, 0)
	n := 0
	return func() time.Time {
		if n++; n > 1 {
			t = t.Add(time.Hour)
		}
		return t
	}
}

func TestDeadlineOverrunIsAnErrorNeverALateSuccess(t *testing.T) {
	src := read(t, "full.hcl")
	if _, err := Parse(src, Limits{}); err != nil {
		t.Fatal(err)
	}
	w, err := Parse(src, Limits{MaxTime: time.Second, Now: fakeClock()})
	if err == nil || w != nil || !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("late parse returned %v, %v", w, err)
	}
}

// TestNoUnderCharging counts the work independently of the budget, by walking
// the parsed HCL tree with hclsyntax's own visitor, and asserts the budget was
// charged at least that much. The check is deterministic: units, not time.
func TestNoUnderCharging(t *testing.T) {
	docs := [][]byte{read(t, "full.hcl"), read(t, "minimal.hcl")}
	dense := "workflow \"w\" {\n on \"push\" {\n  branches = [" + strings.Repeat("\"a\",", 500) + "\"a\"]\n }\n" +
		" job \"j\" {\n  runs_on = \"x\"\n" + strings.Repeat("  step { run = \"x\" }\n", 200) + " }\n}\n"
	docs = append(docs, []byte(dense))
	for i, d := range docs {
		file, diags := hclsyntax.ParseConfig(d, "x", hcl.InitialPos)
		if diags.HasErrors() {
			t.Fatal(diags)
		}
		nodes, strBytes := 0, 0
		hclsyntax.VisitAll(file.Body.(*hclsyntax.Body), func(n hclsyntax.Node) hcl.Diagnostics {
			nodes++
			if l, ok := n.(*hclsyntax.LiteralValueExpr); ok && l.Val.Type().FriendlyName() == "string" && !l.Val.IsNull() {
				strBytes += len(l.Val.AsString())
			}
			return nil
		})
		_, bud, err := run(d, Limits{})
		if err != nil {
			t.Fatalf("doc %d: %v", i, err)
		}
		// the pre-parse charge is len(d); the walk charges the rest
		if want := int64(nodes + strBytes); bud.spent < want {
			t.Fatalf("doc %d: charged %d units for %d nodes and %d string bytes", i, bud.spent, nodes, strBytes)
		}
		if bud.spent > int64(unitsPerByte)*int64(len(d))+unitsFloor {
			t.Fatalf("doc %d: charged more than the budget", i)
		}
	}
}

// ---- bombs: each must be REFUSED, inside a bounded allocation ----

func allocated(f func()) uint64 {
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	f()
	runtime.ReadMemStats(&b)
	return b.TotalAlloc - a.TotalAlloc
}

func TestBombsAreRefused(t *testing.T) {
	old := debug.SetMemoryLimit(512 << 20)
	defer debug.SetMemoryLimit(old)
	big := func(s string) string { return strings.Repeat(s, (256<<10)/len(s)) }
	bombs := map[string]string{
		"oversize":          big("a"),
		"deep brackets":     big("["),
		"deep braces":       big("{"),
		"deep interp":       `x = "` + big("${"),
		"deep heredoc":      "x = <<E\n" + big("${"),
		"unary chain":       "x = " + big("!"),
		"negate chain":      "x = " + big("-"),
		"binary chain":      "x = " + big("1+"),
		"wide tuple":        "workflow \"w\" { on \"push\" { branches = [" + big("1,") + "] } }",
		"many blocks":       "workflow \"w\" {\n" + big("job \"a\" {}\n") + "}",
		"many steps":        "workflow \"w\" {\n on \"push\" {}\n job \"j\" {\n runs_on = \"x\"\n" + big("step { run = \"x\" }\n") + "}}",
		"long string":       "workflow \"w\" { run_name = \"" + big("a") + "\" }",
		"closers then deep": "x = \"" + big(")") + "\"" + big("["),
	}
	for name, src := range bombs {
		t.Run(name, func(t *testing.T) {
			var err error
			a := allocated(func() { _, err = Parse([]byte(src), Limits{}) })
			if err == nil {
				t.Fatal("bomb accepted")
			}
			if a > 256<<20 {
				t.Fatalf("allocated %d MiB before the refusal", a>>20)
			}
		})
	}
}
