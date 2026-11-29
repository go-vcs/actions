package expr

import "strings"

// Template is a string with embedded ${{ }} expressions.
type Template struct {
	parts []tmplPart
}

type tmplPart struct {
	lit  string
	node Node // nil for a literal part
	src  string
}

// ParseTemplate splits s into literal text and parsed expressions. A "}}"
// inside a single-quoted string does not close an expression.
func ParseTemplate(s string, lim Limits) (*Template, error) {
	lim = lim.withDefaults()
	if len(s) > lim.MaxTemplate {
		return nil, errAt(-1, "string longer than %d bytes", lim.MaxTemplate)
	}
	t := &Template{}
	count := 0
	for len(s) > 0 {
		i := strings.Index(s, "${{")
		if i < 0 {
			t.parts = append(t.parts, tmplPart{lit: s})
			break
		}
		if i > 0 {
			t.parts = append(t.parts, tmplPart{lit: s[:i]})
		}
		body := s[i+3:]
		end := closeIndex(body)
		if end < 0 {
			return nil, errAt(-1, "unterminated ${{")
		}
		count++
		if count > lim.MaxTemplateEx {
			return nil, errAt(-1, "more than %d expressions in one string", lim.MaxTemplateEx)
		}
		src := strings.TrimSpace(body[:end])
		n, err := Parse(src, lim)
		if err != nil {
			return nil, err
		}
		t.parts = append(t.parts, tmplPart{node: n, src: src})
		s = body[end+2:]
	}
	return t, nil
}

func closeIndex(body string) int {
	inStr := false
	for i := 0; i < len(body); i++ {
		switch {
		case body[i] == '\'':
			inStr = !inStr // '' toggles twice: an escaped quote
		case !inStr && body[i] == '}' && i+1 < len(body) && body[i+1] == '}':
			return i
		}
	}
	return -1
}

// HasExpr reports whether the template contains any expression.
func (t *Template) HasExpr() bool {
	for _, p := range t.parts {
		if p.node != nil {
			return true
		}
	}
	return false
}

// Literal returns the text of a template that holds no expression, which is
// what Eval returns for it, without the cost of an evaluation.
func (t *Template) Literal() (string, bool) {
	switch len(t.parts) {
	case 0:
		return "", true
	case 1:
		if t.parts[0].node == nil {
			return t.parts[0].lit, true
		}
	}
	return "", false
}

// Single reports whether the template is exactly one expression, whose typed
// value Eval then returns.
func (t *Template) Single() bool { return len(t.parts) == 1 && t.parts[0].node != nil }

// Eval evaluates the template: the typed value for a single expression, the
// concatenation (each value coerced to a string) otherwise.
func (t *Template) Eval(env *Env) (any, error) {
	if env == nil {
		env = &Env{}
	}
	if t.Single() {
		return Eval(t.parts[0].node, env)
	}
	lim := env.Limits.withDefaults()
	ev := &evaluator{env: env, lim: lim} // one work budget for the whole template
	defer func() { env.spent(ev.work) }()
	var sb strings.Builder
	for _, p := range t.parts {
		if p.node == nil {
			sb.WriteString(p.lit)
		} else {
			v, err := ev.eval(p.node)
			if err != nil {
				return nil, err
			}
			s := ToString(v)
			if sb.Len()+len(s) > lim.MaxResult { // before the copy
				return nil, errAt(-1, "string longer than %d bytes", lim.MaxResult)
			}
			if err := ev.charge(len(s)); err != nil {
				return nil, err
			}
			sb.WriteString(s)
		}
		if sb.Len() > lim.MaxResult {
			return nil, errAt(-1, "string longer than %d bytes", lim.MaxResult)
		}
	}
	return sb.String(), nil
}

// EvalString is Eval coerced to a string.
func (t *Template) EvalString(env *Env) (string, error) {
	v, err := t.Eval(env)
	if err != nil {
		return "", err
	}
	return ToString(v), nil
}

// ParseCondition parses an `if:` value: either a template, or (as GitHub
// allows) a bare expression. An empty condition is the constant true.
func ParseCondition(s string, lim Limits) (*Template, error) {
	if strings.TrimSpace(s) == "" {
		n, _ := Parse("true", lim)
		return &Template{parts: []tmplPart{{node: n, src: "true"}}}, nil
	}
	if strings.Contains(s, "${{") {
		return ParseTemplate(s, lim)
	}
	n, err := Parse(s, lim)
	if err != nil {
		return nil, err
	}
	return &Template{parts: []tmplPart{{node: n, src: s}}}, nil
}

// EvalCondition evaluates a condition to a boolean. When it calls no status
// function it is implicitly wrapped in success() &&, as GitHub does.
func (t *Template) EvalCondition(env *Env) (bool, error) {
	if env == nil {
		env = &Env{}
	}
	if !t.HasStatusCheck() && env.Status != nil && !env.Status.Success() {
		return false, nil
	}
	v, err := t.Eval(env)
	if err != nil {
		return false, err
	}
	return Truthy(v), nil
}

// HasStatusCheck reports whether a parsed condition calls success(),
// failure(), always() or cancelled(); without one GitHub wraps the condition
// in success() &&.
func (t *Template) HasStatusCheck() bool {
	for _, p := range t.parts {
		if p.node != nil && callsStatus(p.node) {
			return true
		}
	}
	return false
}

// Reads reports whether the template names the context (matched like an
// expression does, ASCII case-insensitively): a name inside a string literal
// is not a read.
func (t *Template) Reads(context string) bool {
	for _, p := range t.parts {
		if p.node != nil && readsContext(p.node, context) {
			return true
		}
	}
	return false
}

func readsContext(n Node, name string) bool {
	switch n := n.(type) {
	case varNode:
		return asciiEqualFold(n.name, name)
	case callNode:
		for _, a := range n.args {
			if readsContext(a, name) {
				return true
			}
		}
	case propNode:
		return readsContext(n.recv, name)
	case indexNode:
		return readsContext(n.recv, name) || readsContext(n.idx, name)
	case starNode:
		return readsContext(n.recv, name)
	case notNode:
		return readsContext(n.x, name)
	case cmpNode:
		return readsContext(n.l, name) || readsContext(n.r, name)
	case logicNode:
		for _, o := range n.ops {
			if readsContext(o, name) {
				return true
			}
		}
	}
	return false
}

func callsStatus(n Node) bool {
	switch n := n.(type) {
	case callNode:
		switch n.name {
		case "success", "failure", "always", "cancelled":
			return true
		}
		for _, a := range n.args {
			if callsStatus(a) {
				return true
			}
		}
	case propNode:
		return callsStatus(n.recv)
	case indexNode:
		return callsStatus(n.recv) || callsStatus(n.idx)
	case starNode:
		return callsStatus(n.recv)
	case notNode:
		return callsStatus(n.x)
	case cmpNode:
		return callsStatus(n.l) || callsStatus(n.r)
	case logicNode:
		for _, o := range n.ops {
			if callsStatus(o) {
				return true
			}
		}
	}
	return false
}
