//go:build !race

package workflow

import (
	"flag"
	"testing"
)

// skipTiming skips a test whose assertion is a time when the binary is built
// for fuzzing: coverage instrumentation slows every branch several times over.
func skipTiming(t testing.TB) {
	t.Helper()
	if f := flag.Lookup("test.fuzz"); f != nil && f.Value.String() != "" {
		t.Skip("timing assertion: not meaningful while fuzzing")
	}
}
