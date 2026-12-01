package workflow

import "gopkg.in/yaml.v3"

// ParseNode parses a workflow from an already-built YAML node tree: the entry
// point of a front end whose own syntax is not YAML (hclwf builds the tree from
// HCL). The tree goes through exactly the checks and bounds Parse applies to a
// decoded document, so two front ends cannot disagree about what a valid
// workflow is. root is the top-level mapping; size is the byte length of the
// source text, kept in Workflow.Size.
func ParseNode(root *yaml.Node, size int, lim Limits) (*Workflow, error) {
	p := &parser{lim: lim.withDefaults()}
	w, err := p.workflow(root)
	if w != nil {
		w.Size = size
	}
	return w, err
}
