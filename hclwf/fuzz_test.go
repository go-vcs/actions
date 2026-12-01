package hclwf

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

func readFile(name string) ([]byte, error) { return os.ReadFile(filepath.Join("testdata", name)) }

// FuzzDepthBound is the soundness property of the allow-list: a text it lets
// through is parsed by hclsyntax with the goroutine stack capped at 1 MiB (the
// bound needs about 100 KiB; 32-bit hosts cap at 250 MB), so a weight that
// undershoots the parser's recursion is a fatal stack overflow the fuzzer
// reports as a crash. The committed corpus (testdata/fuzz/FuzzDepthBound) holds
// the shapes the two deny-list scans were beaten by.
func FuzzDepthBound(f *testing.F) {
	f.Add([]byte("x = !(a)[!(b)[c]] == [d == e] && \"${b == c}\"\n"))
	f.Add([]byte("x = <<EOT\n${a}\nEOT\n"))
	old := debug.SetMaxStack(1 << 20)
	f.Cleanup(func() { debug.SetMaxStack(old) })
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > DefaultLimits().MaxBytes {
			return
		}
		data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
		if refusal(string(data), DefaultLimits().MaxNesting) != "" {
			return
		}
		hclsyntax.ParseConfig(data, "f.hcl", hcl.InitialPos)
	})
}

// FuzzParse: arbitrary bytes never panic, never take unbounded work, and what
// is accepted parses to the same model twice. The committed corpus under
// testdata/fuzz/FuzzParse holds the bomb and escape shapes found so far.
func FuzzParse(f *testing.F) {
	for _, name := range []string{"full.hcl", "minimal.hcl"} {
		b, err := readFile(name)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	f.Add([]byte("workflow \"w\" {\n on \"push\" {}\n job \"j\" {\n  runs_on = \"x\"\n  step { run = \"a $${b} %%{c}\" }\n }\n}\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		w, bud, err := run(data, Limits{})
		if err != nil {
			if w != nil {
				t.Fatal("a result and an error")
			}
			return
		}
		if len(w.Jobs) == 0 {
			t.Fatal("accepted a workflow without jobs")
		}
		if bud.spent > int64(unitsPerByte)*int64(len(data))+unitsFloor {
			t.Fatal("charged past the budget and still succeeded")
		}
		w2, err := Parse(data, Limits{})
		if err != nil || !reflect.DeepEqual(w, w2) {
			t.Fatalf("second parse differs: %v", err)
		}
	})
}
