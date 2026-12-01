package regsvc

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	runnerv1 "github.com/go-vcs/actions/runnerproto/gen/runner/v1"
	"github.com/go-vcs/actions/runnerproto/tokenstore"
)

// FuzzRegsvc sends arbitrary body bytes, with arbitrary runner headers, to
// Register and Declare with the headers the real runner sends. Properties: no
// panic; never a 5xx (a bad input is the caller's fault, whatever it is); a
// Declare with credentials that were never issued is never a 200; a reply
// never echoes the identity headers; no reply exceeds what two bounded fields
// can make (the request bound plus a fixed envelope).
func FuzzRegsvc(f *testing.F) {
	reg, _ := proto.Marshal(&runnerv1.RegisterRequest{Name: "n", Token: strings.Repeat("0", 64), Labels: []string{"ubuntu-latest:host"}})
	dec, _ := proto.Marshal(&runnerv1.DeclareRequest{Version: "v", Labels: []string{"l"}})
	f.Add(uint8(0), reg, "", "")
	f.Add(uint8(1), dec, "", "")
	f.Add(uint8(1), dec, "00000000-0000-4000-8000-000000000000", strings.Repeat("0", 64))
	f.Add(uint8(0), []byte{}, "", "")
	f.Add(uint8(0), []byte{0x0a, 0xff, 0xff, 0xff, 0xff, 0x0f}, "", "")
	f.Add(uint8(1), bytes.Repeat([]byte{0x32, 0x00}, 5000), "x", "y")
	h := NewHandler(tokenstore.New(tokenstore.Config{RegisterBurst: 1 << 30, RegisterPerSec: 1 << 30}))
	f.Fuzz(func(t *testing.T, which uint8, body []byte, uuid, token string) {
		path := []string{"/runner.v1.RunnerService/Register", "/runner.v1.RunnerService/Declare"}[which%2]
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/proto")
		req.Header.Set("Connect-Protocol-Version", "1")
		if uuid != "" {
			req.Header.Set(UUIDHeader, uuid)
		}
		if token != "" {
			req.Header.Set(TokenHeader, token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		res := rec.Result()
		out, _ := io.ReadAll(res.Body)
		if res.StatusCode >= 500 {
			t.Fatalf("status %d: %s", res.StatusCode, out)
		}
		if which%2 == 1 && res.StatusCode == http.StatusOK {
			t.Fatalf("Declare answered 200 for credentials nobody was issued: %q %q", uuid, token)
		}
		if len(out) > 2*MaxRequestBytes {
			t.Fatalf("reply of %d bytes", len(out))
		}
		for _, secret := range []string{uuid, token} {
			if len(secret) > 3 && bytes.Contains(out, []byte(secret)) {
				t.Fatalf("reply echoes a header value: %s", out)
			}
		}
	})
}
