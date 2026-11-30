package convert

import (
	"gopkg.in/yaml.v3"
)

// The schema, as the inverse of hclwf/build.go: where that file reads a block
// or an attribute into a YAML node, this one writes the node as one.

var (
	workflowAttrs = map[string]kind{"run-name": kScalar, "env": kMap, "permissions": kPerm}
	eventAttrs    = map[string]kind{
		"types": kList, "branches": kList, "branches-ignore": kList, "tags": kList, "tags-ignore": kList,
		"paths": kList, "paths-ignore": kList, "workflows": kList,
	}
	inputAttrs = map[string]kind{
		"description": kScalar, "required": kScalar, "default": kScalar, "type": kScalar, "options": kList,
	}
	jobAttrs = map[string]kind{
		"name": kScalar, "runs-on": kRunsOn, "needs": kList, "if": kCond, "env": kMap, "outputs": kMap,
		"timeout-minutes": kScalar, "continue-on-error": kScalar, "environment": kScalar, "uses": kScalar,
		"with": kMap, "secrets": kPerm, "permissions": kPerm,
	}
	strategyAttrs = map[string]kind{"matrix": kAny, "fail-fast": kScalar, "max-parallel": kScalar}
	stepAttrs     = map[string]kind{
		"name": kScalar, "if": kCond, "uses": kScalar, "run": kScalar, "shell": kScalar, "working-directory": kScalar,
		"with": kMap, "env": kMap, "timeout-minutes": kScalar, "continue-on-error": kScalar,
	}
	containerAttrs   = map[string]kind{"image": kScalar, "env": kMap, "ports": kList, "volumes": kList, "options": kScalar}
	credentialsAttrs = map[string]kind{"username": kScalar, "password": kScalar}
	concurrencyAttrs = map[string]kind{"group": kScalar, "cancel-in-progress": kScalar}
	environmentAttrs = map[string]kind{"name": kScalar, "url": kScalar}
	defaultsAttrs    = map[string]kind{"shell": kScalar, "working-directory": kScalar}
)

func (e *emitter) workflow(root *yaml.Node) {
	name := ""
	for _, p := range e.pairs(root) {
		if p.key == "name" {
			v := deref(p.val)
			if v.Kind != yaml.ScalarNode {
				e.fail(v, "a scalar is expected")
			}
			name = v.Value
		}
	}
	e.line(0, "workflow "+quote(name)+" {")
	e.body(2, root, workflowAttrs, func(p pair) bool {
		switch p.key {
		case "name":
		case "on":
			e.on(p.val)
		case "concurrency":
			e.concurrency(2, p.val)
		case "defaults":
			e.defaults(2, p.val)
		case "jobs":
			for _, j := range e.pairs(p.val) {
				e.job(j)
			}
		default:
			return false
		}
		return true
	})
	e.line(0, "}")
}

func (e *emitter) on(n *yaml.Node) {
	n = deref(n)
	switch n.Kind {
	case yaml.ScalarNode:
		e.event(n, n.Value, nil)
	case yaml.SequenceNode:
		for _, c := range n.Content {
			c = deref(c)
			if c.Kind != yaml.ScalarNode {
				e.fail(c, "an event name is expected")
			}
			e.event(c, c.Value, nil)
		}
	default:
		for _, p := range e.pairs(n) {
			e.event(p.keyNode, p.key, p.val)
		}
	}
}

func (e *emitter) event(at *yaml.Node, name string, v *yaml.Node) {
	e.block(2, "on "+quote(name), func() {
		if v == nil || isNull(deref(v)) {
			return
		}
		if name == "schedule" {
			e.schedule(4, v)
			return
		}
		e.body(4, v, eventAttrs, func(p pair) bool {
			if p.key != "inputs" {
				return false
			}
			for _, in := range e.pairs(p.val) {
				e.block(4, "input "+quote(in.key), func() {
					if !isNull(deref(in.val)) {
						e.body(6, in.val, inputAttrs, nil)
					}
				})
			}
			return true
		})
	})
}

// schedule writes the list of {cron: ...} as the cron attribute.
func (e *emitter) schedule(ind int, v *yaml.Node) {
	v = deref(v)
	if v.Kind != yaml.SequenceNode {
		e.fail(v, "schedule is a list of { cron: ... }")
	}
	var crons []*yaml.Node
	for _, item := range v.Content {
		ps := e.pairs(item)
		if len(ps) != 1 || ps[0].key != "cron" {
			e.fail(item, "a schedule entry is { cron: ... } and nothing else")
		}
		crons = append(crons, ps[0].val)
	}
	seq := &yaml.Node{Kind: yaml.SequenceNode, Content: crons, Line: v.Line, Column: v.Column}
	e.line(ind, "cron = "+e.value(kList, seq, ind, true))
}

func (e *emitter) concurrency(ind int, v *yaml.Node) {
	e.block(ind, "concurrency", func() {
		if d := deref(v); d.Kind == yaml.ScalarNode {
			e.line(ind+2, "group = "+e.value(kScalar, d, ind+2, true))
			return
		}
		e.body(ind+2, v, concurrencyAttrs, nil)
	})
}

// defaults is { run: { shell, working-directory } }, written as one block.
func (e *emitter) defaults(ind int, v *yaml.Node) {
	e.block(ind, "defaults", func() {
		for _, p := range e.pairs(v) {
			if p.key != "run" {
				e.fail(p.keyNode, "the key %q cannot be written in HCL", short(p.key))
			}
			e.body(ind+2, p.val, defaultsAttrs, nil)
		}
	})
}

func (e *emitter) job(j pair) {
	e.block(2, "job "+quote(j.key), func() {
		e.body(4, j.val, jobAttrs, func(p pair) bool {
			switch p.key {
			case "strategy":
				e.block(4, "strategy", func() { e.body(6, p.val, strategyAttrs, nil) })
			case "steps":
				sv := deref(p.val)
				if sv.Kind != yaml.SequenceNode {
					e.fail(sv, "steps is a list")
				}
				for _, s := range sv.Content {
					e.step(s)
				}
			case "container":
				e.container(4, "container", p.val)
			case "services":
				for _, s := range e.pairs(p.val) {
					e.container(4, "service "+quote(s.key), s.val)
				}
			case "concurrency":
				e.concurrency(4, p.val)
			case "defaults":
				e.defaults(4, p.val)
			case "environment":
				e.block(4, "environment", func() { e.body(6, p.val, environmentAttrs, nil) })
			default:
				return false
			}
			return true
		})
	})
}

func (e *emitter) step(s *yaml.Node) {
	header := "step"
	for _, p := range e.pairs(s) {
		if p.key == "id" {
			v := deref(p.val)
			if v.Kind != yaml.ScalarNode {
				e.fail(v, "a step id is a scalar")
			}
			header += " " + quote(v.Value)
		}
	}
	e.block(4, header, func() {
		e.body(6, s, stepAttrs, func(p pair) bool { return p.key == "id" })
	})
}

// container writes a job container or a service: an image alone may be a scalar.
func (e *emitter) container(ind int, header string, v *yaml.Node) {
	e.block(ind, header, func() {
		if d := deref(v); d.Kind == yaml.ScalarNode {
			e.line(ind+2, "image = "+e.value(kScalar, d, ind+2, true))
			return
		}
		e.body(ind+2, v, containerAttrs, func(p pair) bool {
			switch p.key {
			case "credentials":
				e.block(ind+2, "credentials", func() { e.body(ind+4, p.val, credentialsAttrs, nil) })
				return true
			}
			return false
		})
	})
}
