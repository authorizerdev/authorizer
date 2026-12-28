package interceptors

import (
	"context"
	"time"

	"github.com/rs/zerolog"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/authorizerdev/authorizer/internal/authctx"
	"github.com/authorizerdev/authorizer/internal/utils"
)

// Logging returns a unary interceptor that emits one structured log line per
// RPC at info level (or error/warn when the status code reflects failure).
// Method name, duration, request ID and gRPC code are always present; the caller
// is named once authenticated.
func Logging(log *zerolog.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		start := time.Now()
		var incoming string
		if ids := metadata.ValueFromIncomingContext(ctx, utils.RequestIDHeader); len(ids) > 0 {
			incoming = ids[0]
		}
		ctx, caller := authctx.WithCallerCapture(ctx)
		resp, err := handler(ctx, req)
		dur := time.Since(start)

		code := status.Code(err)
		evt := log.Info()
		switch code {
		case codes.OK:
			// stays info
		case codes.Internal, codes.Unknown, codes.DataLoss:
			evt = log.Error()
		default:
			evt = log.Warn()
		}
		if p := caller.Principal; p != nil {
			if p.IsSuperAdmin {
				evt = evt.Bool("super_admin", true)
			}
			if p.UserID != "" {
				evt = evt.Str("user_id", p.UserID)
			}
			if p.ActorID != "" {
				evt = evt.Str("agent_id", p.ActorID)
			}
		}
		evt.
			Str("request_id", utils.RequestID(incoming)).
			Str("method", info.FullMethod).
			Str("code", code.String()).
			Dur("duration", dur).
			Err(err).
			Msg("grpc")
		return resp, err
	}
}
