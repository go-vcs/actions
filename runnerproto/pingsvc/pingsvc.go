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
// body read is capped whatever the protocol. The filter is package gate, shared
// with the runner service.
package pingsvc

import (
	"context"
	"net/http"

	"connectrpc.com/connect/v2"

	"github.com/go-vcs/actions/runnerproto/gate"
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

// MaxHeaderBytes bounds the request headers this handler accepts.
const MaxHeaderBytes = gate.MaxHeaderBytes

// bodyMargin is what the request body may exceed MaxRequestBytes by.
const bodyMargin = gate.BodyMargin

var spec = gate.Spec{
	Procedures:      []string{pingv1connect.PingServicePingProcedure},
	MaxRequestBytes: MaxRequestBytes,
}

func newHandler(svc pingv1connect.PingServiceHandler) http.Handler {
	return gate.New(spec, func(s *connect.Server) { pingv1connect.RegisterPingServiceHandler(s, svc) })
}

// boundedConnect is the connect handler without the gate, for the test that
// sends gRPC-Web at it directly.
func boundedConnect(svc pingv1connect.PingServiceHandler) http.Handler {
	return gate.Bounded(spec, func(s *connect.Server) { pingv1connect.RegisterPingServiceHandler(s, svc) })
}

func validTimeout(vs []string) bool { return gate.ValidTimeout(vs) }
