package expr

import (
	"strings"
	"testing"
)

// The last charge of a template part is the copy of its text: a budget that
// covers every node but not the text refuses.
func TestRound3TemplateTextIsCharged(t *testing.T) {
	tp, err := ParseTemplate("a${{ github.s }}", Limits{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := map[string]any{"github": map[string]any{"s": strings.Repeat("x", 1000)}}
	if _, err := tp.Eval(&Env{Contexts: ctx, Limits: Limits{MaxWork: 500}}); err == nil || !strings.Contains(err.Error(), "work budget") {
		t.Errorf("%v", err)
	}
	if v, err := tp.Eval(&Env{Contexts: ctx, Limits: Limits{MaxWork: 1100}}); err != nil || len(v.(string)) != 1001 {
		t.Errorf("%v", err)
	}
}

// A literal over the result bound is refused as it is read, not after it has
// been copied whole.
func TestRound3FormatLiteralRefusedWhileCopying(t *testing.T) {
	env := &Env{Limits: Limits{MaxResult: 1 << 20}, Contexts: map[string]any{"github": map[string]any{"s": strings.Repeat("x", 8<<20)}}}
	before := totalAlloc()
	_, err := Evaluate("format(github.s)", env)
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("%v", err)
	}
	if used := (totalAlloc() - before) >> 20; used > 6 {
		t.Errorf("%d MiB allocated before the refusal", used)
	}
}
