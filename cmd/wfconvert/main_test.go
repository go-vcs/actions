package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sample = "name: ci\non: push\njobs:\n  j:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo hi\n"

func run(t *testing.T, in string, args ...string) (string, string, error) {
	t.Helper()
	cmd := RootCmd()
	var out, errb bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errb)
	cmd.SetIn(strings.NewReader(in))
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), errb.String(), err
}

func TestStdinToStdout(t *testing.T) {
	out, _, err := run(t, sample)
	if err != nil || !strings.HasPrefix(out, `workflow "ci" {`) {
		t.Fatalf("out=%q err=%v", out, err)
	}
	out2, _, err := run(t, sample, "-")
	if err != nil || out2 != out {
		t.Fatalf("dash differs: %v", err)
	}
}

func TestFileInputAndOutput(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "a.yml")
	if err := os.WriteFile(in, []byte(sample), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "a.hcl")
	if _, _, err := run(t, "", "-o", dst, in); err != nil {
		t.Fatal(err)
	}
	want, _, _ := run(t, sample)
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != want {
		t.Fatalf("file = %q, %v", got, err)
	}
	_, _, err = run(t, "", "-o", dst, in)
	if err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("overwrite without --force: %v", err)
	}
	if err := os.WriteFile(dst, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err = run(t, "", "-f", "-o", dst, in); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dst); string(got) != want {
		t.Fatalf("forced file = %q", got)
	}
	if _, _, err = run(t, "", "-o", filepath.Join(dir, "no", "such", "x.hcl"), in); err == nil {
		t.Fatal("an unwritable output succeeded")
	}
}

func TestRefusals(t *testing.T) {
	if _, _, err := run(t, "", filepath.Join(t.TempDir(), "missing.yml")); err == nil || !strings.Contains(err.Error(), "missing.yml") {
		t.Fatalf("a missing file: %v", err)
	}
	// reading a directory fails with a message that depends on the system, but
	// always names it; a swallowed read error would be a conversion error instead
	dir := t.TempDir()
	if _, _, err := run(t, "", dir); err == nil || !strings.Contains(err.Error(), dir) {
		t.Fatalf("a directory as input: %v", err)
	}
	if _, _, err := run(t, "name: [unclosed"); err == nil {
		t.Fatal("bad yaml succeeded")
	}
	if _, _, err := run(t, "", "a", "b"); err == nil {
		t.Fatal("two inputs succeeded")
	}
	if _, _, err := run(t, strings.Repeat("a", maxInput+1)); err == nil || !strings.Contains(err.Error(), "longer than") {
		t.Fatalf("oversize input: %v", err)
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestWriteFailure(t *testing.T) {
	cmd := RootCmd()
	cmd.SetOut(failWriter{})
	cmd.SetIn(strings.NewReader(sample))
	cmd.SetArgs(nil)
	if err := cmd.Execute(); err == nil {
		t.Fatal("a failed write succeeded")
	}
}

func TestMainExits(t *testing.T) {
	code := -1
	osExit = func(c int) { code = c }
	defer func() { osExit = os.Exit }()
	oldArgs, oldIn, oldErr := os.Args, os.Stdin, os.Stderr
	defer func() { os.Args, os.Stdin, os.Stderr = oldArgs, oldIn, oldErr }()
	os.Args = []string{"wfconvert", filepath.Join(t.TempDir(), "missing.yml")}
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	os.Stderr = null
	main()
	if code != 1 {
		t.Fatalf("exit code %d", code)
	}
}

func TestHelpStatesWhatIsLost(t *testing.T) {
	out, _, err := run(t, "", "--help")
	if err != nil || !strings.Contains(out, "Comments") {
		t.Fatalf("help: %v", err)
	}
}
