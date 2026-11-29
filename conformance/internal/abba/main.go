// Command abba interleaves two benchmarks of one test binary in ABBA order,
// with an A/A pair as the noise floor, pinned to one core, and refuses a round
// whose 1-minute load is above the limit.
package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var nsRe = regexp.MustCompile(`\s([0-9.]+) ns/op(?:\s+([0-9.]+) B/op\s+([0-9.]+) allocs/op)?`)

// parseNs returns ns/op and allocs/op from `go test -bench` output.
func parseNs(out string) (ns, allocs float64, ok bool) {
	m := nsRe.FindStringSubmatch(out)
	if m == nil {
		return 0, 0, false
	}
	ns, _ = strconv.ParseFloat(m[1], 64)
	if m[3] != "" {
		allocs, _ = strconv.ParseFloat(m[3], 64)
	}
	return ns, allocs, true
}

func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	if len(s)%2 == 1 {
		return s[len(s)/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}

// load1 reads the first field of a /proc/loadavg line.
func load1(line string) (float64, error) {
	f := strings.Fields(line)
	if len(f) == 0 {
		return 0, fmt.Errorf("empty loadavg")
	}
	return strconv.ParseFloat(f[0], 64)
}

type runner func(name string) (ns, allocs float64, err error)

// plan is the order of one round: A B B A, then the A/A pair.
func plan() []string { return []string{"A", "B", "B", "A", "A1", "A2"} }

// loadavgPath and command are what run reads and starts; the tests replace
// them (taskset and /proc exist on the measuring host only).
var loadavgPath = "/proc/loadavg"

var command = func(cpu, bin string, args ...string) *exec.Cmd {
	return exec.Command("taskset", append([]string{"-c", cpu, bin}, args...)...)
}

func run(bin, cpu string, maxLoad float64) runner {
	return func(name string) (float64, float64, error) {
		b, err := os.ReadFile(loadavgPath)
		if err != nil {
			return 0, 0, err
		}
		l, err := load1(string(b))
		if err != nil {
			return 0, 0, err
		}
		if l > maxLoad {
			return 0, 0, fmt.Errorf("load %.2f above %.2f, round skipped", l, maxLoad)
		}
		cmd := command(cpu, bin, "-test.run", "^$", "-test.bench", "^"+name+"$", "-test.benchmem", "-test.benchtime", "1s")
		cmd.Stdin = nil
		out, err := cmd.CombinedOutput()
		if err != nil {
			return 0, 0, fmt.Errorf("%v: %s", err, out)
		}
		ns, al, ok := parseNs(string(out))
		if !ok {
			return 0, 0, fmt.Errorf("no ns/op in %q", out)
		}
		return ns, al, nil
	}
}

func measure(a, b string, rounds int, r runner, w io.Writer) {
	var av, bv, a1, a2 []float64
	var aal, bal float64
	skipped := 0
	for i := 0; i < rounds; i++ {
		ok := true
		var ra, rb, r1, r2 []float64
		for _, s := range plan() {
			name := a
			if s == "B" {
				name = b
			}
			ns, al, err := r(name)
			if err != nil {
				fmt.Fprintf(w, "round %d: %v\n", i, err)
				ok = false
				break
			}
			switch s {
			case "A":
				ra = append(ra, ns)
				aal = al
			case "B":
				rb = append(rb, ns)
				bal = al
			case "A1":
				r1 = append(r1, ns)
			case "A2":
				r2 = append(r2, ns)
			}
		}
		if !ok {
			skipped++
			continue
		}
		av, bv, a1, a2 = append(av, ra...), append(bv, rb...), append(a1, r1...), append(a2, r2...)
	}
	fmt.Fprintf(w, "%s vs %s: %d rounds kept, %d skipped\n", a, b, rounds-skipped, skipped)
	if len(av) == 0 || len(bv) == 0 {
		fmt.Fprintln(w, "no measurement")
		return
	}
	fmt.Fprintf(w, "  A median %.0f ns/op (%.0f allocs)  B median %.0f ns/op (%.0f allocs)  B/A = %.3f\n", median(av), aal, median(bv), bal, median(bv)/median(av))
	fmt.Fprintf(w, "  A/A noise floor: %.3f\n", median(a2)/median(a1))
}

func main() {
	if len(os.Args) != 6 {
		fmt.Fprintln(os.Stderr, "usage: abba <test-binary> <cpu> <benchA> <benchB> <rounds>")
		os.Exit(2)
	}
	n, err := strconv.Atoi(os.Args[5])
	if err != nil || n < 1 {
		fmt.Fprintln(os.Stderr, "rounds must be a positive number")
		os.Exit(2)
	}
	measure(os.Args[3], os.Args[4], n, run(os.Args[1], os.Args[2], 2.0), os.Stdout)
}
