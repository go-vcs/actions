package plan

import "strings"

// automaton finds every occurrence of every masked value in one pass over the
// text (Aho-Corasick), so hiding the values of a log line costs O(len(text)
// + matches), not len(text) per value and not len(text)*len(value) per
// overlapping start.
type automaton struct {
	next    []map[byte]int32 // trie edges
	fail    []int32
	longest []int32 // longest value that ends at this state (suffix link closure)
}

// newAutomaton builds the automaton of the non-empty values. Its size is the
// total length of the values, which the caller of the plan chose.
func newAutomaton(values []string) *automaton {
	a := &automaton{next: []map[byte]int32{nil}, fail: []int32{0}, longest: []int32{0}}
	for _, v := range values {
		if v == "" {
			continue
		}
		var s int32
		for i := 0; i < len(v); i++ {
			t, ok := a.next[s][v[i]]
			if !ok {
				t = int32(len(a.next))
				if a.next[s] == nil {
					a.next[s] = map[byte]int32{}
				}
				a.next[s][v[i]] = t
				a.next = append(a.next, nil)
				a.fail = append(a.fail, 0)
				a.longest = append(a.longest, 0)
			}
			s = t
		}
		a.longest[s] = max(a.longest[s], int32(len(v)))
	}
	// breadth first: a state's failure link is shorter, so already final
	queue := make([]int32, 0, len(a.next))
	for _, t := range a.next[0] {
		queue = append(queue, t)
	}
	for len(queue) > 0 {
		s := queue[0]
		queue = queue[1:]
		for c, t := range a.next[s] {
			f := a.fail[s]
			for f != 0 {
				if _, ok := a.next[f][c]; ok {
					break
				}
				f = a.fail[f]
			}
			if g, ok := a.next[f][c]; ok && g != t {
				f = g
			} else {
				f = 0
			}
			a.fail[t] = f
			a.longest[t] = max(a.longest[t], a.longest[f])
			queue = append(queue, t)
		}
	}
	return a
}

func (a *automaton) empty() bool { return a == nil || len(a.next) == 1 }

// mask replaces every occurrence of every value by ***. The spans of all of
// them are unioned first, so overlapping or adjacent ones become one and no
// tail of a longer value is left.
func (a *automaton) mask(s string) string {
	var diff []int32 // +1 where a span starts, -1 where it ends
	var st int32
	for i := 0; i < len(s); i++ {
		c := s[i]
		for st != 0 {
			if _, ok := a.next[st][c]; ok {
				break
			}
			st = a.fail[st]
		}
		if t, ok := a.next[st][c]; ok {
			st = t
		}
		if l := int(a.longest[st]); l > 0 {
			if diff == nil {
				diff = make([]int32, len(s)+1)
			}
			diff[i+1-l]++
			diff[i+1]--
		}
	}
	if diff == nil {
		return s
	}
	var sb strings.Builder
	for i := 1; i < len(diff); i++ { // prefix sums: diff[i] > 0 is a covered byte
		diff[i] += diff[i-1]
	}
	last := 0 // start of the uncopied text
	for i := 0; i < len(s); {
		if diff[i] <= 0 {
			i++
			continue
		}
		sb.WriteString(s[last:i])
		for i < len(s) && diff[i] > 0 { // one run of covered bytes
			i++
		}
		sb.WriteString(masked)
		last = i
	}
	sb.WriteString(s[last:])
	return sb.String()
}
