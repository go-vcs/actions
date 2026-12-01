package pingsvc

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"google.golang.org/protobuf/proto"

	pingv1 "github.com/go-vcs/actions/runnerproto/gen/ping/v1"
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

// FuzzPing drives the whole handler with a content type, a content encoding
// and arbitrary body bytes. Properties: no panic; the reply is never larger
// than a bounded multiple of the request limit; the handler never reads more
// than the body bound; a 200 comes only from the runner's own request shape
// and carries a well-formed response.
func FuzzPing(f *testing.F) {
	ok, _ := proto.Marshal(&pingv1.PingRequest{Data: "runner-1"})
	f.Add(uint8(0), uint8(0), ok)
	f.Add(uint8(0), uint8(2), ok)
	f.Add(uint8(0), uint8(0), rawBody)
	f.Add(uint8(0), uint8(0), garbage(64))
	f.Add(uint8(0), uint8(1), ok)
	f.Add(uint8(1), uint8(0), []byte(`{"data":"runner-1"}`))
	f.Add(uint8(2), uint8(0), append([]byte{0, 0, 0, 0, byte(len(ok))}, ok...))
	f.Add(uint8(3), uint8(0), append([]byte{0, 0, 0, 0, byte(len(ok))}, ok...))
	f.Add(uint8(4), uint8(0), []byte{0, 0xff, 0xff, 0xff, 0xff})
	f.Add(uint8(0), uint8(0), []byte{})
	h := NewHandler()
	f.Fuzz(func(t *testing.T, ct, enc uint8, body []byte) {
		contentType := fuzzContentTypes[int(ct)%len(fuzzContentTypes)]
		encoding := fuzzEncodings[int(enc)%len(fuzzEncodings)]
		var read int
		req := httptest.NewRequest(http.MethodPost, "/ping.v1.PingService/Ping", io.NopCloser(&countReader{r: bytes.NewReader(body), n: &read}))
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Connect-Protocol-Version", "1")
		if encoding != "" {
			req.Header.Set("Content-Encoding", encoding)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		res := rec.Result()
		out, _ := io.ReadAll(res.Body)
		if len(out) > 4*MaxRequestBytes {
			t.Fatalf("reply of %d bytes to a %d byte request", len(out), len(body))
		}
		if read > MaxRequestBytes+bodyMargin+1<<12 {
			t.Fatalf("read %d body bytes", read)
		}
		if res.StatusCode == http.StatusOK {
			if contentType != "application/proto" || encoding == "gzip" || encoding == "br" {
				t.Fatalf("served content-type %q encoding %q", contentType, encoding)
			}
			var r pingv1.PingResponse
			if err := proto.Unmarshal(out, &r); err != nil {
				t.Fatalf("200 with an undecodable reply: %v", err)
			}
		}
	})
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
