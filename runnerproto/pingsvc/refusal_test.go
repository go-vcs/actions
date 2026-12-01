package pingsvc

// Refusals found by the security review of PR #16. Each test asserts the
// REFUSAL, and a control that the same shape is served when it is what the
// runner sends.

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/protobuf/proto"

	pingv1 "github.com/go-vcs/actions/runnerproto/gen/ping/v1"
)

const refPath = "/ping.v1.PingService/Ping"

type countingBody struct {
	io.ReadCloser
	n *atomic.Int64
}

func (c countingBody) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// refServer serves the handler and counts the body bytes it pulled and the
// service calls it made.
func refServer(t *testing.T) (url string, read *atomic.Int64, calls *atomic.Int32) {
	t.Helper()
	read, calls = new(atomic.Int64), new(atomic.Int32)
	h := newHandler(countingService{calls})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = countingBody{r.Body, read}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, read, calls
}

type reply struct {
	status int
	header http.Header
	body   []byte
}

func do(t *testing.T, method, url string, hdr map[string]string, body io.Reader) reply {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	h := res.Header.Clone()
	for k, v := range res.Trailer {
		h[k] = v
	}
	return reply{res.StatusCode, h, b}
}

func envelope(flags byte, payload []byte) []byte {
	out := make([]byte, 5, 5+len(payload))
	out[0] = flags
	binary.BigEndian.PutUint32(out[1:], uint32(len(payload)))
	return append(out, payload...)
}

func heapAllocated() uint64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.TotalAlloc
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

var runnerHeaders = map[string]string{"Content-Type": "application/proto", "Connect-Protocol-Version": "1"}

func TestRunnerRequestIsStillServed(t *testing.T) {
	url, _, calls := refServer(t)
	r := do(t, http.MethodPost, url+refPath, runnerHeaders, bytes.NewReader(rawBody))
	if r.status != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("status %d, calls %d: %s", r.status, calls.Load(), r.body)
	}
}

// A 1 GiB announcement must not be drained: connect discards an envelope's
// announced size, so only the byte bound stops the read.
func TestHugeEnvelopeIsNotDrained(t *testing.T) {
	const announced = 1 << 30
	for _, ct := range []string{
		"application/grpc-web+proto", "application/grpc+proto", "application/grpc", "application/connect+proto",
	} {
		t.Run(ct, func(t *testing.T) {
			url, read, calls := refServer(t)
			prefix := []byte{0, 0, 0, 0, 0}
			binary.BigEndian.PutUint32(prefix[1:], announced)
			body := io.MultiReader(bytes.NewReader(prefix), io.LimitReader(zeros{}, announced))
			r := do(t, http.MethodPost, url+refPath, map[string]string{"Content-Type": ct}, body)
			if r.status < 400 {
				t.Errorf("status %d", r.status)
			}
			// 4 KiB bound plus the margin plus what the transport had in flight.
			if got := read.Load(); got > MaxRequestBytes+64<<10 {
				t.Errorf("handler read %d bytes of a request refused at byte 5", got)
			}
			if calls.Load() != 0 {
				t.Errorf("service ran %d times", calls.Load())
			}
		})
	}
	// The Connect unary path with the runner's own content type stops too.
	url, read, _ := refServer(t)
	r := do(t, http.MethodPost, url+refPath, runnerHeaders, io.LimitReader(zeros{}, announced))
	if r.status != http.StatusTooManyRequests && r.status != http.StatusRequestEntityTooLarge {
		t.Errorf("status %d: %s", r.status, r.body)
	}
	if got := read.Load(); got > MaxRequestBytes+64<<10 {
		t.Errorf("unary path read %d bytes", got)
	}
}

// The handler's own read bound, exercised without the gate in front: even a
// gRPC-Web request that got past the content-type check could not be drained.
func TestBodyBoundHoldsWithoutTheGate(t *testing.T) {
	const announced = 1 << 30
	for _, ct := range []string{"application/grpc-web+proto", "application/grpc+proto", "application/connect+proto"} {
		t.Run(ct, func(t *testing.T) {
			var read atomic.Int64
			h := boundedConnect(New())
			prefix := []byte{0, 0, 0, 0, 0}
			binary.BigEndian.PutUint32(prefix[1:], announced)
			req := httptest.NewRequest(http.MethodPost, refPath, countingBody{
				io.NopCloser(io.MultiReader(bytes.NewReader(prefix), io.LimitReader(zeros{}, announced))), &read})
			req.Header.Set("Content-Type", ct)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			t.Logf("status %d, read %d", rec.Code, read.Load())
			if got := read.Load(); got > MaxRequestBytes+1<<10 {
				t.Fatalf("read %d bytes of a refused request", got)
			}
		})
	}
}

func TestGzipBombRefused(t *testing.T) {
	url, _, calls := refServer(t)
	msg, _ := proto.Marshal(&pingv1.PingRequest{Data: strings.Repeat("a", 3<<20)})
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	zw.Write(msg)
	zw.Close()
	if buf.Len() > MaxRequestBytes {
		t.Fatalf("bomb is %d bytes on the wire: it would be refused for its size", buf.Len())
	}
	for name, tc := range map[string]struct {
		hdr  map[string]string
		body []byte
	}{
		"connect unary": {map[string]string{"Content-Type": "application/proto", "Connect-Protocol-Version": "1", "Content-Encoding": "gzip"}, buf.Bytes()},
		"grpc-web":      {map[string]string{"Content-Type": "application/grpc-web+proto", "Grpc-Encoding": "gzip"}, envelope(1, buf.Bytes())},
		"grpc":          {map[string]string{"Content-Type": "application/grpc+proto", "Grpc-Encoding": "gzip"}, envelope(1, buf.Bytes())},
		"connect+proto": {map[string]string{"Content-Type": "application/connect+proto", "Connect-Content-Encoding": "gzip"}, envelope(1, buf.Bytes())},
	} {
		t.Run(name, func(t *testing.T) {
			before := heapAllocated()
			r := do(t, http.MethodPost, url+refPath, tc.hdr, bytes.NewReader(tc.body))
			if r.status < 400 && r.header.Get("Grpc-Status") != "8" {
				t.Errorf("bomb served: status %d", r.status)
			}
			if grew := heapAllocated() - before; grew > 1<<20 {
				t.Errorf("allocated %d bytes for a refused bomb", grew)
			}
		})
	}
	if calls.Load() != 0 {
		t.Errorf("service ran %d times on bombs", calls.Load())
	}
}

func TestOnlyTheRunnersShapeIsServed(t *testing.T) {
	url, _, calls := refServer(t)
	ok, _ := proto.Marshal(&pingv1.PingRequest{Data: "x"})
	for _, tc := range []struct {
		name, method, path string
		hdr                map[string]string
		body               []byte
	}{
		{"json", "POST", refPath, map[string]string{"Content-Type": "application/json", "Connect-Protocol-Version": "1"}, []byte(`{"data":"x"}`)},
		{"json charset", "POST", refPath, map[string]string{"Content-Type": "application/json; charset=utf-8"}, []byte(`{"data":"x"}`)},
		{"proto with parameter", "POST", refPath, map[string]string{"Content-Type": "application/proto; x=y", "Connect-Protocol-Version": "1"}, ok},
		{"no protocol version header", "POST", refPath, map[string]string{"Content-Type": "application/proto"}, ok},
		{"grpc-web", "POST", refPath, map[string]string{"Content-Type": "application/grpc-web"}, envelope(0, ok)},
		{"grpc-web-text", "POST", refPath, map[string]string{"Content-Type": "application/grpc-web-text"}, envelope(0, ok)},
		{"grpc", "POST", refPath, map[string]string{"Content-Type": "application/grpc"}, envelope(0, ok)},
		{"grpc+json", "POST", refPath, map[string]string{"Content-Type": "application/grpc+json"}, envelope(0, []byte(`{"data":"x"}`))},
		{"connect streaming", "POST", refPath, map[string]string{"Content-Type": "application/connect+proto"}, envelope(0, ok)},
		{"gzip request", "POST", refPath, map[string]string{"Content-Type": "application/proto", "Connect-Protocol-Version": "1", "Content-Encoding": "gzip"}, ok},
		{"GET query", "GET", refPath + "?encoding=proto&message=CgF4&connect=v1", nil, nil},
		{"PUT", "PUT", refPath, runnerHeaders, ok},
		{"text/plain", "POST", refPath, map[string]string{"Content-Type": "text/plain", "Connect-Protocol-Version": "1"}, ok},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body io.Reader
			if tc.body != nil {
				body = bytes.NewReader(tc.body)
			}
			r := do(t, tc.method, url+tc.path, tc.hdr, body)
			if r.status < 400 {
				t.Errorf("served: status %d %q", r.status, r.body)
			}
			if tc.method == "GET" && r.status != http.StatusMethodNotAllowed {
				t.Errorf("GET status %d, want 405", r.status)
			}
		})
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("the service ran %d times", n)
	}
}

// A request header value must not come back in the reply, and the headers the
// handler accepts are bounded.
func TestHeadersAreBoundedAndNotReflected(t *testing.T) {
	url, _, calls := refServer(t)
	big := strings.Repeat("A", 200<<10)
	for name, hdr := range map[string]map[string]string{
		"content-encoding": {"Content-Encoding": big},
		"connect-timeout":  {"Connect-Timeout-Ms": big},
		"grpc-timeout":     {"Grpc-Timeout": big},
		"protocol-version": {"Connect-Protocol-Version": big},
		"content-type":     {"Content-Type": "application/proto; x=" + big},
		"accept-encoding":  {"Accept-Encoding": big},
	} {
		t.Run(name, func(t *testing.T) {
			h := map[string]string{"Content-Type": "application/proto", "Connect-Protocol-Version": "1"}
			for k, v := range hdr {
				h[k] = v
			}
			r := do(t, http.MethodPost, url+refPath, h, bytes.NewReader(rawBody))
			total := len(r.body)
			for _, vs := range r.header {
				for _, s := range vs {
					total += len(s)
				}
			}
			if r.status < 400 {
				t.Errorf("served: status %d", r.status)
			}
			if total > MaxRequestBytes {
				t.Errorf("reply of %d bytes to a header-only abuse", total)
			}
			if bytes.Contains(r.body, []byte("AAAAAAAA")) {
				t.Errorf("a request header came back in the body")
			}
		})
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("the service ran %d times", n)
	}
}

// send sends one request with full control of header multiplicity and no
// redirect following, and returns the reply and what the service saw.
func send(t *testing.T, method, path string, hdr http.Header, body io.Reader, length int64) (r reply, calls int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(newHandler(countingService{&n}))
	defer srv.Close()
	req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header = hdr
	req.ContentLength = length
	cli := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return reply{res.StatusCode, res.Header, b}, n.Load()
}

func (r reply) size() int {
	n := len(r.body)
	for k, vs := range r.header {
		for _, v := range vs {
			n += len(k) + len(v)
		}
	}
	return n
}

func runnerHdr() http.Header {
	return http.Header{"Content-Type": {"application/proto"}, "Connect-Protocol-Version": {"1"}}
}

// Nothing the client chose in the URL or in these headers comes back: the
// documented reply bound (MaxRequestBytes plus a short text) holds.
func TestReplyBoundCoversPathQueryAndHeaders(t *testing.T) {
	obs := strings.Repeat("\xff", 7<<10)
	for _, tc := range []struct {
		name, path string
		mut        func(http.Header)
	}{
		{"protocol-version 7 KiB", refPath, func(h http.Header) { h.Set("Connect-Protocol-Version", strings.Repeat("A", 7<<10)) }},
		{"protocol-version 0xff", refPath, func(h http.Header) { h.Set("Connect-Protocol-Version", obs) }},
		{"timeout 0xff", refPath, func(h http.Header) { h.Set("Connect-Timeout-Ms", obs) }},
		{"timeout 11 digits", refPath, func(h http.Header) { h.Set("Connect-Timeout-Ms", "12345678901") }},
		{"timeout negative", refPath, func(h http.Header) { h.Set("Connect-Timeout-Ms", "-1") }},
		{"unknown method, 200 KiB path", "/ping.v1.PingService/" + strings.Repeat("A", 200<<10), func(http.Header) {}},
		{"unknown service, 200 KiB path", "/" + strings.Repeat("A", 200<<10), func(http.Header) {}},
		{"dot-dot path, 200 KiB query", "/x/../ping.v1.PingService/Ping?" + strings.Repeat("A", 200<<10), func(http.Header) {}},
		{"double slash, 200 KiB query", "//ping.v1.PingService/Ping?" + strings.Repeat("A", 200<<10), func(http.Header) {}},
		{"200 KiB query on Ping", refPath + "?" + strings.Repeat("A", 200<<10), func(http.Header) {}},
		{"empty query", refPath + "?", func(http.Header) {}},
		{"escaped path", "/ping.v1.PingService/%50ing", func(http.Header) {}},
		{"dot-dot path", "/x/../ping.v1.PingService/Ping", func(http.Header) {}},
		{"double slash", "//ping.v1.PingService/Ping", func(http.Header) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := runnerHdr()
			tc.mut(h)
			r, calls := send(t, "POST", tc.path, h, bytes.NewReader(rawBody), int64(len(rawBody)))
			if r.status < 400 || calls != 0 {
				t.Errorf("served: status %d, calls %d", r.status, calls)
			}
			if r.header.Get("Location") != "" {
				t.Errorf("redirect to %d bytes", len(r.header.Get("Location")))
			}
			if r.size() > 1<<10 {
				t.Errorf("reply of %d bytes to a request refused for its shape", r.size())
			}
		})
	}
}

// Repeated Content-Type, Content-Encoding and Connect-Protocol-Version values
// are refused, and so is every variant of a single one that is not the
// runner's. The control proves the same request, once, is served.
func TestRepeatedAndVariantHeadersAreRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mut    func(http.Header)
		served bool
	}{
		{"control", func(http.Header) {}, true},
		{"identity", func(h http.Header) { h.Set("Content-Encoding", "identity") }, true},
		{"timeout digits", func(h http.Header) { h.Set("Connect-Timeout-Ms", "5000") }, true},
		{"ct charset", func(h http.Header) { h.Set("Content-Type", "application/proto; charset=utf-8") }, false},
		{"ct upper", func(h http.Header) { h.Set("Content-Type", "Application/Proto") }, false},
		{"ct twice proto,grpc-web", func(h http.Header) { h["Content-Type"] = []string{"application/proto", "application/grpc-web+proto"} }, false},
		{"ct twice grpc-web,proto", func(h http.Header) { h["Content-Type"] = []string{"application/grpc-web+proto", "application/proto"} }, false},
		{"ct twice proto,proto", func(h http.Header) { h["Content-Type"] = []string{"application/proto", "application/proto"} }, false},
		{"ce Identity", func(h http.Header) { h.Set("Content-Encoding", "Identity") }, false},
		{"ce identity,gzip (two)", func(h http.Header) { h["Content-Encoding"] = []string{"identity", "gzip"} }, false},
		{"ce gzip,identity (two)", func(h http.Header) { h["Content-Encoding"] = []string{"gzip", "identity"} }, false},
		{"ce identity twice", func(h http.Header) { h["Content-Encoding"] = []string{"identity", "identity"} }, false},
		{"ce empty then gzip", func(h http.Header) { h["Content-Encoding"] = []string{"", "gzip"} }, false},
		{"protocol version twice", func(h http.Header) { h["Connect-Protocol-Version"] = []string{"1", "2"} }, false},
		{"protocol version 2", func(h http.Header) { h.Set("Connect-Protocol-Version", "2") }, false},
		{"no protocol version", func(h http.Header) { h.Del("Connect-Protocol-Version") }, false},
		{"timeout twice", func(h http.Header) { h["Connect-Timeout-Ms"] = []string{"1", "2"} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := runnerHdr()
			tc.mut(h)
			r, calls := send(t, "POST", refPath, h, bytes.NewReader(rawBody), int64(len(rawBody)))
			if got := r.status == 200 && calls == 1; got != tc.served {
				t.Errorf("served=%v (status %d, calls %d), want %v", got, r.status, calls, tc.served)
			}
		})
	}
}

// The gate, not connect, refuses a malformed Connect-Timeout-Ms: its fixed
// text is the observable, so each rule of validTimeout is held by a case.
func TestTimeoutIsValidatedByTheGate(t *testing.T) {
	for _, tc := range []struct {
		value  string
		served bool
	}{
		{"5000", true},
		{"9999999999", true}, // ten digits: the protocol's limit
		{"12345678901", false},
		{"", false},
		{"12a4", false},
		{"/", false}, // the byte before '0'
		{":", false}, // the byte after '9'
		{"-1", false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			h := runnerHdr()
			h.Set("Connect-Timeout-Ms", tc.value)
			r, calls := send(t, "POST", refPath, h, bytes.NewReader(rawBody), int64(len(rawBody)))
			if got := r.status == 200 && calls == 1; got != tc.served {
				t.Fatalf("served=%v (status %d), want %v", got, r.status, tc.served)
			}
			if !tc.served && !bytes.Contains(r.body, []byte("invalid Connect-Timeout-Ms")) {
				t.Errorf("refused by connect, not by the gate: %s", r.body)
			}
		})
	}
}
