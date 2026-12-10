package integration_tests

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	authorizerv1 "github.com/authorizerdev/authorizer/gen/go/authorizer/v1"
	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/gateway"
	"github.com/authorizerdev/authorizer/internal/grpcsrv"
)

// startGRPCForTLSTest builds the production gRPC server for cfg and runs it via
// Server.Run on a free loopback port, as cmd/root.go does.
func startGRPCForTLSTest(t *testing.T, ts *testSetup, cfg *config.Config) (*grpcsrv.Server, string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())

	srv, err := grpcsrv.New(addr, &grpcsrv.Dependencies{
		Log:             ts.Logger,
		Config:          cfg,
		ServiceProvider: ts.ServiceProvider,
		TokenProvider:   ts.TokenProvider,
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	require.Eventually(t, func() bool {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	}, 5*time.Second, 20*time.Millisecond)
	return srv, addr
}

func tlsClientCreds(t *testing.T, certPath string) credentials.TransportCredentials {
	t.Helper()
	pemBytes, err := os.ReadFile(certPath)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(pemBytes))
	return credentials.NewTLS(&tls.Config{RootCAs: pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12})
}

// With --grpc-tls-cert/--grpc-tls-key set, the gRPC listener serves TLS only:
// a cleartext client is refused and nothing it sends is accepted, while a TLS
// client that verifies the certificate is served.
func TestGRPCTLSFlagsServeTLS(t *testing.T) {
	cfg := getTestConfig()
	ts := initTestSetup(t, cfg)

	certPath, keyPath := writeGRPCTestCert(t, t.TempDir())
	cfg.GRPCTLSCert = certPath
	cfg.GRPCTLSKey = keyPath
	cfg.GRPCInsecure = false
	_, addr := startGRPCForTLSTest(t, ts, cfg)

	// Recording TCP proxy: what an on-path observer sees.
	pl, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = pl.Close() })
	var mu sync.Mutex
	var wire bytes.Buffer
	go func() {
		for {
			c, err := pl.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", addr)
			if err != nil {
				_ = c.Close()
				return
			}
			go func() {
				buf := make([]byte, 4096)
				for {
					n, err := c.Read(buf)
					if n > 0 {
						mu.Lock()
						wire.Write(buf[:n])
						mu.Unlock()
						_, _ = up.Write(buf[:n])
					}
					if err != nil {
						_ = up.Close()
						return
					}
				}
			}()
			go func() { _, _ = io.Copy(c, up); _ = c.Close() }()
		}
	}()

	conn, err := grpc.NewClient(pl.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer ccancel()
	_, plainErr := authorizerv1.NewAuthorizerAdminServiceClient(conn).AdminLogin(cctx, &authorizerv1.AdminLoginRequest{AdminSecret: cfg.AdminSecret})
	require.Error(t, plainErr, "a cleartext client must not be served when TLS is configured")

	tconn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(tlsClientCreds(t, certPath)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = tconn.Close() })
	tctx, tcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer tcancel()
	resp, err := authorizerv1.NewAuthorizerAdminServiceClient(tconn).AdminLogin(tctx, &authorizerv1.AdminLoginRequest{AdminSecret: cfg.AdminSecret})
	require.NoError(t, err, "a TLS client must be served")
	assert.NotEmpty(t, resp.GetMessage())

	// The cleartext client never got past the TLS handshake, so it never sent
	// the request carrying the admin secret.
	mu.Lock()
	defer mu.Unlock()
	assert.False(t, bytes.Contains(wire.Bytes(), []byte(cfg.AdminSecret)), "admin secret must not cross the network in cleartext")
}

// The REST gateway reaches the gRPC server in process, so turning on TLS for
// the network listener must not break /v1/*.
func TestGRPCTLSRESTGatewayStillWorks(t *testing.T) {
	cfg := getTestConfig()
	cfg.ClientID = "test-client"
	ts := initTestSetup(t, cfg)
	certPath, keyPath := writeGRPCTestCert(t, t.TempDir())
	cfg.GRPCTLSCert = certPath
	cfg.GRPCTLSKey = keyPath
	srv, _ := startGRPCForTLSTest(t, ts, cfg)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	gw, cleanup, err := gateway.Handler(ctx, srv.GRPCServer())
	require.NoError(t, err)
	t.Cleanup(cleanup)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Any("/v1/*path", gin.WrapH(gw))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/meta", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"client_id":"test-client"`)

	// An authenticated admin REST call over the same gateway.
	w = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/admin/login", strings.NewReader(`{"admin_secret":"`+cfg.AdminSecret+`"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

// Without TLS material the listener keeps serving cleartext (unchanged
// behaviour), with or without --grpc-insecure.
func TestGRPCWithoutTLSStillServesCleartext(t *testing.T) {
	for _, acknowledged := range []bool{false, true} {
		cfg := getTestConfig()
		cfg.GRPCInsecure = acknowledged
		ts := initTestSetup(t, cfg)
		_, addr := startGRPCForTLSTest(t, ts, cfg)

		conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		_, err = authorizerv1.NewAuthorizerServiceClient(conn).Meta(context.Background(), &authorizerv1.MetaRequest{})
		_ = conn.Close()
		require.NoError(t, err, "grpc-insecure=%v", acknowledged)
	}
}

// A partial or unusable TLS configuration stops startup instead of silently
// falling back to cleartext.
func TestGRPCTLSMisconfigurationRefusesToStart(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := writeGRPCTestCert(t, dir)
	garbage := filepath.Join(dir, "garbage.pem")
	require.NoError(t, os.WriteFile(garbage, []byte("not a pem"), 0o600))

	cases := map[string][2]string{
		"only_cert":     {certPath, ""},
		"only_key":      {"", keyPath},
		"missing_cert":  {filepath.Join(dir, "nope.pem"), keyPath},
		"missing_key":   {certPath, filepath.Join(dir, "nope.pem")},
		"garbage_cert":  {garbage, keyPath},
		"swapped_files": {keyPath, certPath},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := getTestConfig()
			cfg.GRPCTLSCert, cfg.GRPCTLSKey = c[0], c[1]
			cfg.GRPCInsecure = true // must not paper over a broken TLS config
			log := zerolog.New(zerolog.NewTestWriter(t))
			_, err := grpcsrv.New("127.0.0.1:0", &grpcsrv.Dependencies{Log: &log, Config: cfg})
			require.Error(t, err)
		})
	}
}

func writeGRPCTestCert(t *testing.T, dir string) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	kb, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	cp := filepath.Join(dir, "cert.pem")
	kp := filepath.Join(dir, "key.pem")
	require.NoError(t, os.WriteFile(cp, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(kp, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600))
	return cp, kp
}

// A cleartext listener warns at startup unless --grpc-insecure acknowledges
// it; a TLS listener does not warn.
func TestGRPCCleartextStartupWarning(t *testing.T) {
	certPath, keyPath := writeGRPCTestCert(t, t.TempDir())
	cases := []struct {
		name     string
		insecure bool
		tls      bool
		wantWarn bool
	}{
		{"cleartext_unacknowledged", false, false, true},
		{"cleartext_acknowledged", true, false, false},
		{"tls", false, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := getTestConfig()
			cfg.GRPCInsecure = c.insecure
			if c.tls {
				cfg.GRPCTLSCert, cfg.GRPCTLSKey = certPath, keyPath
			}
			buf := &grpcTLSLogBuffer{}
			log := zerolog.New(buf)
			srv, err := grpcsrv.New("127.0.0.1:0", &grpcsrv.Dependencies{Log: &log, Config: cfg})
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { _ = srv.Run(ctx); close(done) }()
			require.Eventually(t, func() bool { return strings.Contains(buf.String(), "Starting gRPC server") }, 5*time.Second, 10*time.Millisecond)
			cancel()
			<-done
			assert.Equal(t, c.wantWarn, strings.Contains(buf.String(), "CLEARTEXT"), buf.String())
		})
	}
}

type grpcTLSLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *grpcTLSLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *grpcTLSLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
