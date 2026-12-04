//go:build smoke

package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReleaseSmokeCIBA is the release gate for OpenID CIBA (poll mode): the
// real binary, a CIBA-registered service account, the approval link delivered
// through a real user.approval_requested webhook, approval on the server-
// rendered page with the user's own session, and the action-bound token.
func TestReleaseSmokeCIBA(t *testing.T) {
	// Webhook receiver: the approval link reaches the test the way an app would
	// receive it. --env=e2e is what allows a loopback webhook endpoint.
	var mu sync.Mutex
	var approvalURL string
	recv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if ar, ok := body["approval_request"].(map[string]any); ok {
			mu.Lock()
			approvalURL, _ = ar["approval_url"].(string)
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer recv.Close()

	bin := buildBinary(t)
	dbPath := filepath.Join(t.TempDir(), "ciba.db")
	httpPort, metricsPort, grpcPort := freePort(t), freePort(t), freePort(t)
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", httpPort)
	startServer(t, bin, []string{
		"--database-type=sqlite", "--database-url=" + dbPath,
		"--jwt-type=HS256", "--jwt-secret=" + smokeJWTSecret,
		"--admin-secret=" + smokeAdminSecret,
		"--client-id=" + smokeClientID, "--client-secret=" + smokeClientSecret,
		fmt.Sprintf("--http-port=%d", httpPort),
		fmt.Sprintf("--metrics-port=%d", metricsPort),
		fmt.Sprintf("--grpc-port=%d", grpcPort),
		"--disable-mfa",
		"--env=e2e",
		"--url=" + baseURL,
		"--enable-ciba",
		"--ciba-authorization-details-types=payment_initiation",
	}, baseURL)

	gql := newGraphQLClient(t, baseURL)
	gql.mutate(t, `mutation { _admin_login(params:{admin_secret:"`+smokeAdminSecret+`"}) { message } }`)
	created := gql.mutate(t, `mutation { _create_client(params:{name:"Payments agent", allowed_scopes:["openid","payments:write"], backchannel_token_delivery_mode:"poll"}) { client { client_id backchannel_token_delivery_mode } client_secret } }`)
	client := created["_create_client"].(map[string]any)["client"].(map[string]any)
	require.Equal(t, "poll", client["backchannel_token_delivery_mode"])
	agentID := client["client_id"].(string)
	agentSecret := created["_create_client"].(map[string]any)["client_secret"].(string)
	gql.mutate(t, `mutation { _add_webhook(params:{event_name:"user.approval_requested", endpoint:"`+recv.URL+`", enabled:true}) { message } }`)

	// The user signs up in their own browser (cookie jar = their session).
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	browser := &http.Client{Jar: jar, Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	userGQL := &graphQLClient{url: baseURL + "/graphql", client: browser}
	signup := userGQL.mutate(t, `mutation { signup(params:{email:"ciba@test.dev", password:"`+smokeUserPassword+`", confirm_password:"`+smokeUserPassword+`"}) { user { id } } }`)
	userID := signup["signup"].(map[string]any)["user"].(map[string]any)["id"].(string)

	agentPost := func(path string, form url.Values) (int, map[string]any) {
		req, err := http.NewRequest(http.MethodPost, baseURL+path, strings.NewReader(form.Encode()))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetBasicAuth(agentID, agentSecret)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		body := map[string]any{}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return resp.StatusCode, body
	}

	t.Run("discovery", func(t *testing.T) {
		resp, err := http.Get(baseURL + "/.well-known/openid-configuration")
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var doc map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&doc))
		assert.Equal(t, baseURL+"/oauth/bc-authorize", doc["backchannel_authentication_endpoint"])
		assert.Equal(t, []any{"poll"}, doc["backchannel_token_delivery_modes_supported"])
	})

	status, body := agentPost("/oauth/bc-authorize", url.Values{
		"scope":                 {"openid payments:write"},
		"login_hint":            {userID},
		"binding_message":       {"Pay $40 to Acme Corp"},
		"resource":              {"https://api.example.com/payments"},
		"authorization_details": {`[{"type":"payment_initiation","amount":40,"currency":"USD","creditor":"Acme Corp"}]`},
	})
	require.Equal(t, http.StatusOK, status, body)
	authReqID := body["auth_req_id"].(string)

	_, body = agentPost("/oauth/token", url.Values{"grant_type": {"urn:openid:params:grant-type:ciba"}, "auth_req_id": {authReqID}})
	require.Equal(t, "authorization_pending", body["error"])

	deadline := time.Now().Add(10 * time.Second)
	link := ""
	for link == "" && time.Now().Before(deadline) {
		mu.Lock()
		link = approvalURL
		mu.Unlock()
		time.Sleep(50 * time.Millisecond)
	}
	require.NotEmpty(t, link, "the webhook carried the approval link")

	resp, err := browser.Get(link)
	require.NoError(t, err)
	page, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, string(page))
	require.Contains(t, string(page), "Pay $40 to Acme Corp")
	m := regexp.MustCompile(`name="form_token" value="([^"]+)"`).FindStringSubmatch(string(page))
	require.Len(t, m, 2)

	req, err := http.NewRequest(http.MethodPost, baseURL+"/oauth/bc-approve",
		strings.NewReader(url.Values{"form_token": {m[1]}, "decision": {"approve"}}.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", baseURL)
	resp, err = browser.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	status, body = agentPost("/oauth/token", url.Values{"grant_type": {"urn:openid:params:grant-type:ciba"}, "auth_req_id": {authReqID}})
	require.Equal(t, http.StatusOK, status, body)
	require.NotEmpty(t, body["id_token"])
	require.NotNil(t, body["authorization_details"])

	claims := jwtPayload(t, body["access_token"].(string))
	assert.Equal(t, userID, claims["sub"])
	assert.Equal(t, "https://api.example.com/payments", claims["aud"])
	assert.Equal(t, map[string]any{"sub": agentID}, claims["act"])
	assert.NotNil(t, claims["ciba"])
	assert.NotNil(t, claims["authorization_details"])

	// Not usable at Authorizer's own API.
	ui, err := http.NewRequest(http.MethodGet, baseURL+"/userinfo", nil)
	require.NoError(t, err)
	ui.Header.Set("Authorization", "Bearer "+body["access_token"].(string))
	resp, err = http.DefaultClient.Do(ui)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.NotEqual(t, http.StatusOK, resp.StatusCode)

	_, body = agentPost("/oauth/token", url.Values{"grant_type": {"urn:openid:params:grant-type:ciba"}, "auth_req_id": {authReqID}})
	assert.Equal(t, "invalid_grant", body["error"], "redeemed once")
}
