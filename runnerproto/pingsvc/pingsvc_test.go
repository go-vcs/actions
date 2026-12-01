package pingsvc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"

	pingv1 "github.com/go-vcs/actions/runnerproto/gen/ping/v1"
	"github.com/go-vcs/actions/runnerproto/gen/ping/v1/pingv1connect"
	"github.com/go-vcs/actions/runnerproto/gen/runner/v1/runnerv1connect"
)

// mountedServer serves h where gitea-runner expects it: under /api/actions.
func mountedServer(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/api/actions/", http.StripPrefix("/api/actions", h))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// runnerClient is built the way gitea-runner v6.0.1 builds its client:
// internal/pkg/client/http.go:61-89 (connect-go v2, WithReadMaxBytes(0), base
// URL = endpoint + "/api/actions", User-Agent "gitea-runner/<version>").
func runnerClient(httpClient connecthttp.HTTPClient, endpoint string) pingv1connect.PingServiceClient {
	baseURL := strings.TrimRight(endpoint, "/") + "/api/actions"
	rpc := connect.NewClient(
		connecthttp.NewTransport(httpClient, baseURL, connecthttp.WithReadMaxBytes(0)),
		func(next connect.ClientFunc) connect.ClientFunc {
			return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
				info, _ := connect.CallInfoForClientContext(ctx)
				info.RequestHeader().Set("User-Agent", "gitea-runner/6.0.1")
				return next(ctx, spec)
			}
		})
	return pingv1connect.NewPingServiceClient(rpc)
}

func TestProcedurePathsGolden(t *testing.T) {
	// The runner's paths are part of the wire contract (design doc section 2).
	for got, want := range map[string]string{
		pingv1connect.PingServicePingProcedure:           "/ping.v1.PingService/Ping",
		runnerv1connect.RunnerServiceRegisterProcedure:   "/runner.v1.RunnerService/Register",
		runnerv1connect.RunnerServiceDeclareProcedure:    "/runner.v1.RunnerService/Declare",
		runnerv1connect.RunnerServiceFetchTaskProcedure:  "/runner.v1.RunnerService/FetchTask",
		runnerv1connect.RunnerServiceUpdateTaskProcedure: "/runner.v1.RunnerService/UpdateTask",
		runnerv1connect.RunnerServiceUpdateLogProcedure:  "/runner.v1.RunnerService/UpdateLog",
	} {
		if got != want {
			t.Errorf("procedure %q, want %q", got, want)
		}
	}
}

func TestGeneratedClient(t *testing.T) {
	srv := mountedServer(t, NewHandler())
	cli := runnerClient(srv.Client(), srv.URL)
	res, err := cli.Ping(t.Context(), &pingv1.PingRequest{Data: "runner-1"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := res.GetData(), "Hello, runner-1!"; got != want {
		t.Fatalf("Data = %q, want %q", got, want)
	}
}

// recorder keeps the request a client sent, then lets it through.
type recorder struct {
	inner http.RoundTripper
	req   *http.Request
	body  []byte
}

func (r *recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	b, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	r.req, r.body = req.Clone(req.Context()), b
	req.Body = io.NopCloser(bytes.NewReader(b))
	return r.inner.RoundTrip(req)
}

// The exact request gitea-runner v6.0.1 sends for
//
//	cli.Ping(ctx, &pingv1.PingRequest{Data: inputs.RunnerName})
//
// (internal/app/cmd/register.go:355-357), through the client built at
// internal/pkg/client/http.go:61-89: a connect-protocol unary POST whose body
// is the bare protobuf message, field 1 (tag 0x0a) holding the runner name.
const (
	rawPath        = "/api/actions/ping.v1.PingService/Ping"
	rawContentType = "application/proto"
	rawName        = "runner-1"
)

var rawBody = append([]byte{0x0a, byte(len(rawName))}, rawName...)

func TestRawBytesMatchWhatTheClientSends(t *testing.T) {
	// Pin the constants above to the real client, so they cannot drift from
	// connect-go: record what it puts on the wire.
	srv := mountedServer(t, NewHandler())
	rec := &recorder{inner: srv.Client().Transport}
	cli := runnerClient(&http.Client{Transport: rec, Timeout: 10 * time.Second}, srv.URL)
	if _, err := cli.Ping(t.Context(), &pingv1.PingRequest{Data: rawName}); err != nil {
		t.Fatal(err)
	}
	if rec.req.Method != http.MethodPost || rec.req.URL.Path != rawPath {
		t.Errorf("request line = %s %s, want POST %s", rec.req.Method, rec.req.URL.Path, rawPath)
	}
	if got := rec.req.Header.Get("Content-Type"); got != rawContentType {
		t.Errorf("Content-Type = %q, want %q", got, rawContentType)
	}
	if got := rec.req.Header.Get("Connect-Protocol-Version"); got != "1" {
		t.Errorf("Connect-Protocol-Version = %q, want 1", got)
	}
	if !bytes.Equal(rec.body, rawBody) {
		t.Errorf("body = % x, want % x", rec.body, rawBody)
	}
}

func TestRawPostOfRunnerBytes(t *testing.T) {
	srv := mountedServer(t, NewHandler())
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+rawPath, bytes.NewReader(rawBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", rawContentType)
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("User-Agent", "gitea-runner/6.0.1")
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", res.StatusCode, body)
	}
	if got := res.Header.Get("Content-Type"); got != rawContentType {
		t.Errorf("Content-Type = %q, want %q", got, rawContentType)
	}
	var got pingv1.PingResponse
	if err := proto.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.GetData() != "Hello, runner-1!" {
		t.Errorf("Data = %q", got.GetData())
	}
}

// post sends body to the Ping procedure and returns status and body.
func post(t *testing.T, url string, body io.Reader, contentLength int64) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url+rawPath, body)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = contentLength // -1 sends it chunked
	req.Header.Set("Content-Type", rawContentType)
	req.Header.Set("Connect-Protocol-Version", "1")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, b
}

func errCode(t *testing.T, body []byte) string {
	t.Helper()
	var e struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatalf("not a connect error: %q", body)
	}
	return e.Code
}

// garbage is not a protobuf message: 0xff starts a varint tag that never ends.
func garbage(n int) []byte { return bytes.Repeat([]byte{0xff}, n) }

func TestOversizedRequestRefusedBeforeDecoding(t *testing.T) {
	var calls atomic.Int32
	srv := mountedServer(t, newHandler(countingService{&calls}))

	// Control: at the limit, the garbage reaches the decoder, which rejects
	// it. This proves the oversized case below could only have been refused
	// by the size check, never by the decoder.
	status, body := post(t, srv.URL, bytes.NewReader(garbage(MaxRequestBytes)), MaxRequestBytes)
	if status != http.StatusBadRequest || errCode(t, body) != "invalid_argument" {
		t.Fatalf("control: status %d, %s; want the decoder's invalid_argument", status, body)
	}

	for name, tc := range map[string]struct {
		body   func() io.Reader
		length int64
	}{
		"declared length": {func() io.Reader { return bytes.NewReader(garbage(MaxRequestBytes + 1)) }, MaxRequestBytes + 1},
		"chunked": {func() io.Reader {
			return io.MultiReader(bytes.NewReader(garbage(MaxRequestBytes+1)), strings.NewReader(""))
		}, -1},
		"1 MiB": {func() io.Reader { return bytes.NewReader(garbage(1 << 20)) }, 1 << 20},
		"valid but larger": {func() io.Reader {
			b, _ := proto.Marshal(&pingv1.PingRequest{Data: strings.Repeat("a", 3*MaxRequestBytes)})
			return bytes.NewReader(b)
		}, -1},
	} {
		t.Run(name, func(t *testing.T) {
			status, body := post(t, srv.URL, tc.body(), tc.length)
			if status != http.StatusTooManyRequests && status != http.StatusRequestEntityTooLarge {
				// connect maps resource_exhausted to 429; net/http's own
				// MaxBytes refusal is 413. Either is a refusal.
				t.Fatalf("status %d, %s", status, body)
			}
			if code := errCode(t, body); code != "resource_exhausted" {
				t.Fatalf("code %q, want resource_exhausted", code)
			}
		})
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("the service ran %d times for refused or undecodable requests", n)
	}
}

type countingService struct{ n *atomic.Int32 }

func (c countingService) Ping(ctx context.Context, req *pingv1.PingRequest) (*pingv1.PingResponse, error) {
	c.n.Add(1)
	return New().Ping(ctx, req)
}

func TestOversizedRequestThroughClient(t *testing.T) {
	srv := mountedServer(t, NewHandler())
	cli := runnerClient(srv.Client(), srv.URL)
	_, err := cli.Ping(t.Context(), &pingv1.PingRequest{Data: strings.Repeat("a", 1<<20)})
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Code() != connect.CodeResourceExhausted {
		t.Fatalf("err = %v, want resource_exhausted", err)
	}
}

func TestRequestAtTheLimitIsServed(t *testing.T) {
	srv := mountedServer(t, NewHandler())
	cli := runnerClient(srv.Client(), srv.URL)
	// 3 bytes of tag and length varint leave room for MaxRequestBytes-3 of data.
	data := strings.Repeat("a", MaxRequestBytes-3)
	res, err := cli.Ping(t.Context(), &pingv1.PingRequest{Data: data})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetData() != "Hello, "+data+"!" {
		t.Fatal("echo differs")
	}
}

func TestOnlyPostReachesTheService(t *testing.T) {
	srv := mountedServer(t, NewHandler())
	res, err := http.Get(srv.URL + rawPath)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode == http.StatusOK {
		t.Fatal("GET was served")
	}
}
