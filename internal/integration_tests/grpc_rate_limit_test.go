package integration_tests

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthv1 "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	authorizerv1 "github.com/authorizerdev/authorizer/gen/go/authorizer/v1"
	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/gateway"
	"github.com/authorizerdev/authorizer/internal/grpcsrv"
	"github.com/authorizerdev/authorizer/internal/rate_limit"
)

// startRateLimitedGRPC builds the gRPC server as cmd/root.go does (with a rate
// limit provider) and serves it on a real TCP socket, so the peer address is a
// genuine 127.0.0.1 client.
func startRateLimitedGRPC(t *testing.T, ts *testSetup, cfg *config.Config) (*grpcsrv.Server, *grpc.ClientConn) {
	t.Helper()
	rl, err := rate_limit.New(cfg, &rate_limit.Dependencies{Log: ts.Logger})
	require.NoError(t, err)
	t.Cleanup(func() { _ = rl.Close() })
	srv, err := grpcsrv.New("127.0.0.1:0", &grpcsrv.Dependencies{
		Log:               ts.Logger,
		Config:            cfg,
		ServiceProvider:   ts.ServiceProvider,
		TokenProvider:     ts.TokenProvider,
		RateLimitProvider: rl,
	})
	require.NoError(t, err)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = srv.GRPCServer().Serve(lis) }()
	t.Cleanup(srv.GRPCServer().Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return srv, conn
}

// The per-IP limit configured for HTTP also applies to the gRPC listener.
func TestGRPCEnforcesPerIPRateLimit(t *testing.T) {
	cfg := getTestConfig()
	cfg.RateLimitRPS = 1
	cfg.RateLimitBurst = 1
	ts := initTestSetup(t, cfg)

	// Control: HTTP enforces the limit.
	router := gin.New()
	router.Use(ts.HttpProvider.ContextMiddleware())
	router.Use(ts.HttpProvider.RateLimitMiddleware())
	router.POST("/graphql", ts.HttpProvider.GraphqlHandler())
	httpLimited := 0
	for i := 0; i < 30; i++ {
		req := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(`{"query":"{ meta { version } }"}`))
		req.RemoteAddr = "203.0.113.9:5555"
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code == http.StatusTooManyRequests {
			httpLimited++
		}
	}
	require.Greater(t, httpLimited, 0)

	_, conn := startRateLimitedGRPC(t, ts, cfg)
	c := authorizerv1.NewAuthorizerServiceClient(conn)
	served, limited := 0, 0
	for i := 0; i < 30; i++ {
		_, err := c.Meta(context.Background(), &authorizerv1.MetaRequest{})
		switch {
		case err == nil:
			served++
		case status.Code(err) == codes.ResourceExhausted:
			limited++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	assert.Greater(t, served, 0, "the budget is served")
	assert.Greater(t, limited, 0, "the gRPC surface enforces the same per-IP rate limit")

	// The health service stays reachable for probes even when the budget is spent.
	for i := 0; i < 5; i++ {
		_, err := healthv1.NewHealthClient(conn).Check(context.Background(), &healthv1.HealthCheckRequest{})
		require.NoError(t, err)
	}
}

// A burst of ForgotPassword over gRPC is throttled like it is over HTTP, so it
// cannot be used to send reset emails without limit.
func TestGRPCRateLimitThrottlesForgotPassword(t *testing.T) {
	cfg := getTestConfig()
	cfg.RateLimitRPS = 1
	cfg.RateLimitBurst = 2
	ts := initTestSetup(t, cfg)
	_, conn := startRateLimitedGRPC(t, ts, cfg)
	c := authorizerv1.NewAuthorizerServiceClient(conn)

	ctx := context.Background()
	email := "rl_" + uuid.New().String() + "@authorizer.dev"
	_, err := c.Signup(ctx, &authorizerv1.SignupRequest{Email: email, Password: "Password@123", ConfirmPassword: "Password@123"})
	require.NoError(t, err)

	const n = 50
	ok, limited := 0, 0
	for i := 0; i < n; i++ {
		_, err := c.ForgotPassword(ctx, &authorizerv1.ForgotPasswordRequest{Email: email})
		switch {
		case err == nil:
			ok++
		case status.Code(err) == codes.ResourceExhausted:
			limited++
		default:
			t.Logf("call %d: %v", i, err)
		}
	}
	time.Sleep(500 * time.Millisecond)
	ts.SentEmails.mu.Lock()
	sent := 0
	for _, m := range ts.SentEmails.sent {
		if len(m.To) == 1 && m.To[0] == email {
			sent++
		}
	}
	ts.SentEmails.mu.Unlock()
	t.Logf("%d/%d ForgotPassword calls succeeded, %d rate-limited, %d reset emails", ok, n, limited, sent)
	assert.Greater(t, limited, 0)
	assert.Less(t, sent, n/2)
}

// REST calls reach gRPC through the in-process gateway, whose single peer
// stands for every REST client. The HTTP middleware already limited them, so
// the gRPC limiter must not charge them again.
func TestGRPCRateLimitDoesNotChargeRESTGateway(t *testing.T) {
	cfg := getTestConfig()
	cfg.RateLimitRPS = 1
	cfg.RateLimitBurst = 1
	ts := initTestSetup(t, cfg)
	srv, conn := startRateLimitedGRPC(t, ts, cfg)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	gw, cleanup, err := gateway.Handler(ctx, srv.GRPCServer())
	require.NoError(t, err)
	t.Cleanup(cleanup)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Any("/v1/*path", gin.WrapH(gw))
	for i := 0; i < 20; i++ {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/meta", nil))
		require.Equal(t, http.StatusOK, w.Code, "REST call %d", i)
	}

	// A direct gRPC client on the same server is still limited.
	c := authorizerv1.NewAuthorizerServiceClient(conn)
	limited := 0
	for i := 0; i < 10; i++ {
		if _, err := c.Meta(context.Background(), &authorizerv1.MetaRequest{}); status.Code(err) == codes.ResourceExhausted {
			limited++
		}
	}
	assert.Greater(t, limited, 0)
}

// --rate-limit-rps=0 disables limiting on gRPC exactly as on HTTP.
func TestGRPCRateLimitDisabledWithZeroRPS(t *testing.T) {
	cfg := getTestConfig()
	cfg.RateLimitRPS = 0
	cfg.RateLimitBurst = 1
	ts := initTestSetup(t, cfg)
	_, conn := startRateLimitedGRPC(t, ts, cfg)
	c := authorizerv1.NewAuthorizerServiceClient(conn)
	for i := 0; i < 30; i++ {
		_, err := c.Meta(context.Background(), &authorizerv1.MetaRequest{})
		require.NoError(t, err, "call %d", i)
	}
}
