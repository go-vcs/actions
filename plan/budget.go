package plan

import (
	"errors"
	"fmt"
	"strings"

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
	masks []string // the non-empty values to hide
}

func newBudget(opt Options) *budget {
	b := &budget{lim: opt.Limits.withDefaults(), tmpl: map[string]*expr.Template{}}
	for _, m := range opt.Mask {
		if m != "" {
			b.masks = append(b.masks, m)
		}
	}
	return b
}

// spend charges n units and refuses once the budget is spent; a negative or
// wrapping charge is a refusal too.
func (b *budget) spend(n int) error {
	if n < 0 || b.used < 0 || n > b.lim.MaxWork-b.used {
		b.used = b.lim.MaxWork + 1
		return errPlanBudget
	}
	b.used += n
	return nil
}

// template parses s once per plan; the parse is charged by its length.
func (b *budget) template(s string) (*expr.Template, error) {
	if t, ok := b.tmpl[s]; ok {
		return t, nil
	}
	if err := b.spend(len(s) + 1); err != nil {
		return nil, err
	}
	t, err := expr.ParseTemplate(s, b.lim.Expr)
	if err != nil {
		return nil, err
	}
	b.tmpl[s] = t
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
	left := b.lim.MaxWork - b.used
	if left <= 0 {
		return nil, errPlanBudget
	}
	lim := b.lim.Expr
	if lim.MaxWork <= 0 || lim.MaxWork > left {
		lim.MaxWork = left
	}
	v, err := t.Eval(&expr.Env{Contexts: c, Limits: lim, Work: &b.used})
	if err != nil {
		if b.used > b.lim.MaxWork { // the plan's budget ran out, not the evaluation's
			return nil, errPlanBudget
		}
		return nil, err
	}
	return v, nil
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
func (b *budget) contexts(opt Options) (map[string]any, error) {
	if err := b.spend(len(opt.Contexts) + 8); err != nil {
		return nil, err
	}
	return opt.contexts(), nil
}

// mask hides every masked value in s: where two of them overlap, the union of
// their spans goes, so no tail of the longer one is left.
func (b *budget) mask(s string) (string, error) {
	if len(b.masks) == 0 {
		return s, nil
	}
	for range b.masks { // one scan of s per mask; no product to overflow
		if err := b.spend(len(s)); err != nil {
			return "", err
		}
	}
	if err := b.spend(1); err != nil {
		return "", err
	}
	return maskString(b.masks, s), nil
}

func (b *budget) maskValue(v any) (any, error) { return b.maskDeep(v, 0) }

func (b *budget) maskDeep(v any, depth int) (any, error) {
	if depth > maxDepth {
		return nil, fmt.Errorf("matrix value nested deeper than %d", maxDepth)
	}
	if err := b.spend(1); err != nil {
		return nil, err
	}
	switch x := v.(type) {
	case string:
		return b.mask(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			m, err := b.maskDeep(e, depth+1)
			if err != nil {
				return nil, err
			}
			out[i] = m
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			mk, err := b.mask(k)
			if err != nil {
				return nil, err
			}
			m, err := b.maskDeep(e, depth+1)
			if err != nil {
				return nil, err
			}
			out[mk] = m
		}
		return out, nil
	}
	return v, nil
}

// text masks without charging: for the short messages of an error.
func (b *budget) text(s string) string { return maskString(b.masks, s) }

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
func maskString(masks []string, s string) string {
	var covered []bool
	for _, m := range masks {
		if m == "" {
			continue
		}
		to := 0 // what is below `to` this mask has already marked
		for i := 0; i < len(s); {
			j := strings.Index(s[i:], m)
			if j < 0 {
				break
			}
			start := i + j
			if covered == nil {
				covered = make([]bool, len(s))
			}
			end := start + len(m)
			for k := max(start, to); k < end; k++ {
				covered[k] = true
			}
			to = end
			i = start + 1
		}
	}
	if covered == nil {
		return s
	}
	var sb strings.Builder
	for i := 0; i < len(s); {
		if covered[i] {
			sb.WriteString(masked)
			for i < len(s) && covered[i] {
				i++
			}
			continue
		}
		a := i
		for i < len(s) && !covered[i] {
			i++
		}
		sb.WriteString(s[a:i])
	}
	return sb.String()
}
