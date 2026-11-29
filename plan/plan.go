package plan

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/go-vcs/actions/expr"
	"github.com/go-vcs/actions/workflow"
)

// Limits bound what a plan may grow to.
type Limits struct {
	MaxMatrix int // combinations per job (GitHub: 256)
	MaxJobs   int // job instances per plan
	// MaxWork is the work of the WHOLE plan (default 16M units): template
	// parses, evaluations, strings built and values copied, however many jobs,
	// labels and combinations multiply them.
	MaxWork int
	Expr    expr.Limits
}

func (l Limits) withDefaults() Limits {
	if l.MaxWork <= 0 {
		l.MaxWork = 1 << 24
	}
	if l.MaxMatrix <= 0 {
		l.MaxMatrix = 256
	}
	if l.MaxJobs <= 0 {
		l.MaxJobs = 4096
	}
	return l
}

// Options are the inputs of a plan besides the workflow.
type Options struct {
	// Contexts feeds the expressions the planner evaluates (matrix, job name,
	// runs-on, timeouts): github, inputs, vars, needs... The secrets context is
	// never read, whatever is passed.
	Contexts map[string]any
	// Mask lists values that must not appear in a plan: every string the
	// planner evaluates has them replaced by ***, as the Actions log does.
	Mask   []string
	Limits Limits
}

const masked = "***"

func (o Options) contexts() map[string]any {
	c := make(map[string]any, len(o.Contexts)+2)
	for k, v := range o.Contexts {
		if strings.EqualFold(k, "secrets") {
			continue
		}
		c[k] = v
	}
	return c
}

func (o Options) mask(s string) string { return maskString(o.Mask, s) }

// Job is one job instance: a job of the workflow, or one combination of its
// matrix. Expression-valued fields are resolved; the steps, env and the rest
// stay with Source for the runner, which has the secrets.
type Job struct {
	ID              string         `json:"id"`
	Key             string         `json:"key"` // unique in the plan: the id, or id/index with a matrix
	Name            string         `json:"name"`
	Needs           []string       `json:"needs,omitempty"` // job ids
	Level           int            `json:"level"`           // 0: nothing to wait for
	RunsOn          []string       `json:"runs_on,omitempty"`
	RunsOnGroup     string         `json:"runs_on_group,omitempty"`
	If              string         `json:"if,omitempty"` // raw, evaluated by ShouldRun
	Matrix          map[string]any `json:"matrix,omitempty"`
	MatrixKeys      []string       `json:"matrix_keys,omitempty"`
	Index           int            `json:"index"`
	Total           int            `json:"total"`
	FailFast        bool           `json:"fail_fast"`
	MaxParallel     int            `json:"max_parallel,omitempty"` // 0: no limit
	ContinueOnError bool           `json:"continue_on_error,omitempty"`
	TimeoutMinutes  int            `json:"timeout_minutes"`
	// Deferred is set when the matrix needs outputs of other jobs that are
	// not known yet: call Expand again once they are, with needs in Contexts.
	Deferred bool          `json:"deferred,omitempty"`
	Source   *workflow.Job `json:"-"`
}

// Plan is the ordered job instances of a workflow.
type Plan struct {
	Workflow string `json:"workflow"`
	Jobs     []*Job `json:"jobs"` // dependency order, ties by declaration
}

// Build plans every job of the workflow.
func Build(w *workflow.Workflow, opt Options) (*Plan, error) {
	lim := opt.Limits.withDefaults()
	level, err := levels(w)
	if err != nil {
		return nil, err
	}
	b := newBudget(opt) // one budget for the whole workflow
	name, err := b.mask(w.Name)
	if err != nil {
		return nil, err
	}
	p := &Plan{Workflow: name}
	for _, id := range orderByLevel(w, level) {
		jobs, err := expand(w, id, opt, b)
		if err != nil {
			return nil, err
		}
		for _, j := range jobs {
			j.Level = level[id]
		}
		p.Jobs = append(p.Jobs, jobs...)
		if len(p.Jobs) > lim.MaxJobs {
			return nil, fmt.Errorf("plan has more than %d jobs", lim.MaxJobs)
		}
	}
	return p, nil
}

// levels gives each job its depth in the needs graph and rejects cycles.
func levels(w *workflow.Workflow) (map[string]int, error) {
	level := make(map[string]int, len(w.Jobs))
	state := make(map[string]int, len(w.Jobs)) // 1 visiting, 2 done
	var path []string
	var visit func(id string) error
	visit = func(id string) error {
		switch state[id] {
		case 2:
			return nil
		case 1:
			cyc := append(append([]string(nil), path...), id)
			start := 0
			for i, x := range cyc {
				if x == id {
					start = i
					break
				}
			}
			return fmt.Errorf("needs cycle: %s", strings.Join(cyc[start:], " -> "))
		}
		state[id] = 1
		path = append(path, id)
		j := w.Jobs[id]
		if j == nil {
			return fmt.Errorf("unknown job %q", id)
		}
		lv := 0
		for _, n := range j.Needs {
			if err := visit(n); err != nil {
				return err
			}
			lv = max(lv, level[n]+1)
		}
		path = path[:len(path)-1]
		state[id] = 2
		level[id] = lv
		return nil
	}
	for _, id := range w.JobOrder {
		if err := visit(id); err != nil {
			return nil, err
		}
	}
	return level, nil
}

// orderByLevel is a stable topological order: by level, then declaration.
func orderByLevel(w *workflow.Workflow, level map[string]int) []string {
	top := 0
	for _, l := range level {
		top = max(top, l)
	}
	var out []string
	for l := 0; l <= top; l++ {
		for _, id := range w.JobOrder {
			if level[id] == l {
				out = append(out, id)
			}
		}
	}
	return out
}

// Expand plans one job: its matrix combinations, with every expression-valued
// field resolved. It is the call to repeat for a Deferred job once the outputs
// it waited for are in opt.Contexts["needs"].
func Expand(w *workflow.Workflow, id string, opt Options) ([]*Job, error) {
	return expand(w, id, opt, newBudget(opt))
}

// expand is Expand under a budget the caller owns: Build gives every job the
// same one.
func expand(w *workflow.Workflow, id string, opt Options, b *budget) ([]*Job, error) {
	src := w.Jobs[id]
	if src == nil {
		return nil, fmt.Errorf("unknown job %q", id)
	}
	lim := b.lim
	base, err := b.contexts(opt)
	if err != nil {
		return nil, err
	}
	evalBase := func(s string) (any, error) { return b.eval(base, s) }

	var combos []Combo
	deferred := false
	failFast, maxParallel := true, 0
	if src.Strategy != nil && src.Strategy.Matrix != nil {
		m := src.Strategy.Matrix
		def, err := evalMatrix(m, evalBase)
		if err != nil {
			// outputs not known yet, only when the matrix READS them (parsed, not
			// searched as text) and the plan has none
			if !errors.Is(err, errPlanBudget) && base["needs"] == nil && b.readsNeeds(m) {
				deferred = true
			} else {
				return nil, b.wrap(fmt.Sprintf("job %q: ", id), err)
			}
		} else if combos, err = def.expand(lim.MaxMatrix, b.spend); err != nil {
			return nil, b.wrap(fmt.Sprintf("job %q: ", id), err)
		}
	}
	if src.Strategy != nil {
		var err error
		if failFast, err = boolField(src.Strategy.FailFast, true, evalBase); err != nil {
			return nil, b.wrap(fmt.Sprintf("job %q: fail-fast: ", id), err)
		}
		if s := src.Strategy.MaxParallel; s != "" {
			v, err := evalBase(s)
			if err != nil {
				return nil, b.wrap(fmt.Sprintf("job %q: max-parallel: ", id), err)
			}
			n, ok := v.(float64)
			if !ok && v != nil {
				n, ok = expr.ToNumber(v), true
			}
			if !ok || n != n || n < 0 || n > 65536 {
				return nil, fmt.Errorf("job %q: max-parallel must be a number between 0 and 65536", id)
			}
			maxParallel = int(n)
		}
	}
	if deferred {
		mid, err := b.mask(id)
		if err != nil {
			return nil, err
		}
		return []*Job{{ID: id, Key: id, Name: mid, Needs: src.Needs, If: src.If, Index: 0, Total: 0,
			FailFast: failFast, MaxParallel: maxParallel, TimeoutMinutes: 360, Deferred: true, Source: src}}, nil
	}
	if len(combos) == 0 {
		combos = []Combo{{}}
	}
	out := make([]*Job, 0, len(combos))
	for i, c := range combos {
		ctx, err := b.contexts(opt)
		if err != nil {
			return nil, err
		}
		var matrix any
		if len(c.Keys) > 0 {
			matrix = c.Values
		}
		ctx["matrix"] = matrix
		ctx["strategy"] = map[string]any{
			"fail-fast": failFast, "job-index": float64(i), "job-total": float64(len(combos)), "max-parallel": float64(maxParallel),
		}
		needsCost := 1
		for _, n := range src.Needs {
			needsCost += len(n) + 1
		}
		if err := b.spend(needsCost); err != nil {
			return nil, err
		}
		j := &Job{
			ID: id, Key: id, Needs: append([]string(nil), src.Needs...), If: src.If, Index: i, Total: len(combos),
			FailFast: failFast, MaxParallel: maxParallel, Source: src,
		}
		if j.RunsOnGroup, err = b.mask(src.RunsOnGroup); err != nil {
			return nil, err
		}
		if len(c.Keys) > 0 {
			j.Key = id + "/" + strconv.Itoa(i)
			mv, err := b.maskValue(c.Values)
			if err != nil {
				return nil, b.wrap(fmt.Sprintf("job %q: matrix: ", id), err)
			}
			j.Matrix, _ = mv.(map[string]any)
			j.MatrixKeys = make([]string, len(c.Keys))
			for k, key := range c.Keys {
				if j.MatrixKeys[k], err = b.mask(key); err != nil {
					return nil, err
				}
			}
		}
		ev := func(s string) (any, error) { return b.eval(ctx, s) }
		if j.Name, err = jobName(b, src, id, c, ev); err != nil {
			return nil, b.wrap(fmt.Sprintf("job %q: name: ", id), err)
		}
		for _, l := range src.RunsOn {
			v, err := ev(l)
			if err != nil {
				return nil, b.wrap(fmt.Sprintf("job %q: runs-on: ", id), err)
			}
			var vals []any
			if x, ok := v.([]any); ok {
				vals = x
			} else {
				vals = []any{v}
			}
			for _, e := range vals {
				s, err := b.mask(expr.ToString(e))
				if err != nil {
					return nil, err
				}
				j.RunsOn = append(j.RunsOn, s)
			}
		}
		if j.ContinueOnError, err = boolField(src.ContinueOnError, false, ev); err != nil {
			return nil, b.wrap(fmt.Sprintf("job %q: continue-on-error: ", id), err)
		}
		j.TimeoutMinutes = 360
		if s := src.TimeoutMinutes; s != "" {
			v, err := ev(s)
			if err != nil {
				return nil, b.wrap(fmt.Sprintf("job %q: timeout-minutes: ", id), err)
			}
			n := expr.ToNumber(v)
			if n != n || n <= 0 || n > 35791394 {
				return nil, fmt.Errorf("job %q: timeout-minutes must be a positive number", id)
			}
			j.TimeoutMinutes = int(n)
		}
		out = append(out, j)
	}
	return out, nil
}

// readsNeeds reports whether a matrix expression mentions the needs context:
// only then can a failure mean "outputs not known yet" rather than "wrong".
func (b *budget) readsNeeds(m *workflow.Matrix) bool {
	srcs := []string{m.Expr, m.IncludeExpr, m.ExcludeExpr}
	for _, e := range m.AxisExprs {
		srcs = append(srcs, e)
	}
	return b.reads("needs", srcs...)
}

func jobName(b *budget, src *workflow.Job, id string, c Combo, ev func(string) (any, error)) (string, error) {
	if src.Name != "" {
		v, err := ev(src.Name)
		if err != nil {
			return "", err
		}
		return b.mask(expr.ToString(v))
	}
	if len(c.Keys) == 0 {
		return b.mask(id)
	}
	parts := make([]string, len(c.Keys))
	total := len(id) + 3
	for i, k := range c.Keys {
		parts[i] = expr.ToString(c.Values[k])
		total += len(parts[i]) + 2
		if total > maxName {
			return "", fmt.Errorf("the default name is longer than %d bytes", maxName)
		}
	}
	if err := b.spend(total); err != nil {
		return "", err
	}
	return b.mask(id + " (" + strings.Join(parts, ", ") + ")")
}

// boolField resolves a true/false/expression field; empty gives def.
func boolField(s string, def bool, ev func(string) (any, error)) (bool, error) {
	if s == "" {
		return def, nil
	}
	switch s {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	v, err := ev(s)
	if err != nil {
		return false, err
	}
	if str, ok := v.(string); ok {
		switch str {
		case "true":
			return true, nil
		case "false":
			return false, nil
		}
	}
	return expr.Truthy(v), nil
}

// String is a deterministic one-line-per-job dump. It carries only what the
// plan carries, so it holds no secret and no masked value.
func (p *Plan) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "workflow %q\n", p.Workflow)
	for _, j := range p.Jobs {
		fmt.Fprintf(&sb, "L%d %s %q needs=%v runs-on=%v", j.Level, j.Key, j.Name, j.Needs, j.RunsOn)
		if len(j.MatrixKeys) > 0 {
			sb.WriteString(" matrix={")
			for i, k := range j.MatrixKeys {
				if i > 0 {
					sb.WriteString(", ")
				}
				fmt.Fprintf(&sb, "%s: %s", k, expr.ToString(j.Matrix[k]))
			}
			sb.WriteString("}")
		}
		if j.Deferred {
			sb.WriteString(" deferred")
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

// Result is the outcome of a job.
type Result string

const (
	Success   Result = "success"
	Failure   Result = "failure"
	Cancelled Result = "cancelled"
	Skipped   Result = "skipped"
)

type needsStatus struct{ results []Result }

func (n needsStatus) Success() bool {
	for _, r := range n.results {
		if r != Success {
			return false
		}
	}
	return true
}

func (n needsStatus) Failure() bool {
	for _, r := range n.results {
		if r == Failure {
			return true
		}
	}
	return false
}

func (n needsStatus) Cancelled() bool {
	for _, r := range n.results {
		if r == Cancelled {
			return true
		}
	}
	return false
}

// ShouldRun evaluates the job's if: against the results of the jobs it needs
// (by job id; a need without a result counts as skipped). Without an if:, the
// job runs when every need succeeded; with one, success() is implied unless it
// calls a status function. A skipped need is neither success nor failure, so
// only always() and failure()-free-of-skip conditions can run past it.
func (j *Job) ShouldRun(results map[string]Result, opt Options) (bool, error) {
	rs := make([]Result, len(j.Needs))
	for i, n := range j.Needs {
		r, ok := results[n]
		if !ok {
			r = Skipped
		}
		rs[i] = r
	}
	lim := opt.Limits.withDefaults()
	env := &expr.Env{Contexts: opt.contexts(), Status: needsStatus{rs}, Limits: lim.Expr}
	t, err := expr.ParseCondition(j.If, lim.Expr)
	if err != nil {
		return false, fmt.Errorf("job %q: if: %w", j.ID, err)
	}
	ok, err := t.EvalCondition(env)
	if err != nil {
		return false, fmt.Errorf("job %q: if: %w", j.ID, err)
	}
	return ok, nil
}
