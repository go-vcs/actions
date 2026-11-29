package plan

import (
	"errors"
	"fmt"
	"sort"

	"github.com/go-vcs/actions/expr"
)

// errPlanBudget is the one refusal of the work budget: it names no value.
var errPlanBudget = errors.New("plan exceeds its work budget")

// ErrBudget is the error Build and Expand return, as is, when a workflow
// costs more than Limits.MaxWork to plan.
var ErrBudget = errPlanBudget

// maxDepth bounds the nesting maskValue and the budget walk follow.
const maxDepth = 256

// maxName bounds a job name built from the matrix values of a combination.
const maxName = 64 << 10

// budget is the ONE work budget of a plan: every template parse, every
// evaluation (its expr work is added to used through Env.Work), every string
// built and every value copied is charged here, so the cost of a workflow is
// bounded by Limits.MaxWork however many jobs, labels and combinations it
// multiplies. Each template is compiled once per plan.
type budget struct {
	lim   Limits
	used  int
	tmpl  map[string]*expr.Template
	cond  map[string]*expr.Template // parsed if: conditions
	globs map[string][]atom         // compiled path and ref patterns
	ac    *automaton                // the values to hide, one scan finds them all
}

// newBudget is called by New and by nothing else: the budget of a plan is
// created once, with the plan.
func newBudget(opt Options) *budget {
	return &budget{
		lim:   opt.Limits.withDefaults(),
		tmpl:  map[string]*expr.Template{},
		cond:  map[string]*expr.Template{},
		globs: map[string][]atom{},
		ac:    newAutomaton(opt.Mask),
	}
}

// stop is the panic a refusal raises inside the planner; guard turns it back
// into the error, once, at the entry points. A refusal therefore cannot be
// dropped by a caller that forgets to look at it.
type stop struct{ err error }

// guard is deferred by every entry point that charges the budget.
func guard(err *error) {
	if r := recover(); r != nil {
		s, ok := r.(stop)
		if !ok {
			panic(r)
		}
		*err = s.err
	}
}

// spend charges n units and refuses once the budget is spent; a negative or
// wrapping charge is a refusal too, and charges nothing.
func (b *budget) spend(n int) error {
	if n < 0 || b.used < 0 || n > b.lim.MaxWork-b.used {
		return errPlanBudget
	}
	b.used += n
	return nil
}

// charge is spend that stops the plan when it refuses.
func (b *budget) charge(n int) {
	if err := b.spend(n); err != nil {
		panic(stop{err})
	}
}

// template parses s once per plan; the parse is charged by its length.
func (b *budget) template(s string) (*expr.Template, error) {
	if t, ok := b.tmpl[s]; ok {
		return t, nil
	}
	b.charge(len(s) + 1)
	t, err := expr.ParseTemplate(s, b.lim.Expr)
	if err != nil {
		return nil, err
	}
	b.tmpl[s] = t
	return t, nil
}

// condition parses an if: once per plan, charged by its length.
func (b *budget) condition(s string) (*expr.Template, error) {
	if t, ok := b.cond[s]; ok {
		return t, nil
	}
	b.charge(len(s) + 1)
	t, err := expr.ParseCondition(s, b.lim.Expr)
	if err != nil {
		return nil, err
	}
	b.cond[s] = t
	return t, nil
}

// eval evaluates the template s over the contexts c, within what the plan has
// left: the evaluation's own limit is the remainder, and its work is added to
// the plan's.
func (b *budget) eval(c map[string]any, s string) (any, error) {
	t, err := b.template(s)
	if err != nil {
		return nil, err
	}
	v, err := t.Eval(b.env(c))
	b.settled()
	return v, err
}

// env is an evaluation environment whose limit is what the plan has left, and
// whose work is added to the plan's. Nothing left is a refusal here: expr reads
// a limit of 0 as its default.
func (b *budget) env(c map[string]any) *expr.Env {
	left := b.lim.MaxWork - b.used
	if left <= 0 {
		panic(stop{errPlanBudget})
	}
	lim := b.lim.Expr
	if lim.MaxWork <= 0 || lim.MaxWork > left {
		lim.MaxWork = left
	}
	return &expr.Env{Contexts: c, Limits: lim, Work: &b.used}
}

// settled refuses once an evaluation has spent more than the plan had: the
// plan's budget ran out, not the evaluation's.
func (b *budget) settled() {
	if b.used > b.lim.MaxWork {
		panic(stop{errPlanBudget})
	}
}

// reads reports whether any of the template sources names the context.
func (b *budget) reads(name string, srcs ...string) bool {
	for _, s := range srcs {
		if s == "" {
			continue
		}
		if t, err := b.template(s); err == nil && t.Reads(name) {
			return true
		}
	}
	return false
}

// contexts is Options.contexts, charged for the copy.
func (b *budget) contexts(opt Options) map[string]any {
	b.charge(len(opt.Contexts) + 8)
	return opt.contexts()
}

// mask hides every masked value in s: where two of them overlap, the union of
// their spans goes, so no tail of the longer one is left.
func (b *budget) mask(s string) string {
	if b.ac.empty() { // nothing to hide: nothing is scanned
		b.charge(1)
		return s
	}
	b.charge(len(s) + 1) // one linear scan, whatever the number of masks
	return b.ac.mask(s)
}

func (b *budget) maskValue(v any) any { return b.maskDeep(v, 0) }

func (b *budget) maskDeep(v any, depth int) any {
	if depth > maxDepth {
		panic(stop{fmt.Errorf("matrix value nested deeper than %d", maxDepth)})
	}
	b.charge(1)
	switch x := v.(type) {
	case string:
		return b.mask(x)
	case float64, bool:
		// a number or a flag is a value too: a masked "123" must not survive as 123
		s := expr.ToString(x)
		if m := b.mask(s); m != s {
			return m
		}
		return v
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = b.maskDeep(e, depth+1)
		}
		return out
	case map[string]any:
		// keys that mask alike are one key: the order is by the MASKED form (then
		// the raw one), so which value survives never depends on a hidden key
		out := make(map[string]any, len(x))
		for _, k := range b.sortedKeys(x) {
			out[b.mask(k)] = b.maskDeep(x[k], depth+1)
		}
		return out
	}
	return v
}

// sortedKeys orders the keys of m by their masked form, ties by the raw key.
func (b *budget) sortedKeys(m map[string]any) []string {
	type kk struct{ masked, raw string }
	pairs := make([]kk, 0, len(m))
	for k := range m {
		pairs = append(pairs, kk{b.mask(k), k})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].masked != pairs[j].masked {
			return pairs[i].masked < pairs[j].masked
		}
		return pairs[i].raw < pairs[j].raw
	})
	b.charge(len(pairs) + 1)
	out := make([]string, len(pairs))
	for i, p := range pairs {
		out[i] = p.raw
	}
	return out
}

// text masks without charging: for the short messages of an error.
func (b *budget) text(s string) string { return b.ac.mask(s) }

// planError is an error whose text has been masked; it unwraps to nothing, so
// the unmasked cause is not reachable from it.
type planError struct{ msg string }

func (e *planError) Error() string { return e.msg }

// wrap makes the error "job id: what: cause", masked.
func (b *budget) wrap(prefix string, err error) error {
	if errors.Is(err, errPlanBudget) {
		return err
	}
	return &planError{b.text(prefix + err.Error())}
}

// maskString replaces every occurrence of every mask by *** : the spans of
// all of them are marked first, so overlapping or adjacent ones are one.
func maskString(masks []string, s string) string { return newAutomaton(masks).mask(s) }
