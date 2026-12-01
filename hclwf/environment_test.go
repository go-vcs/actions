package hclwf

import (
	"strings"
	"testing"
)

func TestEnvironmentBlock(t *testing.T) {
	w, err := Parse([]byte(ml(inWorkflow(`environment {
  name = "prod"
  url  = "https://example.org/${github.run_id}"
}`))), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if got := w.Jobs["j"].Environment; got != "prod" {
		t.Fatalf("environment = %q", got)
	}
	w, err = Parse([]byte(ml(inWorkflow(`environment = "staging"`))), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if got := w.Jobs["j"].Environment; got != "staging" {
		t.Fatalf("environment = %q", got)
	}
}

func TestEnvironmentBlockRefusals(t *testing.T) {
	for want, body := range map[string]string{
		"takes 0 label": `environment "x" { name = "a" }`,
		"unknown attribute": `environment { name = "a"
  other = "b" }`,
	} {
		_, err := Parse([]byte(ml(inWorkflow(body))), Limits{})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: err = %v", want, err)
		}
	}
}
