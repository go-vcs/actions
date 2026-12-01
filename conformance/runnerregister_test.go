package conformance

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-vcs/actions/runnerproto/pingsvc"
	"github.com/go-vcs/actions/runnerproto/regsvc"
	"github.com/go-vcs/actions/runnerproto/tokenstore"
)

// registerRunner runs `gitea-runner register` in its own home against srv with
// the registration token (passed by file, never on the command line) and
// returns the runner's output, the error, and the directory it registered in.
func registerRunner(t *testing.T, bin, instance, token, name string) (string, error, string) {
	t.Helper()
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "register", "--no-interactive",
		"--instance", instance, "--token-file", tokenFile, "--name", name, "--labels", "ubuntu-latest:host")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+dir)
	out, err := cmd.CombinedOutput()
	return string(out), err, dir
}

// TestRealRunnerRegisters is the oracle for Register: a real
// `gitea-runner register` (gitea.com/gitea/runner v6.0.1, built from its tag)
// pings, registers with a token our store issued, and writes its .runner file
// from our reply (internal/app/cmd/register.go:379-400). The registration
// token is then dead: a second runner using it is refused, and the command
// fails.
//
// GITEA_RUNNER names the binary; the test is skipped when it is unset.
func TestRealRunnerRegisters(t *testing.T) {
	bin := os.Getenv("GITEA_RUNNER")
	if bin == "" {
		t.Skip("GITEA_RUNNER is not set: no gitea-runner binary to drive")
	}
	store := tokenstore.New(tokenstore.Config{})
	mux := http.NewServeMux()
	mux.Handle("/api/actions/ping.v1.PingService/", http.StripPrefix("/api/actions", pingsvc.NewHandler()))
	mux.Handle("/api/actions/runner.v1.RunnerService/", http.StripPrefix("/api/actions", regsvc.NewHandler(store)))
	srv := httptest.NewServer(mux)
	defer srv.Close()

	token, err := store.IssueRegistration("o/r", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	out, err, dir := registerRunner(t, bin, srv.URL, token, "conformance-runner")
	if err != nil {
		t.Fatalf("register failed: %v\n%s", err, out)
	}
	dot, err := os.ReadFile(filepath.Join(dir, ".runner"))
	if err != nil {
		t.Fatalf("no .runner file: %v\n%s", err, out)
	}
	if n, _ := store.Len(); n != 1 {
		t.Fatalf("%d runners after one registration", n)
	}
	var saved struct{ UUID, Token, Name string }
	if err := json.Unmarshal(dot, &saved); err != nil || saved.Name != "conformance-runner" {
		t.Fatalf(".runner: %v\n%s", err, dot)
	}
	// The runner asked for a persistent runner (no --ephemeral) and its file says
	// so (it writes its own input, register.go:397-400), but the token was not
	// issued with the persistent opt-in: the server holds an ephemeral runner.
	r, err := store.Authenticate(saved.UUID, saved.Token)
	if err != nil {
		t.Fatalf("the credentials the runner saved do not authenticate: %v", err)
	}
	if !r.Ephemeral || r.Name != "conformance-runner" || r.Scope != "o/r" {
		t.Fatalf("server-side runner %+v", r)
	}

	out, err, _ = registerRunner(t, bin, srv.URL, token, "second-runner")
	if err == nil {
		t.Fatalf("a second runner registered with a spent token:\n%s", out)
	}
	if n, _ := store.Len(); n != 1 {
		t.Fatalf("%d runners after the refused registration", n)
	}
	t.Logf("second (refused): %s", out)
}
