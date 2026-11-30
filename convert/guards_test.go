package convert

import (
	"strings"
	"testing"

	"github.com/go-vcs/actions/workflow"
	"gopkg.in/yaml.v3"
)

const head = "name: x\non: push\njobs:\n  j:\n    runs-on: x\n"

func TestVerifyRefusesAnUnparsableOrDifferentDocument(t *testing.T) {
	want, err := workflow.Parse([]byte(head+"    steps:\n      - run: x\n"), workflow.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if err := verify([]byte("workflow {"), want); err == nil || !strings.Contains(err.Error(), "cannot be written") {
		t.Fatalf("unparsable: %v", err)
	}
	other := mustConvert(t, head+"    steps:\n      - run: y\n")
	err = verify([]byte(other), want)
	if err == nil || !strings.Contains(err.Error(), "does not survive") {
		t.Fatalf("different: %v", err)
	}
	if err := verify([]byte(mustConvert(t, head+"    steps:\n      - run: x\n")), want); err != nil {
		t.Fatalf("same: %v", err)
	}
}

func TestConvertRefusesWhatDoesNotSurvive(t *testing.T) {
	out, err := Convert([]byte(head + "    steps:\n      - run: 'echo $${{ github.sha }}'\n"))
	if err == nil || out != nil {
		t.Fatalf("a dollar before an interpolation was written: %q %v", out, err)
	}
}

func TestTheWorkflowParserSpeaksFirst(t *testing.T) {
	_, err := Convert([]byte(head + "    unknown-key: 1\n    steps:\n      - run: x\n"))
	if err == nil || !strings.Contains(err.Error(), `unknown key "unknown-key"`) {
		t.Fatalf("err = %v", err)
	}
}

func TestRootOf(t *testing.T) {
	if rootOf([]byte("a: [")) != nil || rootOf(nil) != nil {
		t.Fatal("a text that is not one document has a root")
	}
	if n := rootOf([]byte("a: 1\n")); n == nil || n.Kind != yaml.MappingNode {
		t.Fatalf("a mapping: %v", n)
	}
	if _, err := emit(nil); err == nil {
		t.Fatal("a nil root was emitted")
	}
}

func TestAnchorsAreFollowed(t *testing.T) {
	src := "name: x\non: push\njobs:\n  a:\n    runs-on: x\n    env: &e\n      A: '1'\n    steps:\n      - run: x\n  b:\n    runs-on: x\n    env: *e\n    steps:\n      - run: x\n"
	if n := strings.Count(mustConvert(t, src), `A = "1"`); n != 2 {
		t.Fatalf("A written %d times", n)
	}
}

func TestShortCutsLongNames(t *testing.T) {
	k48, k49 := strings.Repeat("k", 48), strings.Repeat("k", 49)
	if short(k48) != k48 || short(k49) != k48+"..." {
		t.Fatalf("short: %q %q", short(k48), short(k49))
	}
}

func TestEmptyCollectionsAndLoneExpressions(t *testing.T) {
	out := mustConvert(t, head+"    env: {}\n    needs: []\n    steps:\n      - run: ${{ github.sha }}\n      - run: |\n          echo ${{ github.ref }}\n          echo done\n      - run: x\n        if: true\n      - run: x\n        if: 'true'\n")
	for _, want := range []string{
		"env = {}",
		"needs = []",
		"run = github.sha\n",
		"run = <<EOT\necho ${github.ref}\necho done\nEOT",
		"if = true\n",
		`if = "${true}"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in\n%s", want, out)
		}
	}
}

func TestContainerKeys(t *testing.T) {
	out := mustConvert(t, head+"    container:\n      image: x\n      credentials:\n        username: u\n        password: p\n    steps:\n      - run: x\n")
	if !strings.Contains(out, "credentials {") {
		t.Fatalf("no credentials block in\n%s", out)
	}
	if _, err := Convert([]byte(head + "    container:\n      image: x\n      bogus: 1\n    steps:\n      - run: x\n")); err == nil {
		t.Fatal("an unknown container key was accepted")
	}
}

func TestDumpAndCanonOfEdgeValues(t *testing.T) {
	if got := dump((*workflow.Workflow)(nil)); len(got) != 1 || got[0] != "=nil" {
		t.Fatalf("dump of nil = %v", got)
	}
	if got := canonString("${{ a b }}"); got != "${{ a b }}" {
		t.Fatalf("an unparsable template changed: %q", got)
	}
}
