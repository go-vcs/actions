package expr

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
)

// jsonWriter writes the two-space indented form of encoding/json (keys
// sorted, no HTML escaping) while the value is walked. The first write that
// would pass max bytes sets failed; from then on nothing is written and the
// walk stops, so the work is bounded by max whatever the value looks like
// (shared sub-values included). Callers read failed once, at the end.
type jsonWriter struct {
	buf    bytes.Buffer
	max    int
	failed bool
	visits int // calls of value, for the test that the walk stops

	// keys returns a map's keys in order; the evaluator's charges what the
	// sort costs BEFORE it sorts. A refusal is kept in err and stops the walk.
	keys func(map[string]any) ([]string, error)
	err  error
}

func (w *jsonWriter) put(s string) {
	if w.failed || w.buf.Len()+len(s) > w.max {
		w.failed = true
		return
	}
	w.buf.WriteString(s)
}

func (w *jsonWriter) nl(level int) {
	w.put("\n")
	for i := 0; i < level; i++ {
		w.put("  ")
	}
}

// plainJSONString is true when encoding/json would write s between quotes
// unchanged: printable ASCII without a quote or a backslash.
func plainJSONString(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c >= 0x7f || c == '"' || c == '\\' {
			return false
		}
	}
	return true
}

// str writes one string with encoding/json's own escaping.
func (w *jsonWriter) str(s string) {
	if w.buf.Len()+len(s)+2 > w.max {
		w.failed = true // refuse before any escaping copy is made
		return
	}
	if plainJSONString(s) {
		w.put(`"`)
		w.put(s)
		w.put(`"`)
		return
	}
	w.encoded(s)
}

// encoded writes one value with encoding/json (strings that need escaping,
// numbers).
func (w *jsonWriter) encoded(v any) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v) // only strings and finite numbers get here: it cannot fail
	w.put(strings.TrimSuffix(b.String(), "\n"))
}

// value writes v; nesting deeper than depth is written as null, NaN and the
// infinities too (neither is JSON).
func (w *jsonWriter) value(v any, depth, level int) {
	w.visits++
	if w.failed {
		return
	}
	if depth < 0 {
		w.put("null")
		return
	}
	switch x := norm(v).(type) {
	case bool:
		if x {
			w.put("true")
		} else {
			w.put("false")
		}
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			w.put("null")
		} else {
			w.encoded(x)
		}
	case string:
		w.str(x)
	case []any:
		if len(x) == 0 {
			w.put("[]")
			return
		}
		w.put("[")
		for i, e := range x {
			if i > 0 {
				w.put(",")
			}
			w.nl(level + 1)
			w.value(e, depth-1, level+1)
		}
		w.nl(level)
		w.put("]")
	case map[string]any:
		if len(x) == 0 {
			w.put("{}")
			return
		}
		ks := []string(nil)
		if w.keys != nil {
			var err error
			if ks, err = w.keys(x); err != nil {
				w.err, w.failed = err, true
				return
			}
		} else {
			ks = sortedKeys(x)
		}
		w.put("{")
		for i, k := range ks {
			if i > 0 {
				w.put(",")
			}
			w.nl(level + 1)
			w.str(k)
			w.put(": ")
			w.value(x[k], depth-1, level+1)
		}
		w.nl(level)
		w.put("}")
	default: // null
		w.put("null")
	}
}
