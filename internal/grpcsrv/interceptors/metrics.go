package interceptors

import (
	"context"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/authorizerdev/authorizer/internal/grpcsrv/transport"
	"github.com/authorizerdev/authorizer/internal/metrics"
)

// Metrics returns a unary interceptor that records
// authorizer_api_operations_total for every RPC, labeled by transport protocol,
// the short method name, and ok|error status. REST calls arrive through the
// grpc-gateway's in-process connection, which transport.Protocol recognises
// from the connection itself (never from client metadata); everything else
// came over pure gRPC. This single interceptor therefore covers both the gRPC
// and REST surfaces.
func Metrics() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		resp, err := handler(ctx, req)

		st := metrics.OperationStatusOK
		if status.Code(err) != codes.OK {
			st = metrics.OperationStatusError
		}
		metrics.RecordAPIOperation(transport.Protocol(ctx), shortMethod(info.FullMethod), st)
		return resp, err
	}
}

// shortMethod extracts the trailing method name from a gRPC FullMethod, e.g.
// "/authorizer.v1.AuthorizerAdminService/AdminMeta" -> "AdminMeta".
func shortMethod(fullMethod string) string {
	if i := strings.LastIndex(fullMethod, "/"); i >= 0 {
		return fullMethod[i+1:]
	}
	return fullMethod
}
