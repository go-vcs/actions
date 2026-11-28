package workflow

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Every place that reads a node must hand its refusal up: a refusal that is
// dropped lets the parser carry on with nothing and answer differently.
func TestMalformedNodesAreRefusedWhereTheyAreRead(t *testing.T) {
	const job = "jobs: {a: {runs-on: x, steps: [{run: y}]}}\n"
	for _, c := range []struct{ name, src, want string }{
		{"schedule not a list", "on: {schedule: x}\n" + job, "must be a sequence"},
		{"schedule entry not a mapping", "on: {schedule: [x]}\n" + job, "must be a mapping"},
		{"cron not a scalar", "on: {schedule: [{cron: [a]}]}\n" + job, "must be a scalar"},
		{"concurrency a list", "on: push\nconcurrency: [a]\n" + job, "must be a mapping"},
		{"concurrency group a list", "on: push\nconcurrency: {group: [a]}\n" + job, "must be a scalar"},
		{"runs-on duplicate key", "on: push\njobs: {a: {runs-on: {group: a, group: b}, steps: [{run: y}]}}\n", "duplicate key"},
		{"runs-on group a list", "on: push\njobs: {a: {runs-on: {group: [a]}, steps: [{run: y}]}}\n", "must be a scalar"},
		{"runs-on labels a mapping", "on: push\njobs: {a: {runs-on: {labels: {a: b}}, steps: [{run: y}]}}\n", "labels"},
		{"container a list", "on: push\njobs: {a: {runs-on: x, container: [a], steps: [{run: y}]}}\n", "must be a mapping"},
		{"job a scalar", "on: push\njobs: {a: x}\n", "must be a mapping"},
		{"step a scalar", "on: push\njobs: {a: {runs-on: x, steps: [x]}}\n", "must be a mapping"},
		{"matrix a list", "on: push\njobs: {a: {runs-on: x, strategy: {matrix: [a]}, steps: [{run: y}]}}\n", "must be a mapping"},
		{"matrix axis a mapping", "on: push\njobs: {a: {runs-on: x, strategy: {matrix: {os: {a: b}}}, steps: [{run: y}]}}\n", "sequence"},
		{"nested merge key", "on: push\nenv: {a: &m {<<: {k: v}}, <<: *m}\n" + job, "nested merge key"},
	} {
		_, err := Parse([]byte(c.src), Limits{})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

func TestNullScalarIsEmpty(t *testing.T) {
	w, err := Parse([]byte("on: push\nname: ~\njobs: {a: {runs-on: x, steps: [{run: y}]}}\n"), Limits{})
	if err != nil || w.Name != "" {
		t.Errorf("%q %v", w.Name, err)
	}
}

func TestVisitRefusesBrokenAliases(t *testing.T) {
	p := &parser{lim: Limits{}.withDefaults()}
	target := &yaml.Node{Kind: yaml.ScalarNode, Value: "x"}
	mid := &yaml.Node{Kind: yaml.AliasNode, Alias: target}
	for name, n := range map[string]*yaml.Node{
		"dangling":      {Kind: yaml.AliasNode},
		"three aliases": {Kind: yaml.AliasNode, Alias: &yaml.Node{Kind: yaml.AliasNode, Alias: mid}},
	} {
		guarded(t, name, func() {
			if _, err := p.visit(n, 0); err == nil {
				t.Errorf("%s accepted", name)
			}
		})
	}
	if v, err := p.visit(mid, 0); err != nil || v != target {
		t.Errorf("a plain alias: %v %v", v, err)
	}
}
