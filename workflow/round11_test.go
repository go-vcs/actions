package workflow

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestDedupFilterKeepsTheLastOccurrence(t *testing.T) {
	for _, c := range []struct {
		in, want []string
	}{
		{nil, []string{}},
		{[]string{"a"}, []string{"a"}},
		{[]string{"a", "a", "a"}, []string{"a"}},
		{[]string{"a/**", "!a/b/**", "a/**", "c"}, []string{"!a/b/**", "a/**", "c"}},
		{[]string{"x", "y", "x"}, []string{"y", "x"}},
	} {
		got, n := dedupFilter(c.in)
		wantN := 0
		for _, s := range c.want {
			wantN += len(s)
		}
		if !reflect.DeepEqual(got, c.want) || n != wantN {
			t.Errorf("dedupFilter(%q) = %q, %d; want %q, %d", c.in, got, n, c.want, wantN)
		}
	}
}

const jobTail = "jobs:\n  a: {runs-on: x, steps: [{run: a}]}\n"

func TestFilterAliasesAreOnePatternAndTheCapIsExact(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("on:\n  push:\n    paths:\n      - &p 'src/**'\n")
	for i := 1; i < 1000; i++ { // 1000 entries is the most a list holds
		sb.WriteString("      - *p\n")
	}
	w, err := Parse([]byte(sb.String()+jobTail), DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if n := len(w.On["push"].Paths); n != 1 {
		t.Errorf("%d patterns after 1000 aliases", n)
	}
	// the cap: exactly MaxFilterBytes of distinct bytes is accepted, one more is not
	for _, c := range []struct {
		extra int
		bad   bool
	}{{0, false}, {1, true}} {
		lim := DefaultLimits()
		lim.MaxFilterBytes = 2000
		var b strings.Builder
		b.WriteString("on:\n  push:\n    paths:\n")
		fmt.Fprintf(&b, "      - '%s'\n      - '%s'\n", strings.Repeat("a", 1000), strings.Repeat("b", 1000+c.extra))
		_, err := Parse([]byte(b.String()+jobTail), lim)
		if (err != nil) != c.bad {
			t.Errorf("extra %d: %v", c.extra, err)
		}
	}
}
