// Package plan decides which workflows an event triggers and turns a parsed
// workflow into an ordered plan of job instances: filter matching, matrix
// expansion, dependency ordering and the job-level conditions. It runs nothing
// and holds no secret: secrets are never evaluated here, and any value the
// caller declares sensitive is masked in everything the plan carries.
package plan

import (
	"fmt"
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
			if end <= 0 {
				return nil, fmt.Errorf("glob pattern has an unclosed '['")
			}
			body := p[i+1 : i+1+end]
			a := atom{kind: 'c'}
			if body[0] == '!' {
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
	return p.b.glob(pattern, s)
}

// glob matches under the plan's budget: each pattern is compiled once, and a
// match is charged what it computes, class ranges included.
func (b *budget) glob(pattern, s string) (bool, error) {
	if len(s) > MaxSubject {
		return false, fmt.Errorf("glob subject longer than %d bytes", MaxSubject)
	}
	atoms, ok := b.globs[pattern]
	if !ok {
		b.charge(len(pattern) + 1)
		var err error
		if atoms, err = compileGlob(pattern); err != nil {
			return false, err
		}
		b.globs[pattern] = atoms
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
	return globMatch(atoms, s), nil
}

func globMatch(atoms []atom, s string) bool {
	m := len(s)
	cur := make([]bool, m+1)
	next := make([]bool, m+1)
	cur[0] = true
	for _, a := range atoms {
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
	return p.b.filter(patterns, s)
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
