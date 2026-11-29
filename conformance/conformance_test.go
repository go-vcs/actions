// Package conformance runs go-vcs/actions against act v0.2.99 (the reference
// implementation of the same languages): the same expressions, the same
// workflow files, and every disagreement must be listed in knownExpr or
// knownWorkflow with the reason, or fixed.
package conformance

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"

	"github.com/go-vcs/actions/expr"
	"github.com/go-vcs/actions/plan"
	"github.com/go-vcs/actions/workflow"
	"github.com/nektos/act/pkg/exprparser"
	"github.com/nektos/act/pkg/model"
)

// ---------------------------------------------------------------- expressions

var exprContexts = map[string]any{
	"matrix": map[string]any{
		"os": "linux", "n": float64(3), "on": true, "nil": nil,
		"list": []any{"a", "b", float64(1)}, "obj": map[string]any{"k": "v", "z": float64(2)},
	},
	"env":    map[string]any{"HOME": "/home/x", "EMPTY": ""},
	"vars":   map[string]any{"V": "val"},
	"inputs": map[string]any{"flag": true, "name": "Zed", "num": float64(2.5)},
	"needs":  map[string]any{"a": map[string]any{"result": "success", "outputs": map[string]any{"o": "[1,2]", "j": `{"a":1}`}}},
	"strategy": map[string]any{
		"fail-fast": true, "job-index": float64(0), "job-total": float64(2), "max-parallel": float64(1),
	},
}

var exprCorpus = []string{
	"1", "1.5", "-1", "0x10", "1e3", "'str'", "'it''s'", "true", "false", "null",
	"1 == 1", "1 == '1'", "'a' == 'A'", "'a' != 'b'", "null == ''", "null == 0", "0 == ''", "true == 1", "'' == false",
	"1 < 2", "'a' < 'b'", "'10' < '9'", "1 < 'x'", "null < 1", "true > false", "2 >= 2", "1 <= 0",
	"!true", "!0", "!''", "!'a'", "!null", "!!1",
	"true && 'x'", "false && 'x'", "null || 'd'", "'' || 0", "0 || ''", "1 && 2 && 3", "0 || null || false",
	"1 == 1 && 2 == 2 || 3 == 4", "(1 || 2) && 0",
	"contains('Hello', 'ell')", "contains('Hello', 'ELL')", "contains(matrix.list, 'a')", "contains(matrix.list, 1)", "contains(matrix.list, '1')",
	"contains(1234, 23)", "contains(null, '')",
	"startsWith('Hello', 'he')", "endsWith('Hello', 'LO')", "startsWith(1234, 12)",
	"format('{0}-{1}', 'a', 2)", "format('{{0}}')", "format('{0}', null)", "format('{0}{0}', 1.5)", "format('}}')", "format('{0} {1}', true, false)",
	"join(matrix.list)", "join(matrix.list, '-')", "join('abc', ',')", "join(null)",
	"toJSON(matrix.obj)", "toJSON(matrix.list)", "toJSON('x')", "toJSON(null)", "toJSON(1.5)", "toJSON(true)",
	"fromJSON('[1,2]')[1]", "fromJSON('{\"a\":{\"b\":3}}').a.b", "fromJSON('1')", "fromJSON('\"x\"')", "fromJSON('null')", "fromJSON(needs.a.outputs.o)[0]",
	"fromJSON(needs.a.outputs.j).a", "fromJSON('true')",
	"matrix.os", "matrix.n", "matrix.on", "matrix.nil", "matrix.missing", "matrix.obj.k", "matrix.obj.missing.deeper", "matrix.list[0]", "matrix.list[5]",
	"matrix['os']", "matrix.list.*", "matrix.obj.*", "matrix.OS", "MATRIX.os", "matrix.obj['K']",
	"env.HOME", "env.EMPTY", "env.NOPE", "vars.V", "inputs.flag", "inputs.name", "inputs.num",
	"needs.a.result", "needs.a.outputs.o", "needs.b.result", "strategy.fail-fast", "strategy.job-total",
	"success()", "failure()", "always()", "cancelled()",
	"1 + 1", "'a' ==", "(", ")", "matrix.", "unknownFn(1)", "contains('a')", "format()", "toJSON()", "fromJSON('{')", "fromJSON('')",
	"matrix.list[", "'unterminated", "1 2", "a b",
	"inputs.num == 2.5", "inputs.num == '2.5'", "'2.5' == inputs.num", "1.0 == 1", "'1.0' == 1", "' 1 ' == 1", "'0x1' == 1", "'1e0' == 1",
	"'abc' < 'abd'", "'B' < 'a'", "null == null", "null != null", "matrix.obj == matrix.obj", "matrix.list == matrix.list", "matrix.obj == null",
	"hashFiles('x')",
}

// knownExpr lists the expressions on which we disagree with act, and why.
// Each entry is a decision, not a bug left behind.
var knownExpr = map[string]string{
	"matrix.obj.*": "an object filter yields the array of the values (GitHub's documented object filter); act returns the object itself",
	"success()":    "act refuses a status function outside a job or step context; the planner passes the needs-derived status, and with none success() is true",
	"failure()":    "same: act has no job context here; ours is false without a failed need",
	"cancelled()":  "same, and act dereferences a nil job context and crashes; ours is false",
	"null != null": "act answers true, which contradicts null == null; GitHub's comparison is false",

	"matrix.obj == matrix.obj":   "objects compare by reference on GitHub and never equal here: false; act refuses the comparison",
	"matrix.list == matrix.list": "same for arrays: false; act refuses",
}

func normalise(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("<unmarshalable %T>", v)
	}
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

func actEval(src string) (res any, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("act crashed: %v", r)
		}
	}()
	env := &exprparser.EvaluationEnvironment{
		Env:      map[string]string{"HOME": "/home/x", "EMPTY": ""},
		Vars:     map[string]string{"V": "val"},
		Matrix:   exprContexts["matrix"].(map[string]any),
		Inputs:   exprContexts["inputs"].(map[string]any),
		Strategy: exprContexts["strategy"].(map[string]any),
		Needs:    map[string]exprparser.Needs{"a": {Result: "success", Outputs: map[string]string{"o": "[1,2]", "j": `{"a":1}`}}},
	}
	in := exprparser.NewInterpeter(env, exprparser.Config{})
	return in.Evaluate(src, exprparser.DefaultStatusCheckNone)
}

func ourEval(src string) (any, error) {
	return expr.Evaluate(src, &expr.Env{Contexts: exprContexts})
}

func TestExpressionConformance(t *testing.T) {
	var diffs []string
	agree := 0
	for _, src := range exprCorpus {
		a, aerr := actEval(src)
		o, oerr := ourEval(src)
		same := (aerr != nil && oerr != nil) || (aerr == nil && oerr == nil && reflect.DeepEqual(normalise(a), normalise(o)))
		if same {
			agree++
			if _, ok := knownExpr[src]; ok {
				t.Errorf("%q is listed as a difference but now agrees: remove the entry", src)
			}
			continue
		}
		if why, ok := knownExpr[src]; ok {
			_ = why
			continue
		}
		diffs = append(diffs, fmt.Sprintf("%-40s act=%v (%v)  ours=%v (%v)", src, normalise(a), aerr, normalise(o), oerr))
	}
	t.Logf("%d expressions, %d agree, %d differ", len(exprCorpus), agree, len(diffs))
	for _, d := range diffs {
		t.Errorf("unexplained difference: %s", d)
	}
}

// ------------------------------------------------------------------ workflows

// knownWorkflow lists the files on which we disagree with act, and why.
var knownWorkflow = map[string]string{}

// knownBothRefuse lists the corpus files that act and we both refuse (they
// compare nothing), and why.
var knownBothRefuse = map[string]string{}

func sortedCopy(s []string) []string {
	out := append([]string(nil), s...)
	sort.Strings(out)
	return out
}

func TestWorkflowConformance(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "workflows", "*.yml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no corpus: %v", err)
	}
	var diffs []string
	both, compared, deferred := 0, 0, 0
	var bothRefuse []string
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		rec := func(format string, a ...any) {
			if _, ok := knownWorkflow[filepath.Base(f)]; ok {
				return
			}
			diffs = append(diffs, filepath.Base(f)+": "+fmt.Sprintf(format, a...))
		}
		aw, aerr := model.ReadWorkflow(bytes.NewReader(data), false)
		ow, oerr := workflow.Parse(data, workflow.Limits{})
		switch {
		case aerr != nil && oerr != nil:
			// agreement, but recorded: a corpus file both refuse compares nothing,
			// so each one must be listed in knownBothRefuse with its reason
			bothRefuse = append(bothRefuse, filepath.Base(f))
			continue
		case aerr != nil:
			rec("act refuses (%v), we accept", aerr)
			continue
		case oerr != nil:
			rec("we refuse (%v), act accepts", oerr)
			continue
		}
		both++
		var aj []string
		for id := range aw.Jobs {
			aj = append(aj, id)
		}
		oj := append([]string(nil), ow.JobOrder...)
		if !reflect.DeepEqual(sortedCopy(aj), sortedCopy(oj)) {
			rec("jobs act=%v ours=%v", sortedCopy(aj), sortedCopy(oj))
			continue
		}
		var ae, oe []string
		ae = append(ae, aw.On()...)
		for k := range ow.On {
			oe = append(oe, k)
		}
		if !reflect.DeepEqual(sortedCopy(ae), sortedCopy(oe)) {
			rec("events act=%v ours=%v", sortedCopy(ae), sortedCopy(oe))
		}
		// one plan per DOCUMENT, as a caller has: its budget is shared by every
		// job, filter and condition of the workflow
		pl := plan.New(ow, plan.Options{})
		feedPlan(t, filepath.Base(f), ow, pl, rec)
		for id, aj := range aw.Jobs {
			oj := ow.Jobs[id]
			if !reflect.DeepEqual(sortedCopy(aj.Needs()), sortedCopy(oj.Needs)) {
				rec("job %s needs act=%v ours=%v", id, aj.Needs(), oj.Needs)
			}
			combos, merr := aj.GetMatrixes()
			if merr != nil || oj.Strategy == nil || oj.Strategy.Matrix == nil {
				continue
			}
			jobs, perr := pl.Expand(id, nil)
			if errors.Is(perr, plan.ErrBudget) {
				rec("job %s: the plan refused a corpus workflow: %v", id, perr)
				continue
			}
			if perr != nil || (len(jobs) == 1 && jobs[0].Deferred) {
				deferred++ // the matrix reads a context act could not read either: counted, not compared
				continue
			}
			compared++
			if len(combos) != len(jobs) {
				rec("job %s matrix act=%d combinations ours=%d", id, len(combos), len(jobs))
			}
		}
	}
	t.Logf("%d files, %d accepted by both, %d refused by both %v, %d matrices compared, %d deferred", len(files), both, len(bothRefuse), bothRefuse, compared, deferred)
	for _, n := range bothRefuse {
		if _, ok := knownBothRefuse[n]; !ok {
			t.Errorf("%s: both parsers refuse it and nothing says why (add it to knownBothRefuse, or fix the file)", n)
		}
	}
	if both == 0 || compared == 0 {
		t.Errorf("the corpus compared nothing: %d workflows, %d matrices", both, compared)
	}
	for _, d := range diffs {
		t.Errorf("unexplained difference: %s", d)
	}
}
