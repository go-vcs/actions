//go:build !race

package plan

import (
	"flag"
	"testing"
)

// skipTiming skips a test whose assertion is a time when the binary is built
// for fuzzing: coverage instrumentation slows every branch several times over
// (the CI fuzz step ran the 30 s budget tests at 0 execs/sec).
func skipTiming(t testing.TB) {
	t.Helper()
	if f := flag.Lookup("test.fuzz"); f != nil && f.Value.String() != "" {
		t.Skip("timing assertion: not meaningful while fuzzing")
	}
}
