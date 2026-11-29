package plan

import "github.com/go-vcs/actions/workflow"

// The entry points are methods of a Plan, which owns the work budget. These
// helpers give a test one plan of its own for a single call; nothing outside
// the tests can do that.

func Glob(pattern, s string) (bool, error) {
	return New(&workflow.Workflow{}, Options{}).Glob(pattern, s)
}

func Filter(patterns []string, s string) (bool, error) {
	return New(&workflow.Workflow{}, Options{}).Filter(patterns, s)
}

func Matches(w *workflow.Workflow, ev Event) (bool, error) {
	return New(w, Options{}).Matches(ev)
}

func Expand(w *workflow.Workflow, id string, opt Options) ([]*Job, error) {
	return New(w, opt).Expand(id, nil)
}
