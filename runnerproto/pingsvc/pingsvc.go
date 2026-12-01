// Package pingsvc implements ping.v1.PingService, the first call a
// gitea-runner makes when it registers (gitea.com/gitea/runner v6.0.1,
// internal/app/cmd/register.go:355).
//
// The service needs no credentials, so it is the one an unauthenticated peer
// can reach. It is therefore stricter than Gitea's: the request is bounded
// before it is decoded (MaxRequestBytes), and the reply never exceeds
// MaxRequestBytes plus a short fixed greeting.
//
// It serves only what gitea-runner v6.0.1 sends: a Connect-protocol unary
// POST, Content-Type application/proto, no compression, with
// Connect-Protocol-Version. gRPC, gRPC-Web, JSON, streaming, GET, compressed
// requests and oversize headers are refused before the body is read, and the
// body read is capped whatever the protocol.
package pingsvc

import (
	"context"
	"net/http"
	"strings"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectproto"

	pingv1 "github.com/go-vcs/actions/runnerproto/gen/ping/v1"
	"github.com/go-vcs/actions/runnerproto/gen/ping/v1/pingv1connect"
)

// MaxRequestBytes bounds one Ping request message, after any decompression.
// Ping is unary, so that is the whole request. A runner sends its own name,
// a few dozen bytes; Gitea reads without any limit.
const MaxRequestBytes = 4 << 10

// Service answers Ping by echoing the caller's data in the greeting Gitea
// sends: "Hello, <data>!".
type Service struct{}

// New returns the Ping service.
func New() *Service { return &Service{} }

var _ pingv1connect.PingServiceHandler = (*Service)(nil)

// Ping implements pingv1connect.PingServiceHandler.
func (*Service) Ping(_ context.Context, req *pingv1.PingRequest) (*pingv1.PingResponse, error) {
	return &pingv1.PingResponse{Data: "Hello, " + req.GetData() + "!"}, nil
}

// NewHandler returns an http.Handler that serves PingProcedure under its
// own path ("/ping.v1.PingService/Ping"); mount it with http.StripPrefix at
// "/api/actions" the way the runner addresses it. Requests larger than
// MaxRequestBytes are refused with CodeResourceExhausted before their
// payload is decoded.
func NewHandler() http.Handler { return newHandler(New()) }

// MaxHeaderBytes bounds the request headers this handler accepts (names,
// values and the Host), so no header value can be reflected into a long reply.
const MaxHeaderBytes = 8 << 10

// bodyMargin is what the request body may exceed MaxRequestBytes by before the
// connection stops being read: enough for connect to see that the message is
// too large and answer resource_exhausted.
const bodyMargin = 16

// The only request gitea-runner v6.0.1 sends is a Connect-protocol unary POST,
// binary protobuf, uncompressed, with Connect-Protocol-Version: 1 (client built
// at internal/pkg/client/http.go:61-89 with no codec, compression or protocol
// option; defaults in connecthttp/option.go). Everything else is refused
// before connect reads the body.
const wantContentType = "application/proto"

func newHandler(svc pingv1connect.PingServiceHandler) http.Handler {
	return gate(boundedConnect(svc))
}

// boundedConnect is the connect handler with its own limits and the byte
// bound, behind the gate. It is separate so a test can send gRPC-Web at it
// directly and prove the bound holds even if the gate were bypassed.
func boundedConnect(svc pingv1connect.PingServiceHandler) http.Handler {
	server := connect.NewServer()
	pingv1connect.RegisterPingServiceHandler(server, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, server,
		connecthttp.WithReadMaxBytes(MaxRequestBytes),
		connecthttp.WithCodecs(connectproto.NewBinaryCodec()),
		connecthttp.WithCompressors(),
		connecthttp.WithRequireConnectProtocolHeader(),
	)
	// MaxBytesHandler bounds what is read whatever the protocol; the gate in
	// front refuses gRPC, gRPC-Web, JSON, compression and oversize headers
	// without touching the body.
	return http.MaxBytesHandler(mux, MaxRequestBytes+bodyMargin)
}

// gate refuses everything but the runner's request, with fixed text, before
// ServeMux (which would redirect an unclean path with a Location echoing it)
// or connect (which echoes bad header values in its errors) sees it. With it,
// no reply carries a client-chosen byte: the reply is at most a fixed text.
//
// The 431 bounds what is reflected, not memory: net/http has parsed the
// headers (up to the server's MaxHeaderBytes, 1 MiB by default) before any
// handler runs. A server that mounts this handler must set MaxHeaderBytes.
func gate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method != http.MethodPost:
			w.Header().Set("Allow", http.MethodPost)
			refuse(w, http.StatusMethodNotAllowed, "unimplemented", "only POST is served")
		case headerBytes(r) > MaxHeaderBytes:
			refuse(w, http.StatusRequestHeaderFieldsTooLarge, "resource_exhausted", "request headers too large")
		case r.URL.Path != pingv1connect.PingServicePingProcedure || r.URL.RawPath != "" ||
			r.URL.RawQuery != "" || r.URL.ForceQuery || strings.Contains(r.RequestURI, "?"):
			refuse(w, http.StatusNotFound, "not_found", "no such procedure")
		case !single(r, "Content-Type", wantContentType):
			refuse(w, http.StatusUnsupportedMediaType, "unknown", "only application/proto is served")
		case len(r.Header.Values("Content-Encoding")) > 1 ||
			(len(r.Header.Values("Content-Encoding")) == 1 && r.Header.Get("Content-Encoding") != "identity"):
			refuse(w, http.StatusUnsupportedMediaType, "unimplemented", "compressed requests are not served")
		case !single(r, "Connect-Protocol-Version", "1"):
			refuse(w, http.StatusBadRequest, "invalid_argument", "Connect-Protocol-Version must be 1")
		case !validTimeout(r.Header.Values("Connect-Timeout-Ms")):
			refuse(w, http.StatusBadRequest, "invalid_argument", "invalid Connect-Timeout-Ms")
		default:
			next.ServeHTTP(w, r)
		}
	})
}

// single reports whether the request carries the header exactly once, with
// exactly that value.
func single(r *http.Request, name, want string) bool {
	vs := r.Header.Values(name)
	return len(vs) == 1 && vs[0] == want
}

// validTimeout accepts no Connect-Timeout-Ms, or one of at most ten ASCII
// digits (the Connect protocol's own limit).
func validTimeout(vs []string) bool {
	switch len(vs) {
	case 0:
		return true
	case 1:
		v := vs[0]
		if len(v) == 0 || len(v) > 10 {
			return false
		}
		for i := 0; i < len(v); i++ {
			if v[i] < '0' || v[i] > '9' {
				return false
			}
		}
		return true
	}
	return false
}

func headerBytes(r *http.Request) int {
	n := len(r.Host)
	for k, vs := range r.Header {
		for _, v := range vs {
			n += len(k) + len(v)
		}
	}
	return n
}

// refuse writes a Connect error with a fixed message: nothing the client sent
// is echoed back.
func refuse(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"code":"` + code + `","message":"` + msg + `"}`))
}
