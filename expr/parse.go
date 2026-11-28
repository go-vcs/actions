package expr

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Limits bounds every resource an expression can consume. A zero field takes
// its default; there is no "unlimited".
type Limits struct {
	MaxLength     int // bytes of one expression (default 21000, GitHub's own)
	MaxDepth      int // AST depth, also bounds evaluation recursion (default 100)
	MaxResult     int // bytes of any string an evaluation builds (default 1 MiB)
	MaxJSONBytes  int // input of fromJSON (default 64 KiB)
	MaxJSONDepth  int // nesting inside fromJSON (default 32)
	MaxJSONNodes  int // values inside fromJSON (default 10000)
	MaxTemplate   int // bytes of a ${{ }} template string (default 256 KiB)
	MaxTemplateEx int // expressions in one template string (default 256)
	MaxWork       int // cumulative work of one evaluation, one unit per byte touched or node visited (default 16 MiB)
	// MaxTime is the wall-clock deadline of one evaluation (default 2 s), read
	// at the charge points: a second line of defence behind MaxWork.
	MaxTime time.Duration
}

// DefaultLimits are applied to zero fields.
func DefaultLimits() Limits {
	return Limits{
		MaxLength: 21000, MaxDepth: 100, MaxResult: 1 << 20,
		MaxJSONBytes: 64 << 10, MaxJSONDepth: 32, MaxJSONNodes: 10000,
		MaxTemplate: 256 << 10, MaxTemplateEx: 256, MaxWork: 16 << 20,
		MaxTime: 2 * time.Second,
	}
}

func (l Limits) withDefaults() Limits {
	d := DefaultLimits()
	if l.MaxLength <= 0 {
		l.MaxLength = d.MaxLength
	}
	if l.MaxDepth <= 0 {
		l.MaxDepth = d.MaxDepth
	}
	if l.MaxResult <= 0 {
		l.MaxResult = d.MaxResult
	}
	if l.MaxJSONBytes <= 0 {
		l.MaxJSONBytes = d.MaxJSONBytes
	}
	if l.MaxJSONDepth <= 0 {
		l.MaxJSONDepth = d.MaxJSONDepth
	}
	if l.MaxJSONNodes <= 0 {
		l.MaxJSONNodes = d.MaxJSONNodes
	}
	if l.MaxTemplate <= 0 {
		l.MaxTemplate = d.MaxTemplate
	}
	if l.MaxTemplateEx <= 0 {
		l.MaxTemplateEx = d.MaxTemplateEx
	}
	if l.MaxWork <= 0 {
		l.MaxWork = d.MaxWork
	}
	if l.MaxTime <= 0 {
		l.MaxTime = d.MaxTime
	}
	return l
}

// Error is a syntax, limit or evaluation error. Its text names positions,
// kinds and source tokens, never an evaluated value, so a secret that flowed
// through an expression cannot appear in it.
type Error struct {
	Pos int // byte offset in the expression, -1 when not positional
	Msg string
}

func (e *Error) Error() string {
	if e.Pos < 0 {
		return "expression: " + e.Msg
	}
	return fmt.Sprintf("expression: %s (at offset %d)", e.Msg, e.Pos)
}

func errAt(pos int, f string, a ...any) *Error { return &Error{Pos: pos, Msg: fmt.Sprintf(f, a...)} }

// Node is a parsed expression.
type Node interface{ depth() int }

type (
	litNode struct{ v any }
	varNode struct {
		name string
		pos  int
	}
	propNode struct {
		recv Node
		name string
		d    int
	}
	indexNode struct {
		recv, idx Node
		d         int
	}
	starNode struct {
		recv Node
		d    int
	}
	notNode struct {
		x Node
		d int
	}
	cmpNode struct {
		op   string
		l, r Node
		d    int
	}
	logicNode struct {
		and bool
		ops []Node
		d   int
	}
	callNode struct {
		name string
		args []Node
		pos  int
		d    int
	}
)

func (litNode) depth() int     { return 1 }
func (varNode) depth() int     { return 1 }
func (n propNode) depth() int  { return n.d }
func (n indexNode) depth() int { return n.d }
func (n starNode) depth() int  { return n.d }
func (n notNode) depth() int   { return n.d }
func (n cmpNode) depth() int   { return n.d }
func (n logicNode) depth() int { return n.d }
func (n callNode) depth() int  { return n.d }

type tok struct {
	kind byte // n number, s string, i ident, p punct, e end
	text string
	num  float64
	pos  int
}

type parser struct {
	toks []tok
	i    int
	nest int
	lim  Limits
}

// Parse parses one expression (the text between ${{ and }}).
func Parse(src string, lim Limits) (Node, error) {
	lim = lim.withDefaults()
	if len(src) > lim.MaxLength {
		return nil, errAt(-1, "expression longer than %d bytes", lim.MaxLength)
	}
	toks, err := lex(src)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks, lim: lim}
	n, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if t := p.peek(); t.kind != 'e' {
		return nil, errAt(t.pos, "unexpected %q", t.text)
	}
	if err := p.checkDepth(n.depth(), 0); err != nil {
		return nil, err
	}
	return n, nil
}

func (p *parser) checkDepth(d, pos int) error {
	if d > p.lim.MaxDepth {
		return errAt(pos, "expression nested deeper than %d", p.lim.MaxDepth)
	}
	return nil
}

func lex(src string) ([]tok, error) {
	var out []tok
	i := 0
	for i < len(src) {
		c := src[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '\'':
			var sb strings.Builder
			j := i + 1
			for {
				if j >= len(src) {
					return nil, errAt(i, "unterminated string")
				}
				if src[j] == '\'' {
					if j+1 < len(src) && src[j+1] == '\'' {
						sb.WriteByte('\'')
						j += 2
						continue
					}
					break
				}
				sb.WriteByte(src[j])
				j++
			}
			out = append(out, tok{kind: 's', text: sb.String(), pos: i})
			i = j + 1
		case c >= '0' && c <= '9' || c == '-' && i+1 < len(src) && (src[i+1] >= '0' && src[i+1] <= '9' || src[i+1] == '.' || src[i+1] == 'I'):
			j := i
			if src[j] == '-' {
				j++
			}
			if strings.HasPrefix(src[j:], "Infinity") {
				out = append(out, tok{kind: 'n', text: src[i : j+8], num: math.Inf(-1), pos: i})
				i = j + 8
				continue
			}
			for j < len(src) && isNumChar(src, i, j) {
				j++
			}
			f, ok := parseNumLit(src[i:j])
			if !ok {
				return nil, errAt(i, "invalid number %q", src[i:j])
			}
			out = append(out, tok{kind: 'n', text: src[i:j], num: f, pos: i})
			i = j
		case isIdentStart(c):
			j := i + 1
			for j < len(src) && (isIdentStart(src[j]) || src[j] >= '0' && src[j] <= '9' || src[j] == '-') {
				j++
			}
			out = append(out, tok{kind: 'i', text: src[i:j], pos: i})
			i = j
		default:
			two := ""
			if i+1 < len(src) {
				two = src[i : i+2]
			}
			switch two {
			case "<=", ">=", "==", "!=", "&&", "||":
				out = append(out, tok{kind: 'p', text: two, pos: i})
				i += 2
				continue
			}
			switch c {
			case '(', ')', '[', ']', '.', ',', '!', '<', '>', '*':
				out = append(out, tok{kind: 'p', text: string(c), pos: i})
				i++
			default:
				return nil, errAt(i, "unexpected character %q", string(rune(c)))
			}
		}
	}
	out = append(out, tok{kind: 'e', text: "end of expression", pos: len(src)})
	return out, nil
}

func isIdentStart(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_'
}

// isNumChar accepts the characters of a decimal, hex or exponent literal.
func isNumChar(src string, start, j int) bool {
	c := src[j]
	switch {
	case c >= '0' && c <= '9', c == '.', c >= 'a' && c <= 'f', c >= 'A' && c <= 'F', c == 'x', c == 'X':
		return true
	case c == '+' || c == '-':
		p := src[j-1]
		return (p == 'e' || p == 'E') && !strings.HasPrefix(strings.TrimPrefix(src[start:], "-"), "0x")
	}
	return false
}

func parseNumLit(s string) (float64, bool) {
	neg := strings.HasPrefix(s, "-")
	t := strings.TrimPrefix(s, "-")
	var f float64
	if strings.HasPrefix(t, "0x") || strings.HasPrefix(t, "0X") {
		n, err := strconv.ParseUint(t[2:], 16, 64)
		if err != nil {
			return 0, false
		}
		f = float64(n)
	} else {
		var err error
		f, err = strconv.ParseFloat(t, 64)
		if err != nil || math.IsInf(f, 0) {
			return 0, false
		}
	}
	if neg {
		f = -f
	}
	return f, true
}

func (p *parser) peek() tok { return p.toks[p.i] }
func (p *parser) next() tok {
	t := p.toks[p.i]
	if t.kind != 'e' {
		p.i++
	}
	return t
}
func (p *parser) isP(s string) bool { t := p.peek(); return t.kind == 'p' && t.text == s }

// Precedence, loosest first: ||  &&  == !=  < <= > >=  !  . []  ().
func (p *parser) parseOr() (Node, error)  { return p.parseLogic(false) }
func (p *parser) parseAnd() (Node, error) { return p.parseLogic(true) }

func (p *parser) parseLogic(and bool) (Node, error) {
	op, sub := "||", p.parseAnd
	if and {
		op, sub = "&&", p.parseEq
	}
	first, err := sub()
	if err != nil {
		return nil, err
	}
	ops := []Node{first}
	for p.isP(op) {
		p.next()
		n, err := sub()
		if err != nil {
			return nil, err
		}
		ops = append(ops, n)
	}
	if len(ops) == 1 {
		return first, nil
	}
	d := 0
	for _, o := range ops {
		d = max(d, o.depth())
	}
	return logicNode{and: and, ops: ops, d: d + 1}, nil
}

func (p *parser) parseBin(ops []string, sub func() (Node, error)) (Node, error) {
	l, err := sub()
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		hit := false
		for _, o := range ops {
			if t.kind == 'p' && t.text == o {
				hit = true
			}
		}
		if !hit {
			return l, nil
		}
		p.next()
		r, err := sub()
		if err != nil {
			return nil, err
		}
		l = cmpNode{op: t.text, l: l, r: r, d: max(l.depth(), r.depth()) + 1}
		if err := p.checkDepth(l.depth(), t.pos); err != nil {
			return nil, err
		}
	}
}

func (p *parser) parseEq() (Node, error) {
	return p.parseBin([]string{"==", "!="}, p.parseRel)
}

func (p *parser) parseRel() (Node, error) {
	return p.parseBin([]string{"<", "<=", ">", ">="}, p.parseUnary)
}

func (p *parser) parseUnary() (Node, error) {
	if p.isP("!") {
		t := p.next()
		// A run of "!" is folded iteratively so that a long run cannot
		// exhaust the stack before the depth check.
		n := 1
		for p.isP("!") {
			p.next()
			n++
		}
		x, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		if err := p.checkDepth(x.depth()+n, t.pos); err != nil {
			return nil, err
		}
		for k := 0; k < n; k++ {
			x = notNode{x: x, d: x.depth() + 1}
		}
		return x, nil
	}
	return p.parsePostfix()
}

func (p *parser) parsePostfix() (Node, error) {
	n, err := p.parsePrimary()
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		switch {
		case t.kind == 'p' && t.text == ".":
			p.next()
			nt := p.next()
			switch {
			case nt.kind == 'p' && nt.text == "*":
				n = starNode{recv: n, d: n.depth() + 1}
			case nt.kind == 'i':
				n = propNode{recv: n, name: nt.text, d: n.depth() + 1}
			default:
				return nil, errAt(nt.pos, "expected a property name after '.', found %q", nt.text)
			}
		case t.kind == 'p' && t.text == "[":
			p.next()
			if err := p.enter(t.pos); err != nil {
				return nil, err
			}
			idx, err := p.parseOr()
			p.nest--
			if err != nil {
				return nil, err
			}
			if c := p.next(); !(c.kind == 'p' && c.text == "]") {
				return nil, errAt(c.pos, "expected ']', found %q", c.text)
			}
			n = indexNode{recv: n, idx: idx, d: max(n.depth(), idx.depth()) + 1}
		default:
			return n, nil
		}
		if err := p.checkDepth(n.depth(), t.pos); err != nil {
			return nil, err
		}
	}
}

func (p *parser) parsePrimary() (Node, error) {
	t := p.next()
	switch t.kind {
	case 'n':
		return litNode{v: t.num}, nil
	case 's':
		return litNode{v: t.text}, nil
	case 'i':
		if p.isP("(") {
			return p.parseCall(t)
		}
		switch t.text {
		case "true":
			return litNode{v: true}, nil
		case "false":
			return litNode{v: false}, nil
		case "null":
			return litNode{v: nil}, nil
		case "NaN":
			return litNode{v: math.NaN()}, nil
		case "Infinity":
			return litNode{v: math.Inf(1)}, nil
		}
		return varNode{name: t.text, pos: t.pos}, nil
	case 'p':
		if t.text == "(" {
			if err := p.enter(t.pos); err != nil {
				return nil, err
			}
			x, err := p.parseOr()
			p.nest--
			if err != nil {
				return nil, err
			}
			if c := p.next(); !(c.kind == 'p' && c.text == ")") {
				return nil, errAt(c.pos, "expected ')', found %q", c.text)
			}
			return x, nil
		}
	}
	return nil, errAt(t.pos, "unexpected %q", t.text)
}

// enter bounds the recursion of the parser itself (parentheses, call
// arguments, index brackets), which the AST depth cannot see.
func (p *parser) enter(pos int) error {
	p.nest++
	if p.nest > p.lim.MaxDepth {
		return errAt(pos, "expression nested deeper than %d", p.lim.MaxDepth)
	}
	return nil
}

var arity = map[string][2]int{
	"contains": {2, 2}, "startswith": {2, 2}, "endswith": {2, 2},
	"format": {1, 256}, "join": {1, 2}, "tojson": {1, 1}, "fromjson": {1, 1},
	"hashfiles": {1, 64},
	"success":   {0, 0}, "failure": {0, 0}, "always": {0, 0}, "cancelled": {0, 0},
}

func (p *parser) parseCall(name tok) (Node, error) {
	p.next() // (
	lname := strings.ToLower(name.text)
	ar, ok := arity[lname]
	if !ok {
		return nil, errAt(name.pos, "unknown function %q", name.text)
	}
	var args []Node
	if err := p.enter(name.pos); err != nil {
		return nil, err
	}
	defer func() { p.nest-- }()
	if !p.isP(")") {
		for {
			a, err := p.parseOr()
			if err != nil {
				return nil, err
			}
			args = append(args, a)
			if len(args) > ar[1] {
				return nil, errAt(name.pos, "function %q takes at most %d arguments", name.text, ar[1])
			}
			if p.isP(",") {
				p.next()
				continue
			}
			break
		}
	}
	if c := p.next(); !(c.kind == 'p' && c.text == ")") {
		return nil, errAt(c.pos, "expected ')', found %q", c.text)
	}
	if len(args) < ar[0] {
		return nil, errAt(name.pos, "function %q takes at least %d arguments", name.text, ar[0])
	}
	d := 0
	for _, a := range args {
		d = max(d, a.depth())
	}
	n := callNode{name: lname, args: args, pos: name.pos, d: d + 1}
	return n, p.checkDepth(n.d, name.pos)
}
