package workflow

import (
	"fmt"
	"math"
	"runtime"
	"strings"
	"testing"
	"time"
)

const head = "on: push\njobs:\n  a:\n    runs-on: x\n    steps: [{run: y}]\n"

// maxErrText is the longest text any error may have: the message bound plus
// the "workflow: line N: " prefix, with room.
const maxErrText = maxErrMsg + 64

// echoes builds documents in which a huge string chosen by the document lands
// in each place an error message names a key, an id or a value.
func echoes(k string) map[string]string {
	return map[string]string{
		"workflow key":    "on: push\n" + k + ": 1\njobs: {}\n",
		"duplicate key":   head + "    env: {" + k + ": 1, " + k + ": 2}\n",
		"job id":          "on: push\njobs:\n  " + k + ":\n    runs-on: x\n    steps: [{run: y}]\n",
		"needs":           head + "    needs: " + k + "\n",
		"matrix axis":     head + "    strategy:\n      matrix:\n        " + k + ": v\n",
		"job key":         head + "    " + k + ": 1\n",
		"event":           "on: {" + k + ": {}}\njobs:\n  a:\n    runs-on: x\n    steps: [{run: y}]\n",
		"permission":      head + "    permissions: {" + k + ": read}\n",
		"permission val":  head + "    permissions: {contents: " + k + "}\n",
		"matrix key":      head + "    strategy:\n      matrix:\n        include: [{" + k + ": [1]}]\n",
		"step key":        "on: push\njobs:\n  a:\n    runs-on: x\n    steps: [{" + k + ": y}]\n",
		"template":        head + "    env: {A: \"${{ " + k + " ( }}\"}\n",
		"yaml anchor":     head + "    env: {A: *" + k + "}\n",
		"concurrency key": head + "    concurrency: {" + k + ": 1}\n",
		"defaults key":    head + "    defaults: {" + k + ": 1}\n",
		"container key":   head + "    container: {" + k + ": 1}\n",
		"input key":       "on: {workflow_dispatch: {inputs: {a: {" + k + ": 1}}}}\njobs:\n  a:\n    runs-on: x\n    steps: [{run: y}]\n",
	}
}

// No error can carry more than maxErrText bytes, whatever the document put in
// the key, id or value it names.
func TestRound6NoErrorEchoesTheDocument(t *testing.T) {
	k := strings.Repeat("k", 100<<10)
	for name, doc := range echoes(k) {
		_, err := Parse([]byte(doc), Limits{})
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if len(err.Error()) > maxErrText || strings.Contains(err.Error(), strings.Repeat("k", 200)) {
			t.Errorf("%s: error of %d bytes", name, len(err.Error()))
		}
	}
}

// newError cuts on a rune boundary.
func TestRound6TruncationKeepsUTF8(t *testing.T) {
	for cut := 0; cut < 4; cut++ {
		msg := strings.Repeat("a", maxErrMsg-cut) + strings.Repeat("é", 100)
		e := newError(1, 1, msg)
		if len(e.Msg) > maxErrMsg+3 || !strings.HasSuffix(e.Msg, "...") {
			t.Fatalf("%d: %d bytes", cut, len(e.Msg))
		}
		for _, r := range e.Msg {
			if r == '\ufffd' {
				t.Fatalf("%d: cut inside a rune", cut)
			}
		}
	}
}

// !!float and !!int tags can put nan and infinities into a matrix.
func TestRound6MatrixRefusesTaggedNonFinite(t *testing.T) {
	for _, v := range []string{
		"!!float nan", "!!float NaN", "!!float inf", "!!float -inf", "!!float +Inf", "!!float infinity",
		"!!float -Infinity", "!!int nan", "!!int inf", "!!float 1e999", "!!float -1e999", "!!float 1_0e999",
	} {
		for _, shape := range []string{"n: [%s]", "include: [{n: %s}]", "exclude: [{n: %s}]"} {
			y := head + "    strategy:\n      matrix:\n        " + fmt.Sprintf(shape, v) + "\n"
			start := time.Now()
			if _, err := Parse([]byte(y), Limits{}); err == nil {
				t.Errorf("%s in %s accepted as a matrix value", v, shape)
			}
			if time.Since(start) > time.Second {
				t.Errorf("%s: slow", v)
			}
		}
	}
	// the survivors are finite
	ok := head + "    strategy:\n      matrix:\n        n: [1, 2.5, 1e3, !!float 3, !!int 7, 0x10, 1_000]\n"
	w, err := Parse([]byte(ok), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range w.Jobs["a"].Strategy.Matrix.Axes["n"] {
		if f, ok := v.(float64); ok && (math.IsNaN(f) || math.IsInf(f, 0)) {
			t.Errorf("non-finite %v", v)
		}
	}
}

// A scalar reached through many aliases is parsed once: 11.9 KB of YAML used
// to allocate 317 MiB before it was refused.
func TestRound6AliasedTemplateIsParsedOnce(t *testing.T) {
	doc := aliasedTemplates(3000, 900)
	if len(doc) > 20<<10 {
		t.Fatalf("document of %d bytes", len(doc))
	}
	before := totalAlloc()
	_, err := Parse(doc, Limits{})
	used := (totalAlloc() - before) >> 20
	if err == nil {
		t.Error("accepted")
	}
	t.Logf("%d MiB for %d bytes: %v", used, len(doc), err)
	if used > 24 {
		t.Errorf("%d MiB allocated for %d bytes: the template is parsed per alias", used, len(doc))
	}
}

func aliasedTemplates(scalar, aliases int) []byte {
	var b strings.Builder
	b.WriteString(head + "    env:\n      K: &s \"" + strings.Repeat("${{ a }}", 250) + strings.Repeat("x", scalar-2000) + "\"\n")
	for i := 0; i < aliases; i++ {
		fmt.Fprintf(&b, "      k%d: *s\n", i)
	}
	return []byte(b.String())
}

func totalAlloc() uint64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.TotalAlloc
}
