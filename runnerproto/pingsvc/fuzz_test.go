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
	"application/proto",
	"application/json",
	"application/connect+proto",
	"application/grpc",
	"application/grpc-web",
	"text/plain",
	"",
}

// FuzzPing drives the whole decode path (content negotiation, envelope and
// body framing, decompression, protobuf and JSON decoding) with arbitrary
// bytes. Properties: no panic; the reply is never larger than a bounded
// multiple of the request limit; a 200 carries a well-formed response.
func FuzzPing(f *testing.F) {
	ok, _ := proto.Marshal(&pingv1.PingRequest{Data: "runner-1"})
	f.Add(uint8(0), ok)
	f.Add(uint8(0), rawBody)
	f.Add(uint8(0), garbage(64))
	f.Add(uint8(1), []byte(`{"data":"runner-1"}`))
	f.Add(uint8(1), []byte(`{"data":`))
	f.Add(uint8(2), append([]byte{0, 0, 0, 0, byte(len(ok))}, ok...))
	f.Add(uint8(2), []byte{0, 0xff, 0xff, 0xff, 0xff})
	f.Add(uint8(3), append([]byte{0, 0, 0, 0, byte(len(ok))}, ok...))
	f.Add(uint8(0), []byte{})
	h := NewHandler()
	f.Fuzz(func(t *testing.T, ct uint8, body []byte) {
		req := httptest.NewRequest(http.MethodPost, "/ping.v1.PingService/Ping", bytes.NewReader(body))
		req.Header.Set("Content-Type", fuzzContentTypes[int(ct)%len(fuzzContentTypes)])
		req.Header.Set("Connect-Protocol-Version", "1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		res := rec.Result()
		out, _ := io.ReadAll(res.Body)
		if len(out) > 4*MaxRequestBytes {
			t.Fatalf("reply of %d bytes to a %d byte request", len(out), len(body))
		}
		if res.StatusCode == http.StatusOK && res.Header.Get("Content-Type") == "application/proto" {
			var r pingv1.PingResponse
			if err := proto.Unmarshal(out, &r); err != nil {
				t.Fatalf("200 with an undecodable reply: %v", err)
			}
		}
	})
}
