package inprocess

import (
	"context"
	"crypto/tls"
	"net"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthv1 "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
)

type seen struct {
	mu        sync.Mutex
	gateway   bool
	inProcess bool
}

// newServer returns a gRPC server whose interceptor records what the inprocess
// helpers report for the last call.
func newServer(t *testing.T, opts ...grpc.ServerOption) (*grpc.Server, *seen) {
	t.Helper()
	s := &seen{}
	opts = append(opts, grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		s.mu.Lock()
		s.gateway, s.inProcess = IsGateway(ctx), IsInProcess(ctx)
		s.mu.Unlock()
		return h(ctx, req)
	}))
	srv := grpc.NewServer(opts...)
	hs := health.NewServer()
	healthv1.RegisterHealthServer(srv, hs)
	t.Cleanup(srv.Stop)
	return srv, s
}

func dialBuf(t *testing.T, dial func() (net.Conn, error)) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func check(t *testing.T, conn *grpc.ClientConn, ctx context.Context) {
	t.Helper()
	_, err := healthv1.NewHealthClient(conn).Check(ctx, &healthv1.HealthCheckRequest{})
	require.NoError(t, err)
}

func TestGatewayListenerIsRecognisedFromTheConnection(t *testing.T) {
	srv, s := newServer(t)
	lis := ListenGateway(1 << 16)
	go func() { _ = srv.Serve(lis) }()

	check(t, dialBuf(t, lis.Dial), context.Background())
	assert.True(t, s.gateway)
	assert.True(t, s.inProcess)
}

func TestPlainBufconnIsInProcessButNotGateway(t *testing.T) {
	srv, s := newServer(t)
	lis := bufconn.Listen(1 << 16)
	go func() { _ = srv.Serve(lis) }()

	check(t, dialBuf(t, lis.Dial), context.Background())
	assert.False(t, s.gateway)
	assert.True(t, s.inProcess)
}

// A network client cannot become "the gateway" by sending metadata: nothing in
// this package reads metadata.
func TestTCPClientIsNeitherGatewayNorInProcess(t *testing.T) {
	srv, s := newServer(t)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = srv.Serve(lis) }()

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	ctx := metadata.AppendToOutgoingContext(context.Background(), "x-authorizer-transport", "rest")
	check(t, conn, ctx)
	assert.False(t, s.gateway)
	assert.False(t, s.inProcess)
}

// With TLS server credentials, in-process connections skip the handshake while
// network connections still require TLS.
func TestServerCredentialsSkipTLSOnlyInProcess(t *testing.T) {
	cert := selfSigned(t)
	srv, _ := newServer(t, grpc.Creds(ServerCredentials(credentials.NewServerTLSFromCert(&cert))))

	gw := ListenGateway(1 << 16)
	go func() { _ = srv.Serve(gw) }()
	check(t, dialBuf(t, gw.Dial), context.Background())

	plain := bufconn.Listen(1 << 16)
	go func() { _ = srv.Serve(plain) }()
	check(t, dialBuf(t, plain.Dial), context.Background())

	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = srv.Serve(tcp) }()

	// Cleartext network client is refused.
	pc, err := grpc.NewClient(tcp.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = pc.Close() })
	_, err = healthv1.NewHealthClient(pc).Check(context.Background(), &healthv1.HealthCheckRequest{})
	require.Error(t, err)

	// TLS network client is served.
	tc, err := grpc.NewClient(tcp.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		RootCAs:    certPool(t, cert),
		ServerName: "127.0.0.1",
	})))
	require.NoError(t, err)
	t.Cleanup(func() { _ = tc.Close() })
	check(t, tc, context.Background())
}
