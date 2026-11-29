package plan

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/go-vcs/actions/workflow"
)

// Event is what happened, reduced to what trigger filters read.
type Event struct {
	Name    string   // push, pull_request, workflow_dispatch, schedule, ...
	Ref     string   // push: the pushed ref (refs/heads/x or refs/tags/x); others: the head or run ref
	BaseRef string   // pull_request*: the target branch
	Action  string   // activity type: opened, synchronize, published, ...
	Files   []string // changed paths; nil means unknown: path filters are then not evaluated
	Cron    string   // schedule: the expression that fired
}

const (
	headsPrefix = "refs/heads/"
	tagsPrefix  = "refs/tags/"

	// MaxFiles bounds the changed-file list a path filter reads (GitHub's own
	// push payload stops at 3000).
	MaxFiles = 3000
)

var defaultTypes = map[string][]string{
	"pull_request":        {"opened", "synchronize", "reopened"},
	"pull_request_target": {"opened", "synchronize", "reopened"},
}

// Matches reports whether the event triggers the workflow of the plan, with a
// meter of its own for this one workflow. A caller that matches one event
// against several workflows creates ONE EventMeter and calls MatchesIn, so that
// the event, not each workflow, is what the work is counted for. A refusal is
// never a match: the result is false whenever the error is not nil.
func (p *Plan) Matches(ev Event) (ok bool, err error) {
	m := NewEventMeter(ev, p)
	defer m.Close()
	return p.MatchesIn(m, ev)
}

// MatchesIn is Matches under the meter of the event: the filters of every
// workflow matched through the same EventMeter draw from the same units and
// stop at the same deadline. Exhausting it is an error, which a caller reads
// as run-or-fail, never as no match.
func (p *Plan) MatchesIn(m *EventMeter, ev Event) (ok bool, err error) {
	defer func() {
		if err != nil {
			ok = false
		}
	}()
	defer guard(&err)
	b, cancel := p.b.view()
	defer cancel()
	b.alive()
	return p.matches(b.withMeter(m.m), ev)
}

// MaxEventBytes bounds the event payload a filter reads: the bytes of the
// changed paths, refs and names together. A larger one is an error, so the
// work a filter does is linear in a quantity the caller has already capped.
const MaxEventBytes = 16 << 20

// eventSize is the bytes of the event, stopping once it is over MaxEventBytes.
func eventSize(ev Event) int {
	size := len(ev.Name) + len(ev.Ref) + len(ev.BaseRef) + len(ev.Action) + len(ev.Cron)
	for _, f := range ev.Files {
		if size > MaxEventBytes {
			break
		}
		size += len(f)
	}
	return size
}

func (p *Plan) matches(m *budget, ev Event) (bool, error) {
	if eventSize(ev) > MaxEventBytes {
		return false, fmt.Errorf("the event is larger than %d bytes", MaxEventBytes)
	}
	cfg, found := p.w.On[ev.Name]
	if !found {
		return false, nil
	}
	if cfg == nil {
		cfg = &workflow.Event{}
	}
	switch ev.Name {
	case "schedule":
		return hasString(normaliseAll(cfg.Crons), normaliseCron(ev.Cron)), nil
	case "workflow_dispatch", "workflow_call":
		return true, nil
	}
	types := cfg.Types
	if len(types) == 0 {
		types = defaultTypes[ev.Name]
	}
	if len(types) > 0 && ev.Action != "" && !hasString(types, ev.Action) {
		return false, nil
	}
	hasBranch := len(cfg.Branches)+len(cfg.BranchesIgnore) > 0
	hasTag := len(cfg.Tags)+len(cfg.TagsIgnore) > 0
	ref, isTag := ev.Ref, false
	if ev.Name == "pull_request" || ev.Name == "pull_request_target" {
		ref = ev.BaseRef
	}
	switch {
	case strings.HasPrefix(ref, tagsPrefix):
		ref, isTag = strings.TrimPrefix(ref, tagsPrefix), true
	default:
		ref = strings.TrimPrefix(ref, headsPrefix)
	}
	if ev.Name == "push" || ev.Name == "workflow_run" || hasBranch || hasTag {
		var ok bool
		var err error
		switch {
		case isTag && hasTag:
			ok, err = refFilter(m, cfg.Tags, cfg.TagsIgnore, ref)
		case !isTag && hasBranch:
			ok, err = refFilter(m, cfg.Branches, cfg.BranchesIgnore, ref)
		default:
			// the other kind of ref is filtered and this one is not: no run;
			// no filter at all: run
			ok = !(hasBranch || hasTag)
		}
		if err != nil || !ok {
			return false, err
		}
	}
	if isTag || ev.Files == nil || len(cfg.Paths)+len(cfg.PathsIgnore) == 0 {
		return true, nil
	}
	return pathsMatch(m, cfg, ev.Files)
}

// prepare compiles every pattern of a list, as the matches will spell it: a
// list that has a pattern that does not compile is an error whichever pattern
// would have decided, and the matches below cannot fail. trim is true for the
// lists whose '!' marks a negation, false for the ignore lists, where a '!' is
// a byte of the pattern.
func (b *budget) prepare(patterns []string, trim bool) error {
	for _, p := range patterns {
		if trim {
			p = strings.TrimPrefix(p, "!")
		}
		if _, err := b.cpatOf(p); err != nil {
			return err
		}
	}
	return nil
}

func refFilter(b *budget, pos, ignore []string, ref string) (bool, error) {
	if err := b.prepare(pos, true); err != nil {
		return false, err
	}
	if err := b.prepare(ignore, false); err != nil {
		return false, err
	}
	if len(pos) > 0 {
		return b.filter(pos, ref)
	}
	for _, p := range ignore {
		ok, err := b.glob(p, ref)
		if err != nil {
			return false, err
		}
		if ok {
			return false, nil
		}
	}
	return true, nil
}

// must is the answer of a match whose patterns and subjects have already been
// compiled and measured, so that it cannot fail; if it ever does, the plan
// stops with that error (guard returns it), never with a "no match".
func must(ok bool, err error) bool {
	if err != nil {
		panic(stop{err})
	}
	return ok
}

// pathsMatch: with paths, at least one changed file must pass the filter; with
// paths-ignore, at least one changed file must escape every pattern. An empty
// (but known) file list matches neither.
//
// GitHub documents that a diff of more than 3,000 files is cut at 3,000 and
// that the workflow then does not run if what the filter matches is not in the
// first 3,000 (workflow-syntax, on.<push|pull_request>.paths). Skipping on a
// list we were handed whole would be a silent skip, so above MaxFiles the
// filter is taken as matched, without being matched: the workflow runs.
func pathsMatch(b *budget, cfg *workflow.Event, files []string) (bool, error) {
	if len(files) > MaxFiles {
		return true, nil
	}
	// every name is checked before any is matched, so the answer does not depend
	// on the order of the changed files: [match, long] and [long, match] are both
	// an error, which a caller reads as "run or fail", never as "no match"
	for _, f := range files {
		if len(f) > MaxSubject {
			return false, fmt.Errorf("glob subject longer than %d bytes", MaxSubject)
		}
	}
	if err := b.prepare(cfg.Paths, true); err != nil {
		return false, err
	}
	if err := b.prepare(cfg.PathsIgnore, false); err != nil {
		return false, err
	}
	for _, f := range files {
		if len(cfg.Paths) > 0 {
			if must(b.filter(cfg.Paths, f)) {
				return true, nil
			}
			continue
		}
		escapes := true
		for _, p := range cfg.PathsIgnore {
			if must(b.glob(p, f)) {
				escapes = false
				break
			}
		}
		if escapes {
			return true, nil
		}
	}
	return false, nil
}

func hasString(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func normaliseCron(s string) string { return strings.Join(strings.Fields(s), " ") }

func normaliseAll(l []string) []string {
	out := make([]string, len(l))
	for i, s := range l {
		out[i] = normaliseCron(s)
	}
	return out
}

// MaxInputValue bounds one dispatch input value.
const MaxInputValue = 64 << 10

// ResolveInputs checks the values given to a workflow_dispatch against the
// declared inputs and returns them with the defaults filled in. Errors name
// the input, never its value.
func ResolveInputs(w *workflow.Workflow, given map[string]string) (map[string]string, error) {
	var decl map[string]*workflow.Input
	if ev := w.On["workflow_dispatch"]; ev != nil {
		decl = ev.Inputs
	}
	names := make([]string, 0, len(given))
	for k := range given {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		if _, ok := decl[k]; !ok {
			return nil, fmt.Errorf("input %q is not declared by the workflow", k)
		}
		if len(given[k]) > MaxInputValue {
			return nil, fmt.Errorf("input %q is larger than %d bytes", k, MaxInputValue)
		}
	}
	out := make(map[string]string, len(decl))
	for k, in := range decl {
		v, set := given[k]
		if !set {
			if in.Required && !in.HasDefault {
				return nil, fmt.Errorf("input %q is required", k)
			}
			if in.HasDefault {
				v = in.Default
			} else if in.Type == "boolean" {
				v = "false"
			}
		}
		if err := checkInput(k, in, v, set || in.HasDefault); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, nil
}

func checkInput(name string, in *workflow.Input, v string, present bool) error {
	if !present {
		return nil
	}
	switch in.Type {
	case "boolean":
		if v != "true" && v != "false" {
			return fmt.Errorf("input %q must be true or false", name)
		}
	case "number":
		if _, err := strconv.ParseFloat(v, 64); err != nil {
			return fmt.Errorf("input %q must be a number", name)
		}
	case "choice":
		if !hasString(in.Options, v) {
			return fmt.Errorf("input %q is not one of its options", name)
		}
	}
	return nil
}
