package interceptors

import (
	"context"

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

// RateLimit returns a unary interceptor that applies the HTTP surface's per-IP
// limit (--rate-limit-rps / --rate-limit-burst / --rate-limit-fail-closed) to
// the gRPC methods that need no credential, sharing the HTTP middleware's
// provider so one client has one budget for those methods across both surfaces.
//
// Scope: only methods Auth lets through unauthenticated (isNoCredentialRPC, the
// same proto `public` annotation Auth honours). That is where abuse needs no
// account: signup spam, password spraying, reset-email and OTP bombing.
// Authenticated methods are not limited here, so high-volume server-to-server
// callers presenting a token or the admin secret are unaffected. Health checks,
// reflection and unknown methods are not public Authorizer RPCs and pass too.
//
// Behaviour otherwise mirrors the HTTP RateLimitMiddleware: disabled when
// rps <= 0 or no provider is wired; a backend error rejects (Unavailable) only
// when fail-closed is set and otherwise allows; an exhausted budget returns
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
func RateLimit(provider rate_limit.Provider, cfg *config.Config, log *zerolog.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if provider == nil || cfg == nil || cfg.RateLimitRPS <= 0 ||
			!isNoCredentialRPC(info.FullMethod) || inprocess.IsInProcess(ctx) {
			return handler(ctx, req)
		}
		allowed, err := provider.Allow(ctx, transport.ClientIP(ctx))
		if err != nil {
			l := log.With().Str("func", "grpc.RateLimit").Logger()
			l.Error().Err(err).Msg("rate limit check failed")
			if cfg.RateLimitFailClosed {
				return nil, status.Error(codes.Unavailable, "rate limiting is temporarily unavailable, please try again later")
			}
			l.Warn().Msg("rate limit fail-open: allowing request after backend error")
			return handler(ctx, req)
		}
		if !allowed {
			_ = grpc.SetHeader(ctx, metadata.Pairs("retry-after", "1"))
			return nil, status.Error(codes.ResourceExhausted, "too many requests, please try again later")
		}
		return handler(ctx, req)
	}
}
