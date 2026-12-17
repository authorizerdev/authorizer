package integration_tests

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	authorizerv1 "github.com/authorizerdev/authorizer/gen/go/authorizer/v1"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/gateway"
	"github.com/authorizerdev/authorizer/internal/grpcsrv"
	"github.com/authorizerdev/authorizer/internal/metrics"
)

// The protocol label on authorizer_api_operations_total (and on audit events)
// is decided by the connection: REST only for the in-process gateway, gRPC for
// every network caller whatever metadata it sends.
func TestAPIOperationProtocolComesFromConnection(t *testing.T) {
	cfg := getTestConfig()
	ts := initTestSetup(t, cfg)

	srv, err := grpcsrv.New("127.0.0.1:0", &grpcsrv.Dependencies{
		Log:             ts.Logger,
		Config:          cfg,
		ServiceProvider: ts.ServiceProvider,
		TokenProvider:   ts.TokenProvider,
	})
	require.NoError(t, err)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = srv.GRPCServer().Serve(lis) }()
	t.Cleanup(srv.GRPCServer().Stop)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	gw, cleanup, err := gateway.Handler(ctx, srv.GRPCServer())
	require.NoError(t, err)
	t.Cleanup(cleanup)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Any("/v1/*path", gin.WrapH(gw))

	rest := func() float64 {
		return testutil.ToFloat64(metrics.APIOperationsTotal.WithLabelValues(constants.ProtocolREST, "Meta", metrics.OperationStatusOK))
	}
	grpcOps := func() float64 {
		return testutil.ToFloat64(metrics.APIOperationsTotal.WithLabelValues(constants.ProtocolGRPC, "Meta", metrics.OperationStatusOK))
	}

	t.Run("gateway_call_is_rest", func(t *testing.T) {
		restBefore, grpcBefore := rest(), grpcOps()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/meta", nil))
		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, restBefore+1, rest())
		assert.Equal(t, grpcBefore, grpcOps())
	})

	t.Run("rest_client_header_does_not_matter", func(t *testing.T) {
		restBefore := rest()
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/meta", nil)
		req.Header.Set("Grpc-Metadata-X-Authorizer-Transport", constants.ProtocolGRPC)
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, restBefore+1, rest())
	})

	t.Run("direct_grpc_claiming_rest_is_grpc", func(t *testing.T) {
		conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		restBefore, grpcBefore := rest(), grpcOps()
		mctx := metadata.AppendToOutgoingContext(context.Background(), "x-authorizer-transport", constants.ProtocolREST)
		_, err = authorizerv1.NewAuthorizerServiceClient(conn).Meta(mctx, &authorizerv1.MetaRequest{})
		require.NoError(t, err)
		assert.Equal(t, restBefore, rest())
		assert.Equal(t, grpcBefore+1, grpcOps())
	})
}
