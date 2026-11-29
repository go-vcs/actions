package plan

import (
	"errors"
	"strings"
	"testing"

	"github.com/go-vcs/actions/workflow"
)

const boom = `"${{ fromJSON('{') }}"`

// Every field the planner evaluates refuses a runtime error, naming the field.
func TestExpandRefusesEvaluationErrors(t *testing.T) {
	for _, c := range []struct{ name, job, want string }{
		{"fail-fast", "strategy: {fail-fast: " + boom + "}", "fail-fast"},
		{"max-parallel", "strategy: {max-parallel: " + boom + "}", "max-parallel"},
		{"name", "name: " + boom, "name"},
		{"runs-on", "runs-on: " + boom, "runs-on"},
		{"continue-on-error", "continue-on-error: " + boom, "continue-on-error"},
		{"timeout-minutes", "timeout-minutes: " + boom, "timeout-minutes"},
		{"matrix", "strategy: {matrix: " + boom + "}", "job"},
		{"matrix axis", "strategy: {matrix: {a: " + boom + "}}", "job"},
		{"matrix include", "strategy: {matrix: {a: [1], include: " + boom + "}}", "job"},
		{"matrix exclude", "strategy: {matrix: {a: [1], exclude: " + boom + "}}", "job"},
	} {
		src := "on: push\njobs:\n  a:\n    steps: [{run: y}]\n    " + c.job + "\n"
		if c.name != "runs-on" {
			src += "    runs-on: x\n"
		}
		w, err := workflow.Parse([]byte(src), workflow.DefaultLimits())
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		_, err = Build(w, Options{})
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "must be") {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// A template that does not parse is refused with the parser's error, not read
// as an empty value.
func TestExpandRefusesTemplateSyntaxErrors(t *testing.T) {
	const bad = `${{ 1 +`
	// the workflow parser refuses these first, so the jobs are built by hand
	for _, c := range []struct {
		name string
		job  workflow.Job
	}{
		{"max-parallel", workflow.Job{RunsOn: []string{"x"}, Strategy: &workflow.Strategy{MaxParallel: bad}}},
		{"timeout-minutes", workflow.Job{RunsOn: []string{"x"}, TimeoutMinutes: bad}},
		{"fail-fast", workflow.Job{RunsOn: []string{"x"}, Strategy: &workflow.Strategy{FailFast: bad}}},
		{"name", workflow.Job{RunsOn: []string{"x"}, Name: bad}},
		{"runs-on", workflow.Job{RunsOn: []string{bad}}},
	} {
		j := c.job
		w := &workflow.Workflow{Jobs: map[string]*workflow.Job{"a": &j}, JobOrder: []string{"a"}}
		_, err := Build(w, Options{})
		if err == nil || !strings.Contains(err.Error(), "unterminated") {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestExpandUnknownJob(t *testing.T) {
	w := parse(t, "on: push\njobs:\n  a: {runs-on: x, steps: [{run: y}]}\n")
	if _, err := New(w, Options{}).Expand("zz", nil); err == nil || !strings.Contains(err.Error(), "unknown job") {
		t.Errorf("%v", err)
	}
	// a needs naming a job the map does not hold
	bad := &workflow.Workflow{Jobs: map[string]*workflow.Job{"a": {Needs: []string{"zz"}}}, JobOrder: []string{"a"}}
	if _, err := Build(bad, Options{}); err == nil || !strings.Contains(err.Error(), "unknown job") {
		t.Errorf("%v", err)
	}
}

func TestJobDefaults(t *testing.T) {
	w := parse(t, "on: push\njobs:\n  a:\n    runs-on: x\n    strategy: {matrix: {k: [1]}}\n    steps: [{run: y}]\n  b: {runs-on: x, steps: [{run: y}]}\n")
	p, err := Build(w, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range p.Jobs {
		if !j.FailFast || j.ContinueOnError || j.TimeoutMinutes != 360 || j.MaxParallel != 0 {
			t.Errorf("%s: %+v", j.ID, j)
		}
	}
	if p.Jobs[0].Name != "a (1)" || p.Jobs[1].Name != "b" {
		t.Errorf("names %q %q", p.Jobs[0].Name, p.Jobs[1].Name)
	}
}

func TestBoolFieldForms(t *testing.T) {
	ev := func(s string) (any, error) { return s, nil }
	for _, c := range []struct {
		in   string
		def  bool
		want bool
	}{{"", true, true}, {"", false, false}, {"true", false, true}, {"false", true, false}, {"x", false, true}, {"", true, true}} {
		got, err := boolField(c.in, c.def, ev)
		if err != nil || got != c.want {
			t.Errorf("%q %v: %v %v", c.in, c.def, got, err)
		}
	}
	// the expression is never evaluated for an empty field
	called := false
	_, _ = boolField("", true, func(string) (any, error) { called = true; return nil, nil })
	if called {
		t.Error("empty field evaluated")
	}
	sentinel := errors.New("e")
	if _, err := boolField("x", true, func(string) (any, error) { return nil, sentinel }); err != sentinel {
		t.Errorf("%v", err)
	}
	if got, _ := boolField("x", false, func(string) (any, error) { return "false", nil }); got {
		t.Error("string false is true")
	}
}

// evalMatrix passes every evaluation error and every shape error up.
func TestEvalMatrixErrors(t *testing.T) {
	sentinel := errors.New("sentinel")
	fail := func(string) (any, error) { return nil, sentinel }
	val := func(v any) func(string) (any, error) { return func(string) (any, error) { return v, nil } }
	for _, c := range []struct {
		name string
		m    *workflow.Matrix
		ev   func(string) (any, error)
		want string
	}{
		{"expr error", &workflow.Matrix{Expr: "e"}, fail, "sentinel"},
		{"expr not object", &workflow.Matrix{Expr: "e"}, val([]any{}), "must produce an object"},
		{"expr include error", &workflow.Matrix{Expr: "e"}, val(map[string]any{"include": 5.0}), "array of objects"},
		{"expr include entry", &workflow.Matrix{Expr: "e"}, val(map[string]any{"include": []any{1.0}}), "entries must be objects"},
		{"expr exclude error", &workflow.Matrix{Expr: "e"}, val(map[string]any{"exclude": "x"}), "array of objects"},
		{"expr axis", &workflow.Matrix{Expr: "e"}, val(map[string]any{"os": "x"}), "must be an array"},
		{"axis error", &workflow.Matrix{AxisOrder: []string{"a"}, AxisExprs: map[string]string{"a": "e"}}, fail, "sentinel"},
		{"axis shape", &workflow.Matrix{AxisOrder: []string{"a"}, AxisExprs: map[string]string{"a": "e"}}, val("x"), "must be an array"},
		{"include error", &workflow.Matrix{IncludeExpr: "e"}, fail, "sentinel"},
		{"include shape", &workflow.Matrix{IncludeExpr: "e"}, val("x"), "array of objects"},
		{"include entry", &workflow.Matrix{IncludeExpr: "e"}, val([]any{"x"}), "entries must be objects"},
		{"exclude error", &workflow.Matrix{ExcludeExpr: "e"}, fail, "sentinel"},
		{"exclude shape", &workflow.Matrix{ExcludeExpr: "e"}, val(1.0), "array of objects"},
	} {
		_, err := evalMatrix(c.m, c.ev, tb())
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// the happy shape of each, so a refusal is not simply unconditional
	d, err := evalMatrix(&workflow.Matrix{Expr: "e"}, val(map[string]any{
		"b": []any{1.0}, "a": []any{2.0}, "include": []any{map[string]any{"x": 1.0}}, "exclude": []any{map[string]any{"a": 2.0}},
	}), tb())
	if err != nil || strings.Join(d.order, ",") != "a,b" || len(d.include) != 1 || len(d.exclude) != 1 {
		t.Errorf("%+v %v", d, err)
	}
}

// tb is a budget as a plan has one, for the internals tested alone.
func tb() *budget { return New(&workflow.Workflow{}, Options{}).b }

func TestExpandNoJobsAndEmptyAxis(t *testing.T) {
	d := &matrixDef{axes: map[string][]any{"a": {1.0}}, order: []string{"a"}, exclude: []map[string]any{{"a": 1.0}}}
	if _, err := d.expand(10, tb()); err == nil || !strings.Contains(err.Error(), "no jobs") {
		t.Errorf("all excluded: %v", err)
	}
	if _, err := (&matrixDef{axes: map[string][]any{}}).expand(10, tb()); err == nil || !strings.Contains(err.Error(), "no jobs") {
		t.Errorf("no axes: %v", err)
	}
	d = &matrixDef{axes: map[string][]any{"a": {}}, order: []string{"a"}}
	if _, err := d.expand(10, tb()); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("empty axis: %v", err)
	}
	// an exclude entry naming a key the combination lacks does not match it
	d = &matrixDef{axes: map[string][]any{"a": {1.0}}, order: []string{"a"}, exclude: []map[string]any{{"zz": 1.0}, {"a": 2.0}}}
	if c, err := d.expand(10, tb()); err != nil || len(c) != 1 {
		t.Errorf("%v %v", c, err)
	}
}

func TestCancelledStatus(t *testing.T) {
	w := parse(t, "on: push\njobs:\n  a: {runs-on: x, steps: [{run: y}]}\n  b: {needs: a, if: cancelled(), runs-on: x, steps: [{run: y}]}\n")
	p, err := Build(w, Options{})
	if err != nil {
		t.Fatal(err)
	}
	b := p.Jobs[1]
	for r, want := range map[Result]bool{Cancelled: true, Success: false, Failure: false, Skipped: false} {
		got, err := b.ShouldRun(map[string]Result{"a": r}, nil)
		if err != nil || got != want {
			t.Errorf("cancelled() after %s: %v %v", r, got, err)
		}
	}
}

func TestShouldRunEvaluationError(t *testing.T) {
	p := New(&workflow.Workflow{}, Options{})
	j := &Job{ID: "z", If: "fromJSON('{')", plan: p}
	_, err := j.ShouldRun(nil, nil)
	if err == nil || !strings.Contains(err.Error(), "if:") {
		t.Errorf("%v", err)
	}
	j = &Job{ID: "z", If: "1 +", plan: p}
	if _, err = j.ShouldRun(nil, nil); err == nil || !strings.Contains(err.Error(), "if:") {
		t.Errorf("%v", err)
	}
}

// A bad pattern in a filter is refused wherever it is read: at parse time for
// a parsed workflow, and by Matches for one built by hand.
func TestMatchesRefusesBadPatterns(t *testing.T) {
	for _, c := range []struct {
		name, on string
		cfg      workflow.Event
		ev       Event
	}{
		{"branches-ignore", "push: {branches-ignore: ['[']}", workflow.Event{BranchesIgnore: []string{"["}}, Event{Name: "push", Ref: "refs/heads/main"}},
		{"paths", "push: {paths: ['[']}", workflow.Event{Paths: []string{"["}}, Event{Name: "push", Ref: "refs/heads/main", Files: []string{"a"}}},
		{"paths-ignore", "push: {paths-ignore: ['[']}", workflow.Event{PathsIgnore: []string{"["}}, Event{Name: "push", Ref: "refs/heads/main", Files: []string{"a"}}},
	} {
		src := "on:\n  " + c.on + "\njobs:\n  a: {runs-on: x, steps: [{run: y}]}\n"
		if _, err := workflow.Parse([]byte(src), workflow.DefaultLimits()); err == nil {
			t.Errorf("%s: the parser accepted it", c.name)
		}
		// built by hand, as onPush does: the planner still refuses it
		w := onPush(c.cfg)
		if ok, err := New(w, Options{}).Matches(c.ev); err == nil || ok {
			t.Errorf("%s: %v %v", c.name, ok, err)
		}
	}
}

func TestOptionalInputsAreNotChecked(t *testing.T) {
	w := parse(t, "on:\n  workflow_dispatch:\n    inputs:\n      n: {type: number}\n      c: {type: choice, options: [a, b]}\n      s: {}\njobs:\n  a: {runs-on: x, steps: [{run: y}]}\n")
	got, err := ResolveInputs(w, nil)
	if err != nil || got["n"] != "" || got["c"] != "" {
		t.Errorf("%v %v", got, err)
	}
	if _, err := ResolveInputs(w, map[string]string{"n": "x"}); err == nil {
		t.Error("bad number accepted")
	}
	if _, err := ResolveInputs(w, map[string]string{"c": "z"}); err == nil {
		t.Error("bad choice accepted")
	}
}
