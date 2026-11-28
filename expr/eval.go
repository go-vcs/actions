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
	lookup   map[string]any
}

func (e *Env) context(name string) (any, bool) {
	if e.lookup == nil {
		e.lookup = make(map[string]any, len(e.Contexts))
		for k, v := range e.Contexts {
			e.lookup[strings.ToLower(k)] = v
		}
	}
	v, ok := e.lookup[strings.ToLower(name)]
	return v, ok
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
	env *Env
	lim Limits
}

func (ev *evaluator) eval(n Node) (any, error) {
	switch n := n.(type) {
	case litNode:
		return n.v, nil
	case varNode:
		if v, ok := ev.env.context(n.name); ok {
			return v, nil
		}
		if knownContexts[strings.ToLower(n.name)] {
			return nil, nil
		}
		return nil, errAt(n.pos, "unavailable context %q", n.name)
	case propNode:
		r, err := ev.eval(n.recv)
		if err != nil {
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
		return index(r, i), nil
	case starNode:
		r, err := ev.eval(n.recv)
		if err != nil {
			return nil, err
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
	for k, v := range m {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return nil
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
		return strings.HasPrefix(strings.ToLower(ToString(args[0])), strings.ToLower(ToString(args[1]))), nil
	case "endswith":
		return strings.HasSuffix(strings.ToLower(ToString(args[0])), strings.ToLower(ToString(args[1]))), nil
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
	return strings.Contains(strings.ToLower(ToString(search)), strings.ToLower(ToString(item)))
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
			idx, err := strconv.Atoi(f[i+1 : i+j])
			if err != nil || idx < 0 || f[i+1] == '+' {
				return nil, errAt(n.pos, "format: invalid placeholder")
			}
			if idx >= len(rest) {
				return nil, errAt(n.pos, "format: placeholder {%d} has no argument", idx)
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
	return sb.String(), nil
}

// capWriter fails a json encoding as soon as it exceeds the result bound.
type capWriter struct {
	buf bytes.Buffer
	max int
}

func (w *capWriter) Write(p []byte) (int, error) {
	if w.buf.Len()+len(p) > w.max {
		return 0, io.ErrShortWrite
	}
	return w.buf.Write(p)
}

func (ev *evaluator) toJSON(n callNode, v any) (any, error) {
	w := &capWriter{max: ev.lim.MaxResult}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(jsonSafe(v, ev.lim.MaxJSONDepth*4)); err != nil {
		return nil, errAt(n.pos, "toJSON: value too large or not encodable")
	}
	return strings.TrimSuffix(w.buf.String(), "\n"), nil
}

// jsonSafe replaces NaN and the infinities (not JSON) by null and bounds the
// nesting handed to the encoder.
func jsonSafe(v any, depth int) any {
	if depth < 0 {
		return nil
	}
	switch x := norm(v).(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil
		}
		return x
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = jsonSafe(e, depth-1)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = jsonSafe(e, depth-1)
		}
		return out
	default:
		return x
	}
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
