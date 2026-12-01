package hclwf

import (
	"strings"
	"time"

	"github.com/go-vcs/actions/workflow"
)

// The work budget of one document.
//
// A document gets exactly one budget, made by newBudget from the byte length of
// the text, in Parse and nowhere else (TestOneBudget reads the source to check).
// The budget is k units per input byte plus a floor: it scales with the input
// the caller handed over, never with a configured limit, so raising a limit
// cannot raise the work a small document may cause. Every step is charged
// BEFORE it is done; an overrun is an error, and so is a deadline that passed
// while the work ran, even when the work then succeeded.

const (
	unitsPerByte = 64      // k: the walk costs about 2 units a byte; 32x headroom
	unitsFloor   = 1 << 16 // so that a tiny document is not refused over rounding
	clockEvery   = 64      // the clock is read once per this many charges
)

type budget struct {
	left     int64
	spent    int64
	charges  int
	probes   int64 // keys examined by the indexed lookup, read by the tests that bound it
	deadline time.Time
	now      func() time.Time
	over     error // sticky: the first overrun
}

func newBudget(inputBytes int, maxTime time.Duration, now func() time.Time) *budget {
	if now == nil {
		now = time.Now
	}
	return &budget{
		left:     int64(unitsPerByte)*int64(inputBytes) + unitsFloor,
		deadline: now().Add(maxTime),
		now:      now,
	}
}

// charge takes n units before the work they pay for. A negative n is refused
// (a budget is never refilled).
func (b *budget) charge(n int) error {
	if b.over != nil {
		return b.over
	}
	if n < 0 {
		b.over = &Error{Msg: "negative charge"}
		return b.over
	}
	b.spent += int64(n)
	if int64(n) > b.left {
		b.left = 0
		b.over = &Error{Msg: "work budget exhausted"}
		return b.over
	}
	b.left -= int64(n)
	if b.charges++; b.charges%clockEvery == 0 {
		return b.clock()
	}
	return nil
}

// must is charge for the walk: an overrun panics with the *Error, which run
// recovers and returns.
func (b *budget) must(n int) {
	if err := b.charge(n); err != nil {
		panic(err)
	}
}

// clamp bounds the work of workflow.ParseNode by what is left of the document
// budget: it visits one node and one byte of scalar per unit at most, so its own
// counters (MaxNodes, MaxExpandedBytes) never exceed the units remaining. A
// limit the caller set lower stays lower.
func (b *budget) clamp(l workflow.Limits) workflow.Limits {
	d := workflow.DefaultLimits()
	if l.MaxNodes <= 0 {
		l.MaxNodes = d.MaxNodes
	}
	if l.MaxExpandedBytes <= 0 {
		l.MaxExpandedBytes = d.MaxExpandedBytes
	}
	left := int(min(b.left, int64(1<<31-1)))
	l.MaxNodes = min(l.MaxNodes, left)
	l.MaxExpandedBytes = min(l.MaxExpandedBytes, left)
	return l
}

// stoppedByClamp reports whether err is the refusal of a limit that clamp
// lowered below what the caller (or the defaults) had set: the bound that
// stopped the parse is then this document's budget, not a limit of the YAML
// layer.
func stoppedByClamp(err error, asked, clamped workflow.Limits) bool {
	d := workflow.DefaultLimits()
	nodes, scalars := asked.MaxNodes, asked.MaxExpandedBytes
	if nodes <= 0 {
		nodes = d.MaxNodes
	}
	if scalars <= 0 {
		scalars = d.MaxExpandedBytes
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "YAML nodes after alias expansion"):
		return clamped.MaxNodes < nodes
	case strings.Contains(msg, "bytes of scalars after alias expansion"):
		return clamped.MaxExpandedBytes < scalars
	}
	return false
}

func (b *budget) clock() error {
	if b.over == nil && b.now().After(b.deadline) {
		b.over = &Error{Msg: "deadline exceeded"}
	}
	return b.over
}

// finish is the last check: a result produced after the deadline is not
// returned.
func (b *budget) finish() error { return b.clock() }
