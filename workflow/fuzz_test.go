package workflow

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// FuzzParse feeds arbitrary bytes to the parser under small bounds: it must
// neither panic nor hang, and an accepted document must respect the bounds.
func FuzzParse(f *testing.F) {
	seeds, _ := filepath.Glob("testdata/seeds/*.yml")
	for _, s := range seeds {
		if b, err := os.ReadFile(s); err == nil {
			f.Add(b)
		}
	}
	f.Add([]byte(full))
	for _, d := range reproductions() {
		f.Add(d)
	}
	lim := Limits{MaxBytes: 1 << 16, MaxDepth: 16, MaxNodes: 2000, MaxScalar: 4096, MaxJobs: 8, MaxSteps: 8, MaxMatrixAxes: 4, MaxAxisValues: 8}
	f.Fuzz(func(t *testing.T, data []byte) {
		w, err := Parse(data, lim)
		if err != nil {
			if strings.Contains(err.Error(), "\x00") {
				t.Errorf("error carries raw input bytes: %q", err)
			}
			if len(err.Error()) > maxErrText {
				t.Errorf("error of %d bytes echoes the document", len(err.Error()))
			}
			return
		}
		if len(w.Jobs) > lim.MaxJobs || len(w.JobOrder) != len(w.Jobs) {
			t.Fatalf("jobs bound: %d", len(w.Jobs))
		}
		for _, j := range w.Jobs {
			if len(j.Steps) > lim.MaxSteps {
				t.Fatalf("steps bound: %d", len(j.Steps))
			}
			if j.Strategy != nil && j.Strategy.Matrix != nil && len(j.Strategy.Matrix.Axes) > lim.MaxMatrixAxes {
				t.Fatalf("axes bound")
			}
		}
	})
}
