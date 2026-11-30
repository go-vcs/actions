package hclwf

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func readFile(name string) ([]byte, error) { return os.ReadFile(filepath.Join("testdata", name)) }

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
