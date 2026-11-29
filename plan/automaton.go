package plan

import (
	"encoding/json"
	"strconv"
	"strings"
)

// maskVariants adds, for each value, the forms an error text or a log line
// spells it in once it has been QUOTED (Go) or ENCODED (JSON): a quote, a
// backslash, a newline, a control byte or a non-ASCII rune becomes an escape,
// and the raw value is no longer in the text. The quoted text of the raw value
// is hidden at the source (budget.q); this is the second line.
func maskVariants(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		out = append(out, v)
		if v == "" {
			continue
		}
		bases := []string{v}
		// A value that is not UTF-8 comes back from toJSON and the encoders with
		// each bad byte as U+FFFD: that text is a base of its own.
		if r := replaceInvalid(v); r != v {
			bases = append(bases, r)
			out = append(out, r)
		}
		for _, b := range bases {
			if q := strconv.Quote(b); q[1:len(q)-1] != b {
				out = append(out, q[1:len(q)-1])
			}
			if j, err := json.Marshal(b); err == nil && string(j[1:len(j)-1]) != b {
				out = append(out, string(j[1:len(j)-1]))
			}
			// the encoder that does not escape <, > and &
			var sb strings.Builder
			enc := json.NewEncoder(&sb)
			enc.SetEscapeHTML(false)
			if enc.Encode(b) == nil {
				if j := strings.TrimSuffix(sb.String(), "\n"); len(j) >= 2 && j[1:len(j)-1] != b {
					out = append(out, j[1:len(j)-1])
				}
			}
		}
	}
	return out
}

// replaceInvalid replaces each invalid byte of s by U+FFFD, one for one (what a
// range loop and the JSON encoder do; strings.ToValidUTF8 would merge a run).
func replaceInvalid(s string) string {
	var sb strings.Builder
	for _, r := range s {
		sb.WriteRune(r)
	}
	return sb.String()
}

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
	for _, v := range maskVariants(values) {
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
