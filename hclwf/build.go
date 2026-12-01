package hclwf

import (
	"fmt"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"gopkg.in/yaml.v3"
)

// The schema. Attribute and block names are the workflow keys with "_" for
// "-" (runs_on is runs-on); keys the user chooses (env variables, matrix axes,
// permission scopes, with: inputs) are kept exactly as written.
//
//	workflow "<name>" { run_name env permissions
//	    on "<event>" { types branches branches_ignore tags tags_ignore paths
//	                   paths_ignore workflows cron   input "<id>" { ... } }
//	    concurrency { group cancel_in_progress }   defaults { shell working_directory }
//	    job "<id>" { name runs_on needs if env outputs timeout_minutes
//	                 continue_on_error environment uses with secrets permissions
//	        environment { name url }   (or the attribute: environment = "name")
//	        strategy { matrix fail_fast max_parallel }
//	        container { image env ports volumes options   credentials { username password } }
//	        service "<name>" { ...like container }
//	        concurrency {..} defaults {..}
//	        step ["<id>"] { name if uses run shell working_directory with env
//	                        timeout_minutes continue_on_error } } }

type conv func(*builder, hclsyntax.Expression) (*yaml.Node, error)
type blockFn func(*builder, *hclsyntax.Block, *yaml.Node) error

type builder struct {
	src      []byte
	bud      *budget
	depth    int
	maxDepth int
	cur      hcl.Range                            // the expression being lowered, for a constructor's refusal
	index    map[*yaml.Node]map[string]*yaml.Node // keys of a mapping, see child
}

// newBuilder makes the builder of one document. The second fence is as deep as
// the scan lets a document be: an expression of MaxNesting under the blocks
// that hold it (scan.go bounds those apart).
func newBuilder(src []byte, bud *budget, lim Limits) *builder {
	return &builder{src: src, bud: bud, maxDepth: lim.MaxNesting + maxBlocks}
}

func (b *builder) errAt(r hcl.Range, f string, a ...any) error {
	return newError(r.Start.Line, r.Start.Column, fmt.Sprintf(f, a...))
}

// ---- nodes ----

func at(n *yaml.Node, r hcl.Range) *yaml.Node {
	n.Line, n.Column = r.Start.Line, r.Start.Column
	return n
}

func mapping(r hcl.Range) *yaml.Node {
	return at(&yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}, r)
}

func sequence(r hcl.Range) *yaml.Node {
	return at(&yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}, r)
}

func str(s string, r hcl.Range) *yaml.Node {
	return at(&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s}, r)
}

func put(m *yaml.Node, key string, v *yaml.Node, r hcl.Range) {
	m.Content = append(m.Content, str(key, r), v)
}

// child returns the mapping or sequence stored under key in m, making it. The
// keys of m are indexed ONCE (charged by their number), then every lookup is a
// map read charged one unit: a scan per block would cost keys x blocks, work
// the budget never saw.
func (b *builder) child(m *yaml.Node, key string, seq bool, r hcl.Range) *yaml.Node {
	b.must(1)
	idx, ok := b.index[m]
	if !ok {
		b.must(len(m.Content)/2 + 1)
		idx = make(map[string]*yaml.Node, len(m.Content)/2+1)
		for i := 0; i+1 < len(m.Content); i += 2 {
			b.bud.probes++ // counted so a test can bound the work without a clock
			if _, dup := idx[m.Content[i].Value]; !dup {
				idx[m.Content[i].Value] = m.Content[i+1]
			}
		}
		if b.index == nil {
			b.index = map[*yaml.Node]map[string]*yaml.Node{}
		}
		b.index[m] = idx
	}
	if n, ok := idx[key]; ok {
		return n
	}
	var n *yaml.Node
	if seq {
		n = sequence(r)
	} else {
		n = mapping(r)
	}
	put(m, key, n, r)
	idx[key] = n
	return n
}

func yamlKey(name string) string { return strings.ReplaceAll(name, "_", "-") }

// ---- the walk ----

// must charges n units before the work they pay for. An overrun unwinds the
// whole walk with a panic carrying the *Error, which run turns back into the
// error it returns: the budget is sticky, so every caller would only pass the
// same error up, and a propagation written at each of fifteen call sites is
// fifteen places to forget one.
func (b *builder) must(n int) { b.bud.must(n) }

// enter charges one step, before it is done, and bounds the recursion. The
// pre-scan already refuses any text this deep; this is the second fence.
func (b *builder) enter(units int, r hcl.Range) {
	b.must(units)
	if b.depth++; b.depth > b.maxDepth {
		panic(b.errAt(r, "nested deeper than %d", b.maxDepth))
	}
}

func (b *builder) leave() { b.depth-- }

// document reads the file: exactly one workflow block.
func (b *builder) document(body *hclsyntax.Body) (*yaml.Node, error) {
	for _, a := range body.Attributes {
		return nil, b.errAt(a.NameRange, "attribute %q outside the workflow block", a.Name)
	}
	if len(body.Blocks) != 1 || body.Blocks[0].Type != "workflow" {
		return nil, b.errAt(body.SrcRange, "the file must hold exactly one workflow block")
	}
	blk := body.Blocks[0]
	if len(blk.Labels) != 1 {
		return nil, b.errAt(blk.TypeRange, "workflow takes one label, its name")
	}
	root := mapping(blk.TypeRange)
	put(root, "name", str(b.label(blk, 0), blk.LabelRanges[0]), blk.TypeRange)
	err := b.body(blk.Body, "workflow", root,
		map[string]conv{"run_name": (*builder).scalar, "env": (*builder).strMap, "permissions": (*builder).permissions},
		map[string]blockFn{
			"on": (*builder).onBlock, "concurrency": (*builder).concurrencyBlock,
			"defaults": (*builder).defaultsBlock, "job": (*builder).jobBlock,
		})
	return root, err
}

// body walks the attributes (in source order) and blocks of one body.
func (b *builder) body(body *hclsyntax.Body, what string, out *yaml.Node, attrs map[string]conv, blocks map[string]blockFn) error {
	b.enter(1+len(body.Attributes)+len(body.Blocks), body.SrcRange)
	defer b.leave()
	as := make([]*hclsyntax.Attribute, 0, len(body.Attributes))
	for _, a := range body.Attributes {
		as = append(as, a)
	}
	sort.Slice(as, func(i, j int) bool { return as[i].SrcRange.Start.Byte < as[j].SrcRange.Start.Byte })
	for _, a := range as {
		f, ok := attrs[a.Name]
		if !ok {
			return b.errAt(a.NameRange, "unknown attribute %q in %s", a.Name, what)
		}
		v, err := f(b, a.Expr)
		if err != nil {
			return err
		}
		put(out, yamlKey(a.Name), v, a.NameRange)
	}
	for _, blk := range body.Blocks {
		f, ok := blocks[blk.Type]
		if !ok {
			return b.errAt(blk.TypeRange, "unknown block %q in %s", blk.Type, what)
		}
		if err := f(b, blk, out); err != nil {
			return err
		}
	}
	return nil
}

// label returns a block label. A label that holds "${{" (written $${{) would
// read as an expression once it is a string of the model, so it is refused.
func (b *builder) label(blk *hclsyntax.Block, i int) string {
	s := blk.Labels[i]
	if strings.Contains(s, "${{") {
		panic(b.errAt(blk.LabelRanges[i], "a literal \"${{\" would be read as an expression by the workflow model"))
	}
	return s
}

func labels(b *builder, blk *hclsyntax.Block, n int) error {
	if len(blk.Labels) != n {
		return b.errAt(blk.TypeRange, "%s takes %d label(s)", blk.Type, n)
	}
	return nil
}

func (b *builder) onBlock(blk *hclsyntax.Block, out *yaml.Node) error {
	if err := labels(b, blk, 1); err != nil {
		return err
	}
	ev := mapping(blk.TypeRange)
	put(b.child(out, "on", false, blk.TypeRange), b.label(blk, 0), ev, blk.LabelRanges[0])
	list := (*builder).strList
	err := b.body(blk.Body, "on", ev,
		map[string]conv{
			"types": list, "branches": list, "branches_ignore": list, "tags": list, "tags_ignore": list,
			"paths": list, "paths_ignore": list, "workflows": list, "cron": (*builder).cron,
		},
		map[string]blockFn{"input": (*builder).inputBlock})
	if err != nil {
		return err
	}
	// schedule is a list of {cron: ...}, not a mapping: cron is its only content
	for i := 0; i+1 < len(ev.Content); i += 2 {
		if ev.Content[i].Value != "cron" {
			continue
		}
		if blk.Labels[0] != "schedule" || len(ev.Content) != 2 {
			return newError(ev.Content[i].Line, ev.Content[i].Column, "cron is the only content of on \"schedule\", and of no other event")
		}
		seq := ev.Content[i+1]
		ev.Kind, ev.Tag, ev.Content = seq.Kind, seq.Tag, seq.Content
	}
	return nil
}

// cron turns the list of cron strings into schedule's list of {cron: ...}.
func (b *builder) cron(e hclsyntax.Expression) (*yaml.Node, error) {
	t, ok := e.(*hclsyntax.TupleConsExpr)
	if !ok {
		return nil, b.errAt(e.Range(), "cron must be a list of strings")
	}
	b.enter(1+len(t.Exprs), t.Range())
	defer b.leave()
	seq := sequence(t.Range())
	for _, x := range t.Exprs {
		s, err := b.scalar(x)
		if err != nil {
			return nil, err
		}
		m := mapping(x.Range())
		put(m, "cron", s, x.Range())
		seq.Content = append(seq.Content, m)
	}
	return seq, nil
}

func (b *builder) inputBlock(blk *hclsyntax.Block, out *yaml.Node) error {
	if err := labels(b, blk, 1); err != nil {
		return err
	}
	in := mapping(blk.TypeRange)
	put(b.child(out, "inputs", false, blk.TypeRange), b.label(blk, 0), in, blk.LabelRanges[0])
	return b.body(blk.Body, "input", in,
		map[string]conv{
			"description": (*builder).scalar, "required": (*builder).scalar, "default": (*builder).scalar,
			"type": (*builder).scalar, "options": (*builder).strList,
		}, nil)
}

func (b *builder) concurrencyBlock(blk *hclsyntax.Block, out *yaml.Node) error {
	if err := labels(b, blk, 0); err != nil {
		return err
	}
	c := mapping(blk.TypeRange)
	put(out, "concurrency", c, blk.TypeRange)
	return b.body(blk.Body, "concurrency", c,
		map[string]conv{"group": (*builder).scalar, "cancel_in_progress": (*builder).scalar}, nil)
}

func (b *builder) defaultsBlock(blk *hclsyntax.Block, out *yaml.Node) error {
	if err := labels(b, blk, 0); err != nil {
		return err
	}
	run := mapping(blk.TypeRange)
	d := mapping(blk.TypeRange)
	put(d, "run", run, blk.TypeRange)
	put(out, "defaults", d, blk.TypeRange)
	return b.body(blk.Body, "defaults", run,
		map[string]conv{"shell": (*builder).scalar, "working_directory": (*builder).scalar}, nil)
}

func (b *builder) jobBlock(blk *hclsyntax.Block, out *yaml.Node) error {
	if err := labels(b, blk, 1); err != nil {
		return err
	}
	j := mapping(blk.TypeRange)
	put(b.child(out, "jobs", false, blk.TypeRange), b.label(blk, 0), j, blk.LabelRanges[0])
	return b.body(blk.Body, "job", j,
		map[string]conv{
			"name": (*builder).scalar, "runs_on": (*builder).runsOn, "needs": (*builder).strList,
			"if": (*builder).condition, "env": (*builder).strMap, "outputs": (*builder).strMap,
			"timeout_minutes": (*builder).scalar, "continue_on_error": (*builder).scalar,
			"environment": (*builder).scalar, "uses": (*builder).scalar, "with": (*builder).strMap,
			"secrets": (*builder).secrets, "permissions": (*builder).permissions,
		},
		map[string]blockFn{
			"strategy": (*builder).strategyBlock, "step": (*builder).stepBlock,
			"container": (*builder).containerBlock, "service": (*builder).serviceBlock,
			"concurrency": (*builder).concurrencyBlock, "defaults": (*builder).defaultsBlock,
			"environment": (*builder).environmentBlock,
		})
}

// environmentBlock is the long form of environment, { name, url }; the short
// form is the environment attribute, a name.
func (b *builder) environmentBlock(blk *hclsyntax.Block, out *yaml.Node) error {
	if err := labels(b, blk, 0); err != nil {
		return err
	}
	m := mapping(blk.TypeRange)
	put(out, "environment", m, blk.TypeRange)
	return b.body(blk.Body, "environment", m,
		map[string]conv{"name": (*builder).scalar, "url": (*builder).scalar}, nil)
}

func (b *builder) strategyBlock(blk *hclsyntax.Block, out *yaml.Node) error {
	if err := labels(b, blk, 0); err != nil {
		return err
	}
	s := mapping(blk.TypeRange)
	put(out, "strategy", s, blk.TypeRange)
	return b.body(blk.Body, "strategy", s,
		map[string]conv{"matrix": (*builder).anyValue, "fail_fast": (*builder).scalar, "max_parallel": (*builder).scalar}, nil)
}

func (b *builder) stepBlock(blk *hclsyntax.Block, out *yaml.Node) error {
	if len(blk.Labels) > 1 {
		return b.errAt(blk.TypeRange, "step takes at most one label, its id")
	}
	s := mapping(blk.TypeRange)
	if len(blk.Labels) == 1 {
		put(s, "id", str(b.label(blk, 0), blk.LabelRanges[0]), blk.TypeRange)
	}
	steps := b.child(out, "steps", true, blk.TypeRange)
	steps.Content = append(steps.Content, s)
	return b.body(blk.Body, "step", s,
		map[string]conv{
			"name": (*builder).scalar, "if": (*builder).condition, "uses": (*builder).scalar, "run": (*builder).scalar,
			"shell": (*builder).scalar, "working_directory": (*builder).scalar, "with": (*builder).strMap,
			"env": (*builder).strMap, "timeout_minutes": (*builder).scalar, "continue_on_error": (*builder).scalar,
		}, nil)
}

func (b *builder) containerBlock(blk *hclsyntax.Block, out *yaml.Node) error {
	if err := labels(b, blk, 0); err != nil {
		return err
	}
	c := mapping(blk.TypeRange)
	put(out, "container", c, blk.TypeRange)
	return b.containerBody(blk, c)
}

func (b *builder) serviceBlock(blk *hclsyntax.Block, out *yaml.Node) error {
	if err := labels(b, blk, 1); err != nil {
		return err
	}
	c := mapping(blk.TypeRange)
	put(b.child(out, "services", false, blk.TypeRange), b.label(blk, 0), c, blk.LabelRanges[0])
	return b.containerBody(blk, c)
}

func (b *builder) containerBody(blk *hclsyntax.Block, c *yaml.Node) error {
	return b.body(blk.Body, blk.Type, c,
		map[string]conv{
			"image": (*builder).scalar, "env": (*builder).strMap, "ports": (*builder).strList,
			"volumes": (*builder).strList, "options": (*builder).scalar,
		},
		map[string]blockFn{"credentials": func(b *builder, cb *hclsyntax.Block, out *yaml.Node) error {
			if err := labels(b, cb, 0); err != nil {
				return err
			}
			m := mapping(cb.TypeRange)
			put(out, "credentials", m, cb.TypeRange)
			return b.body(cb.Body, "credentials", m,
				map[string]conv{"username": (*builder).scalar, "password": (*builder).scalar}, nil)
		}})
}

// ---- values ----

// literalString returns the text of a string template made of literals only.
func literalString(t *hclsyntax.TemplateExpr) (string, bool) {
	var sb strings.Builder
	for _, p := range t.Parts {
		l, ok := p.(*hclsyntax.LiteralValueExpr)
		if !ok || l.Val.IsNull() || l.Val.Type() != cty.String {
			return "", false
		}
		sb.WriteString(l.Val.AsString())
	}
	return sb.String(), true
}

// scalar reads a string, number, bool or null literal.
func (b *builder) scalar(e hclsyntax.Expression) (*yaml.Node, error) {
	b.must(1)
	switch e := e.(type) {
	case *hclsyntax.LiteralValueExpr:
		return b.literal(e), nil
	case *hclsyntax.UnaryOpExpr:
		if e.Op == hclsyntax.OpNegate {
			if l, ok := e.Val.(*hclsyntax.LiteralValueExpr); ok && l.Val.Type() == cty.Number && !l.Val.IsNull() {
				n := b.literal(l)
				n.Value = "-" + n.Value
				n.Line, n.Column = e.Range().Start.Line, e.Range().Start.Column
				return n, nil
			}
		}
	}
	return b.native(e)
}

// literal reads a null, bool or number literal; any other literal value (HCL
// has no other) panics with a refusal, which run returns.
func (b *builder) literal(l *hclsyntax.LiteralValueExpr) *yaml.Node {
	r := l.Range()
	switch {
	case l.Val.IsNull():
		return at(&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}, r)
	case l.Val.Type() == cty.Bool:
		v := "false"
		if l.Val.True() {
			v = "true"
		}
		return at(&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: v}, r)
	case l.Val.Type() == cty.Number:
		// the spelling of the source, not the value: 1.10 stays 1.10
		text := string(b.src[r.Start.Byte:r.End.Byte])
		// HCL reads 010 as the decimal ten, and so does the matrix (lower.go):
		// the zeros are not part of the number, or YAML's int rules would read
		// them as something else
		for len(text) > 1 && text[0] == '0' && text[1] >= '0' && text[1] <= '9' {
			text = text[1:]
		}
		tag := "!!int"
		if strings.ContainsAny(text, ".eE") {
			tag = "!!float"
		}
		b.must(len(text))
		return at(&yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: text}, r)
	}
	panic(b.errAt(r, "unsupported literal"))
}

// condition is an if: a native expression (lowered in lower.go) or a bool.
func (b *builder) condition(e hclsyntax.Expression) (*yaml.Node, error) {
	if l, ok := e.(*hclsyntax.LiteralValueExpr); ok && !l.Val.IsNull() && l.Val.Type() == cty.Bool {
		return b.literal(l), nil
	}
	if t, ok := e.(*hclsyntax.TemplateExpr); ok {
		if _, lit := literalString(t); lit {
			return nil, b.errAt(e.Range(), "a condition is an expression or a bool, not a string")
		}
	}
	if l, ok := e.(*hclsyntax.LiteralValueExpr); ok && l.Val.IsNull() {
		return nil, b.errAt(e.Range(), "a condition is an expression or a bool, not null")
	}
	return b.native(e)
}

// strList reads a scalar or a list of scalars.
func (b *builder) strList(e hclsyntax.Expression) (*yaml.Node, error) {
	t, ok := e.(*hclsyntax.TupleConsExpr)
	if !ok {
		return b.scalar(e)
	}
	b.enter(1+len(t.Exprs), t.Range())
	defer b.leave()
	seq := sequence(t.Range())
	for _, x := range t.Exprs {
		s, err := b.scalar(x)
		if err != nil {
			return nil, err
		}
		seq.Content = append(seq.Content, s)
	}
	return seq, nil
}

// key reads an object key: a bare identifier (dashes allowed) or a literal string.
func (b *builder) key(k hclsyntax.Expression) (string, error) {
	if w, ok := k.(*hclsyntax.ObjectConsKeyExpr); ok {
		k = w.Wrapped
	}
	switch k := k.(type) {
	case *hclsyntax.ScopeTraversalExpr:
		if len(k.Traversal) == 1 {
			if r, ok := k.Traversal[0].(hcl.TraverseRoot); ok {
				return r.Name, nil
			}
		}
	case *hclsyntax.TemplateExpr:
		if s, ok := literalString(k); ok && !strings.Contains(s, "${{") {
			return s, nil
		}
	}
	return "", b.errAt(k.Range(), "an object key must be a name or a literal string")
}

func (b *builder) object(e hclsyntax.Expression, item conv) (*yaml.Node, error) {
	o, ok := e.(*hclsyntax.ObjectConsExpr)
	if !ok {
		return nil, b.errAt(e.Range(), "an object { name = value } is expected")
	}
	b.enter(1+2*len(o.Items), o.Range())
	defer b.leave()
	m := mapping(o.Range())
	for _, it := range o.Items {
		k, err := b.key(it.KeyExpr)
		if err != nil {
			return nil, err
		}
		b.must(len(k))
		v, err := item(b, it.ValueExpr)
		if err != nil {
			return nil, err
		}
		put(m, k, v, it.KeyExpr.Range())
	}
	return m, nil
}

// strMap reads an object whose values are scalars.
func (b *builder) strMap(e hclsyntax.Expression) (*yaml.Node, error) {
	return b.object(e, (*builder).scalar)
}

// anyValue reads a JSON-shaped value: scalars, lists and objects, nested.
func (b *builder) anyValue(e hclsyntax.Expression) (*yaml.Node, error) {
	switch e := e.(type) {
	case *hclsyntax.TupleConsExpr:
		b.enter(1+len(e.Exprs), e.Range())
		defer b.leave()
		seq := sequence(e.Range())
		for _, x := range e.Exprs {
			v, err := b.anyValue(x)
			if err != nil {
				return nil, err
			}
			seq.Content = append(seq.Content, v)
		}
		return seq, nil
	case *hclsyntax.ObjectConsExpr:
		return b.object(e, (*builder).anyValue)
	}
	return b.scalar(e)
}

// permissions reads read-all, write-all or a scope object.
func (b *builder) permissions(e hclsyntax.Expression) (*yaml.Node, error) {
	if _, ok := e.(*hclsyntax.ObjectConsExpr); ok {
		return b.strMap(e)
	}
	return b.scalar(e)
}

// secrets reads "inherit" or an object.
func (b *builder) secrets(e hclsyntax.Expression) (*yaml.Node, error) {
	return b.permissions(e)
}

// runsOn reads a label, a list of labels, or { group = ..., labels = [...] }.
func (b *builder) runsOn(e hclsyntax.Expression) (*yaml.Node, error) {
	if o, ok := e.(*hclsyntax.ObjectConsExpr); ok {
		return b.object(o, (*builder).strList)
	}
	return b.strList(e)
}
