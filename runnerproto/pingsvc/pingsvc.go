// Package pingsvc implements ping.v1.PingService, the first call a
// gitea-runner makes when it registers (gitea.com/gitea/runner v6.0.1,
// internal/app/cmd/register.go:355).
//
// The service needs no credentials, so it is the one an unauthenticated peer
// can reach. It is therefore stricter than Gitea's: the request is bounded
// before it is decoded (MaxRequestBytes), and the reply never exceeds
// MaxRequestBytes plus a short fixed greeting.
package pingsvc

import (
	"context"
	"net/http"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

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

func newHandler(svc pingv1connect.PingServiceHandler) http.Handler {
	server := connect.NewServer()
	pingv1connect.RegisterPingServiceHandler(server, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, server, connecthttp.WithReadMaxBytes(MaxRequestBytes))
	return mux
}
