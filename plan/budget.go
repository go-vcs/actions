package plan

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/go-vcs/actions/expr"
)

// errPlanBudget is the one refusal of the work budget: it names no value.
var errPlanBudget = errors.New("plan exceeds its work budget")

// ErrBudget is the error Build and Expand return, as is, when a workflow
// costs more than Limits.MaxWork to plan.
var ErrBudget = errPlanBudget

// maxDepth bounds the nesting maskValue and the budget walk follow.
const maxDepth = 256

// maskWeight is the units one byte scanned for masked values costs.
const maskWeight = 8

// maxName bounds a job name built from the matrix values of a combination.
const maxName = 64 << 10

// errPlanMemory is the refusal of the retained-bytes bound; it is a budget
// refusal too (errors.Is(err, ErrBudget)).
var errPlanMemory = fmt.Errorf("%w: it would retain more than the memory bound", errPlanBudget)

// counter is the units one meter has spent; the mutex makes it safe for the
// goroutines that share a plan.
type counter struct {
	mu   sync.Mutex
	used int
}

// budget is the work budget of a plan. There are TWO kinds of meter:
//
//   - the plan's own (c), sized from the workflow: every template parse,
//     evaluation (its expr work is added through Env.Work), string built and
//     value copied while planning is charged here, so the cost of a workflow is
//     bounded by Limits.MaxWork however many jobs, labels and combinations it
//     multiplies;
//   - one meter per FILTER call (filterView), sized from what that call was
//     given: K x (pattern bytes + subject bytes x pattern weight). A filter
//     charges nothing to the plan's meter, so whoever picks the changed-file
//     list cannot spend what the workflow's own planning needs.
//
// Everything mutable is guarded: the counters by their mutex, the caches by
// cmu, so one plan can be used from many goroutines. Each template is
// compiled once per plan.
type budget struct {
	lim   Limits
	c     *counter
	total *atomic.Int64 // every unit spent through this plan, filter meters included
	ret   *atomic.Int64 // bytes the current operation keeps (jobs, matrix values)
	cmu   *sync.Mutex   // guards tmpl, cond and globs
	tmpl  map[string]*expr.Template
	cond  map[string]*expr.Template // parsed if: conditions
	globs map[string]*cpat          // compiled path and ref patterns
	fm    *meter                    // the meter of the event a filter call belongs to; nil: the plan's own
	ac    *automaton                // the values to hide, one scan finds them all
	ctx   context.Context           // the deadline: a second line of defence behind the budget
	ticks *atomic.Uint32
}

// newBudget is called by New and by nothing else: the budget of a plan is
// created once, with the plan.
func newBudget(opt Options) *budget {
	ctx := opt.Context
	if ctx == nil {
		ctx = context.Background()
	}
	return &budget{
		lim:   opt.Limits.withDefaults(),
		c:     &counter{},
		total: new(atomic.Int64),
		ret:   new(atomic.Int64),
		cmu:   new(sync.Mutex),
		tmpl:  map[string]*expr.Template{},
		cond:  map[string]*expr.Template{},
		globs: map[string]*cpat{},
		ac:    newAutomaton(opt.Mask),
		ctx:   ctx,
		ticks: new(atomic.Uint32),
	}
}

// view is the budget of one call into the plan: the same meter, caches and
// counters, with the call's own deadline (Limits.Timeout from now, or the
// plan's context, whichever is first) and its own retained-bytes count.
func (b *budget) view() (*budget, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(b.ctx, b.lim.Timeout)
	if err := ctx.Err(); err != nil { // every caller has deferred guard: a stopped plan answers at once
		cancel()
		panic(stop{fmt.Errorf("plan stopped: %w", err)})
	}
	v := *b
	v.ctx = ctx
	v.ret = new(atomic.Int64)
	return &v, cancel
}

// spent is the work spent through the plan so far, on every meter.
func (b *budget) spent() int { return int(min(b.total.Load(), math.MaxInt)) }

// tick checks the deadline every 64 charges: cheap, and never later than a
// few microseconds of work.
func (b *budget) tick() {
	if b.ticks.Add(1)&63 != 0 {
		return
	}
	if b.ctx.Err() != nil {
		panic(stop{fmt.Errorf("plan stopped: %w", context.Cause(b.ctx))})
	}
}

// retain charges the bytes an operation KEEPS (not merely allocates), and
// refuses once they pass Limits.MaxRetained: the work budget alone is a
// bound on time, not on what an accepted plan holds.
func (b *budget) retain(n int) {
	b.charge(n)
	if b.ret.Add(int64(n)) > int64(b.lim.MaxRetained) {
		panic(stop{errPlanMemory})
	}
}

// q quotes s for an error text AFTER hiding the masked values in it: quoting
// first would escape a quote, a backslash or a newline of a secret and the
// mask would no longer find it.
func (b *budget) q(s string) string { return strconv.Quote(b.text(s)) }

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
	b.c.mu.Lock()
	defer b.c.mu.Unlock()
	if n < 0 || b.c.used < 0 || n > b.lim.MaxWork-b.c.used {
		return errPlanBudget
	}
	b.c.used += n
	b.total.Add(int64(n))
	return nil
}

// charge is spend that stops the plan when it refuses, or when the deadline
// has passed.
func (b *budget) charge(n int) {
	if err := b.spend(n); err != nil {
		panic(stop{err})
	}
	if n >= bigCharge { // one charge this large is more work than 64 small ones
		b.alive()
		return
	}
	b.tick()
}

// bigCharge is the charge from which the deadline is looked at every time.
const bigCharge = 4096

// alive stops the plan when its deadline has passed or it was cancelled.
func (b *budget) alive() {
	if b.ctx.Err() != nil {
		panic(stop{fmt.Errorf("plan stopped: %w", context.Cause(b.ctx))})
	}
}

// template parses s once per plan; the parse is charged by its length.
func (b *budget) template(s string) (*expr.Template, error) {
	b.cmu.Lock()
	t, ok := b.tmpl[s]
	b.cmu.Unlock()
	if ok {
		return t, nil
	}
	b.charge(len(s) + 1)
	t, err := expr.ParseTemplate(s, b.lim.Expr)
	if err != nil {
		return nil, err
	}
	b.cmu.Lock()
	b.tmpl[s] = t
	b.cmu.Unlock()
	return t, nil
}

// condition parses an if: once per plan, charged by its length.
func (b *budget) condition(s string) (*expr.Template, error) {
	b.cmu.Lock()
	t, ok := b.cond[s]
	b.cmu.Unlock()
	if ok {
		return t, nil
	}
	b.charge(len(s) + 1)
	t, err := expr.ParseCondition(s, b.lim.Expr)
	if err != nil {
		return nil, err
	}
	b.cmu.Lock()
	b.cond[s] = t
	b.cmu.Unlock()
	return t, nil
}

// litMax is the longest text taken as its own value without an evaluation.
const litMax = 4096

// eval evaluates the template s over the contexts c, within what the plan has
// left: the evaluation's own limit is the remainder, and its work is added to
// the plan's.
func (b *budget) eval(c map[string]any, s string) (any, error) {
	t, err := b.template(s)
	if err != nil {
		return nil, err
	}
	// a text with no expression is its own value, at no work: what an
	// evaluation would return, without its environment (the plan's budget is
	// still checked, and the tick still counted)
	if lit, ok := t.Literal(); ok && len(lit) <= litMax && (b.lim.Expr.MaxResult <= 0 || len(lit) <= b.lim.Expr.MaxResult) {
		b.c.mu.Lock()
		left := b.lim.MaxWork - b.c.used
		b.c.mu.Unlock()
		if left <= 0 {
			panic(stop{errPlanBudget})
		}
		b.tick()
		return lit, nil
	}
	env := b.env(c)
	v, err := t.Eval(env)
	b.settle(env)
	return v, err
}

// env is an evaluation environment whose limit is what the plan has left, and
// whose work is counted in a local the caller hands to settle: no other
// goroutine sees the counter while the evaluation runs. Nothing left is a
// refusal here: expr reads a limit of 0 as its default.
func (b *budget) env(c map[string]any) *expr.Env {
	b.c.mu.Lock()
	left := b.lim.MaxWork - b.c.used
	b.c.mu.Unlock()
	if left <= 0 {
		panic(stop{errPlanBudget})
	}
	lim := b.lim.Expr
	if lim.MaxWork <= 0 || lim.MaxWork > left {
		lim.MaxWork = left
	}
	return &expr.Env{Contexts: c, Limits: lim, Work: new(int)}
}

// settle adds the work of an evaluation to the meter, saturating, and refuses
// once it has spent more than the plan had: the plan's budget ran out, not the
// evaluation's.
func (b *budget) settle(env *expr.Env) {
	w := *env.Work
	b.c.mu.Lock()
	over := w < 0 || b.c.used < 0 || w > math.MaxInt-b.c.used
	if over {
		b.c.used = math.MaxInt
	} else {
		b.c.used += w
	}
	over = over || b.c.used > b.lim.MaxWork
	b.c.mu.Unlock()
	b.total.Add(int64(max(w, 0)))
	if over {
		panic(stop{errPlanBudget})
	}
	b.tick()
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
	// one linear scan, whatever the number of masks: an automaton step costs
	// several times a glob cell (measured 10 ns a byte against 1 ns a unit),
	// so a byte weighs maskWeight units
	n := len(s)
	if n > (math.MaxInt-1)/maskWeight {
		panic(stop{errPlanBudget})
	}
	b.charge(maskWeight*n + 1)
	return b.ac.mask(s)
}

// maskScalarMap is maskValue for a map of scalars when nothing is masked: the
// map itself is the answer (the caller owns it), and the units charged are
// those maskDeep charges for the map, its keys and its values.
func (b *budget) maskScalarMap(m map[string]any) (map[string]any, bool) {
	if !b.ac.empty() {
		return nil, false
	}
	for _, v := range m {
		switch v.(type) {
		case string, float64, bool, nil:
		default:
			return nil, false
		}
	}
	b.charge(1)              // the map
	b.retain(48 + 48*len(m)) // its table
	b.charge(2*len(m) + 1)   // sortedKeys: a mask a key, then the sort
	for k, v := range m {
		b.retain(len(k) + 16)
		b.charge(1) // mask(k)
		b.charge(1) // the value
		switch x := v.(type) {
		case string:
			b.retain(len(x) + 16)
			b.charge(1) // mask(x)
		case float64, bool:
			b.retain(16)
			b.charge(1)
		}
	}
	return m, true
}

func (b *budget) maskValue(v any) any { return b.maskDeep(v, 0) }

func (b *budget) maskDeep(v any, depth int) any {
	if depth > maxDepth {
		panic(stop{fmt.Errorf("matrix value nested deeper than %d", maxDepth)})
	}
	b.charge(1)
	switch x := v.(type) {
	case string:
		b.retain(len(x) + 16)
		return b.mask(x)
	case float64, bool:
		// a number or a flag is a value too: a masked "123" must not survive as 123
		b.retain(16)
		if b.ac.empty() { // nothing to hide: mask would charge 1 and return the text
			b.charge(1)
			return v
		}
		s := expr.ToString(x)
		if m := b.mask(s); m != s {
			return m
		}
		return v
	case []any:
		b.retain(24 + 16*len(x))
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = b.maskDeep(e, depth+1)
		}
		return out
	case map[string]any:
		// keys that mask alike are one key: the order is by the MASKED form (then
		// the raw one), so which value survives never depends on a hidden key
		b.retain(48 + 48*len(x))
		out := make(map[string]any, len(x))
		for _, k := range b.sortedKeys(x) {
			b.retain(len(k) + 16)
			out[b.mask(k)] = b.maskDeep(x[k], depth+1)
		}
		return out
	}
	return v
}

// sortedKeys orders the keys of m by their masked form, ties by the raw key.
func (b *budget) sortedKeys(m map[string]any) []string {
	if b.ac.empty() { // nothing is masked: the masked form is the raw one
		// both charges first: a map the budget cannot pay for is refused before
		// it is copied or sorted
		b.charge(len(m)) // what mask charges for each key
		b.charge(len(m) + 1)
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		slices.Sort(out)
		return out
	}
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
	if errors.Is(err, errPlanBudget) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	return &planError{b.text(prefix + err.Error())}
}

// maskString replaces every occurrence of every mask by *** : the spans of
// all of them are marked first, so overlapping or adjacent ones are one.
func maskString(masks []string, s string) string { return newAutomaton(masks).mask(s) }
