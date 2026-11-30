// Package convert writes a GitHub Actions workflow, in YAML, as an HCL
// workflow document, the native format of go-vcs (package hclwf).
//
// The converter does not trust itself. Convert parses its own output with
// hclwf, builds both workflow models, and returns the HCL only when the two
// models are the same (an expression compared in canonical form, a position
// ignored). A document the HCL format cannot say, or the converter cannot
// write, is refused with the place and the key, never silently changed.
// Comments and the layout of the YAML are not carried over: they are not part
// of the model.
package convert

import (
	"fmt"

	"github.com/go-vcs/actions/hclwf"
	"github.com/go-vcs/actions/workflow"
	"gopkg.in/yaml.v3"
)

// Convert returns the HCL text of the workflow in src, or the reason it cannot
// be written without changing what the workflow means.
func Convert(src []byte) (out []byte, err error) {
	want, err := workflow.Parse(src, workflow.Limits{})
	if err != nil {
		return nil, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(src, &doc); err != nil {
		return nil, fmt.Errorf("yaml: %w", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		return nil, &Error{Msg: "the file holds no workflow"}
	}
	hcl, err := emit(doc.Content[0])
	if err != nil {
		return nil, err
	}
	if err := verify(hcl, want); err != nil {
		return nil, err
	}
	return hcl, nil
}

// verify parses the HCL and compares its model with the model of the YAML.
func verify(hcl []byte, want *workflow.Workflow) error {
	got, err := hclwf.Parse(hcl, hclwf.Limits{})
	if err != nil {
		return fmt.Errorf("the workflow cannot be written in HCL: %w", err)
	}
	if path, differs := firstDifference(dump(want), dump(got)); differs {
		return &Error{Msg: fmt.Sprintf("the workflow does not survive the conversion (it differs at %s); nothing was written", path)}
	}
	return nil
}

// emit writes the HCL text, turning the emitter's refusals back into errors.
func emit(root *yaml.Node) (out []byte, err error) {
	e := &emitter{}
	defer func() {
		if r := recover(); r != nil {
			ce, ok := r.(*Error)
			if !ok {
				panic(r)
			}
			out, err = nil, ce
		}
	}()
	e.workflow(root)
	return e.buf, nil
}
