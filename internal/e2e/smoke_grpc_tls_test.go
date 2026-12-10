//go:build smoke

package e2e

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	authorizerv1 "github.com/authorizerdev/authorizer/gen/go/authorizer/v1"
)

// TestReleaseSmokeGRPCTLS boots the real binary with --grpc-tls-cert and
// --grpc-tls-key and checks every surface: the gRPC port serves TLS only, and
// the in-process REST gateway and MCP bridge keep working with TLS on.
func TestReleaseSmokeGRPCTLS(t *testing.T) {
	bin := buildBinary(t)
	certPath, keyPath := writeSmokeCert(t, t.TempDir())
	httpPort, metricsPort, grpcPort := freePort(t), freePort(t), freePort(t)
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", httpPort)
	grpcAddr := fmt.Sprintf("127.0.0.1:%d", grpcPort)

	startServer(t, bin, []string{
		"--database-type=sqlite", "--database-url=" + filepath.Join(t.TempDir(), "smoke.db"),
		"--jwt-type=HS256", "--jwt-secret=" + smokeJWTSecret,
		"--admin-secret=" + smokeAdminSecret,
		"--client-id=" + smokeClientID, "--client-secret=" + smokeClientSecret,
		fmt.Sprintf("--http-port=%d", httpPort),
		fmt.Sprintf("--metrics-port=%d", metricsPort),
		fmt.Sprintf("--grpc-port=%d", grpcPort),
		"--grpc-tls-cert=" + certPath, "--grpc-tls-key=" + keyPath,
		"--disable-mfa",
		"--mcp-enabled",
		"--url=" + baseURL,
	}, baseURL)

	gql := newGraphQLClient(t, baseURL)
	gql.mutate(t, `mutation { _admin_login(params:{admin_secret:"`+smokeAdminSecret+`"}) { message } }`)
	gql.mutate(t, `mutation { _fga_write_model(params:{dsl:"`+strings.ReplaceAll(fgaModelDSL, "\n", `\n`)+`"}) { id } }`)
	signup := gql.mutate(t, `mutation { signup(params:{email:"`+smokeUserEmail+`", password:"`+smokeUserPassword+`", confirm_password:"`+smokeUserPassword+`"}) { access_token user { id } } }`)
	token := signup["signup"].(map[string]any)["access_token"].(string)
	userID := signup["signup"].(map[string]any)["user"].(map[string]any)["id"].(string)
	gql.mutate(t, `mutation { _fga_write_tuples(params:{tuples:[{user:"user:`+userID+`", relation:"viewer", object:"document:readme"}]}) { message } }`)

	t.Run("grpc cleartext refused", func(t *testing.T) {
		conn, err := grpc.NewClient(grpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		defer conn.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err = authorizerv1.NewAuthorizerServiceClient(conn).Meta(ctx, &authorizerv1.MetaRequest{})
		require.Error(t, err)
	})

	t.Run("grpc tls", func(t *testing.T) {
		pemBytes, err := os.ReadFile(certPath)
		require.NoError(t, err)
		pool := x509.NewCertPool()
		require.True(t, pool.AppendCertsFromPEM(pemBytes))
		conn, err := grpc.NewClient(grpcAddr, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
			RootCAs: pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12,
		})))
		require.NoError(t, err)
		defer conn.Close()
		ctx := metadata.AppendToOutgoingContext(context.Background(),
			"authorization", "Bearer "+token, "x-authorizer-url", baseURL)
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		res, err := authorizerv1.NewAuthorizerServiceClient(conn).CheckPermissions(ctx, &authorizerv1.CheckPermissionsRequest{
			Checks: []*authorizerv1.PermissionCheckInput{{Relation: "viewer", Object: "document:readme"}},
		})
		require.NoError(t, err)
		require.Len(t, res.Results, 1)
		assert.True(t, res.Results[0].Allowed)

		actx := metadata.AppendToOutgoingContext(context.Background(), "x-authorizer-admin-secret", smokeAdminSecret)
		_, err = authorizerv1.NewAuthorizerAdminServiceClient(conn).AdminMeta(actx, &authorizerv1.AdminMetaRequest{})
		require.NoError(t, err)
	})

	t.Run("rest via gateway", func(t *testing.T) {
		var out struct {
			Results []struct {
				Allowed bool `json:"allowed"`
			} `json:"results"`
		}
		status := restJSON(t, baseURL, "/v1/check_permissions", token,
			`{"checks":[{"relation":"viewer","object":"document:readme"}]}`, &out)
		require.Equal(t, http.StatusOK, status)
		require.Len(t, out.Results, 1)
		assert.True(t, out.Results[0].Allowed)

		var meta map[string]any
		require.Equal(t, http.StatusOK, adminREST(t, baseURL, http.MethodGet, "/v1/admin/meta", smokeAdminSecret, "", &meta))
	})

	t.Run("mcp", func(t *testing.T) {
		resource := baseURL + "/mcp"
		created := gql.mutate(t, `mutation { _create_client(params:{name:"smoke-tls-agent", allowed_scopes:["openid"]}) { client { client_id } client_secret } }`)
		agent := created["_create_client"].(map[string]any)
		agentID := agent["client"].(map[string]any)["client_id"].(string)
		agentSecret := agent["client_secret"].(string)

		postForm := func(form url.Values) map[string]any {
			resp, err := http.Post(baseURL+"/oauth/token", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			raw, _ := io.ReadAll(resp.Body)
			require.Equal(t, http.StatusOK, resp.StatusCode, "token endpoint: %s", raw)
			var out map[string]any
			require.NoError(t, json.Unmarshal(raw, &out))
			return out
		}
		cc := url.Values{}
		cc.Set("grant_type", "client_credentials")
		cc.Set("client_id", agentID)
		cc.Set("client_secret", agentSecret)
		actorToken := postForm(cc)["access_token"].(string)
		ex := url.Values{}
		ex.Set("grant_type", "urn:ietf:params:oauth:grant-type:token-exchange")
		ex.Set("client_id", agentID)
		ex.Set("client_secret", agentSecret)
		ex.Set("subject_token", token)
		ex.Set("subject_token_type", "urn:ietf:params:oauth:token-type:access_token")
		ex.Set("actor_token", actorToken)
		ex.Set("actor_token_type", "urn:ietf:params:oauth:token-type:access_token")
		ex.Set("resource", resource)
		delegated := postForm(ex)["access_token"].(string)

		call := func(body string) *http.Response {
			req, err := http.NewRequest(http.MethodPost, resource, strings.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Authorization", "Bearer "+delegated)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			return resp
		}
		initResp := call(mcpInitializeRPC)
		defer func() { _ = initResp.Body.Close() }()
		require.Equal(t, http.StatusOK, initResp.StatusCode)

		// A tool call dispatches through the MCP bridge's own gRPC server.
		prof := call(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"profile","arguments":{}}}`)
		defer func() { _ = prof.Body.Close() }()
		var out struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		require.NoError(t, json.NewDecoder(prof.Body).Decode(&out))
		require.False(t, out.Result.IsError, "profile: %+v", out.Result.Content)
		require.NotEmpty(t, out.Result.Content)
		assert.Contains(t, out.Result.Content[0].Text, smokeUserEmail)
	})
}

// TestReleaseSmokeGRPCTLSMisconfigured checks that a partial TLS configuration
// stops the binary instead of serving cleartext.
func TestReleaseSmokeGRPCTLSMisconfigured(t *testing.T) {
	bin := buildBinary(t)
	certPath, _ := writeSmokeCert(t, t.TempDir())
	t.Run("only the certificate", func(t *testing.T) {
		assertTLSMisconfigRefused(t, bin, "--grpc-tls-cert and --grpc-tls-key must be set together",
			"--grpc-tls-cert="+certPath)
	})
	t.Run("key file missing", func(t *testing.T) {
		assertTLSMisconfigRefused(t, bin, "load gRPC TLS certificate/key",
			"--grpc-tls-cert="+certPath, "--grpc-tls-key="+filepath.Join(t.TempDir(), "absent.pem"))
	})
}

// assertTLSMisconfigRefused boots the binary with a broken gRPC TLS config and
// requires it to exit non-zero with want in its output, BEFORE opening the
// database: a config error must never leave a half-upgraded database behind
// (storage start-up runs one-time migrations).
func assertTLSMisconfigRefused(t *testing.T, bin, want string, tlsArgs ...string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "smoke.db")
	args := append([]string{
		"--database-type=sqlite", "--database-url=" + dbPath,
		"--jwt-type=HS256", "--jwt-secret=" + smokeJWTSecret,
		"--admin-secret=" + smokeAdminSecret,
		"--client-id=" + smokeClientID, "--client-secret=" + smokeClientSecret,
		fmt.Sprintf("--http-port=%d", freePort(t)),
		fmt.Sprintf("--metrics-port=%d", freePort(t)),
		fmt.Sprintf("--grpc-port=%d", freePort(t)),
		"--url=http://127.0.0.1",
	}, tlsArgs...)
	cmd := exec.Command(bin, args...)
	cmd.Dir = repoRoot(t)
	done := make(chan error, 1)
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	require.NoError(t, cmd.Start())
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		require.Error(t, err, "binary must exit non-zero; output:\n%s", out.String())
		assert.Contains(t, out.String(), want)
		_, statErr := os.Stat(dbPath)
		assert.True(t, os.IsNotExist(statErr), "the database must not be opened (or migrated) before the TLS config is validated")
	case <-time.After(60 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("binary kept running with a broken gRPC TLS config; output:\n%s", out.String())
	}
}

func writeSmokeCert(t *testing.T, dir string) (string, string) {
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
	cp, kp := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	require.NoError(t, os.WriteFile(cp, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(kp, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600))
	return cp, kp
}
