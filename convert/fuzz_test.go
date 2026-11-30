package convert

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// FuzzConvert: whatever the YAML, Convert returns HCL or an error, never a
// panic, never output over the bound, and the same answer twice. That the HCL
// is the same workflow is Convert's own check (it parses its output and compares
// the models), so a fuzz input that reached a wrong answer would come back as
// an error here, and one that crashed the check itself fails the run.
func FuzzConvert(f *testing.F) {
	seeds, _ := filepath.Glob("../workflow/testdata/seeds/*.yml")
	more, _ := filepath.Glob("../hclwf/testdata/*.yml")
	for _, s := range append(seeds, more...) {
		b, err := os.ReadFile(s)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(string(b))
	}
	f.Fuzz(func(t *testing.T, src string) {
		out, err := Convert([]byte(src))
		if err != nil {
			if out != nil {
				t.Fatal("an error with output")
			}
			return
		}
		if len(out) > maxOut {
			t.Fatalf("output of %d bytes", len(out))
		}
		again, err := Convert([]byte(src))
		if err != nil || !bytes.Equal(out, again) {
			t.Fatalf("a second conversion answered differently: %v", err)
		}
	})
}
