package workflow

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-vcs/actions/expr"
	"gopkg.in/yaml.v3"
)

// Limits bounds what a workflow may cost. Zero fields take the defaults.
type Limits struct {
	MaxBytes         int // size of the YAML text (default 256 KiB: the YAML decoder allocates up to ~290 times it, measured 72 MiB)
	MaxExpandedBytes int // bytes of scalars visited, aliases EXPANDED (default 2 MiB)
	MaxDepth         int // nesting of the YAML tree, aliases included (default 64)
	MaxNodes         int // YAML nodes visited, aliases EXPANDED (default 100000): the billion-laughs bound
	MaxScalar        int // bytes of one scalar (default 256 KiB)
	MaxJobs          int // jobs per workflow (default 256, GitHub's)
	MaxSteps         int // steps per job (default 1000)
	MaxMatrixAxes    int // axes per matrix (default 32)
	MaxAxisValues    int // values per axis, include or exclude entries (default 1000)
	MaxNeeds         int // entries of one needs list (default 256: a job cannot need more jobs than a workflow has)
	// MaxFilterBytes bounds the bytes of the DISTINCT filter patterns of the
	// whole workflow (default 32 KiB), counted once per list after the aliases
	// are expanded and the duplicates removed: 1000 aliases of one pattern are
	// one pattern. GitHub documents no limit on pattern text beyond the size of
	// the workflow file (itself capped by MaxBytes); 32 KiB of distinct pattern
	// text is far above what a hand-written filter holds, and bounds the work of
	// a filter at MaxFilterBytes x changed files.
	MaxFilterBytes int
	Expr           expr.Limits
}

// DefaultLimits are applied to zero fields.
func DefaultLimits() Limits {
	return Limits{
		MaxBytes: 256 << 10, MaxExpandedBytes: 2 << 20, MaxDepth: 64, MaxNodes: 100000, MaxScalar: 256 << 10,
		MaxJobs: 256, MaxSteps: 1000, MaxMatrixAxes: 32, MaxAxisValues: 1000,
		MaxNeeds: 256, MaxFilterBytes: 32 << 10,
	}
}

func (l Limits) withDefaults() Limits {
	d := DefaultLimits()
	set := func(p *int, v int) {
		if *p <= 0 {
			*p = v
		}
	}
	set(&l.MaxBytes, d.MaxBytes)
	set(&l.MaxExpandedBytes, d.MaxExpandedBytes)
	set(&l.MaxDepth, d.MaxDepth)
	set(&l.MaxNodes, d.MaxNodes)
	set(&l.MaxScalar, d.MaxScalar)
	set(&l.MaxJobs, d.MaxJobs)
	set(&l.MaxSteps, d.MaxSteps)
	set(&l.MaxMatrixAxes, d.MaxMatrixAxes)
	set(&l.MaxAxisValues, d.MaxAxisValues)
	set(&l.MaxNeeds, d.MaxNeeds)
	set(&l.MaxFilterBytes, d.MaxFilterBytes)
	return l
}

// Error is a parse error with a position. Its text names keys and kinds, never
// a scalar value taken from the document.
type Error struct {
	Line, Col int
	Msg       string

	limit error // the sentinel of a work limit that stopped the parse, else nil
}

// ErrNodeLimit and ErrExpandedBytesLimit are matched with errors.Is against the
// refusal of Limits.MaxNodes and Limits.MaxExpandedBytes. They are set by the
// parser where the limit trips, never read back from the text of a message,
// which quotes names the document chose.
var (
	ErrNodeLimit          = errors.New("workflow: node limit")
	ErrExpandedBytesLimit = errors.New("workflow: expanded bytes limit")
)

// Is reports whether e is the refusal of the work limit target names.
func (e *Error) Is(target error) bool { return e.limit != nil && e.limit == target }

// limitAt is errAt for the refusal of a work limit.
func limitAt(n *yaml.Node, limit error, f string, a ...any) error {
	e := errAt(n, f, a...).(*Error)
	e.limit = limit
	return e
}

func (e *Error) Error() string {
	if e.Line > 0 {
		return fmt.Sprintf("workflow: line %d: %s", e.Line, e.Msg)
	}
	return "workflow: " + e.Msg
}

type parser struct {
	lim     Limits
	visited int
	bytes   int // scalar bytes visited, aliases EXPANDED
	filter  int // bytes of the distinct filter patterns so far

	tmplOK map[*yaml.Node]bool // scalar nodes whose ${{ }} syntax was already checked
}

// maxErrMsg bounds the message of every Error: an error is built from keys,
// job ids and library text that the document chose, and must not echo it.
const maxErrMsg = 160

// newError is the one constructor of Error: it truncates centrally, on a rune
// boundary, so no call site can echo a document-sized string.
func newError(line, col int, msg string) *Error {
	if len(msg) > maxErrMsg {
		cut := maxErrMsg
		for cut > 0 && !utf8.RuneStart(msg[cut]) {
			cut--
		}
		msg = msg[:cut] + "..."
	}
	return &Error{Line: line, Col: col, Msg: msg}
}

func errAt(n *yaml.Node, f string, a ...any) error {
	var line, col int
	if n != nil {
		line, col = n.Line, n.Column
	}
	return newError(line, col, fmt.Sprintf(f, a...))
}

// Parse parses workflow YAML. The first YAML document is the workflow; a
// second one is refused.
func Parse(data []byte, lim Limits) (*Workflow, error) {
	w, _, err := parse(data, lim)
	return w, err
}

// parse is Parse that also returns the parser, whose counters are the units
// the cost-ratio tests divide by.
func parse(data []byte, lim Limits) (*Workflow, *parser, error) {
	p := &parser{lim: lim.withDefaults()}
	w, err := p.parse(data)
	return w, p, err
}

func (p *parser) parse(data []byte) (*Workflow, error) {
	lim := p.lim
	if len(data) > lim.MaxBytes {
		return nil, errAt(nil, "document larger than %d bytes", lim.MaxBytes)
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errAt(nil, "empty document")
		}
		return nil, yamlErr(err)
	}
	var second yaml.Node
	if err := dec.Decode(&second); !errors.Is(err, io.EOF) {
		return nil, errAt(nil, "more than one YAML document")
	}
	var root *yaml.Node // nil reads as a dangling node: an error, never a crash
	if len(doc.Content) > 0 {
		root = doc.Content[0]
	}
	w, err := p.workflow(root)
	if w != nil {
		w.Size = len(data)
	}
	return w, err
}

const maxYAMLErr = 120

var yamlLine = regexp.MustCompile(`^yaml: (?:line (\d+): )?`)

// yamlErr rewraps a yaml.v3 error; its text is library-generated and holds no
// document values beyond what the YAML syntax error names.
func yamlErr(err error) error {
	msg := err.Error()
	if len(msg) > maxYAMLErr { // an unknown anchor echoes its own name
		msg = msg[:maxYAMLErr] + "..."
	}
	line := 0
	if m := yamlLine.FindStringSubmatch(msg); m != nil && m[1] != "" {
		line, _ = strconv.Atoi(m[1])
	}
	return newError(line, 0, "invalid YAML: "+yamlLine.ReplaceAllString(msg, ""))
}

// ---- node access: every read goes through visit, which counts and bounds ----

func (p *parser) visit(n *yaml.Node, depth int) (*yaml.Node, error) {
	for hops := 0; n != nil && n.Kind == yaml.AliasNode; hops++ {
		if hops > 1 { // an alias of an alias: the anchored node is never an alias
			return nil, errAt(n, "alias of an alias")
		}
		p.visited++
		n = n.Alias
	}
	if n == nil {
		return nil, errAt(nil, "dangling alias")
	}
	p.visited++
	if p.visited > p.lim.MaxNodes {
		return nil, limitAt(n, ErrNodeLimit, "more than %d YAML nodes after alias expansion", p.lim.MaxNodes)
	}
	if depth > p.lim.MaxDepth {
		return nil, errAt(n, "nested deeper than %d", p.lim.MaxDepth)
	}
	if n.Kind == yaml.ScalarNode {
		if len(n.Value) > p.lim.MaxScalar {
			return nil, errAt(n, "scalar larger than %d bytes", p.lim.MaxScalar)
		}
		// every visit of a scalar is charged, an alias's again: the bytes the
		// document EXPANDS to are bounded, not only its nodes
		p.bytes += len(n.Value)
		if p.bytes > p.lim.MaxExpandedBytes {
			return nil, limitAt(n, ErrExpandedBytesLimit, "more than %d bytes of scalars after alias expansion", p.lim.MaxExpandedBytes)
		}
	}
	return n, nil
}

type pair struct {
	key  string
	knd  *yaml.Node
	val  *yaml.Node
	line int
}

// pairs returns a mapping's entries in order, expanding "<<" merge keys.
func (p *parser) pairs(n *yaml.Node, depth int, what string) ([]pair, error) {
	n, err := p.visit(n, depth)
	if err != nil {
		return nil, err
	}
	if n.Kind != yaml.MappingNode {
		return nil, errAt(n, "%s must be a mapping", what)
	}
	var out []pair
	seen := map[string]bool{}
	var add func(n *yaml.Node, merged bool, d int) error
	add = func(n *yaml.Node, merged bool, d int) error {
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, err := p.visit(n.Content[i], d+1)
			if err != nil {
				return err
			}
			if k.Kind != yaml.ScalarNode {
				return errAt(k, "%s: keys must be scalars", what)
			}
			if k.Tag == "!!merge" {
				if merged {
					return errAt(k, "nested merge key")
				}
				v, err := p.visit(n.Content[i+1], d+1)
				if err != nil {
					return err
				}
				srcs := []*yaml.Node{v}
				if v.Kind == yaml.SequenceNode {
					srcs = v.Content
				}
				for _, s := range srcs {
					s, err := p.visit(s, d+2)
					if err != nil {
						return err
					}
					if s.Kind != yaml.MappingNode {
						return errAt(s, "merge key needs a mapping")
					}
					if err := add(s, true, d+2); err != nil {
						return err
					}
				}
				continue
			}
			if seen[k.Value] {
				if merged {
					continue // an explicit key wins over a merged one
				}
				return errAt(k, "%s: duplicate key %q", what, k.Value)
			}
			seen[k.Value] = true
			out = append(out, pair{key: k.Value, knd: k, val: n.Content[i+1], line: k.Line})
		}
		return nil
	}
	// explicit keys first so they win over merged ones
	explicit := &yaml.Node{Kind: yaml.MappingNode}
	var merges []*yaml.Node
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i]
		if k.Kind == yaml.ScalarNode && k.Tag == "!!merge" {
			merges = append(merges, k, n.Content[i+1])
		} else {
			explicit.Content = append(explicit.Content, k, n.Content[i+1])
		}
	}
	if err := add(explicit, false, depth); err != nil {
		return nil, err
	}
	if len(merges) > 0 {
		m := &yaml.Node{Kind: yaml.MappingNode, Content: merges}
		if err := add(m, false, depth); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (p *parser) seq(n *yaml.Node, depth int, what string) ([]*yaml.Node, error) {
	n, err := p.visit(n, depth)
	if err != nil {
		return nil, err
	}
	if n.Kind != yaml.SequenceNode {
		return nil, errAt(n, "%s must be a sequence", what)
	}
	return n.Content, nil
}

// scalar returns the text of a scalar (numbers and booleans keep their source
// spelling); null is "".
func (p *parser) scalar(n *yaml.Node, depth int, what string) (string, error) {
	n, err := p.visit(n, depth)
	if err != nil {
		return "", err
	}
	if n.Kind != yaml.ScalarNode {
		return "", errAt(n, "%s must be a scalar", what)
	}
	if n.ShortTag() == "!!null" {
		return "", nil
	}
	return n.Value, p.template(n, n.Value)
}

// template checks the ${{ }} syntax of a string, without evaluating it.
//
// A scalar reached through an alias is the anchored node itself, so each node
// is parsed once: re-parsing it per visit multiplied the parser's cost by the
// number of aliases (the bytes were charged, the parse's allocations were not).
func (p *parser) template(at *yaml.Node, s string) error {
	if p.tmplOK[at] {
		return nil
	}
	if _, err := expr.ParseTemplate(s, p.lim.Expr); err != nil {
		return errAt(at, "%v", err)
	}
	if p.tmplOK == nil {
		p.tmplOK = map[*yaml.Node]bool{}
	}
	p.tmplOK[at] = true
	return nil
}

func (p *parser) strMap(n *yaml.Node, depth int, what string) (map[string]string, []string, error) {
	ps, err := p.pairs(n, depth, what)
	if err != nil {
		return nil, nil, err
	}
	m := make(map[string]string, len(ps))
	order := make([]string, 0, len(ps))
	for _, kv := range ps {
		v, err := p.scalar(kv.val, depth+1, what+"."+kv.key)
		if err != nil {
			return nil, nil, err
		}
		m[kv.key] = v
		order = append(order, kv.key)
	}
	return m, order, nil
}

// strList accepts a scalar or a sequence of scalars.
func (p *parser) strList(n *yaml.Node, depth int, what string) ([]string, error) {
	n, err := p.visit(n, depth)
	if err != nil {
		return nil, err
	}
	if n.Kind == yaml.ScalarNode {
		s, err := p.scalar(n, depth, what)
		return []string{s}, err
	}
	items, err := p.seq(n, depth, what)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		s, err := p.scalar(it, depth+1, what)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

func (p *parser) checkKeys(ps []pair, what string, allowed ...string) error {
	ok := map[string]bool{}
	for _, a := range allowed {
		ok[a] = true
	}
	for _, kv := range ps {
		if !ok[kv.key] {
			return errAt(kv.knd, "unknown key %q in %s", kv.key, what)
		}
	}
	return nil
}

var jobIDRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,99}$`)

func (p *parser) workflow(root *yaml.Node) (*Workflow, error) {
	ps, err := p.pairs(root, 1, "workflow")
	if err != nil {
		return nil, err
	}
	if err := p.checkKeys(ps, "workflow", "name", "run-name", "on", "env", "permissions", "concurrency", "defaults", "jobs"); err != nil {
		return nil, err
	}
	w := &Workflow{}
	var jobsNode *yaml.Node
	for _, kv := range ps {
		switch kv.key {
		case "name":
			w.Name, err = p.scalar(kv.val, 2, "name")
		case "run-name":
			w.RunName, err = p.scalar(kv.val, 2, "run-name")
		case "on":
			err = p.on(w, kv.val)
		case "env":
			w.Env, _, err = p.strMap(kv.val, 2, "env")
		case "permissions":
			w.Permissions, err = p.permissions(kv.val, 2)
		case "concurrency":
			w.Concurrency, err = p.concurrency(kv.val, 2)
		case "defaults":
			w.Defaults, err = p.defaults(kv.val, 2)
		case "jobs":
			jobsNode = kv.val
		}
		if err != nil {
			return nil, err
		}
	}
	if w.On == nil {
		return nil, errAt(root, "missing \"on\"")
	}
	if jobsNode == nil {
		return nil, errAt(root, "missing \"jobs\"")
	}
	jps, err := p.pairs(jobsNode, 2, "jobs")
	if err != nil {
		return nil, err
	}
	if len(jps) == 0 {
		return nil, errAt(jobsNode, "jobs is empty")
	}
	if len(jps) > p.lim.MaxJobs {
		return nil, errAt(jobsNode, "more than %d jobs", p.lim.MaxJobs)
	}
	w.Jobs = make(map[string]*Job, len(jps))
	for _, kv := range jps {
		if !jobIDRe.MatchString(kv.key) {
			return nil, errAt(kv.knd, "invalid job id %q", kv.key)
		}
		j, err := p.job(kv.key, kv.val)
		if err != nil {
			return nil, err
		}
		w.Jobs[kv.key] = j
		w.JobOrder = append(w.JobOrder, kv.key)
	}
	for _, id := range w.JobOrder {
		for _, need := range w.Jobs[id].Needs {
			if _, ok := w.Jobs[need]; !ok {
				return nil, newError(w.Jobs[id].Line, 0, fmt.Sprintf("job %q needs unknown job %q", id, need))
			}
		}
	}
	return w, nil
}

func (p *parser) on(w *Workflow, n *yaml.Node) error {
	n, err := p.visit(n, 2)
	if err != nil {
		return err
	}
	w.On = map[string]*Event{}
	add := func(name string, e *Event) error {
		if len(name) > MaxEventName {
			return errAt(n, "event name longer than %d bytes", MaxEventName)
		}
		w.On[name] = e
		w.OnOrder = append(w.OnOrder, name)
		return nil
	}
	switch n.Kind {
	case yaml.ScalarNode, yaml.SequenceNode:
		names, err := p.strList(n, 2, "on")
		if err != nil {
			return err
		}
		for _, nm := range names {
			if nm == "" {
				return errAt(n, "empty event name")
			}
			if _, dup := w.On[nm]; dup {
				return errAt(n, "event %q listed twice", nm)
			}
			if err := add(nm, &Event{Line: n.Line}); err != nil {
				return err
			}
		}
		return nil
	}
	ps, err := p.pairs(n, 2, "on")
	if err != nil {
		return err
	}
	for _, kv := range ps {
		e, err := p.event(kv)
		if err != nil {
			return err
		}
		if err := add(kv.key, e); err != nil {
			return err
		}
	}
	return nil
}

// MaxEventName bounds the name of a trigger event (GitHub's longest is 31).
const MaxEventName = 64

var cronRe = regexp.MustCompile(`^[0-9*/,\-A-Za-z?LW#]+$`)

func (p *parser) event(kv pair) (*Event, error) {
	e := &Event{Line: kv.line}
	v, err := p.visit(kv.val, 3)
	if err != nil {
		return nil, err
	}
	if v.Kind == yaml.ScalarNode && v.ShortTag() == "!!null" {
		return e, nil
	}
	if kv.key == "schedule" {
		items, err := p.seq(v, 3, "schedule")
		if err != nil {
			return nil, err
		}
		if len(items) == 0 {
			return nil, errAt(v, "schedule is empty")
		}
		for _, it := range items {
			ips, err := p.pairs(it, 4, "schedule entry")
			if err != nil {
				return nil, err
			}
			if err := p.checkKeys(ips, "schedule entry", "cron"); err != nil || len(ips) != 1 {
				if err == nil {
					err = errAt(it, "schedule entry needs a cron")
				}
				return nil, err
			}
			c, err := p.scalar(ips[0].val, 5, "cron")
			if err != nil {
				return nil, err
			}
			fields := strings.Fields(c)
			if len(fields) != 5 || !cronRe.MatchString(strings.Join(fields, "")) {
				return nil, errAt(ips[0].val, "cron must have five fields")
			}
			e.Crons = append(e.Crons, strings.Join(fields, " "))
		}
		return e, nil
	}
	ps, err := p.pairs(v, 3, "on."+kv.key)
	if err != nil {
		return nil, err
	}
	for _, f := range ps {
		var dst *[]string
		switch f.key {
		case "types":
			dst = &e.Types
		case "branches":
			dst = &e.Branches
		case "branches-ignore":
			dst = &e.BranchesIgnore
		case "tags":
			dst = &e.Tags
		case "tags-ignore":
			dst = &e.TagsIgnore
		case "paths":
			dst = &e.Paths
		case "paths-ignore":
			dst = &e.PathsIgnore
		case "workflows":
			dst = &e.Workflows
		case "inputs", "outputs", "secrets":
			if kv.key != "workflow_dispatch" && kv.key != "workflow_call" {
				return nil, errAt(f.knd, "%q is not valid for %s", f.key, kv.key)
			}
			if f.key == "inputs" {
				if err := p.inputs(e, f.val); err != nil {
					return nil, err
				}
			} else if _, err := p.pairs(f.val, 4, f.key); err != nil {
				return nil, err
			}
			continue
		default:
			return nil, errAt(f.knd, "unknown key %q in on.%s", f.key, kv.key)
		}
		list, err := p.strList(f.val, 4, f.key)
		if err != nil {
			return nil, err
		}
		if len(list) > p.lim.MaxAxisValues {
			return nil, errAt(f.val, "more than %d entries in %s", p.lim.MaxAxisValues, f.key)
		}
		switch f.key {
		case "branches", "tags", "paths", "branches-ignore", "tags-ignore", "paths-ignore":
			if err := CheckFilter(list, !strings.HasSuffix(f.key, "-ignore")); err != nil {
				return nil, errAt(f.val, "on.%s.%s: %v", kv.key, f.key, err)
			}
			var n int
			list, n = dedupFilter(list)
			if p.filter += n; p.filter > p.lim.MaxFilterBytes {
				return nil, errAt(f.val, "the distinct filter patterns of the workflow are longer than %d bytes", p.lim.MaxFilterBytes)
			}
		}
		*dst = list
	}
	if len(e.Branches) > 0 && len(e.BranchesIgnore) > 0 {
		return nil, errAt(v, "branches and branches-ignore cannot both be set")
	}
	if len(e.Tags) > 0 && len(e.TagsIgnore) > 0 {
		return nil, errAt(v, "tags and tags-ignore cannot both be set")
	}
	if len(e.Paths) > 0 && len(e.PathsIgnore) > 0 {
		return nil, errAt(v, "paths and paths-ignore cannot both be set")
	}
	return e, nil
}

func (p *parser) inputs(e *Event, n *yaml.Node) error {
	ps, err := p.pairs(n, 4, "inputs")
	if err != nil {
		return err
	}
	if len(ps) > p.lim.MaxAxisValues {
		return errAt(n, "more than %d inputs", p.lim.MaxAxisValues)
	}
	e.Inputs = map[string]*Input{}
	for _, kv := range ps {
		in := &Input{}
		v, err := p.visit(kv.val, 5)
		if err != nil {
			return err
		}
		if !(v.Kind == yaml.ScalarNode && v.ShortTag() == "!!null") {
			ips, err := p.pairs(v, 5, "input "+kv.key)
			if err != nil {
				return err
			}
			if err := p.checkKeys(ips, "input", "description", "required", "default", "type", "options", "deprecationMessage"); err != nil {
				return err
			}
			for _, f := range ips {
				switch f.key {
				case "description":
					in.Description, err = p.scalar(f.val, 6, f.key)
				case "required":
					var s string
					s, err = p.scalar(f.val, 6, f.key)
					in.Required = s == "true"
				case "default":
					in.Default, err = p.scalar(f.val, 6, f.key)
					in.HasDefault = true
				case "type":
					in.Type, err = p.scalar(f.val, 6, f.key)
				case "options":
					in.Options, err = p.strList(f.val, 6, f.key)
				}
				if err != nil {
					return err
				}
			}
		}
		e.Inputs[kv.key] = in
		e.InputOrder = append(e.InputOrder, kv.key)
	}
	return nil
}

var permValues = map[string]bool{"read": true, "write": true, "none": true}

func (p *parser) permissions(n *yaml.Node, depth int) (*Permissions, error) {
	v, err := p.visit(n, depth)
	if err != nil {
		return nil, err
	}
	if v.Kind == yaml.ScalarNode {
		s := v.Value
		if s != "read-all" && s != "write-all" {
			return nil, errAt(v, "permissions must be read-all, write-all or a mapping")
		}
		return &Permissions{All: s}, nil
	}
	m, _, err := p.strMap(v, depth, "permissions")
	if err != nil {
		return nil, err
	}
	for k, val := range m {
		if !permValues[val] {
			return nil, errAt(v, "permission %q must be read, write or none", k)
		}
	}
	return &Permissions{Scopes: m}, nil
}

func (p *parser) concurrency(n *yaml.Node, depth int) (*Concurrency, error) {
	v, err := p.visit(n, depth)
	if err != nil {
		return nil, err
	}
	if v.Kind == yaml.ScalarNode {
		g, err := p.scalar(v, depth, "concurrency")
		return &Concurrency{Group: g}, err
	}
	ps, err := p.pairs(v, depth, "concurrency")
	if err != nil {
		return nil, err
	}
	if err := p.checkKeys(ps, "concurrency", "group", "cancel-in-progress"); err != nil {
		return nil, err
	}
	c := &Concurrency{}
	for _, kv := range ps {
		s, err := p.scalar(kv.val, depth+1, kv.key)
		if err != nil {
			return nil, err
		}
		if kv.key == "group" {
			c.Group = s
		} else {
			c.CancelInProgress = s
		}
	}
	if c.Group == "" {
		return nil, errAt(v, "concurrency needs a group")
	}
	return c, nil
}

func (p *parser) defaults(n *yaml.Node, depth int) (Defaults, error) {
	var d Defaults
	ps, err := p.pairs(n, depth, "defaults")
	if err != nil {
		return d, err
	}
	if err := p.checkKeys(ps, "defaults", "run"); err != nil {
		return d, err
	}
	for _, kv := range ps {
		rs, err := p.pairs(kv.val, depth+1, "defaults.run")
		if err != nil {
			return d, err
		}
		if err := p.checkKeys(rs, "defaults.run", "shell", "working-directory"); err != nil {
			return d, err
		}
		for _, r := range rs {
			s, err := p.scalar(r.val, depth+2, r.key)
			if err != nil {
				return d, err
			}
			if r.key == "shell" {
				d.Shell = s
			} else {
				d.WorkingDirectory = s
			}
		}
	}
	return d, nil
}

func (p *parser) job(id string, n *yaml.Node) (*Job, error) {
	ps, err := p.pairs(n, 3, "job "+id)
	if err != nil {
		return nil, err
	}
	if err := p.checkKeys(ps, "job", "name", "runs-on", "needs", "if", "env", "outputs", "strategy", "steps",
		"timeout-minutes", "continue-on-error", "container", "services", "permissions", "concurrency",
		"defaults", "environment", "uses", "with", "secrets"); err != nil {
		return nil, err
	}
	j := &Job{ID: id, Line: n.Line}
	var stepsNode *yaml.Node
	for _, kv := range ps {
		switch kv.key {
		case "name":
			j.Name, err = p.scalar(kv.val, 4, "name")
		case "runs-on":
			err = p.runsOn(j, kv.val)
		case "needs":
			j.Needs, err = p.strList(kv.val, 4, "needs")
			if err == nil && len(j.Needs) > p.lim.MaxNeeds {
				err = errAt(kv.val, "more than %d entries in needs", p.lim.MaxNeeds)
			}
		case "if":
			j.If, err = p.scalar(kv.val, 4, "if")
			if err == nil && j.If != "" {
				_, err = expr.ParseCondition(j.If, p.lim.Expr)
				if err != nil {
					err = errAt(kv.val, "%v", err)
				}
			}
		case "env":
			j.Env, _, err = p.strMap(kv.val, 4, "env")
		case "outputs":
			j.Outputs, _, err = p.strMap(kv.val, 4, "outputs")
		case "strategy":
			j.Strategy, err = p.strategy(kv.val)
		case "steps":
			stepsNode = kv.val
		case "timeout-minutes":
			j.TimeoutMinutes, err = p.scalar(kv.val, 4, kv.key)
		case "continue-on-error":
			j.ContinueOnError, err = p.scalar(kv.val, 4, kv.key)
		case "container":
			j.Container, err = p.container(kv.val, 4)
		case "services":
			err = p.services(j, kv.val)
		case "permissions":
			j.Permissions, err = p.permissions(kv.val, 4)
		case "concurrency":
			j.Concurrency, err = p.concurrency(kv.val, 4)
		case "defaults":
			j.Defaults, err = p.defaults(kv.val, 4)
		case "environment":
			j.Environment, err = p.environment(kv.val)
		case "uses":
			j.Uses, err = p.scalar(kv.val, 4, kv.key)
		case "with":
			j.With, _, err = p.strMap(kv.val, 4, "with")
		case "secrets":
			err = p.jobSecrets(j, kv.val)
		}
		if err != nil {
			return nil, err
		}
	}
	for i, need := range j.Needs {
		if need == id {
			return nil, errAt(n, "job %q needs itself", id)
		}
		if !jobIDRe.MatchString(need) {
			return nil, errAt(n, "invalid job id %q in needs[%d]", need, i)
		}
	}
	switch {
	case j.Uses != "":
		if stepsNode != nil || len(j.RunsOn) > 0 {
			return nil, errAt(n, "job %q: a reusable workflow call has no steps or runs-on", id)
		}
	case stepsNode == nil:
		return nil, errAt(n, "job %q has no steps", id)
	case len(j.RunsOn) == 0 && j.RunsOnGroup == "":
		return nil, errAt(n, "job %q has no runs-on", id)
	}
	if stepsNode != nil {
		items, err := p.seq(stepsNode, 4, "steps")
		if err != nil {
			return nil, err
		}
		if len(items) == 0 {
			return nil, errAt(stepsNode, "job %q has no steps", id)
		}
		if len(items) > p.lim.MaxSteps {
			return nil, errAt(stepsNode, "job %q has more than %d steps", id, p.lim.MaxSteps)
		}
		ids := map[string]bool{}
		for _, it := range items {
			s, err := p.step(it)
			if err != nil {
				return nil, err
			}
			if s.ID != "" {
				if ids[s.ID] {
					return nil, errAt(it, "duplicate step id %q", s.ID)
				}
				ids[s.ID] = true
			}
			j.Steps = append(j.Steps, s)
		}
	}
	return j, nil
}

func (p *parser) environment(n *yaml.Node) (string, error) {
	v, err := p.visit(n, 4)
	if err != nil {
		return "", err
	}
	if v.Kind == yaml.ScalarNode {
		return p.scalar(v, 4, "environment")
	}
	ps, err := p.pairs(v, 4, "environment")
	if err != nil {
		return "", err
	}
	for _, kv := range ps {
		if kv.key == "name" {
			return p.scalar(kv.val, 5, "environment.name")
		}
	}
	return "", nil
}

func (p *parser) jobSecrets(j *Job, n *yaml.Node) error {
	v, err := p.visit(n, 4)
	if err != nil {
		return err
	}
	if v.Kind == yaml.ScalarNode {
		if v.Value != "inherit" {
			return errAt(v, "secrets must be a mapping or inherit")
		}
		j.SecretsInherit = true
		return nil
	}
	j.Secrets, _, err = p.strMap(v, 4, "secrets")
	return err
}

func (p *parser) runsOn(j *Job, n *yaml.Node) error {
	v, err := p.visit(n, 4)
	if err != nil {
		return err
	}
	if v.Kind == yaml.MappingNode {
		ps, err := p.pairs(v, 4, "runs-on")
		if err != nil {
			return err
		}
		if err := p.checkKeys(ps, "runs-on", "group", "labels"); err != nil {
			return err
		}
		for _, kv := range ps {
			switch kv.key {
			case "group":
				j.RunsOnGroup, err = p.scalar(kv.val, 5, "group")
			case "labels":
				j.RunsOn, err = p.strList(kv.val, 5, "labels")
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
	j.RunsOn, err = p.strList(v, 4, "runs-on")
	return err
}

func (p *parser) container(n *yaml.Node, depth int) (*Container, error) {
	v, err := p.visit(n, depth)
	if err != nil {
		return nil, err
	}
	c := &Container{}
	if v.Kind == yaml.ScalarNode {
		c.Image, err = p.scalar(v, depth, "container")
		return c, err
	}
	ps, err := p.pairs(v, depth, "container")
	if err != nil {
		return nil, err
	}
	if err := p.checkKeys(ps, "container", "image", "credentials", "env", "ports", "volumes", "options"); err != nil {
		return nil, err
	}
	for _, kv := range ps {
		switch kv.key {
		case "image":
			c.Image, err = p.scalar(kv.val, depth+1, kv.key)
		case "options":
			c.Options, err = p.scalar(kv.val, depth+1, kv.key)
		case "env":
			c.Env, _, err = p.strMap(kv.val, depth+1, "env")
		case "ports":
			c.Ports, err = p.strList(kv.val, depth+1, kv.key)
		case "volumes":
			c.Volumes, err = p.strList(kv.val, depth+1, kv.key)
		case "credentials":
			var m map[string]string
			m, _, err = p.strMap(kv.val, depth+1, "credentials")
			if err == nil {
				c.Credentials = &Credentials{Username: m["username"], Password: m["password"]}
			}
		}
		if err != nil {
			return nil, err
		}
	}
	if c.Image == "" {
		return nil, errAt(v, "container needs an image")
	}
	return c, nil
}

func (p *parser) services(j *Job, n *yaml.Node) error {
	ps, err := p.pairs(n, 4, "services")
	if err != nil {
		return err
	}
	if len(ps) > p.lim.MaxAxisValues {
		return errAt(n, "more than %d services", p.lim.MaxAxisValues)
	}
	j.Services = map[string]*Container{}
	for _, kv := range ps {
		c, err := p.container(kv.val, 5)
		if err != nil {
			return err
		}
		j.Services[kv.key] = c
		j.ServiceOrder = append(j.ServiceOrder, kv.key)
	}
	return nil
}

func (p *parser) step(n *yaml.Node) (*Step, error) {
	ps, err := p.pairs(n, 5, "step")
	if err != nil {
		return nil, err
	}
	if err := p.checkKeys(ps, "step", "id", "name", "if", "uses", "run", "shell", "working-directory",
		"with", "env", "timeout-minutes", "continue-on-error"); err != nil {
		return nil, err
	}
	s := &Step{Line: n.Line}
	for _, kv := range ps {
		switch kv.key {
		case "id":
			s.ID, err = p.scalar(kv.val, 6, kv.key)
		case "name":
			s.Name, err = p.scalar(kv.val, 6, kv.key)
		case "if":
			s.If, err = p.scalar(kv.val, 6, kv.key)
			if err == nil && s.If != "" {
				if _, e := expr.ParseCondition(s.If, p.lim.Expr); e != nil {
					err = errAt(kv.val, "%v", e)
				}
			}
		case "uses":
			s.Uses, err = p.scalar(kv.val, 6, kv.key)
		case "run":
			s.Run, err = p.scalar(kv.val, 6, kv.key)
		case "shell":
			s.Shell, err = p.scalar(kv.val, 6, kv.key)
		case "working-directory":
			s.WorkingDirectory, err = p.scalar(kv.val, 6, kv.key)
		case "with":
			s.With, s.WithOrder, err = p.strMap(kv.val, 6, "with")
		case "env":
			s.Env, _, err = p.strMap(kv.val, 6, "env")
		case "timeout-minutes":
			s.TimeoutMinutes, err = p.scalar(kv.val, 6, kv.key)
		case "continue-on-error":
			s.ContinueOnError, err = p.scalar(kv.val, 6, kv.key)
		}
		if err != nil {
			return nil, err
		}
	}
	if (s.Uses == "") == (s.Run == "") {
		return nil, errAt(n, "a step needs exactly one of uses and run")
	}
	return s, nil
}

func (p *parser) strategy(n *yaml.Node) (*Strategy, error) {
	ps, err := p.pairs(n, 4, "strategy")
	if err != nil {
		return nil, err
	}
	if err := p.checkKeys(ps, "strategy", "matrix", "fail-fast", "max-parallel"); err != nil {
		return nil, err
	}
	st := &Strategy{Line: n.Line}
	for _, kv := range ps {
		switch kv.key {
		case "matrix":
			st.Matrix, err = p.matrix(kv.val)
		case "fail-fast":
			st.FailFast, err = p.scalar(kv.val, 5, kv.key)
		case "max-parallel":
			st.MaxParallel, err = p.scalar(kv.val, 5, kv.key)
		}
		if err != nil {
			return nil, err
		}
	}
	return st, nil
}

func (p *parser) matrix(n *yaml.Node) (*Matrix, error) {
	v, err := p.visit(n, 5)
	if err != nil {
		return nil, err
	}
	m := &Matrix{Axes: map[string][]any{}, AxisExprs: map[string]string{}}
	if v.Kind == yaml.ScalarNode {
		s, err := p.scalar(v, 5, "matrix")
		if err != nil {
			return nil, err
		}
		if !strings.Contains(s, "${{") {
			return nil, errAt(v, "matrix must be a mapping or an expression")
		}
		m.Expr = s
		return m, nil
	}
	ps, err := p.pairs(v, 5, "matrix")
	if err != nil {
		return nil, err
	}
	axes := 0
	for _, kv := range ps {
		val, err := p.visit(kv.val, 6)
		if err != nil {
			return nil, err
		}
		switch kv.key {
		case "include", "exclude":
			if val.Kind == yaml.ScalarNode {
				s, err := p.scalar(val, 6, kv.key)
				if err != nil {
					return nil, err
				}
				if !strings.Contains(s, "${{") {
					return nil, errAt(val, "%s must be a list or an expression", kv.key)
				}
				if kv.key == "include" {
					m.IncludeExpr = s
				} else {
					m.ExcludeExpr = s
				}
				continue
			}
			items, err := p.seq(val, 6, kv.key)
			if err != nil {
				return nil, err
			}
			if len(items) > p.lim.MaxAxisValues {
				return nil, errAt(val, "more than %d %s entries", p.lim.MaxAxisValues, kv.key)
			}
			for _, it := range items {
				o, err := p.object(it, 7, kv.key)
				if err != nil {
					return nil, err
				}
				if kv.key == "include" {
					m.Include = append(m.Include, o)
				} else {
					m.Exclude = append(m.Exclude, o)
				}
			}
		default:
			axes++
			if axes > p.lim.MaxMatrixAxes {
				return nil, errAt(v, "more than %d matrix axes", p.lim.MaxMatrixAxes)
			}
			m.AxisOrder = append(m.AxisOrder, kv.key)
			if val.Kind == yaml.ScalarNode {
				s, err := p.scalar(val, 6, kv.key)
				if err != nil {
					return nil, err
				}
				if !strings.Contains(s, "${{") {
					return nil, errAt(val, "matrix axis %q must be a list or an expression", kv.key)
				}
				m.AxisExprs[kv.key] = s
				continue
			}
			items, err := p.seq(val, 6, "matrix."+kv.key)
			if err != nil {
				return nil, err
			}
			if len(items) > p.lim.MaxAxisValues {
				return nil, errAt(val, "more than %d values in matrix axis %q", p.lim.MaxAxisValues, kv.key)
			}
			vals := make([]any, 0, len(items))
			for _, it := range items {
				a, err := p.toAny(it, 7)
				if err != nil {
					return nil, err
				}
				vals = append(vals, a)
			}
			m.Axes[kv.key] = vals
		}
	}
	return m, nil
}

func (p *parser) object(n *yaml.Node, depth int, what string) (map[string]any, error) {
	ps, err := p.pairs(n, depth, what)
	if err != nil {
		return nil, err
	}
	o := make(map[string]any, len(ps))
	for _, kv := range ps {
		a, err := p.toAny(kv.val, depth+1)
		if err != nil {
			return nil, err
		}
		o[kv.key] = a
	}
	return o, nil
}

// toAny converts a subtree to a JSON-shaped value (numbers as float64).
func (p *parser) toAny(n *yaml.Node, depth int) (any, error) {
	n, err := p.visit(n, depth)
	if err != nil {
		return nil, err
	}
	switch n.Kind {
	case yaml.ScalarNode:
		switch n.ShortTag() {
		case "!!null":
			return nil, nil
		case "!!bool":
			return n.Value == "true", nil
		case "!!int", "!!float":
			switch strings.ToLower(strings.TrimLeft(n.Value, "+-")) { // YAML's .nan and .inf
			case ".nan", ".inf":
				return nil, errAt(n, "a number must be finite")
			}
			f, err := strconv.ParseFloat(strings.ReplaceAll(n.Value, "_", ""), 64)
			if err != nil {
				var ne *strconv.NumError
				if errors.As(err, &ne) && errors.Is(ne.Err, strconv.ErrRange) {
					return nil, errAt(n, "a number must be finite") // 1e999 is +Inf
				}
				if i, err2 := strconv.ParseInt(n.Value, 0, 64); err2 == nil {
					return float64(i), nil
				}
				return n.Value, p.template(n, n.Value)
			}
			// ParseFloat reads "nan", "inf", "-inf" and "infinity" in any case,
			// which an explicit !!float or !!int tag can put in a matrix value
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, errAt(n, "a number must be finite")
			}
			return f, nil
		}
		return n.Value, p.template(n, n.Value)
	case yaml.SequenceNode:
		out := make([]any, 0, len(n.Content))
		for _, c := range n.Content {
			a, err := p.toAny(c, depth+1)
			if err != nil {
				return nil, err
			}
			out = append(out, a)
		}
		return out, nil
	case yaml.MappingNode:
		return p.object(n, depth, "object")
	}
	return nil, errAt(n, "unsupported YAML node")
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// SortedKeys returns the keys of m in order, for deterministic output.
func SortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
