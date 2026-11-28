package expr

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
)

// HashFiler computes hashFiles(patterns...). The library has no file
// system; the caller supplies one (or none, and the call is an error).
type HashFiler interface {
	HashFiles(patterns []string) (string, error)
}

// Status answers the status-check functions. always() needs no answer.
type Status interface {
	Success() bool
	Failure() bool
	Cancelled() bool
}

// StaticStatus is a Status with fixed answers.
type StaticStatus struct{ Succeeded, Failed, Canceled bool }

func (s StaticStatus) Success() bool   { return s.Succeeded }
func (s StaticStatus) Failure() bool   { return s.Failed }
func (s StaticStatus) Cancelled() bool { return s.Canceled }

// knownContexts are the names an expression may use as a context. One that is
// listed but absent from Env.Contexts evaluates to null; any other name is an
// error ("unavailable context").
var knownContexts = map[string]bool{
	"github": true, "env": true, "vars": true, "job": true, "jobs": true,
	"steps": true, "runner": true, "secrets": true, "strategy": true,
	"matrix": true, "needs": true, "inputs": true,
}

// Env is what an evaluation reads. Contexts maps a context name (matched
// case-insensitively) to its value.
type Env struct {
	Contexts map[string]any
	Status   Status    // nil: success() is true, failure() and cancelled() false
	Files    HashFiler // nil: hashFiles is an error
	Limits   Limits
}

// context finds a context by name, ASCII case-insensitively. The table is
// built once per evaluation (never stored in the Env, so a replaced Contexts
// map or a shared Env cannot go stale or race). When two keys differ only by
// case, the smallest key wins. Each value is normalised once, on first use.
func (ev *evaluator) context(name string) (any, bool, error) {
	if ev.ctx == nil {
		ev.ctx = make(map[string]any, len(ev.env.Contexts))
		for _, k := range sortedKeys(ev.env.Contexts) {
			lk := asciiLower(k)
			if _, dup := ev.ctx[lk]; !dup {
				ev.ctx[lk] = ev.env.Contexts[k]
			}
		}
		ev.normed = make(map[string]bool, len(ev.ctx))
	}
	lk := asciiLower(name)
	v, ok := ev.ctx[lk]
	if ok && !ev.normed[lk] {
		v = norm(v)
		ev.ctx[lk] = v
		ev.normed[lk] = true
		if m, isMap := v.(map[string]any); isMap {
			if err := ev.charge(len(m)); err != nil {
				return nil, false, err
			}
		}
	}
	return v, ok, nil
}

// errBudget is the refusal of an evaluation that has done too much work. It
// holds no value.
var errBudget = errAt(-1, "evaluation exceeds its work budget")

// charge adds n units of work and refuses once the budget is spent.
func (ev *evaluator) charge(n int) error {
	ev.work += n
	if ev.work > ev.lim.MaxWork || ev.work < 0 {
		return errBudget
	}
	return nil
}

// asciiLower folds A-Z only: one ordinal mapping for ==, <, contains,
// startsWith, endsWith and property names (no Unicode special cases).
func asciiLower(s string) string {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= 'A' && c <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if b[j] >= 'A' && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}

func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if x >= 'A' && x <= 'Z' {
			x += 'a' - 'A'
		}
		if y >= 'A' && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

// Evaluate parses and evaluates src.
func Evaluate(src string, env *Env) (any, error) {
	if env == nil {
		env = &Env{}
	}
	n, err := Parse(src, env.Limits)
	if err != nil {
		return nil, err
	}
	return Eval(n, env)
}

// Eval evaluates a parsed expression. The result is a JSON-shaped value.
func Eval(n Node, env *Env) (any, error) {
	if env == nil {
		env = &Env{}
	}
	ev := evaluator{env: env, lim: env.Limits.withDefaults()}
	v, err := ev.eval(n)
	if err != nil {
		return nil, err
	}
	return norm(v), nil
}

type evaluator struct {
	env    *Env
	lim    Limits
	work   int
	ctx    map[string]any
	normed map[string]bool
}

// chargeRecv charges the keys a property lookup may scan.
func (ev *evaluator) chargeRecv(r any) error {
	switch x := r.(type) {
	case map[string]any:
		return ev.charge(len(x))
	case filtered:
		return ev.charge(len(x))
	}
	return nil
}

func (ev *evaluator) eval(n Node) (any, error) {
	if err := ev.charge(1); err != nil {
		return nil, err
	}
	switch n := n.(type) {
	case litNode:
		return n.v, nil
	case varNode:
		v, ok, err := ev.context(n.name)
		if err != nil {
			return nil, err
		}
		if ok {
			return v, nil
		}
		if knownContexts[asciiLower(n.name)] {
			return nil, nil
		}
		return nil, errAt(n.pos, "unavailable context %q", n.name)
	case propNode:
		r, err := ev.eval(n.recv)
		if err != nil {
			return nil, err
		}
		r = normTop(r)
		if err := ev.chargeRecv(r); err != nil {
			return nil, err
		}
		return property(r, n.name), nil
	case indexNode:
		r, err := ev.eval(n.recv)
		if err != nil {
			return nil, err
		}
		i, err := ev.eval(n.idx)
		if err != nil {
			return nil, err
		}
		r = normTop(r)
		if err := ev.chargeRecv(r); err != nil {
			return nil, err
		}
		return index(r, i), nil
	case starNode:
		r, err := ev.eval(n.recv)
		if err != nil {
			return nil, err
		}
		if f, ok := r.(filtered); ok { // .*.* flattens one more level
			out := filtered{}
			for _, e := range f {
				if err := ev.charge(1); err != nil {
					return nil, err
				}
				switch y := norm(e).(type) {
				case []any:
					out = append(out, y...)
				case map[string]any:
					for _, k := range sortedKeys(y) {
						out = append(out, y[k])
					}
				}
			}
			return out, nil
		}
		switch x := norm(r).(type) {
		case []any:
			return filtered(x), nil
		case map[string]any:
			out := make(filtered, 0, len(x))
			for _, k := range sortedKeys(x) {
				out = append(out, x[k])
			}
			return out, nil
		}
		return filtered{}, nil
	case notNode:
		x, err := ev.eval(n.x)
		if err != nil {
			return nil, err
		}
		return !Truthy(x), nil
	case cmpNode:
		l, err := ev.eval(n.l)
		if err != nil {
			return nil, err
		}
		r, err := ev.eval(n.r)
		if err != nil {
			return nil, err
		}
		return compare(n.op, l, r), nil
	case logicNode:
		var last any
		for _, o := range n.ops {
			v, err := ev.eval(o)
			if err != nil {
				return nil, err
			}
			last = v
			if Truthy(v) != n.and { // && stops at a falsy value, || at a truthy one
				return v, nil
			}
		}
		return last, nil
	case callNode:
		return ev.call(n)
	}
	return nil, errAt(-1, "unknown node")
}

func sortedKeys(m map[string]any) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

func compare(op string, l, r any) bool {
	switch op {
	case "==":
		return Equal(l, r)
	case "!=":
		return !Equal(l, r)
	}
	c, ok := compareOrdered(l, r)
	if !ok {
		return false
	}
	switch op {
	case "<":
		return c < 0
	case "<=":
		return c <= 0
	case ">":
		return c > 0
	}
	return c >= 0
}

// property reads recv.name: objects case-insensitively, a filtered array maps
// over its elements, anything else is null.
func property(recv any, name string) any {
	if f, ok := recv.(filtered); ok {
		out := make(filtered, 0, len(f))
		for _, e := range f {
			out = append(out, property(norm(e), name))
		}
		return out
	}
	m, _ := norm(recv).(map[string]any) // a nil map reads as empty
	if v, ok := m[name]; ok {
		return v
	}
	// No exact key: the ASCII case-insensitive matches are ranked by key and
	// the smallest wins, so the answer never depends on map order.
	var best string
	var val any
	found := false
	for k, v := range m {
		if asciiEqualFold(k, name) && (!found || k < best) {
			best, val, found = k, v, true
		}
	}
	return val
}

// normTop normalises a receiver, leaving the `.*` filter result as it is.
func normTop(r any) any {
	if f, ok := r.(filtered); ok {
		return f
	}
	return norm(r)
}

func index(recv, idx any) any {
	switch i := norm(idx).(type) {
	case string:
		return property(recv, i)
	case float64:
		var arr []any
		switch r := recv.(type) {
		case filtered:
			arr = r
		default:
			arr, _ = norm(recv).([]any)
		}
		if arr == nil || math.IsNaN(i) || i < 0 || i >= float64(len(arr)) {
			return nil
		}
		return arr[int(i)]
	}
	return nil
}

func (ev *evaluator) call(n callNode) (any, error) {
	args := make([]any, len(n.args))
	for i, a := range n.args {
		v, err := ev.eval(a)
		if err != nil {
			return nil, err
		}
		args[i] = v
	}
	switch n.name {
	case "success":
		if ev.env.Status == nil {
			return true, nil
		}
		return ev.env.Status.Success(), nil
	case "failure":
		return ev.env.Status != nil && ev.env.Status.Failure(), nil
	case "cancelled":
		return ev.env.Status != nil && ev.env.Status.Cancelled(), nil
	case "always":
		return true, nil
	case "contains":
		return contains(args[0], args[1]), nil
	case "startswith":
		if !isScalar(args[0]) || !isScalar(args[1]) {
			return false, nil
		}
		return strings.HasPrefix(asciiLower(ToString(args[0])), asciiLower(ToString(args[1]))), nil
	case "endswith":
		if !isScalar(args[0]) || !isScalar(args[1]) {
			return false, nil
		}
		return strings.HasSuffix(asciiLower(ToString(args[0])), asciiLower(ToString(args[1]))), nil
	case "format":
		return ev.format(n, args)
	case "join":
		return ev.join(n, args)
	case "tojson":
		return ev.toJSON(n, args[0])
	case "fromjson":
		return ev.fromJSON(n, args[0])
	case "hashfiles":
		if ev.env.Files == nil {
			return nil, errAt(n.pos, "hashFiles is not available")
		}
		pats := make([]string, len(args))
		for i, a := range args {
			s, ok := norm(a).(string)
			if !ok {
				return nil, errAt(n.pos, "hashFiles takes string patterns")
			}
			pats[i] = s
		}
		h, err := ev.env.Files.HashFiles(pats)
		if err != nil {
			return nil, errAt(n.pos, "hashFiles failed")
		}
		return h, nil
	}
	return nil, errAt(n.pos, "unknown function %q", n.name)
}

func contains(search, item any) bool {
	switch s := norm(search).(type) {
	case []any:
		for _, e := range s {
			if Equal(e, item) {
				return true
			}
		}
		return false
	case map[string]any:
		return false
	}
	if !isScalar(search) || !isScalar(item) {
		return false
	}
	return strings.Contains(asciiLower(ToString(search)), asciiLower(ToString(item)))
}

// isScalar is true for null, booleans, numbers and strings: the values the
// string functions compare as text. Arrays and objects are never text.
func isScalar(v any) bool {
	switch norm(v).(type) {
	case nil, bool, float64, string:
		return true
	}
	return false
}

func (ev *evaluator) tooBig(n callNode, size int) error {
	if size > ev.lim.MaxResult {
		return errAt(n.pos, "%s result larger than %d bytes", n.name, ev.lim.MaxResult)
	}
	return nil
}

func (ev *evaluator) format(n callNode, args []any) (any, error) {
	f := ToString(args[0])
	rest := args[1:]
	var sb strings.Builder
	for i := 0; i < len(f); i++ {
		switch c := f[i]; c {
		case '{':
			if i+1 < len(f) && f[i+1] == '{' {
				sb.WriteByte('{')
				i++
				continue
			}
			j := strings.IndexByte(f[i:], '}')
			if j < 0 {
				return nil, errAt(n.pos, "format: unclosed '{'")
			}
			// Only the digits 0-9 make an index; the text between the braces
			// can come from a secret, so no error ever repeats it.
			ph := f[i+1 : i+j]
			idx, err := strconv.Atoi(ph)
			if err != nil || ph == "" || strings.Trim(ph, "0123456789") != "" {
				return nil, errAt(n.pos, "format: invalid placeholder")
			}
			if idx >= len(rest) {
				return nil, errAt(n.pos, "format: a placeholder has no argument")
			}
			sb.WriteString(ToString(rest[idx]))
			i += j
		case '}':
			if i+1 < len(f) && f[i+1] == '}' {
				sb.WriteByte('}')
				i++
				continue
			}
			return nil, errAt(n.pos, "format: '}' without '{'")
		default:
			sb.WriteByte(c)
		}
		if err := ev.tooBig(n, sb.Len()); err != nil {
			return nil, err
		}
	}
	if err := ev.charge(sb.Len()); err != nil {
		return nil, err
	}
	return sb.String(), nil
}

func (ev *evaluator) join(n callNode, args []any) (any, error) {
	sep := ","
	if len(args) == 2 {
		sep = ToString(args[1])
	}
	arr, ok := norm(args[0]).([]any)
	if !ok {
		return ToString(args[0]), nil
	}
	if err := ev.charge(len(arr)); err != nil {
		return nil, err
	}
	var sb strings.Builder
	for i, e := range arr {
		if i > 0 {
			sb.WriteString(sep)
		}
		sb.WriteString(ToString(e))
		if err := ev.tooBig(n, sb.Len()); err != nil {
			return nil, err
		}
	}
	if err := ev.charge(sb.Len()); err != nil {
		return nil, err
	}
	return sb.String(), nil
}

func (ev *evaluator) toJSON(n callNode, v any) (any, error) {
	// The output is written as the value is walked and the walk stops at the
	// first byte over the bound, so the work is bounded by MaxResult whatever
	// the value (shared sub-values included) looks like.
	w := &jsonWriter{max: ev.lim.MaxResult}
	if err := w.value(v, ev.lim.MaxJSONDepth*4, 0); err != nil {
		return nil, errAt(n.pos, "toJSON: value too large or not encodable")
	}
	if err := ev.charge(w.buf.Len()); err != nil {
		return nil, err
	}
	return w.buf.String(), nil
}

// jsonWriter writes the two-space indented form of encoding/json (keys
// sorted, no HTML escaping), refusing as soon as max bytes are passed.
type jsonWriter struct {
	buf bytes.Buffer
	max int
}

var errJSONTooBig = io.ErrShortWrite

func (w *jsonWriter) put(s string) error {
	if w.buf.Len()+len(s) > w.max {
		return errJSONTooBig
	}
	w.buf.WriteString(s)
	return nil
}

func (w *jsonWriter) nl(level int) error {
	if w.buf.Len()+1+2*level > w.max {
		return errJSONTooBig
	}
	w.buf.WriteByte('\n')
	for i := 0; i < level; i++ {
		w.buf.WriteString("  ")
	}
	return nil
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

// scalar encodes one string or number with encoding/json's own rules.
func (w *jsonWriter) scalar(v any) error {
	switch x := v.(type) {
	case string:
		if w.buf.Len()+len(x)+2 > w.max {
			return errJSONTooBig // refuse before any escaping copy is made
		}
		if plainJSONString(x) {
			w.buf.WriteByte('"')
			w.buf.WriteString(x)
			w.buf.WriteByte('"')
			return nil
		}
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1e15 && !(x == 0 && math.Signbit(x)) {
			return w.put(strconv.FormatInt(int64(x), 10))
		}
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	return w.put(strings.TrimSuffix(b.String(), "\n"))
}

// value writes v; nesting deeper than depth is written as null, NaN and the
// infinities too (neither is JSON).
func (w *jsonWriter) value(v any, depth, level int) error {
	if depth < 0 {
		return w.put("null")
	}
	switch x := norm(v).(type) {
	case nil:
		return w.put("null")
	case bool:
		if x {
			return w.put("true")
		}
		return w.put("false")
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return w.put("null")
		}
		return w.scalar(x)
	case string:
		return w.scalar(x)
	case []any:
		if len(x) == 0 {
			return w.put("[]")
		}
		if err := w.put("["); err != nil {
			return err
		}
		for i, e := range x {
			if i > 0 {
				if err := w.put(","); err != nil {
					return err
				}
			}
			if err := w.nl(level + 1); err != nil {
				return err
			}
			if err := w.value(e, depth-1, level+1); err != nil {
				return err
			}
		}
		if err := w.nl(level); err != nil {
			return err
		}
		return w.put("]")
	case map[string]any:
		if len(x) == 0 {
			return w.put("{}")
		}
		if err := w.put("{"); err != nil {
			return err
		}
		for i, k := range sortedKeys(x) {
			if i > 0 {
				if err := w.put(","); err != nil {
					return err
				}
			}
			if err := w.nl(level + 1); err != nil {
				return err
			}
			if err := w.scalar(k); err != nil {
				return err
			}
			if err := w.put(": "); err != nil {
				return err
			}
			if err := w.value(x[k], depth-1, level+1); err != nil {
				return err
			}
		}
		if err := w.nl(level); err != nil {
			return err
		}
		return w.put("}")
	}
	return w.put("null")
}

func (ev *evaluator) fromJSON(n callNode, v any) (any, error) {
	s, ok := norm(v).(string)
	if !ok {
		return nil, errAt(n.pos, "fromJSON takes a string")
	}
	out, err := DecodeJSON([]byte(s), ev.lim)
	if err != nil {
		return nil, errAt(n.pos, "fromJSON: %s", err.Error())
	}
	return out, nil
}

// DecodeJSON decodes untrusted JSON under the size, depth and node bounds of
// lim. Its errors never contain the input.
func DecodeJSON(b []byte, lim Limits) (any, error) {
	lim = lim.withDefaults()
	if len(b) > lim.MaxJSONBytes {
		return nil, &jsonErr{"input larger than " + strconv.Itoa(lim.MaxJSONBytes) + " bytes"}
	}
	// Pre-scan: depth and node count, before anything is allocated.
	dec := json.NewDecoder(bytes.NewReader(b))
	depth, nodes := 0, 0
	for {
		t, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, &jsonErr{"invalid JSON"}
		}
		nodes++
		if nodes > lim.MaxJSONNodes {
			return nil, &jsonErr{"more than " + strconv.Itoa(lim.MaxJSONNodes) + " values"}
		}
		if d, ok := t.(json.Delim); ok {
			if d == '[' || d == '{' {
				depth++
				if depth > lim.MaxJSONDepth {
					return nil, &jsonErr{"nested deeper than " + strconv.Itoa(lim.MaxJSONDepth)}
				}
			} else {
				depth--
			}
		}
	}
	var out any
	d := json.NewDecoder(bytes.NewReader(b))
	if err := d.Decode(&out); err != nil {
		return nil, &jsonErr{"invalid JSON"}
	}
	if d.More() {
		return nil, &jsonErr{"invalid JSON"}
	}
	return out, nil
}

type jsonErr struct{ m string }

func (e *jsonErr) Error() string { return e.m }
