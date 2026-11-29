package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestHelperBench is the "test binary" run by the tests below: it prints what
// the HELPER_MODE variable asks for.
func TestHelperBench(t *testing.T) {
	switch os.Getenv("HELPER_MODE") {
	case "ok":
		fmt.Println("BenchmarkX-8   \t 1000\t  1234.5 ns/op\t  96 B/op\t   3 allocs/op")
	case "garbage":
		fmt.Println("nothing to see")
	case "fail":
		fmt.Println("boom")
		os.Exit(3)
	}
}

// withHelper runs the closure with command and loadavg replaced: the command
// re-executes this test binary in the given mode and counts its starts.
func withHelper(t *testing.T, mode, load string, f func(starts *int)) {
	t.Helper()
	oldCmd, oldLoad := command, loadavgPath
	defer func() { command, loadavgPath = oldCmd, oldLoad }()
	starts := 0
	command = func(cpu, bin string, args ...string) *exec.Cmd {
		starts++
		c := exec.Command(os.Args[0], "-test.run", "^TestHelperBench$")
		c.Env = append(os.Environ(), "HELPER_MODE="+mode)
		return c
	}
	if load != "" {
		loadavgPath = filepath.Join(t.TempDir(), "loadavg")
		if err := os.WriteFile(loadavgPath, []byte(load), 0o600); err != nil {
			t.Fatal(err)
		}
	} else {
		loadavgPath = filepath.Join(t.TempDir(), "absent")
	}
	f(&starts)
}

func TestRunMeasures(t *testing.T) {
	withHelper(t, "ok", "0.50 0.40 0.30 1/200 999\n", func(starts *int) {
		ns, al, err := run("bin", "13", 2.0)("BenchX")
		if err != nil || ns != 1234.5 || al != 3 || *starts != 1 {
			t.Errorf("%v %v %v (%d starts)", ns, al, err, *starts)
		}
	})
}

func TestRunRefusals(t *testing.T) {
	cases := []struct {
		name, mode, load, want string
		starts                 int
	}{
		// the OS words a missing file its own way ("no such file or directory",
		// "The system cannot find the file specified."): the path is what is common
		{"no loadavg", "ok", "", "absent", 0},
		{"bad loadavg", "ok", "x y z", "invalid syntax", 0},
		{"load above the limit", "ok", "2.50 1 1 1/1 1", "load 2.50 above 2.00, round skipped", 0},
		{"the command fails", "fail", "0.1 0 0 1/1 1", "exit status 3", 1},
		{"no ns/op in the output", "garbage", "0.1 0 0 1/1 1", "no ns/op", 1},
	}
	for _, c := range cases {
		withHelper(t, c.mode, c.load, func(starts *int) {
			_, _, err := run("bin", "13", 2.0)("BenchX")
			if err == nil || !strings.Contains(err.Error(), c.want) || *starts != c.starts {
				t.Errorf("%s: %v (%d starts, want %d)", c.name, err, *starts, c.starts)
			}
		})
	}
	// a load equal to the limit is allowed
	withHelper(t, "ok", "2.00 1 1 1/1 1", func(starts *int) {
		if _, _, err := run("bin", "13", 2.0)("BenchX"); err != nil {
			t.Errorf("load at the limit: %v", err)
		}
	})
}
