package pingsvc

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	pingv1 "github.com/go-vcs/actions/runnerproto/gen/ping/v1"
)

// The largest reply to a request that is served: the echo of a message of
// exactly MaxRequestBytes. Its body is the greeting and a three-byte frame
// longer than the request, and the whole reply (headers included) is within the
// bound the fuzz test asserts: MaxRequestBytes is not that bound.
func TestLargestEchoIsWithinTheReplyBound(t *testing.T) {
	msg, err := proto.Marshal(&pingv1.PingRequest{Data: strings.Repeat("a", MaxRequestBytes-3)})
	if err != nil || len(msg) != MaxRequestBytes {
		t.Fatalf("the request is %d bytes (%v), want %d", len(msg), err, MaxRequestBytes)
	}
	r, calls := send(t, "POST", refPath, runnerHdr(), bytes.NewReader(msg), int64(len(msg)))
	if r.status != http.StatusOK || calls != 1 {
		t.Fatalf("status %d, calls %d", r.status, calls)
	}
	if want := MaxRequestBytes + greetingBytes; len(r.body) != want { // both frames are 3 bytes at this size
		t.Errorf("reply body is %d bytes, want %d", len(r.body), want)
	}
	if r.size() <= MaxRequestBytes {
		t.Errorf("reply of %d bytes does not exceed MaxRequestBytes: the old bound would have held", r.size())
	}
	if r.size() > replyBound {
		t.Errorf("reply of %d bytes, bound %d", r.size(), replyBound)
	}
}

// The gate, not connect, refuses a Content-Encoding other than one "identity":
// its fixed text is the observable (connect's own refusal says something else).
func TestContentEncodingGateText(t *testing.T) {
	const text = "compressed requests are not served"
	for _, tc := range []struct {
		name   string
		values []string
		served bool
	}{
		{"none", nil, true},
		{"identity", []string{"identity"}, true},
		{"gzip", []string{"gzip"}, false},
		{"br", []string{"br"}, false},
		{"Identity", []string{"Identity"}, false},
		{"empty", []string{""}, false},
		{"identity twice", []string{"identity", "identity"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := runnerHdr()
			if tc.values != nil {
				h["Content-Encoding"] = tc.values
			}
			r, calls := send(t, "POST", refPath, h, bytes.NewReader(rawBody), int64(len(rawBody)))
			if tc.served {
				if r.status != http.StatusOK || calls != 1 {
					t.Errorf("status %d, calls %d, want served", r.status, calls)
				}
				return
			}
			if r.status != http.StatusUnsupportedMediaType || !strings.Contains(string(r.body), text) || calls != 0 {
				t.Errorf("status %d, calls %d, body %q: want the gate's %q", r.status, calls, r.body, text)
			}
		})
	}
}
