package pingsvc

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	pingv1 "github.com/go-vcs/actions/runnerproto/gen/ping/v1"
)

// replyBound is the documented bound on a reply: a request message at the limit
// is echoed as "Hello, <data>!" (greetingBytes more), re-framed with a tag and a
// two-byte length (frameBytes), plus the reply's own headers (headerAllowance;
// a 4,096-byte message measures 4,117 bytes in all).
const (
	greetingBytes   = len("Hello, !")
	frameBytes      = 3
	headerAllowance = 128
	replyBound      = MaxRequestBytes + greetingBytes + frameBytes + headerAllowance
)

var fuzzContentTypes = []string{
	"application/proto", // the only one the runner sends
	"application/json",
	"application/connect+proto",
	"application/grpc",
	"application/grpc-web+proto",
	"text/plain",
	"",
}

var fuzzEncodings = []string{"", "gzip", "identity", "br"}

var fuzzPaths = []string{
	"/ping.v1.PingService/Ping", // the only one served
	"/ping.v1.PingService/Ping?",
	"/ping.v1.PingService/Ping?" + strings.Repeat("A", 20<<10),
	"//ping.v1.PingService/Ping",
	"/x/../ping.v1.PingService/Ping",
	"/ping.v1.PingService/" + strings.Repeat("A", 20<<10),
	"/ping.v1.PingService/%50ing",
	"/",
}

var fuzzVersions = []string{"1", "", "2", "\xff\xff", strings.Repeat("A", 7<<10)}

var fuzzTimeouts = []string{"", "5000", "0xff", "-1", "12345678901", strings.Repeat("\xff", 7<<10)}

// FuzzPing drives the whole handler with a path, a content type, a content
// encoding, Connect-Protocol-Version, Connect-Timeout-Ms and arbitrary body
// bytes. Properties: no panic; the reply is never larger than replyBound (the
// documented bound, defined above); the handler never reads more than the body bound; a 200
// comes only from the runner's own request shape and carries a well-formed
// response.
func FuzzPing(f *testing.F) {
	ok, _ := proto.Marshal(&pingv1.PingRequest{Data: "runner-1"})
	f.Add(uint8(0), uint8(0), uint8(0), uint8(0), uint8(0), ok)
	f.Add(uint8(0), uint8(2), uint8(0), uint8(0), uint8(1), ok)
	atLimit, _ := proto.Marshal(&pingv1.PingRequest{Data: strings.Repeat("a", MaxRequestBytes-3)}) // exactly MaxRequestBytes: the largest echo
	f.Add(uint8(0), uint8(0), uint8(0), uint8(0), uint8(0), atLimit)
	f.Add(uint8(0), uint8(0), uint8(0), uint8(0), uint8(0), rawBody)
	f.Add(uint8(0), uint8(0), uint8(0), uint8(0), uint8(0), garbage(64))
	f.Add(uint8(0), uint8(1), uint8(0), uint8(0), uint8(0), ok)
	f.Add(uint8(1), uint8(0), uint8(0), uint8(0), uint8(0), []byte(`{"data":"runner-1"}`))
	f.Add(uint8(2), uint8(0), uint8(0), uint8(0), uint8(0), append([]byte{0, 0, 0, 0, byte(len(ok))}, ok...))
	f.Add(uint8(4), uint8(0), uint8(0), uint8(0), uint8(0), []byte{0, 0xff, 0xff, 0xff, 0xff})
	f.Add(uint8(0), uint8(0), uint8(0), uint8(0), uint8(0), []byte{})
	f.Add(uint8(0), uint8(0), uint8(2), uint8(0), uint8(0), ok)
	f.Add(uint8(0), uint8(0), uint8(5), uint8(0), uint8(0), ok)
	f.Add(uint8(0), uint8(0), uint8(0), uint8(4), uint8(0), ok)
	f.Add(uint8(0), uint8(0), uint8(0), uint8(0), uint8(5), ok)
	h := NewHandler()
	f.Fuzz(func(t *testing.T, ct, enc, path, ver, timeout uint8, body []byte) {
		contentType := fuzzContentTypes[int(ct)%len(fuzzContentTypes)]
		encoding := fuzzEncodings[int(enc)%len(fuzzEncodings)]
		target := fuzzPaths[int(path)%len(fuzzPaths)]
		version := fuzzVersions[int(ver)%len(fuzzVersions)]
		tmo := fuzzTimeouts[int(timeout)%len(fuzzTimeouts)]
		var read int
		req := httptest.NewRequest(http.MethodPost, "/", io.NopCloser(&countReader{r: bytes.NewReader(body), n: &read}))
		req.RequestURI = target
		req.URL.Path, req.URL.RawQuery = target, ""
		if i := strings.IndexByte(target, '?'); i >= 0 {
			req.URL.Path, req.URL.RawQuery = target[:i], target[i+1:]
			req.URL.ForceQuery = req.URL.RawQuery == ""
		}
		req.Header.Set("Content-Type", contentType)
		if version != "" {
			req.Header.Set("Connect-Protocol-Version", version)
		}
		if encoding != "" {
			req.Header.Set("Content-Encoding", encoding)
		}
		if tmo != "" {
			req.Header.Set("Connect-Timeout-Ms", tmo)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		res := rec.Result()
		out, _ := io.ReadAll(res.Body)
		size := len(out)
		for k, vs := range res.Header {
			for _, v := range vs {
				size += len(k) + len(v)
			}
		}
		if size > replyBound {
			t.Fatalf("reply of %d bytes (path %d bytes, version %d, timeout %d)", size, len(target), len(version), len(tmo))
		}
		if read > MaxRequestBytes+bodyMargin+1<<12 {
			t.Fatalf("read %d body bytes", read)
		}
		if res.StatusCode == http.StatusOK {
			if contentType != "application/proto" || encoding == "gzip" || encoding == "br" ||
				target != "/ping.v1.PingService/Ping" || version != "1" || !validTimeout(nonEmpty(tmo)) {
				t.Fatalf("served %q %q %q %q %q", contentType, encoding, target, version, tmo)
			}
			var r pingv1.PingResponse
			if err := proto.Unmarshal(out, &r); err != nil {
				t.Fatalf("200 with an undecodable reply: %v", err)
			}
		}
	})
}

func nonEmpty(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

type countReader struct {
	r io.Reader
	n *int
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	*c.n += n
	return n, err
}
