//go:build race

package workflow

import "testing"

// skipTiming skips a test whose assertion is a time: the race detector slows
// every memory access several times over, so a time measures the detector.
// The allocation, concurrency and refusal tests all still run under it.
func skipTiming(t testing.TB) {
	t.Helper()
	t.Skip("timing assertion: not meaningful under the race detector")
}
