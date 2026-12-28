// Package grpcsrv builds and runs the Authorizer gRPC server. It registers
// every public-API service (real or stubbed), enables reflection, exposes
// the standard gRPC health checking protocol, and applies the shared
// interceptor chain.
package grpcsrv

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/rs/zerolog"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthv1 "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"

	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/grpcsrv/handlers"
	"github.com/authorizerdev/authorizer/internal/grpcsrv/inprocess"
	"github.com/authorizerdev/authorizer/internal/grpcsrv/interceptors"
	"github.com/authorizerdev/authorizer/internal/rate_limit"
	"github.com/authorizerdev/authorizer/internal/service"
	"github.com/authorizerdev/authorizer/internal/token"

	authorizerv1 "github.com/authorizerdev/authorizer/gen/go/authorizer/v1"
)

// Dependencies is the minimum set the gRPC server needs.
type Dependencies struct {
	Log             *zerolog.Logger
	Config          *config.Config
	ServiceProvider service.Provider
	TokenProvider   token.Provider
	// AuditProvider records calls made with delegated tokens. nil writes no
	// audit rows for them.
	AuditProvider audit.Provider
	// TokenResolver overrides how the auth interceptor turns a request into
	// the caller's identity. nil means the default: a browser session cookie or
	// a first-party bearer token.
	//
	// Set only by the MCP transport, which serves over an in-process bufconn and
	// accepts exactly the resource-bound audience the default rejects. Because
	// the rule lives on the server rather than the request, a token minted for
	// /mcp cannot authenticate the TCP-listening server and vice versa.
	//
	// A non-nil value also disables the interceptor's cookie and admin-secret
	// paths, so the resolver is the only way into that server. See
	// interceptors.Auth and interceptors.MCPTokenResolver.
	TokenResolver interceptors.TokenResolver
	// RateLimitProvider applies the HTTP surface's per-IP limit
	// (--rate-limit-rps/--rate-limit-burst/--rate-limit-fail-closed) to network
	// gRPC callers of the methods that need no credential (proto `public`).
	// Authenticated methods are not limited. Pass the same provider the HTTP
	// middleware uses so a client has one budget for those methods across both
	// surfaces. nil disables gRPC rate limiting.
	// In-process calls (REST gateway, MCP bridge) are never charged here: the
	// HTTP middleware already charged them. See interceptors.RateLimit.
	RateLimitProvider rate_limit.Provider
}

// Server wraps a *grpc.Server plus its listener address.
type Server struct {
	deps   *Dependencies
	addr   string
	srv    *grpc.Server
	health *health.Server
	// tls is true when the network listener requires TLS.
	tls bool
}

// New constructs a configured gRPC server. The server is not yet listening;
// call Run to start serving.
func New(addr string, deps *Dependencies) (*Server, error) {
	validate, err := interceptors.Validate()
	if err != nil {
		return nil, err
	}

	tlsCreds, err := serverTLS(deps.Config)
	if err != nil {
		return nil, err
	}
	var opts []grpc.ServerOption
	if tlsCreds != nil {
		// Network connections must complete a TLS handshake; the in-process
		// REST gateway and MCP bridge (bufconn) skip it, since their bytes
		// never leave the process. See inprocess.ServerCredentials.
		opts = append(opts, grpc.Creds(inprocess.ServerCredentials(tlsCreds)))
	}

	agentRecorder := interceptors.AgentRecorder{Audit: deps.AuditProvider, Log: deps.Log}
	if deps.Config != nil {
		agentRecorder.AuditReads = deps.Config.AuditAgentReads
	}
	srv := grpc.NewServer(append(opts,
		grpc.ChainUnaryInterceptor(
			interceptors.Recovery(deps.Log),
			interceptors.Logging(deps.Log),
			// Records authorizer_api_operations_total{protocol,operation,status}
			// for every RPC (covers both gRPC and REST-via-gateway).
			interceptors.Metrics(),
			// Per-IP limit on unauthenticated (`public`) RPCs, after
			// logging/metrics (rejections are still observed, as on HTTP) and
			// before any auth or handler work.
			interceptors.RateLimit(deps.RateLimitProvider, deps.Config, deps.Log),
			interceptors.Auth(deps.TokenProvider, deps.Log, deps.TokenResolver, agentRecorder),
			validate,
			// Innermost: wraps the handler directly so it can translate typed
			// service.Error values into proper gRPC status codes. Must stay
			// last — see interceptors.ErrorMap docs.
			interceptors.ErrorMap(deps.Log),
		),
	)...)

	// Register the single AuthorizerService. AuthorizerHandler embeds
	// UnimplementedAuthorizerServiceServer, so any RPC whose method has
	// not yet been migrated returns codes.Unimplemented. Migrated methods
	// (today: Meta) override the unimplemented stubs.
	authorizerv1.RegisterAuthorizerServiceServer(srv, &handlers.AuthorizerHandler{Service: deps.ServiceProvider})

	// Register the AuthorizerAdminService on the SAME server (one gRPC port
	// serves the public + admin surfaces). AdminHandler embeds
	// UnimplementedAuthorizerAdminServiceServer, so any not-yet-migrated RPC
	// returns codes.Unimplemented. The concrete service.Provider value also
	// implements service.AdminProvider; the assertion is non-nil once every
	// admin domain group has been migrated.
	adminSvc, _ := deps.ServiceProvider.(service.AdminProvider)
	authorizerv1.RegisterAuthorizerAdminServiceServer(srv, &handlers.AdminHandler{Service: adminSvc})

	// gRPC health checking protocol (used by k8s grpc-probe and similar).
	hs := health.NewServer()
	hs.SetServingStatus("", healthv1.HealthCheckResponse_SERVING)
	healthv1.RegisterHealthServer(srv, hs)

	// Reflection is gated on a config flag so prod deployments can lock it
	// off, but defaults on for dev/test parity with the playground.
	if deps.Config.EnableGRPCReflection {
		reflection.Register(srv)
	}

	return &Server{
		deps:   deps,
		addr:   addr,
		srv:    srv,
		health: hs,
		tls:    tlsCreds != nil,
	}, nil
}

// ValidateTLSConfig reports a --grpc-tls-cert / --grpc-tls-key configuration
// that New would refuse (one flag without the other, or files that cannot be
// loaded). Start-up calls it before opening storage, so a bad TLS config fails
// fast instead of exiting after storage migrations have already run.
func ValidateTLSConfig(cfg *config.Config) error {
	_, err := serverTLS(cfg)
	return err
}

// serverTLS loads the gRPC listener's TLS credentials from --grpc-tls-cert and
// --grpc-tls-key. It returns nil credentials when neither is set (cleartext;
// Run warns unless --grpc-insecure), and an error when only one is set or the
// files cannot be loaded, so a TLS configuration mistake stops startup instead
// of silently serving cleartext.
func serverTLS(cfg *config.Config) (credentials.TransportCredentials, error) {
	cert, key := strings.TrimSpace(cfg.GRPCTLSCert), strings.TrimSpace(cfg.GRPCTLSKey)
	switch {
	case cert == "" && key == "":
		return nil, nil
	case cert == "" || key == "":
		return nil, errors.New("--grpc-tls-cert and --grpc-tls-key must be set together")
	}
	creds, err := credentials.NewServerTLSFromFile(cert, key)
	if err != nil {
		return nil, fmt.Errorf("load gRPC TLS certificate/key: %w", err)
	}
	return creds, nil
}

// GRPCServer exposes the underlying *grpc.Server. Used by the in-process
// REST gateway mount to dial via bufconn during tests.
func (s *Server) GRPCServer() *grpc.Server { return s.srv }

// Run starts the listener and blocks until ctx is cancelled or Serve errors.
// On context cancellation, the server is gracefully stopped (existing RPCs
// finish, no new ones accepted).
func (s *Server) Run(ctx context.Context) error {
	lis, err := net.Listen("tcp", s.addr)
	if err != nil {
		return err
	}
	switch {
	case s.tls:
		s.deps.Log.Info().Str("addr", s.addr).Bool("tls", true).Msg("Starting gRPC server")
	case s.deps.Config.GRPCInsecure:
		s.deps.Log.Info().Str("addr", s.addr).Bool("tls", false).Msg("Starting gRPC server (cleartext, --grpc-insecure)")
	default:
		s.deps.Log.Info().Str("addr", s.addr).Bool("tls", false).Msg("Starting gRPC server")
		s.deps.Log.Warn().Str("addr", s.addr).Msg("gRPC listener is serving CLEARTEXT: credentials, tokens and the admin secret sent to it are readable on the network. Set --grpc-tls-cert and --grpc-tls-key to serve TLS, or --grpc-insecure to acknowledge cleartext (local dev, or TLS terminated in front of this port)")
	}

	errCh := make(chan error, 1)
	go func() { errCh <- s.srv.Serve(lis) }()

	select {
	case <-ctx.Done():
		s.deps.Log.Info().Msg("gRPC shutdown signal received, draining")
		s.health.Shutdown()
		s.srv.GracefulStop()
		return nil
	case err := <-errCh:
		return err
	}
}
