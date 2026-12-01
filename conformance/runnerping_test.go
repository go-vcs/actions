package conformance

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	pingv1 "github.com/go-vcs/actions/runnerproto/gen/ping/v1"
	"github.com/go-vcs/actions/runnerproto/pingsvc"
)

// TestRealRunnerReachesPing is the oracle for ping.v1: a real
// `gitea-runner register` (gitea.com/gitea/runner v6.0.1, built from its tag)
// pings our handler with its runner name before it does anything else
// (internal/app/cmd/register.go:355). The server implements no Register yet,
// so the command is expected to fail afterwards, and not at the ping.
//
// GITEA_RUNNER names the binary; the test is skipped when it is unset. Build
// it from a clean clone of the v6.0.1 tag: `go build -o <path> .`
func TestRealRunnerReachesPing(t *testing.T) {
	bin := os.Getenv("GITEA_RUNNER")
	if bin == "" {
		t.Skip("GITEA_RUNNER is not set: no gitea-runner binary to drive")
	}

	type seen struct {
		path, contentType string
		body              []byte
	}
	var (
		mu    sync.Mutex
		calls []seen
	)
	ping := http.StripPrefix("/api/actions", pingsvc.NewHandler())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		r.Body = io.NopCloser(bytes.NewReader(body))
		mu.Lock()
		calls = append(calls, seen{r.URL.Path, r.Header.Get("Content-Type"), body})
		mu.Unlock()
		ping.ServeHTTP(w, r)
	}))
	defer srv.Close()

	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("not-a-real-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "register", "--no-interactive",
		"--instance", srv.URL, "--token-file", tokenFile,
		"--name", "conformance-runner", "--labels", "ubuntu-latest:host")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+dir)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("register succeeded against a server with no Register:\n%s", out)
	}
	if bytes.Contains(out, []byte("cannot ping")) {
		t.Fatalf("the ping itself failed:\n%s", out)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) == 0 || calls[0].path != "/api/actions/ping.v1.PingService/Ping" {
		t.Fatalf("first call = %+v, want the Ping procedure\n%s", calls, out)
	}
	var req pingv1.PingRequest
	if err := proto.Unmarshal(calls[0].body, &req); err != nil {
		t.Fatal(err)
	}
	if req.GetData() != "conformance-runner" {
		t.Fatalf("Ping data = %q, want the runner name", req.GetData())
	}
	t.Logf("runner sent Content-Type %q, body % x; register then failed: %s", calls[0].contentType, calls[0].body, out)
}
