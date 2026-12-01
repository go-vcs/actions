// Package gate is the request filter shared by the runner-protocol services
// (ping.v1, runner.v1): everything but the one request gitea-runner v6.0.1
// sends is refused with fixed text before connect reads a byte of the body.
//
// The runner's request is a Connect-protocol unary POST, binary protobuf,
// uncompressed, with Connect-Protocol-Version: 1 (client built at
// internal/pkg/client/http.go:61-89 with no codec, compression or protocol
// option). gRPC, gRPC-Web, JSON, streaming, GET, compressed requests, unclean
// paths and oversize headers never reach the service, and the body read is
// capped whatever the protocol (http.MaxBytesHandler).
//
// No reply carries a client-chosen byte: a refusal is at most a fixed text.
package gate

import (
	"net/http"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectproto"
)

// MaxHeaderBytes bounds the request headers this handler accepts (names,
// values and the Host), so no header value can be reflected into a long reply.
const MaxHeaderBytes = 8 << 10

// BodyMargin is what the request body may exceed Spec.MaxRequestBytes by before
// the connection stops being read: enough for connect to see that the message
// is too large and answer resource_exhausted.
const BodyMargin = 16

// ContentType is the only one the runner sends.
const ContentType = "application/proto"

// Spec is what one service lets through.
type Spec struct {
	// Procedures are the exact paths served, e.g. "/runner.v1.RunnerService/Register".
	Procedures []string
	// MaxRequestBytes bounds one request message, after any decompression.
	MaxRequestBytes int
}

// New returns the gate in front of a connect handler made by register.
func New(spec Spec, register func(*connect.Server)) http.Handler {
	return Gate(spec, Bounded(spec, register))
}

// Bounded is the connect handler with its own limits and the byte bound, with
// no gate in front. It is separate so a test can send gRPC-Web at it directly
// and prove the bound holds even if the gate were bypassed.
func Bounded(spec Spec, register func(*connect.Server)) http.Handler {
	server := connect.NewServer()
	register(server)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, server,
		connecthttp.WithReadMaxBytes(spec.MaxRequestBytes),
		connecthttp.WithCodecs(connectproto.NewBinaryCodec()),
		connecthttp.WithCompressors(),
		connecthttp.WithRequireConnectProtocolHeader(),
	)
	return http.MaxBytesHandler(mux, int64(spec.MaxRequestBytes+BodyMargin))
}

// Gate refuses everything but the runner's request, with fixed text, before
// ServeMux (which would redirect an unclean path with a Location echoing it)
// or connect (which echoes bad header values in its errors) sees it.
//
// The 431 bounds what is reflected, not memory: net/http has parsed the
// headers (up to the server's MaxHeaderBytes, 1 MiB by default) before any
// handler runs. A server that mounts this handler must set MaxHeaderBytes.
func Gate(spec Spec, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method != http.MethodPost:
			w.Header().Set("Allow", http.MethodPost)
			Refuse(w, http.StatusMethodNotAllowed, "unimplemented", "only POST is served")
		case headerBytes(r) > MaxHeaderBytes:
			Refuse(w, http.StatusRequestHeaderFieldsTooLarge, "resource_exhausted", "request headers too large")
		case !slices.Contains(spec.Procedures, r.URL.Path) || r.URL.RawPath != "" ||
			r.URL.RawQuery != "" || r.URL.ForceQuery || strings.Contains(r.RequestURI, "?"):
			Refuse(w, http.StatusNotFound, "not_found", "no such procedure")
		case !single(r, "Content-Type", ContentType):
			Refuse(w, http.StatusUnsupportedMediaType, "unknown", "only application/proto is served")
		case len(r.Header.Values("Content-Encoding")) > 1 ||
			(len(r.Header.Values("Content-Encoding")) == 1 && r.Header.Get("Content-Encoding") != "identity"):
			Refuse(w, http.StatusUnsupportedMediaType, "unimplemented", "compressed requests are not served")
		case !single(r, "Connect-Protocol-Version", "1"):
			Refuse(w, http.StatusBadRequest, "invalid_argument", "Connect-Protocol-Version must be 1")
		case !ValidTimeout(r.Header.Values("Connect-Timeout-Ms")):
			Refuse(w, http.StatusBadRequest, "invalid_argument", "invalid Connect-Timeout-Ms")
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

// ValidTimeout accepts no Connect-Timeout-Ms, or one of at most ten ASCII
// digits (the Connect protocol's own limit).
func ValidTimeout(vs []string) bool {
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

// Refuse writes a Connect error with a fixed message: nothing the client sent
// is echoed back. code is a fixed Connect code name and msg a fixed text.
func Refuse(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"code":"` + code + `","message":"` + msg + `"}`))
}
