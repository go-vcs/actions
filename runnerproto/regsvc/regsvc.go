// Package regsvc serves Register and Declare of runner.v1.RunnerService, the
// two calls a gitea-runner makes before it fetches work (gitea.com/gitea/runner
// v6.0.1: Register at internal/app/cmd/register.go:379, Declare at
// internal/app/run/runner.go:891). FetchTask, UpdateTask and UpdateLog are not
// served here: the gate in front refuses their paths.
//
// Register is the one call that takes no runner credentials (its authority is
// the registration token in the body), so it is bounded and rate-limited; Declare
// names the runner by the x-runner-uuid and x-runner-token headers
// (actionslib/pkg/protocol/header.go:11,14) and nothing in its body, so a runner
// can only declare for itself. Credentials live in package tokenstore.
package regsvc

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect/v2"

	"github.com/go-vcs/actions/runnerproto/gate"
	runnerv1 "github.com/go-vcs/actions/runnerproto/gen/runner/v1"
	"github.com/go-vcs/actions/runnerproto/gen/runner/v1/runnerv1connect"
	"github.com/go-vcs/actions/runnerproto/tokenstore"
)

// MaxRequestBytes bounds a Register or Declare message. A runner sends a name,
// a few labels and a token: well under a kilobyte; Gitea reads without a limit.
const MaxRequestBytes = 64 << 10

// Header names the runner sends its credentials in.
const (
	UUIDHeader  = "x-runner-uuid"
	TokenHeader = "x-runner-token"
)

// Service implements Register and Declare over a token store.
type Service struct {
	runnerv1connect.UnimplementedRunnerServiceHandler
	store *tokenstore.Store
}

// New returns the service over store.
func New(store *tokenstore.Store) *Service { return &Service{store: store} }

var _ runnerv1connect.RunnerServiceHandler = (*Service)(nil)

// fail maps a store error to a Connect error with fixed text.
func fail(err error) error {
	switch {
	case errors.Is(err, tokenstore.ErrUnauthenticated):
		return connect.NewError(connect.CodeUnauthenticated, "invalid credentials")
	case errors.Is(err, tokenstore.ErrNameInUse):
		return connect.NewError(connect.CodeAlreadyExists, "runner name already in use")
	case errors.Is(err, tokenstore.ErrLimit):
		return connect.NewError(connect.CodeResourceExhausted, "limit reached")
	case errors.Is(err, tokenstore.ErrRate):
		return connect.NewError(connect.CodeResourceExhausted, "too many registrations")
	case errors.Is(err, tokenstore.ErrInvalid):
		return connect.NewError(connect.CodeInvalidArgument, "invalid request")
	}
	return connect.NewError(connect.CodeInternal, "internal error") // never the cause: it may name a path
}

func toProto(r tokenstore.Runner, token string) *runnerv1.Runner {
	return &runnerv1.Runner{
		Id:        r.ID,
		Uuid:      r.UUID,
		Token:     token,
		Name:      r.Name,
		Status:    runnerv1.RunnerStatus_RUNNER_STATUS_IDLE,
		Version:   r.Version,
		Labels:    r.Labels,
		Ephemeral: r.Ephemeral,
	}
}

// Register implements runnerv1connect.RunnerServiceHandler.
func (s *Service) Register(_ context.Context, req *runnerv1.RegisterRequest) (*runnerv1.RegisterResponse, error) {
	r, tok, err := s.store.Register(tokenstore.RegisterRequest{
		Name: req.GetName(), Token: req.GetToken(), Version: req.GetVersion(),
		Labels: req.GetLabels(), Ephemeral: req.GetEphemeral(), Caps: req.GetCapabilities(),
	})
	if err != nil {
		return nil, fail(err)
	}
	return &runnerv1.RegisterResponse{Runner: toProto(r, tok)}, nil
}

// Declare implements runnerv1connect.RunnerServiceHandler. The runner is the
// one the headers authenticate; the token is not echoed.
func (s *Service) Declare(ctx context.Context, req *runnerv1.DeclareRequest) (*runnerv1.DeclareResponse, error) {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return nil, fail(tokenstore.ErrUnauthenticated)
	}
	h := info.RequestHeader()
	r, err := s.store.Declare(h.Get(UUIDHeader), h.Get(TokenHeader), req.GetVersion(), req.GetLabels(), req.GetCapabilities())
	if err != nil {
		return nil, fail(err)
	}
	return &runnerv1.DeclareResponse{Runner: toProto(r, "")}, nil
}

var spec = gate.Spec{
	Procedures: []string{
		runnerv1connect.RunnerServiceRegisterProcedure,
		runnerv1connect.RunnerServiceDeclareProcedure,
	},
	MaxRequestBytes: MaxRequestBytes,
}

// NewHandler returns the gated handler for Register and Declare; mount it with
// http.StripPrefix at "/api/actions".
func NewHandler(store *tokenstore.Store) http.Handler {
	svc := New(store)
	return gate.New(spec, func(s *connect.Server) { runnerv1connect.RegisterRunnerServiceHandler(s, svc) })
}
