package workflow

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The generic undercharge detector. The parser charges three things: the input
// bytes (before the YAML decoder runs), the YAML nodes it visits and the scalar
// bytes it visits, aliases EXPANDED. Whatever else it does is free, and a path
// that does work without charging shows up here as a ratio blow-up, whatever
// its shape: allocated bytes and nanoseconds stay below
//
//	fixed + perInput*len(data) + perUnit*(visited+bytes)
//
// with the constants calibrated on benign workflows and the hostile seeds
// below, with a wide margin. The YAML decoder runs before any charging and
// costs up to ~300 allocated bytes per input byte on a dense flow sequence
// (measured 297: deeply nested "[[[..."), so the input is weighted separately;
// everything the parser does afterwards must fit in perUnit.
const (
	allocFixed   = 64 << 10 // allocated bytes: maps, the decoder's own set-up
	allocPerIn   = 400      // per input byte: the decoder (measured <= 297)
	allocPerUnit = 8        // per charged unit (benign: well under 1; the per-alias template parse was ~25)

	nsFixed   = 50 * time.Millisecond // scheduling and GC noise, a loaded runner
	nsPerIn   = 100                   // ns per input byte (measured ~25: 4x)
	nsPerUnit = 200                   // ns per charged unit (measured <= 15 on large documents)
)

type cost struct {
	ns    time.Duration
	alloc uint64
	in    int
	units int // visited nodes + scalar bytes
}

// measure parses data and returns its cost. Time is the best of three runs, so
// a descheduled one does not read as a blow-up; allocation is exact.
func measure(data []byte, lim Limits) cost {
	c := cost{ns: time.Duration(1 << 62), in: len(data)}
	for i := 0; i < 3; i++ {
		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		start := time.Now()
		_, p, _ := parse(data, lim)
		d := time.Since(start)
		runtime.ReadMemStats(&m1)
		if d < c.ns {
			c.ns = d
		}
		c.units = p.visited + p.bytes
		c.alloc = m1.TotalAlloc - m0.TotalAlloc
	}
	return c
}

// over reports how the cost exceeds what was charged, or "".
func (c cost) over() string {
	if max := uint64(allocFixed + allocPerIn*c.in + allocPerUnit*c.units); c.alloc > max {
		return fmt.Sprintf("%d bytes allocated for %d input bytes and %d units (bound %d)", c.alloc, c.in, c.units, max)
	}
	if max := nsFixed + time.Duration(nsPerIn*c.in+nsPerUnit*c.units); c.ns > max {
		return fmt.Sprintf("%v for %d input bytes and %d units (bound %v)", c.ns, c.in, c.units, max)
	}
	return ""
}

// benign are workflows as people write them.
func benign(t testing.TB) map[string][]byte {
	m := map[string][]byte{"full": []byte(full)}
	seeds, _ := filepath.Glob("testdata/seeds/*.yml")
	for _, s := range seeds {
		b, err := os.ReadFile(s)
		if err != nil {
			t.Fatal(err)
		}
		m[filepath.Base(s)] = b
	}
	return m
}

// reproductions are every document that has hurt this parser, kept as seeds.
func reproductions() map[string][]byte {
	m := map[string][]byte{}
	for name, doc := range echoes(strings.Repeat("k", 60<<10)) {
		m["echo "+name] = []byte(doc)
	}
	m["aliased templates"] = aliasedTemplates(4000, 1000)
	var b strings.Builder
	b.WriteString(head + "    env:\n      K: &s \"" + strings.Repeat("a", 100<<10) + "\"\n")
	for i := 0; i < 1000; i++ {
		fmt.Fprintf(&b, "      k%d: *s\n", i)
	}
	m["aliased scalar"] = []byte(b.String())
	for _, v := range []string{"!!float nan", "!!float -inf", "!!int nan", "!!float 1e999", ".nan", "-.inf"} {
		m["non-finite "+v] = []byte(head + "    strategy:\n      matrix:\n        n: [" + v + "]\n")
	}
	m["huge axis"] = []byte(head + "    strategy:\n      matrix:\n        n: [" + strings.Repeat("1,", 900) + "1]\n")
	m["many includes"] = []byte(head + "    strategy:\n      matrix:\n        include: [" + strings.Repeat("{a: 1, b: 2},", 900) + "{}]\n")
	m["deep"] = []byte("on: push\njobs: " + strings.Repeat("[", 5000) + strings.Repeat("]", 5000) + "\n")
	m["deep max"] = []byte("on: push\njobs: " + strings.Repeat("[", 120<<10) + strings.Repeat("]", 120<<10) + "\n")
	m["anchor bomb"] = []byte("a: &a [x, x, x, x, x, x, x, x, x]\nb: &b [*a, *a, *a, *a, *a, *a, *a, *a, *a]\n" +
		"c: &c [*b, *b, *b, *b, *b, *b, *b, *b, *b]\nd: &d [*c, *c, *c, *c, *c, *c, *c, *c, *c]\non: push\njobs: {a: *d}\n")
	m["merge chain"] = []byte(head + "    env:\n      <<: [" + strings.Repeat("{a: 1},", 1000) + "{}]\n")
	return m
}

func TestCostPerChargedUnit(t *testing.T) {
	skipTiming(t)
	check := func(group string, docs map[string][]byte) {
		for name, doc := range docs {
			c := measure(doc, Limits{})
			t.Logf("%-8s %-22s %7d bytes %8d units %10v %6.1f B/in %6.2f B/unit", group, name, c.in, c.units, c.ns,
				float64(c.alloc)/float64(c.in), float64(c.alloc)/float64(c.units+1))
			if s := c.over(); s != "" {
				t.Errorf("%s %q: work is done that is not charged: %s", group, name, s)
			}
		}
	}
	check("benign", benign(t))
	check("hostile", reproductions())
}

// FuzzCost runs the whole parse on generated inputs and asserts the same
// bounds: a path that does uncharged work is found by whatever input reaches it.
func FuzzCost(f *testing.F) {
	for _, d := range benign(f) {
		f.Add(d)
	}
	for _, d := range reproductions() {
		f.Add(d)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		skipTiming(t)
		if s := measure(data, Limits{}).over(); s != "" {
			t.Fatalf("work is done that is not charged: %s", s)
		}
	})
}
