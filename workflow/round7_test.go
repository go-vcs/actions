package workflow

import (
	"strings"
	"testing"
)

// explicitEchoes puts k in the places a KEY names it, as an explicit "? key"
// entry: yaml.v3 refuses an implicit (simple) key over 1024 bytes before the
// parser sees the document, so the plain documents of echoes() never reach the
// parser for those places.
func explicitEchoes(k string) map[string]string {
	const tail = "jobs:\n  a:\n    runs-on: x\n    steps: [{run: y}]\n"
	return map[string]string{
		"workflow key":    "on: push\n? " + k + "\n: 1\njobs: {}\n",
		"duplicate key":   head + "    env: {? " + k + " : 1, ? " + k + " : 2}\n",
		"job id":          "on: push\njobs:\n  ? " + k + "\n  :\n    runs-on: x\n    steps: [{run: y}]\n",
		"matrix axis":     head + "    strategy:\n      matrix:\n        ? " + k + "\n        : v\n",
		"job key":         head + "    ? " + k + "\n    : 1\n",
		"permission":      head + "    permissions: {? " + k + " : read}\n",
		"matrix key":      head + "    strategy:\n      matrix:\n        include: [{? " + k + " : [1]}]\n",
		"step key":        "on: push\njobs:\n  a:\n    runs-on: x\n    steps: [{? " + k + " : y}]\n",
		"concurrency key": head + "    concurrency: {? " + k + " : 1}\n",
		"defaults key":    head + "    defaults: {? " + k + " : 1}\n",
		"container key":   head + "    container: {? " + k + " : 1}\n",
		"input key":       "on: {workflow_dispatch: {inputs: {a: {? " + k + " : 1}}}}\n" + tail,
		"event key":       "on: {? " + k + " : {}}\n" + tail,
	}
}

// The explicit-key documents reach the PARSER (the refusal is not the YAML
// library's key-length one), and no error echoes them.
func TestRound7ExplicitKeysReachTheParserAndAreNotEchoed(t *testing.T) {
	k := strings.Repeat("k", 100<<10)
	for name, doc := range explicitEchoes(k) {
		_, err := Parse([]byte(doc), Limits{})
		if err == nil {
			// an arbitrary matrix key and an unvalidated permission name are
			// legitimately accepted: there is no error to echo
			if name != "matrix key" && name != "permission" {
				t.Errorf("%s: accepted", name)
			}
			continue
		}
		if strings.Contains(err.Error(), "invalid YAML") {
			t.Errorf("%s: never reached the parser: %v", name, err)
		}
		if len(err.Error()) > maxErrText || strings.Contains(err.Error(), strings.Repeat("k", 200)) {
			t.Errorf("%s: error of %d bytes", name, len(err.Error()))
		}
	}
}

// Of the plain documents of echoes(), the ones that name k as a KEY are refused
// by the YAML library: list them, so a change of library cannot silently turn
// the vacuous cases into real ones without the explicit variants following.
func TestRound7PlainKeyDocumentsAreTheYAMLLibrarys(t *testing.T) {
	k := strings.Repeat("k", 100<<10)
	reached := 0
	for _, doc := range echoes(k) {
		if _, err := Parse([]byte(doc), Limits{}); err != nil && !strings.Contains(err.Error(), "invalid YAML") {
			reached++
		}
	}
	if reached == 0 {
		t.Fatal("no plain document reaches the parser")
	}
	if reached == len(echoes(k)) {
		t.Log("every plain document now reaches the parser: the explicit variants are redundant")
	}
}

// An event name is bounded: a 100 KiB one under on: is refused, as a mapping
// key, in a list and as a scalar.
func TestRound7EventNameIsCapped(t *testing.T) {
	const tail = "jobs:\n  a:\n    runs-on: x\n    steps: [{run: y}]\n"
	big := strings.Repeat("e", 100<<10)
	docs := map[string]string{
		"mapping": "on: {? " + big + " : {}}\n" + tail,
		"list":    "on: [" + big + "]\n" + tail,
		"scalar":  "on: " + big + "\n" + tail,
	}
	for name, doc := range docs {
		_, err := Parse([]byte(doc), Limits{})
		if err == nil || !strings.Contains(err.Error(), "event name longer than") {
			t.Errorf("%s: %v", name, err)
		}
		if err != nil && len(err.Error()) > maxErrText {
			t.Errorf("%s: error of %d bytes", name, len(err.Error()))
		}
	}
	ok := "on: {" + strings.Repeat("e", MaxEventName) + ": {}}\n" + tail
	if _, err := Parse([]byte(ok), Limits{}); err != nil {
		t.Errorf("a name of MaxEventName bytes: %v", err)
	}
}

// needs is bounded, and the workflow records the size of its text.
func TestRound7NeedsIsCappedAndSizeRecorded(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("on: push\njobs:\n  a: {runs-on: x, steps: [{run: y}]}\n  b:\n    runs-on: x\n    steps: [{run: y}]\n    needs: [")
	for i := 0; i < 45000; i++ {
		sb.WriteString("a,")
	}
	sb.WriteString("a]\n")
	_, err := Parse([]byte(sb.String()), Limits{})
	if err == nil || !strings.Contains(err.Error(), "entries in needs") {
		t.Fatalf("45000 needs: %v", err)
	}
	src := head
	w, err := Parse([]byte(src), Limits{})
	if err != nil || w.Size != len(src) {
		t.Fatalf("size %d, want %d (%v)", w.Size, len(src), err)
	}
}
