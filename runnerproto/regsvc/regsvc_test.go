package regsvc

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"

	runnerv1 "github.com/go-vcs/actions/runnerproto/gen/runner/v1"
	"github.com/go-vcs/actions/runnerproto/gen/runner/v1/runnerv1connect"
	"github.com/go-vcs/actions/runnerproto/tokenstore"
)

func mountedServer(t testing.TB, h http.Handler) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/api/actions/", http.StripPrefix("/api/actions", h))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// runnerClient is built the way gitea-runner v6.0.1 builds its client
// (internal/pkg/client/http.go:61-89): the uuid and token headers are set only
// when non-empty (:74-79), so Register goes out with neither.
func runnerClient(httpClient connecthttp.HTTPClient, endpoint, uuid, token string) runnerv1connect.RunnerServiceClient {
	baseURL := strings.TrimRight(endpoint, "/") + "/api/actions"
	rpc := connect.NewClient(
		connecthttp.NewTransport(httpClient, baseURL, connecthttp.WithReadMaxBytes(0)),
		func(next connect.ClientFunc) connect.ClientFunc {
			return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
				info, _ := connect.CallInfoForClientContext(ctx)
				h := info.RequestHeader()
				h.Set("User-Agent", "gitea-runner/6.0.1")
				if uuid != "" {
					h.Set(UUIDHeader, uuid)
				}
				if token != "" {
					h.Set(TokenHeader, token)
				}
				return next(ctx, spec)
			}
		})
	return runnerv1connect.NewRunnerServiceClient(rpc)
}

type env struct {
	store *tokenstore.Store
	srv   *httptest.Server
}

func newEnv(t testing.TB, cfg tokenstore.Config) *env {
	t.Helper()
	if cfg.RegisterBurst == 0 {
		cfg.RegisterBurst, cfg.RegisterPerSec = 1000, 1000
	}
	s := tokenstore.New(cfg)
	return &env{store: s, srv: mountedServer(t, NewHandler(s))}
}

func (e *env) cli(uuid, token string) runnerv1connect.RunnerServiceClient {
	return runnerClient(e.srv.Client(), e.srv.URL, uuid, token)
}

func (e *env) issue(t testing.TB, persistent bool) string {
	t.Helper()
	tok, err := e.store.IssueRegistration("o/r", 0, persistent)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func code(err error) connect.Code {
	if err == nil {
		return 0
	}
	return connect.CodeOf(err)
}

func TestRegisterThenDeclare(t *testing.T) {
	e := newEnv(t, tokenstore.Config{})
	res, err := e.cli("", "").Register(t.Context(), &runnerv1.RegisterRequest{
		Name: "conformance-runner", Token: e.issue(t, false), Version: "v6.0.1",
		Labels: []string{"ubuntu-latest:host"}, Capabilities: []string{"cache"},
	})
	if err != nil {
		t.Fatal(err)
	}
	r := res.GetRunner()
	if r.GetId() == 0 || len(r.GetUuid()) != 36 || len(r.GetToken()) != 64 || r.GetName() != "conformance-runner" ||
		!r.GetEphemeral() || r.GetStatus() != runnerv1.RunnerStatus_RUNNER_STATUS_IDLE ||
		r.GetLabels()[0] != "ubuntu-latest:host" || r.GetVersion() != "v6.0.1" {
		t.Fatalf("%+v", r)
	}
	d, err := e.cli(r.GetUuid(), r.GetToken()).Declare(t.Context(), &runnerv1.DeclareRequest{
		Version: "v6.0.2", Labels: []string{"a", "b"}, Capabilities: []string{"x"},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := d.GetRunner()
	if got.GetUuid() != r.GetUuid() || got.GetToken() != "" || got.GetVersion() != "v6.0.2" || len(got.GetLabels()) != 2 {
		t.Fatalf("declare response %+v", got)
	}
	st, err := e.store.Authenticate(r.GetUuid(), r.GetToken())
	if err != nil || !st.Declared || st.Caps[0] != "x" {
		t.Fatalf("store %+v %v", st, err)
	}
}

func TestPersistentOnlyByOptIn(t *testing.T) {
	e := newEnv(t, tokenstore.Config{})
	for persistent, want := range map[bool]bool{false: true, true: false} {
		res, err := e.cli("", "").Register(t.Context(), &runnerv1.RegisterRequest{
			Name: map[bool]string{false: "eph", true: "pers"}[persistent], Token: e.issue(t, persistent), Ephemeral: false,
		})
		if err != nil || res.GetRunner().GetEphemeral() != want {
			t.Fatalf("persistent=%v: %+v %v", persistent, res.GetRunner(), err)
		}
	}
}

func TestRegisterRefusals(t *testing.T) {
	e := newEnv(t, tokenstore.Config{})
	tok := e.issue(t, false)
	for name, tc := range map[string]struct {
		req  *runnerv1.RegisterRequest
		want connect.Code
	}{
		"unknown token": {&runnerv1.RegisterRequest{Name: "a", Token: strings.Repeat("0", 64)}, connect.CodeUnauthenticated},
		"no token":      {&runnerv1.RegisterRequest{Name: "a"}, connect.CodeUnauthenticated},
		"no name":       {&runnerv1.RegisterRequest{Token: tok}, connect.CodeInvalidArgument},
		"many labels":   {&runnerv1.RegisterRequest{Name: "a", Token: tok, Labels: make([]string, 65)}, connect.CodeInvalidArgument},
	} {
		if _, err := e.cli("", "").Register(t.Context(), tc.req); code(err) != tc.want {
			t.Errorf("%s: %v", name, err)
		}
	}
	// the refusals above did not consume the token
	if _, err := e.cli("", "").Register(t.Context(), &runnerv1.RegisterRequest{Name: "a", Token: tok}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cli("", "").Register(t.Context(), &runnerv1.RegisterRequest{Name: "b", Token: tok}); code(err) != connect.CodeUnauthenticated {
		t.Fatalf("second use: %v", err)
	}
	if _, err := e.cli("", "").Register(t.Context(), &runnerv1.RegisterRequest{Name: "a", Token: e.issue(t, false)}); code(err) != connect.CodeAlreadyExists {
		t.Fatalf("name in use: %v", err)
	}
}

func TestDeclareRefusals(t *testing.T) {
	e := newEnv(t, tokenstore.Config{})
	a, _ := e.cli("", "").Register(t.Context(), &runnerv1.RegisterRequest{Name: "a", Token: e.issue(t, false)})
	b, _ := e.cli("", "").Register(t.Context(), &runnerv1.RegisterRequest{Name: "b", Token: e.issue(t, false)})
	ar, br := a.GetRunner(), b.GetRunner()
	for name, tc := range map[string][2]string{
		"no headers":      {"", ""},
		"uuid only":       {ar.GetUuid(), ""},
		"token only":      {"", ar.GetToken()},
		"other's token":   {ar.GetUuid(), br.GetToken()},
		"unknown":         {"00000000-0000-4000-8000-000000000000", ar.GetToken()},
		"garbage":         {"x", "y"},
		"registration":    {ar.GetUuid(), e.issue(t, false)},
		"token as a uuid": {ar.GetToken(), ar.GetUuid()},
	} {
		_, err := e.cli(tc[0], tc[1]).Declare(t.Context(), &runnerv1.DeclareRequest{Version: "evil"})
		if code(err) != connect.CodeUnauthenticated {
			t.Errorf("%s: %v", name, err)
		}
	}
	st, _ := e.store.Authenticate(ar.GetUuid(), ar.GetToken())
	if st.Declared || st.Version == "evil" {
		t.Fatalf("a refused Declare changed the runner: %+v", st)
	}
	// a body field cannot name another runner: Declare has no such field, and the
	// headers are the only identity
	if _, err := e.cli(ar.GetUuid(), ar.GetToken()).Declare(t.Context(), &runnerv1.DeclareRequest{Version: "mine"}); err != nil {
		t.Fatal(err)
	}
	other, _ := e.store.Authenticate(br.GetUuid(), br.GetToken())
	if other.Declared {
		t.Fatal("declare reached the wrong runner")
	}
	if _, err := e.cli(ar.GetUuid(), ar.GetToken()).Declare(t.Context(), &runnerv1.DeclareRequest{Labels: make([]string, 65)}); code(err) != connect.CodeInvalidArgument {
		t.Fatalf("many labels: %v", err)
	}
}

func TestRevokedRunnerIsUnauthenticated(t *testing.T) {
	e := newEnv(t, tokenstore.Config{})
	res, _ := e.cli("", "").Register(t.Context(), &runnerv1.RegisterRequest{Name: "a", Token: e.issue(t, false)})
	r := res.GetRunner()
	if !e.store.TaskEnded(r.GetUuid()) {
		t.Fatal("not revoked")
	}
	if _, err := e.cli(r.GetUuid(), r.GetToken()).Declare(t.Context(), &runnerv1.DeclareRequest{}); code(err) != connect.CodeUnauthenticated {
		t.Fatalf("%v", err)
	}
}

// A Declare that reaches the handler without call info (not through the
// gate's transport) is refused as Unauthenticated, never served.
func TestDeclareWithoutCallInfoIsUnauthenticated(t *testing.T) {
	e := newEnv(t, tokenstore.Config{})
	defer func() {
		if p := recover(); p != nil {
			t.Fatalf("panicked instead of refusing: %v", p)
		}
	}()
	res, err := New(e.store).Declare(context.Background(), &runnerv1.DeclareRequest{Version: "v"})
	if res != nil || code(err) != connect.CodeUnauthenticated {
		t.Fatalf("%v %v", res, err)
	}
}

func TestRateLimitOverTheWire(t *testing.T) {
	e := newEnv(t, tokenstore.Config{RegisterBurst: 2, RegisterPerSec: 1})
	var last error
	for i := 0; i < 4; i++ { // fresh valid tokens: the third is over the burst of 2
		_, last = e.cli("", "").Register(t.Context(), &runnerv1.RegisterRequest{Name: string(rune('a' + i)), Token: e.issue(t, true)})
	}
	if code(last) != connect.CodeResourceExhausted {
		t.Fatalf("%v", last)
	}
	// garbage is not charged: it stays Unauthenticated however often it comes
	for i := 0; i < 10; i++ {
		_, err := e.cli("", "").Register(t.Context(), &runnerv1.RegisterRequest{Name: "a", Token: strings.Repeat("0", 64)})
		if code(err) != connect.CodeUnauthenticated {
			t.Fatalf("garbage %d: %v", i, err)
		}
	}
}

// errors carry fixed text, never what the caller sent.
func TestErrorTextIsFixed(t *testing.T) {
	e := newEnv(t, tokenstore.Config{})
	const evil = "EVIL-NAME-<script>"
	_, err := e.cli("", "").Register(t.Context(), &runnerv1.RegisterRequest{Name: evil, Token: strings.Repeat("0", 64)})
	if err == nil || strings.Contains(err.Error(), evil) {
		t.Fatalf("%v", err)
	}
	_, err = e.cli(evil, evil).Declare(t.Context(), &runnerv1.DeclareRequest{Version: evil})
	if err == nil || strings.Contains(err.Error(), evil) {
		t.Fatalf("%v", err)
	}
}

func TestFailMapping(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want connect.Code
		text string
	}{
		{tokenstore.ErrUnauthenticated, connect.CodeUnauthenticated, "invalid credentials"},
		{tokenstore.ErrNameInUse, connect.CodeAlreadyExists, "runner name already in use"},
		{tokenstore.ErrLimit, connect.CodeResourceExhausted, "limit reached"},
		{tokenstore.ErrRate, connect.CodeResourceExhausted, "too many registrations"},
		{tokenstore.ErrInvalid, connect.CodeInvalidArgument, "invalid request"},
		{errors.New("open /secret/path: boom"), connect.CodeInternal, "internal error"},
	} {
		got := fail(tc.err)
		if connect.CodeOf(got) != tc.want || !strings.Contains(got.Error(), tc.text) || strings.Contains(got.Error(), "secret") {
			t.Errorf("%v -> %v", tc.err, got)
		}
	}
}

func TestDeclareWithoutACallContextIsUnauthenticated(t *testing.T) {
	s := New(tokenstore.New(tokenstore.Config{}))
	if _, err := s.Declare(context.Background(), &runnerv1.DeclareRequest{}); code(err) != connect.CodeUnauthenticated {
		t.Fatalf("%v", err)
	}
}

// What gitea-runner v6.0.1 puts on the wire for
//
//	cli.Register(ctx, &runnerv1.RegisterRequest{Name, Token, Version, Labels, Ephemeral, Capabilities})
//
// (internal/app/cmd/register.go:379-386) through the client built at
// internal/pkg/client/http.go:61-89: a connect-protocol unary POST, the bare
// protobuf body, and no runner headers (:74-79, uuid and token are empty).
const (
	rawRegisterPath = "/api/actions/runner.v1.RunnerService/Register"
	rawDeclarePath  = "/api/actions/runner.v1.RunnerService/Declare"
	rawContentType  = "application/proto"
)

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

func TestRawBytesMatchWhatTheClientSends(t *testing.T) {
	e := newEnv(t, tokenstore.Config{})
	rec := &recorder{inner: e.srv.Client().Transport}
	hc := &http.Client{Transport: rec, Timeout: 10 * time.Second}
	tok := e.issue(t, false)
	res, err := runnerClient(hc, e.srv.URL, "", "").Register(t.Context(), &runnerv1.RegisterRequest{Name: "n", Token: tok, Labels: []string{"l"}})
	if err != nil {
		t.Fatal(err)
	}
	if rec.req.Method != http.MethodPost || rec.req.URL.Path != rawRegisterPath {
		t.Errorf("request line %s %s", rec.req.Method, rec.req.URL.Path)
	}
	if rec.req.Header.Get("Content-Type") != rawContentType || rec.req.Header.Get("Connect-Protocol-Version") != "1" {
		t.Errorf("headers %v", rec.req.Header)
	}
	if rec.req.Header.Get(UUIDHeader) != "" || rec.req.Header.Get(TokenHeader) != "" {
		t.Errorf("Register carries runner headers: %v", rec.req.Header)
	}
	// field 1 name (0x0a), field 2 token (0x12), field 6 labels (0x32)
	want := append([]byte{0x0a, 1, 'n', 0x12, 64}, tok...)
	want = append(want, 0x32, 1, 'l')
	if !bytes.Equal(rec.body, want) {
		t.Errorf("body % x\nwant % x", rec.body, want)
	}

	// Declare: the same client, now with the headers (http.go:74-79).
	r := res.GetRunner()
	if _, err := runnerClient(hc, e.srv.URL, r.GetUuid(), r.GetToken()).Declare(t.Context(), &runnerv1.DeclareRequest{Version: "v", Labels: []string{"l"}}); err != nil {
		t.Fatal(err)
	}
	if rec.req.URL.Path != rawDeclarePath || rec.req.Header.Get(UUIDHeader) != r.GetUuid() || rec.req.Header.Get(TokenHeader) != r.GetToken() {
		t.Errorf("declare request %s %v", rec.req.URL.Path, rec.req.Header)
	}
	if !bytes.Equal(rec.body, []byte{0x0a, 1, 'v', 0x12, 1, 'l'}) {
		t.Errorf("declare body % x", rec.body)
	}
}

// postRaw posts the bytes the runner sends, by hand.
func postRaw(t testing.TB, e *env, path string, body []byte, hdr map[string]string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, e.srv.URL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", rawContentType)
	req.Header.Set("Connect-Protocol-Version", "1")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := e.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, b
}

func TestRawPostRegister(t *testing.T) {
	e := newEnv(t, tokenstore.Config{})
	tok := e.issue(t, false)
	body := append([]byte{0x0a, 1, 'n', 0x12, 64}, tok...)
	status, b := postRaw(t, e, rawRegisterPath, body, nil)
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, b)
	}
	var out runnerv1.RegisterResponse
	if err := proto.Unmarshal(b, &out); err != nil || out.GetRunner().GetName() != "n" {
		t.Fatalf("%v %+v", err, &out)
	}
}

// The gate is the one package gate's, in front of this service: its own tests
// cover every header; these cover what this service adds (its two paths).
func TestOnlyRegisterAndDeclareAreServed(t *testing.T) {
	e := newEnv(t, tokenstore.Config{})
	for _, p := range []string{
		runnerv1connect.RunnerServiceFetchTaskProcedure,
		runnerv1connect.RunnerServiceUpdateTaskProcedure,
		runnerv1connect.RunnerServiceUpdateLogProcedure,
		"/runner.v1.RunnerService/Register/",
		"/runner.v1.RunnerService/register",
		"/ping.v1.PingService/Ping",
	} {
		status, _ := postRaw(t, e, "/api/actions"+p, nil, nil)
		if status != http.StatusNotFound {
			t.Errorf("%s: %d", p, status)
		}
	}
	for _, p := range []string{rawRegisterPath, rawDeclarePath} {
		if status, _ := postRaw(t, e, p, nil, nil); status == http.StatusNotFound {
			t.Errorf("%s not served", p)
		}
	}
}

func TestGateHeadersApply(t *testing.T) {
	e := newEnv(t, tokenstore.Config{})
	for name, hdr := range map[string]map[string]string{
		"json":       {"Content-Type": "application/json"},
		"grpc":       {"Content-Type": "application/grpc"},
		"gzip":       {"Content-Encoding": "gzip"},
		"no version": {"Connect-Protocol-Version": "2"},
		"timeout":    {"Connect-Timeout-Ms": "abc"},
	} {
		status, b := postRaw(t, e, rawRegisterPath, nil, hdr)
		if status < 400 || status >= 500 || !strings.Contains(string(b), `"code"`) {
			t.Errorf("%s: %d %s", name, status, b)
		}
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, e.srv.URL+rawRegisterPath, nil)
	res, err := e.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", res.StatusCode)
	}
}

// Bomb tests: a refusal, before the message is decoded, and cheaply.
func TestOversizeRequestIsRefused(t *testing.T) {
	e := newEnv(t, tokenstore.Config{})
	for _, path := range []string{rawRegisterPath, rawDeclarePath} {
		// a valid-looking field of MaxRequestBytes+1 bytes in all
		big := append([]byte{0x0a, 0x80, 0x80, 0x04}, bytes.Repeat([]byte{'a'}, MaxRequestBytes-3)...)
		if len(big) <= MaxRequestBytes {
			t.Fatal("test body not over the limit")
		}
		status, b := postRaw(t, e, path, big, nil)
		if status != http.StatusTooManyRequests && status != http.StatusBadRequest && status != http.StatusRequestEntityTooLarge && status != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %s", path, status, b)
		}
		if !strings.Contains(string(b), "resource_exhausted") {
			t.Errorf("%s: want resource_exhausted, got %s", path, b)
		}
	}
	// a body far over the limit is not read to the end
	status, _ := postRaw(t, e, rawRegisterPath, bytes.Repeat([]byte{'a'}, 4*MaxRequestBytes), nil)
	if status < 400 {
		t.Errorf("4x limit: %d", status)
	}
}

// A message under the byte bound but over the field bounds: the store refuses it.
func TestManyShortLabelsAreRefused(t *testing.T) {
	e := newEnv(t, tokenstore.Config{})
	tok := e.issue(t, false)
	labels := make([]string, 20000) // 20000 x 2 bytes = 40 KiB, under 64 KiB
	for i := range labels {
		labels[i] = "a"
	}
	_, err := e.cli("", "").Register(t.Context(), &runnerv1.RegisterRequest{Name: "a", Token: tok, Labels: labels})
	if code(err) != connect.CodeInvalidArgument {
		t.Fatalf("%v", err)
	}
}

func BenchmarkRegisterStore(b *testing.B) {
	s := tokenstore.New(tokenstore.Config{RegisterBurst: 1 << 30, RegisterPerSec: 1 << 30, MaxRunners: 1 << 30, MaxRegTokens: 1 << 30, MaxPending: 1 << 30})
	svc := New(s)
	ctx := context.Background()
	toks := make([]string, b.N)
	for i := range toks {
		toks[i], _ = s.IssueRegistration("o/r", 0, false)
	}
	reqs := make([]*runnerv1.RegisterRequest, b.N)
	for i := range reqs {
		reqs[i] = &runnerv1.RegisterRequest{Name: "n" + strings.Repeat("x", 8) + string(rune('a'+i%26)) + itoa(i), Token: toks[i], Labels: []string{"ubuntu-latest:host"}}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := svc.Register(ctx, reqs[i]); err != nil {
			b.Fatal(err)
		}
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var d []byte
	for ; n > 0; n /= 10 {
		d = append([]byte{byte('0' + n%10)}, d...)
	}
	return string(d)
}
