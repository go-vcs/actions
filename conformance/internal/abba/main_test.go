package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func TestParseNs(t *testing.T) {
	ns, al, ok := parseNs("BenchmarkX-8   \t 1000\t  1234.5 ns/op\t  96 B/op\t   3 allocs/op\n")
	if !ok || ns != 1234.5 || al != 3 {
		t.Errorf("%v %v %v", ns, al, ok)
	}
	if _, _, ok := parseNs("nothing"); ok {
		t.Error("parsed garbage")
	}
}

func TestMedianAndLoad(t *testing.T) {
	if median([]float64{3, 1, 2}) != 2 || median([]float64{1, 2, 3, 4}) != 2.5 || median(nil) != 0 {
		t.Error("median")
	}
	if l, err := load1("0.52 0.40 0.30 1/200 999"); err != nil || l != 0.52 {
		t.Errorf("%v %v", l, err)
	}
	if _, err := load1(""); err == nil {
		t.Error("empty loadavg accepted")
	}
}

func TestOrderAndSkip(t *testing.T) {
	if got := strings.Join(plan(), ","); got != "A,B,B,A,A1,A2" {
		t.Errorf("order %s", got)
	}
	var seq []string
	r := func(name string) (float64, float64, error) {
		seq = append(seq, name)
		if name == "slow" {
			return 200, 2, nil
		}
		return 100, 1, nil
	}
	var buf bytes.Buffer
	measure("fast", "slow", 1, r, &buf)
	if got := strings.Join(seq, ","); got != "fast,slow,slow,fast,fast,fast" {
		t.Errorf("run order %s", got)
	}
	if !strings.Contains(buf.String(), "B/A = 2.000") || !strings.Contains(buf.String(), "noise floor: 1.000") {
		t.Errorf("%s", buf.String())
	}
	buf.Reset()
	measure("a", "b", 2, func(string) (float64, float64, error) { return 0, 0, fmt.Errorf("load 9 above 2") }, &buf)
	if !strings.Contains(buf.String(), "2 skipped") || !strings.Contains(buf.String(), "no measurement") {
		t.Errorf("%s", buf.String())
	}
}
