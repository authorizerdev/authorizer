package interceptors

import (
	"context"
	"strings"

	"github.com/rs/zerolog"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/grpcsrv/inprocess"
	"github.com/authorizerdev/authorizer/internal/grpcsrv/transport"
	"github.com/authorizerdev/authorizer/internal/rate_limit"
)

// healthServicePrefix is the gRPC health-checking service. Exempt for the same
// reason /health and /healthz are exempt on HTTP: orchestrator probes must not
// be throttled into restarting a healthy server.
const healthServicePrefix = "/grpc.health.v1.Health/"

// RateLimit returns unary and stream interceptors that apply the per-IP limit
// the HTTP surface enforces (--rate-limit-rps / --rate-limit-burst /
// --rate-limit-fail-closed) to the gRPC listener, sharing the same provider so
// one client has one budget across both surfaces.
//
// Behaviour mirrors the HTTP RateLimitMiddleware: disabled when rps <= 0 or no
// provider is wired; a backend error rejects (Unavailable) only when
// fail-closed is set and otherwise allows; an exhausted budget returns
// ResourceExhausted with retry-after: 1.
//
// In-process calls (the REST gateway and the MCP bridge) are exempt. They are
// recognised from the connection, not from metadata, and they only exist
// behind the HTTP router, whose middleware already charged the request; the
// gateway's peer would otherwise be every REST client at once.
//
// The key is transport.ClientIP: the connection's peer address, or a forwarded
// client address only when that peer is a configured trusted proxy, which is
// the HTTP surface's rule too.
func RateLimit(provider rate_limit.Provider, cfg *config.Config, log *zerolog.Logger) (grpc.UnaryServerInterceptor, grpc.StreamServerInterceptor) {
	allow := func(ctx context.Context, fullMethod string) error {
		if provider == nil || cfg == nil || cfg.RateLimitRPS <= 0 {
			return nil
		}
		if strings.HasPrefix(fullMethod, healthServicePrefix) || inprocess.IsInProcess(ctx) {
			return nil
		}
		allowed, err := provider.Allow(ctx, transport.ClientIP(ctx))
		if err != nil {
			l := log.With().Str("func", "grpc.RateLimit").Logger()
			l.Error().Err(err).Msg("rate limit check failed")
			if cfg.RateLimitFailClosed {
				return status.Error(codes.Unavailable, "rate limiting is temporarily unavailable, please try again later")
			}
			l.Warn().Msg("rate limit fail-open: allowing request after backend error")
			return nil
		}
		if !allowed {
			_ = grpc.SetHeader(ctx, metadata.Pairs("retry-after", "1"))
			return status.Error(codes.ResourceExhausted, "too many requests, please try again later")
		}
		return nil
	}

	unary := func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if err := allow(ctx, info.FullMethod); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
	stream := func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if err := allow(ss.Context(), info.FullMethod); err != nil {
			return err
		}
		return handler(srv, ss)
	}
	return unary, stream
}
