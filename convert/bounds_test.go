package convert

import (
	"runtime"
	"strings"
	"testing"

	"github.com/go-vcs/actions/hclwf"
)

func allocated(f func() error) (error, uint64) {
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	err := f()
	runtime.ReadMemStats(&b)
	return err, b.TotalAlloc - a.TotalAlloc
}

// A multi-line run is written as a heredoc, which Convert hands to hclwf for
// its proof: hclsyntax melds a heredoc's lines quadratically, so the reader
// must be bounded by what it is given, and the work must not grow faster than
// the input.
func TestHeredocLinesThroughConvertAreNotQuadratic(t *testing.T) {
	var prev uint64
	for _, n := range []int{8000, 16000, 32000} {
		src := []byte("on: push\njobs:\n  a:\n    runs-on: x\n    steps:\n      - run: |\n" + strings.Repeat("          a\n", n))
		_, alloc := allocated(func() (err error) { _, err = Convert(src); return })
		if alloc > 256<<20 {
			t.Errorf("%d lines allocated %d MiB", n, alloc>>20)
		}
		if prev > 0 && alloc > 3*prev {
			t.Errorf("%d lines: allocation x%.1f for input x2", n, float64(alloc)/float64(prev))
		}
		prev = alloc
	}
}

// Around the output bound: whatever Convert returns is at most the reader's
// MaxBytes and is accepted by a bounded hclwf.Parse.
func TestOutputBoundRoundTrips(t *testing.T) {
	max := hclwf.DefaultLimits().MaxBytes
	accepted, refused := 0, 0
	for d := -200; d <= 200; d += 8 {
		src := []byte("on: push\njobs:\n  a:\n    runs-on: x\n    steps:\n      - run: " + strings.Repeat("p", max+d-130) + "\n")
		out, err := Convert(src)
		if err != nil {
			refused++
			continue
		}
		accepted++
		if len(out) > max {
			t.Errorf("returned %d bytes, over the %d of the reader", len(out), max)
		}
		if _, err := hclwf.Parse(out, hclwf.Limits{}); err != nil {
			t.Errorf("returned %d bytes that hclwf refuses: %v", len(out), err)
		}
	}
	if accepted == 0 || refused == 0 {
		t.Errorf("the sweep did not cross the bound (%d accepted, %d refused around %d bytes)", accepted, refused, max)
	}
}
