//go:build !race

package plan

import "testing"

func skipTiming(t testing.TB) { t.Helper() }
