// Package plan decides which workflows an event triggers and turns a parsed
// workflow into an ordered plan of job instances: filter matching, matrix
// expansion, dependency ordering and the job-level conditions. It runs nothing
// and holds no secret: secrets are never evaluated here, and any value the
// caller declares sensitive is masked in everything the plan carries.
package plan

import (
	"fmt"
	"math"
	"strings"
)

// Bounds on glob matching. A pattern or a subject over them is an error, not
// a slow match.
const (
	MaxPattern = 1024
	MaxSubject = 4096
)

type atom struct {
	kind byte   // 'l' literal, 'c' class, '*' any run without '/', 'S' any run (**)
	lit  byte   // 'l'
	set  []byte // 'c': pairs lo,hi
	neg  bool   // 'c'
	rep  byte   // 0 exactly one, '?' zero or one, '+' one or more
}

// weight is what one cell of the match table costs for this atom: a class
// tests the byte against every one of its ranges.
func (a atom) weight() int {
	if a.kind == 'c' {
		return 1 + len(a.set)/2
	}
	return 1
}

func (a atom) matches(c byte) bool {
	switch a.kind {
	case 'l':
		return c == a.lit
	case 'c':
		in := false
		for i := 0; i < len(a.set); i += 2 {
			if c >= a.set[i] && c <= a.set[i+1] {
				in = true
			}
		}
		return in != a.neg
	}
	return false
}

func compileGlob(p string) ([]atom, error) {
	if len(p) > MaxPattern {
		return nil, fmt.Errorf("glob pattern longer than %d bytes", MaxPattern)
	}
	var out []atom
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c == '*':
			if i+1 < len(p) && p[i+1] == '*' {
				i++
				out = append(out, atom{kind: 'S'})
			} else {
				out = append(out, atom{kind: '*'})
			}
		case (c == '?' || c == '+') && len(out) > 0 && (out[len(out)-1].kind == 'l' || out[len(out)-1].kind == 'c') && out[len(out)-1].rep == 0:
			out[len(out)-1].rep = c
		case c == '[':
			end := strings.IndexByte(p[i+1:], ']')
			if end < 0 {
				return nil, fmt.Errorf("glob pattern has an unclosed '['")
			}
			body := p[i+1 : i+1+end]
			a := atom{kind: 'c'}
			if strings.HasPrefix(body, "!") {
				a.neg = true
				body = body[1:]
			}
			if body == "" {
				return nil, fmt.Errorf("glob pattern has an empty class")
			}
			for k := 0; k < len(body); k++ {
				lo, hi := body[k], body[k]
				if k+2 < len(body) && body[k+1] == '-' {
					hi = body[k+2]
					k += 2
				}
				if lo > hi {
					return nil, fmt.Errorf("glob pattern has a reversed range")
				}
				a.set = append(a.set, lo, hi)
			}
			out = append(out, a)
			i += 1 + end
		case c == '\\' && i+1 < len(p):
			i++
			out = append(out, atom{kind: 'l', lit: p[i]})
		default:
			out = append(out, atom{kind: 'l', lit: c})
		}
	}
	return out, nil
}

// Glob reports whether s matches the pattern, with the GitHub filter syntax:
// * any run of characters except '/', ** any run, ? zero or one of the
// preceding character, + one or more of it, [a-z] a class, \ an escape. The
// match is linear in len(pattern)*len(s), and every cell is charged to the
// work budget of the plan.
func (p *Plan) Glob(pattern, s string) (ok bool, err error) {
	defer func() {
		if err != nil {
			ok = false
		}
	}()
	defer guard(&err)
	b, cancel := p.b.view()
	defer cancel()
	fb, err := b.forFilter([]string{pattern}, []string{s})
	if err != nil {
		return false, err
	}
	return fb.glob(pattern, s)
}

// filterK is the slack of a filter call's meter over the work its input
// determines: the match table of every (pattern, subject) pair is exactly
// weight x (len+1) cells, so the meter holds twice that and a regression that
// does more than the table says is refused.
const filterK = 2

// countLimit is the largest count this platform holds; a variable so a test can
// lower it to reach the refusal that real inputs would need gigabytes for.
var countLimit int64 = math.MaxInt

// maxFilterWork is the absolute ceiling of one filter call's meter, whatever
// the input: about a second of work. The meter is proportional to the input,
// and a small workflow multiplies it (1000 aliases of a 1 KB pattern against
// a 4 KB name cost 4.2e9 units); a call that needs more is refused up front,
// with an error, which a caller reads as "run or fail", never as "no match".
const maxFilterWork = 1 << 30

// atomsOf is the compiled form of pattern, compiled once per plan; miss tells
// the caller it paid for the compile. The compile is not charged here: it is
// linear in len(pattern) <= MaxPattern, and every caller adds it to its meter.
func (b *budget) atomsOf(pattern string) (atoms []atom, miss bool, err error) {
	b.cmu.Lock()
	atoms, ok := b.globs[pattern]
	b.cmu.Unlock()
	if ok {
		return atoms, false, nil
	}
	if atoms, err = compileGlob(pattern); err != nil {
		return nil, false, err
	}
	b.cmu.Lock()
	b.globs[pattern] = atoms
	b.cmu.Unlock()
	return atoms, true, nil
}

// forFilter is the budget of ONE filter call: a meter of its own, sized from
// what the call was given (filterK x (pattern bytes + subject bytes x pattern
// weight)), so that every legitimate input fits by construction, an attacker
// buys work only linear in the bytes sent, and nothing is taken from the
// plan's meter: whoever picks the changed files cannot starve the workflow.
// A pattern that does not compile is an error, never a "no match".
func (b *budget) forFilter(patterns, subjects []string) (*budget, error) {
	var weight, pbytes, cells int64
	for _, p := range patterns {
		p = strings.TrimPrefix(p, "!")
		atoms, _, err := b.atomsOf(p)
		if err != nil {
			return nil, err
		}
		for _, a := range atoms {
			weight += int64(a.weight())
		}
		pbytes += int64(len(p)) + 1
	}
	for _, s := range subjects {
		cells += int64(min(len(s), MaxSubject)) + 1 // a longer subject is refused, not matched
	}
	need, ok := filterNeed(pbytes, weight, cells, int64(len(patterns))*int64(len(subjects)), min(countLimit, maxFilterWork))
	if !ok {
		return nil, errPlanBudget
	}
	v := *b
	v.c = &counter{}
	v.lim.MaxWork = need
	return &v, nil
}

// filterNeed is the meter of a filter call: filterK x (pattern bytes + weight
// x subject cells + pairs) + 1024; false when it wrapped or is more than maxInt,
// what this platform counts.
func filterNeed(pbytes, weight, cells, pairs, maxInt int64) (int, bool) {
	if pbytes < 0 || weight < 0 || cells < 0 || pairs < 0 {
		return 0, false
	}
	limit := maxInt/filterK - 1024 // the sum below must stay under this
	if limit < 0 || (weight > 0 && cells > limit/weight) {
		return 0, false
	}
	sum := weight * cells // <= limit
	if pbytes > limit-sum || pairs > limit-sum-pbytes {
		return 0, false
	}
	return int(filterK*(pbytes+sum+pairs) + 1024), true
}

// glob matches under the budget: each pattern is compiled once, and a match
// is charged what it computes, class ranges included.
func (b *budget) glob(pattern, s string) (bool, error) {
	if len(s) > MaxSubject {
		return false, fmt.Errorf("glob subject longer than %d bytes", MaxSubject)
	}
	atoms, miss, err := b.atomsOf(pattern)
	if err != nil {
		return false, err
	}
	if miss {
		b.charge(len(pattern) + 1)
	}
	weight := 0
	for _, a := range atoms {
		weight += a.weight() // at most MaxPattern * (1+512)
	}
	cells := len(s) + 1
	if weight > (b.lim.MaxWork-1)/cells { // the product cannot wrap on 32 bits
		panic(stop{errPlanBudget})
	}
	b.charge(weight*cells + 1)
	return b.globMatch(atoms, s), nil
}

// globMatch fills the table row by row and looks at the deadline before each
// row: a row is at most len(s) x 513 steps, so a stopped plan stops within one
// row of work, however long the whole match would have been.
func (b *budget) globMatch(atoms []atom, s string) bool {
	m := len(s)
	cur := make([]bool, m+1)
	next := make([]bool, m+1)
	cur[0] = true
	for _, a := range atoms {
		b.alive()
		for j := range next {
			next[j] = false
		}
		switch a.kind {
		case '*', 'S':
			for j := 0; j <= m; j++ {
				if cur[j] {
					next[j] = true
				}
				if next[j] && j < m && (a.kind == 'S' || s[j] != '/') {
					next[j+1] = true
				}
			}
		default:
			for j := 0; j <= m; j++ {
				if a.rep == '?' && cur[j] {
					next[j] = true
				}
				if j < m && a.matches(s[j]) {
					if cur[j] {
						next[j+1] = true
					}
					if a.rep == '+' && next[j] {
						next[j+1] = true
					}
				}
			}
		}
		cur, next = next, cur
	}
	return cur[m]
}

// Filter applies an ordered pattern list to s: a pattern starting with '!'
// removes a previous match, a plain one adds it; the last pattern that
// matches decides. A list of only negations is an error (nothing could ever
// match), as on GitHub.
func (p *Plan) Filter(patterns []string, s string) (ok bool, err error) {
	defer func() {
		if err != nil {
			ok = false
		}
	}()
	defer guard(&err)
	b, cancel := p.b.view()
	defer cancel()
	fb, err := b.forFilter(patterns, []string{s})
	if err != nil {
		return false, err
	}
	return fb.filter(patterns, s)
}

func (m *budget) filter(patterns []string, s string) (bool, error) {
	positive := false
	for _, p := range patterns {
		if !strings.HasPrefix(p, "!") {
			positive = true
		}
	}
	if !positive && len(patterns) > 0 {
		return false, fmt.Errorf("a filter of only negated patterns can never match")
	}
	matched := false
	for _, p := range patterns {
		neg := strings.HasPrefix(p, "!")
		if neg {
			p = p[1:]
		}
		ok, err := m.glob(p, s)
		if err != nil {
			return false, err
		}
		if ok {
			matched = !neg
		}
	}
	return matched, nil
}
