package integration_tests

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v4"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/asyncutil"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/metrics"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/token"
)

// cibaEnv is a server with CIBA on, a CIBA-registered service account and a
// user with an email address.
type cibaEnv struct {
	ts           *testSetup
	srv          *httptest.Server
	clientID     string
	clientSecret string
	user         *schemas.User
	resource     string
}

func newCIBAEnv(t *testing.T) *cibaEnv {
	t.Helper()
	return newCIBAEnvWith(t, false)
}

// newCIBAEnvWith builds the environment, optionally on the database memory
// store (the default for deployments without Redis).
func newCIBAEnvWith(t *testing.T, dbMemoryStore bool) *cibaEnv {
	t.Helper()
	cfg := getTestConfig()
	cfg.EnableCIBA = true
	cfg.CIBARequestTTL = 300
	cfg.CIBAPollInterval = 5
	cfg.CIBAMaxRequestsPerUser = 3
	cfg.CIBAMaxRequestsPerUserTotal = 10
	cfg.CIBAStepUpMaxAge = 300
	cfg.CIBAAuthorizationDetailsTypes = []string{"payment_initiation"}
	cfg.IsEmailServiceEnabled = true // the test email provider records instead of sending
	var ts *testSetup
	if dbMemoryStore {
		ts = withDBMemoryStore(t, func() *testSetup { return initTestSetup(t, cfg) })
	} else {
		ts = initTestSetup(t, cfg)
	}
	_, ctx := createContext(ts)
	setAdminCookie(t, ts)

	poll := "poll"
	created, err := ts.GraphQLProvider.CreateClient(ctx, &model.CreateClientRequest{
		Name:                         "Payments agent",
		AllowedScopes:                []string{"openid", "email", "payments:write"},
		BackchannelTokenDeliveryMode: &poll,
	})
	require.NoError(t, err)

	email := "ciba_" + uuid.NewString() + "@authorizer.dev"
	password := "Password@123"
	_, err = ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: password, ConfirmPassword: password})
	require.NoError(t, err)
	user, err := ts.StorageProvider.GetUserByEmail(ctx, email)
	require.NoError(t, err)

	router := gin.New()
	router.LoadHTMLFiles("../../web/templates/ciba_approve.tmpl", "../../web/templates/au_shell.tmpl")
	router.POST("/oauth/bc-authorize", ts.HttpProvider.BackchannelAuthenticationHandler())
	router.POST("/oauth/token", ts.HttpProvider.TokenHandler())
	router.GET("/oauth/bc-approve", ts.HttpProvider.CIBAApproveHandler())
	router.POST("/oauth/bc-approve", ts.HttpProvider.CIBAApproveHandler())
	router.GET("/userinfo", ts.HttpProvider.UserInfoHandler())
	router.GET("/.well-known/openid-configuration", ts.HttpProvider.OpenIDConfigurationHandler())
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	return &cibaEnv{
		ts: ts, srv: srv,
		clientID: created.Client.ClientID, clientSecret: created.ClientSecret,
		user: user, resource: "https://api.example.com/payments",
	}
}

// post sends a client-authenticated form POST and decodes the JSON reply.
func (e *cibaEnv) post(t *testing.T, path string, form url.Values) (int, map[string]interface{}) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.srv.URL+path, strings.NewReader(form.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(e.clientID, e.clientSecret)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body := map[string]interface{}{}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return resp.StatusCode, body
}

func (e *cibaEnv) request(t *testing.T, overrides map[string]string) (int, map[string]interface{}) {
	t.Helper()
	form := url.Values{
		"scope":           {"openid payments:write"},
		"login_hint":      {e.user.ID},
		"binding_message": {"Pay $40 to Acme Corp"},
		"resource":        {e.resource},
	}
	for k, v := range overrides {
		if v == "" {
			form.Del(k)
		} else {
			form.Set(k, v)
		}
	}
	return e.post(t, "/oauth/bc-authorize", form)
}

func (e *cibaEnv) poll(t *testing.T, authReqID string) (int, map[string]interface{}) {
	t.Helper()
	return e.post(t, "/oauth/token", url.Values{
		"grant_type":  {constants.GrantTypeCIBA},
		"auth_req_id": {authReqID},
	})
}

// approvalURL returns the link from the approval email sent for this request.
func (e *cibaEnv) approvalURL(t *testing.T, sentBefore int) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		e.ts.SentEmails.mu.Lock()
		for i := len(e.ts.SentEmails.sent) - 1; i >= sentBefore; i-- {
			m := e.ts.SentEmails.sent[i]
			if m.Event == constants.CIBAApprovalEmailEvent {
				u, _ := m.Data["approval_url"].(string)
				e.ts.SentEmails.mu.Unlock()
				return u
			}
		}
		e.ts.SentEmails.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no CIBA approval email was sent")
	return ""
}

// drainBackground waits for every background send and audit write, so a
// "nothing was sent" assertion cannot pass just because a send was slow.
func drainBackground() { asyncutil.Wait(zerolog.Nop()) }

// userAccessToken signs the environment's user in and returns their access
// token.
func (e *cibaEnv) userAccessToken(t *testing.T) string {
	t.Helper()
	_, ctx := createContext(e.ts)
	res, err := e.ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: e.user.Email, Password: "Password@123"})
	require.NoError(t, err)
	require.NotNil(t, res.AccessToken)
	return *res.AccessToken
}

// approvalPage opens a fresh approval page for the latest approval email
// sent after `before` and returns the URL and its form token.
func (e *cibaEnv) approvalPage(t *testing.T, before int, sessionToken string) (string, string) {
	t.Helper()
	link := e.approvalURL(t, before)
	resp, page := e.open(t, link, sessionToken)
	require.Equal(t, http.StatusOK, resp.StatusCode, page)
	m := cibaFormTokenRe.FindStringSubmatch(page)
	require.Len(t, m, 2)
	return link, m[1]
}

// waitForEmails waits until at least n emails have been recorded and returns
// the count.
func (e *cibaEnv) waitForEmails(t *testing.T, n int) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := e.emailsSent(); got >= n {
			return got
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("expected %d emails, got %d", n, e.emailsSent())
	return 0
}

func (e *cibaEnv) emailsSent() int {
	e.ts.SentEmails.mu.Lock()
	defer e.ts.SentEmails.mu.Unlock()
	return len(e.ts.SentEmails.sent)
}

// session creates a live browser session for user.
func (e *cibaEnv) session(t *testing.T, user *schemas.User, loginMethod string, authTime int64) string {
	t.Helper()
	sd, sessionToken, exp, err := e.ts.TokenProvider.CreateSessionToken(&token.AuthTokenConfig{
		User: user, Nonce: uuid.NewString(), Roles: e.ts.Config.DefaultRoles,
		Scope: []string{"openid"}, LoginMethod: loginMethod, AuthTime: authTime,
	})
	require.NoError(t, err)
	require.NoError(t, e.ts.MemoryStoreProvider.SetUserSession(
		loginMethod+":"+user.ID, constants.TokenTypeSessionToken+"_"+sd.Nonce, sessionToken, exp))
	return sessionToken
}

var cibaFormTokenRe = regexp.MustCompile(`name="form_token" value="([^"]+)"`)

// open GETs the approval page with an optional session cookie.
func (e *cibaEnv) open(t *testing.T, approvalURL, sessionToken string) (*http.Response, string) {
	t.Helper()
	u, err := url.Parse(approvalURL)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, e.srv.URL+u.RequestURI(), nil)
	require.NoError(t, err)
	if sessionToken != "" {
		req.AddCookie(&http.Cookie{Name: constants.AppCookieName + "_session", Value: sessionToken})
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(body)
}

// decide POSTs the approval form.
func (e *cibaEnv) decide(t *testing.T, formToken, decision, sessionToken, origin string) (int, string) {
	t.Helper()
	form := url.Values{"form_token": {formToken}, "decision": {decision}}
	req, err := http.NewRequest(http.MethodPost, e.srv.URL+"/oauth/bc-approve", strings.NewReader(form.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if sessionToken != "" {
		req.AddCookie(&http.Cookie{Name: constants.AppCookieName + "_session", Value: sessionToken})
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, string(body)
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestCIBAPollFlow(t *testing.T) {
	e := newCIBAEnv(t)

	t.Run("discovery advertises CIBA", func(t *testing.T) {
		resp, err := http.Get(e.srv.URL + "/.well-known/openid-configuration")
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var doc map[string]interface{}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&doc))
		assert.Equal(t, e.srv.URL+"/oauth/bc-authorize", doc["backchannel_authentication_endpoint"])
		assert.Equal(t, []interface{}{"poll"}, doc["backchannel_token_delivery_modes_supported"])
		assert.Equal(t, false, doc["backchannel_user_code_parameter_supported"])
		assert.Contains(t, doc["grant_types_supported"], constants.GrantTypeCIBA)
		assert.Equal(t, []interface{}{"payment_initiation"}, doc["authorization_details_types_supported"])
	})

	before := e.emailsSent()
	details := `[{"type":"payment_initiation","instructedAmount":{"amount":"40"}}]`
	status, body := e.request(t, map[string]string{"authorization_details": details})
	require.Equal(t, http.StatusBadRequest, status, "a nested object is not part of the accepted type definition")
	assert.Equal(t, "invalid_authorization_details", body["error"])

	details = `[{"type":"payment_initiation","actions":["initiate"],"locations":["https://api.example.com/payments"],"amount":40,"currency":"USD","creditor":"Acme Corp"}]`
	status, body = e.request(t, map[string]string{"authorization_details": details})
	require.Equal(t, http.StatusOK, status, body)
	authReqID, _ := body["auth_req_id"].(string)
	require.Len(t, authReqID, 43)
	assert.EqualValues(t, 300, body["expires_in"])
	assert.EqualValues(t, 5, body["interval"])

	t.Run("pending, then slow_down when polled too fast", func(t *testing.T) {
		status, body := e.poll(t, authReqID)
		assert.Equal(t, http.StatusBadRequest, status)
		assert.Equal(t, "authorization_pending", body["error"])
		_, body = e.poll(t, authReqID)
		assert.Equal(t, "slow_down", body["error"])
	})

	approvalURL := e.approvalURL(t, before)
	require.True(t, strings.HasPrefix(approvalURL, e.srv.URL+"/oauth/bc-approve?id="), approvalURL)
	assert.NotContains(t, approvalURL, authReqID, "the agent's handle never reaches the user")

	t.Run("no session: sent to sign in and back", func(t *testing.T) {
		resp, _ := e.open(t, approvalURL, "")
		require.Equal(t, http.StatusFound, resp.StatusCode)
		loc := resp.Header.Get("Location")
		require.True(t, strings.HasPrefix(loc, "/app?redirect_uri="), loc)
		back, err := url.QueryUnescape(strings.TrimPrefix(loc, "/app?redirect_uri="))
		require.NoError(t, err)
		assert.Equal(t, approvalURL, back)
	})

	t.Run("a bearer token cannot approve", func(t *testing.T) {
		u, _ := url.Parse(approvalURL)
		req, _ := http.NewRequest(http.MethodGet, e.srv.URL+u.RequestURI(), nil)
		// The request's OWN user's access token: still not an approval.
		req.Header.Set("Authorization", "Bearer "+e.userAccessToken(t))
		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := client.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusFound, resp.StatusCode, "treated as signed out")
	})

	t.Run("a revoked session cookie cannot approve", func(t *testing.T) {
		sessionToken := e.session(t, e.user, constants.AuthRecipeMethodBasicAuth, 0)
		require.NoError(t, e.ts.MemoryStoreProvider.DeleteAllUserSessions(e.user.ID))
		resp, _ := e.open(t, approvalURL, sessionToken)
		assert.Equal(t, http.StatusFound, resp.StatusCode)
	})

	t.Run("another user's session sees not found", func(t *testing.T) {
		_, ctx := createContext(e.ts)
		email := "other_" + uuid.NewString() + "@authorizer.dev"
		password := "Password@123"
		_, err := e.ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: password, ConfirmPassword: password})
		require.NoError(t, err)
		other, err := e.ts.StorageProvider.GetUserByEmail(ctx, email)
		require.NoError(t, err)
		resp, page := e.open(t, approvalURL, e.session(t, other, constants.AuthRecipeMethodBasicAuth, 0))
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		assert.NotContains(t, page, "Pay $40")
	})

	t.Run("a stale session must sign in again", func(t *testing.T) {
		resp, _ := e.open(t, approvalURL, e.session(t, e.user, constants.AuthRecipeMethodBasicAuth, time.Now().Unix()-3600))
		assert.Equal(t, http.StatusFound, resp.StatusCode)
		assert.True(t, strings.HasPrefix(resp.Header.Get("Location"), "/app?redirect_uri="))
	})

	t.Run("a magic-link session must sign in another way", func(t *testing.T) {
		resp, page := e.open(t, approvalURL, e.session(t, e.user, constants.AuthRecipeMethodMagicLinkLogin, 0))
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, page, "Sign in again to approve")
		assert.NotContains(t, page, "form_token")
	})

	sessionToken := e.session(t, e.user, constants.AuthRecipeMethodBasicAuth, 0)
	resp, page := e.open(t, approvalURL, sessionToken)
	require.Equal(t, http.StatusOK, resp.StatusCode, page)
	assert.Contains(t, page, "Pay $40 to Acme Corp")
	assert.Contains(t, page, "creditor: Acme Corp")
	assert.Contains(t, page, "https://api.example.com/payments")
	assert.Equal(t, "no-store, no-cache, must-revalidate", resp.Header.Get("Cache-Control"))
	assert.Contains(t, resp.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'")
	m := cibaFormTokenRe.FindStringSubmatch(page)
	require.Len(t, m, 2)
	formToken := m[1]

	t.Run("cross-origin and forged submissions are refused", func(t *testing.T) {
		status, _ := e.decide(t, formToken, "approve", sessionToken, "https://evil.example")
		assert.Equal(t, http.StatusForbidden, status)
		status, _ = e.decide(t, formToken, "approve", sessionToken, "")
		assert.Equal(t, http.StatusForbidden, status)
		status, _ = e.decide(t, "forged", "approve", sessionToken, e.srv.URL)
		assert.Equal(t, http.StatusBadRequest, status)
	})

	status, page = e.decide(t, formToken, "approve", sessionToken, e.srv.URL)
	require.Equal(t, http.StatusOK, status, page)
	assert.Contains(t, page, "Approved")

	t.Run("the form token is single use", func(t *testing.T) {
		status, _ := e.decide(t, formToken, "deny", sessionToken, e.srv.URL)
		assert.Equal(t, http.StatusBadRequest, status)
	})

	status, body = e.poll(t, authReqID)
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, "Bearer", body["token_type"])
	assert.Equal(t, "openid payments:write", body["scope"])
	require.NotNil(t, body["authorization_details"], "RFC 9396 §7: returned in the token response")
	_, hasRefresh := body["refresh_token"]
	assert.False(t, hasRefresh)

	t.Run("access token is delegated and bound to the action", func(t *testing.T) {
		claims, err := e.ts.TokenProvider.ParseJWTToken(body["access_token"].(string))
		require.NoError(t, err)
		assert.Equal(t, e.user.ID, claims["sub"])
		assert.Equal(t, e.resource, claims["aud"])
		assert.Equal(t, map[string]interface{}{"sub": e.clientID}, claims["act"])
		assert.Equal(t, e.clientID, claims["client_id"])
		_, hasSID := claims["sid"]
		assert.False(t, hasSID, "no sid: the token cannot authenticate at Authorizer's own API")
		ciba, ok := claims["ciba"].(map[string]interface{})
		require.True(t, ok)
		assert.Equal(t, sha256Hex(authReqID), ciba["req"])
		assert.Equal(t, sha256Hex("Pay $40 to Acme Corp"), ciba["msg"])
		ad, ok := claims["authorization_details"].([]interface{})
		require.True(t, ok)
		require.Len(t, ad, 1)
		assert.Equal(t, "Acme Corp", ad[0].(map[string]interface{})["creditor"])
		assert.EqualValues(t, 40, ad[0].(map[string]interface{})["amount"])
		assert.InDelta(t, 300, claims["exp"].(int64)-claims["iat"].(int64), 1)
	})

	t.Run("ID token is for the agent and carries no unapproved profile", func(t *testing.T) {
		claims, err := e.ts.TokenProvider.ParseJWTToken(body["id_token"].(string))
		require.NoError(t, err)
		assert.Equal(t, e.clientID, claims["aud"])
		assert.Equal(t, e.user.ID, claims["sub"])
		assert.Nil(t, claims["email"], "email scope was not approved")
		assert.Equal(t, []interface{}{"pwd"}, claims["amr"])
	})

	t.Run("the CIBA token is refused at Authorizer's own API", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/userinfo", nil)
		req.Header.Set("Authorization", "Bearer "+body["access_token"].(string))
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.NotEqual(t, http.StatusOK, resp.StatusCode)
	})

	t.Run("the CIBA token cannot be exchanged for an unbound one", func(t *testing.T) {
		// Security review H1: token exchange would otherwise mint a token for
		// any resource, without authorization_details or the ciba claim, with a
		// fresh lifetime.
		status, cc := e.post(t, "/oauth/token", url.Values{"grant_type": {"client_credentials"}})
		require.Equal(t, http.StatusOK, status, cc)
		status, ex := e.post(t, "/oauth/token", url.Values{
			"grant_type":         {constants.GrantTypeTokenExchange},
			"subject_token":      {body["access_token"].(string)},
			"subject_token_type": {constants.TokenTypeURNAccessToken},
			"actor_token":        {cc["access_token"].(string)},
			"actor_token_type":   {constants.TokenTypeURNAccessToken},
			"resource":           {"https://other.example.com/admin"},
		})
		assert.Equal(t, http.StatusBadRequest, status, ex)
		assert.Equal(t, "invalid_grant", ex["error"])
	})

	t.Run("redeemed only once", func(t *testing.T) {
		_, body := e.poll(t, authReqID)
		assert.Equal(t, "invalid_grant", body["error"])
	})

	t.Run("an ID token from CIBA works as id_token_hint", func(t *testing.T) {
		status, hb := e.request(t, map[string]string{"login_hint": "", "id_token_hint": body["id_token"].(string)})
		assert.Equal(t, http.StatusOK, status, hb)
	})
}

func TestCIBADenyAndBlock(t *testing.T) {
	e := newCIBAEnv(t)
	before := e.emailsSent()
	_, body := e.request(t, nil)
	authReqID := body["auth_req_id"].(string)
	sessionToken := e.session(t, e.user, constants.AuthRecipeMethodBasicAuth, 0)
	_, page := e.open(t, e.approvalURL(t, before), sessionToken)
	m := cibaFormTokenRe.FindStringSubmatch(page)
	require.Len(t, m, 2)
	status, page := e.decide(t, m[1], "deny_block", sessionToken, e.srv.URL)
	require.Equal(t, http.StatusOK, status)
	assert.Contains(t, page, "Denied and blocked")

	_, body = e.poll(t, authReqID)
	assert.Equal(t, "access_denied", body["error"])

	// Blocked: still a normal-looking answer, but nobody is asked.
	sent := e.emailsSent()
	status, body = e.request(t, nil)
	require.Equal(t, http.StatusOK, status)
	require.NotEmpty(t, body["auth_req_id"])
	drainBackground()
	assert.Equal(t, sent, e.emailsSent(), "a blocked agent cannot reach the user")
}

func TestCIBAUnknownUsersLookLikeRealOnes(t *testing.T) {
	e := newCIBAEnv(t)
	known, kb := e.request(t, map[string]string{"requested_expiry": "1"})
	unknown, ub := e.request(t, map[string]string{"requested_expiry": "1", "login_hint": uuid.NewString()})
	require.Equal(t, http.StatusOK, known)
	require.Equal(t, known, unknown)
	assert.Equal(t, kb["expires_in"], ub["expires_in"])
	assert.Equal(t, kb["interval"], ub["interval"])
	assert.Len(t, ub["auth_req_id"], 43)

	_, kp := e.poll(t, kb["auth_req_id"].(string))
	_, up := e.poll(t, ub["auth_req_id"].(string))
	assert.Equal(t, kp, up)

	time.Sleep(2100 * time.Millisecond)
	_, kp = e.poll(t, kb["auth_req_id"].(string))
	_, up = e.poll(t, ub["auth_req_id"].(string))
	assert.Equal(t, "expired_token", kp["error"])
	assert.Equal(t, kp, up)
}

func TestCIBACaps(t *testing.T) {
	e := newCIBAEnv(t)
	base := e.emailsSent()
	for i := 0; i < 3; i++ {
		status, _ := e.request(t, nil)
		require.Equal(t, http.StatusOK, status)
	}
	// Emails are sent in the background: wait for all three before taking the
	// count, or a late third email looks like a fourth.
	sent := e.waitForEmails(t, base+3)
	status, body := e.request(t, nil)
	require.Equal(t, http.StatusOK, status, "over the cap still answers normally")
	require.NotEmpty(t, body["auth_req_id"])
	drainBackground()
	assert.Equal(t, sent, e.emailsSent(), "but the user is not asked a fourth time")
}

// TestCIBAOneAgentCannotSilenceAnother: security review M1. Requests that
// will never reach the user (here: over the flooding client's own cap) must
// not use up the user's cross-client budget.
func TestCIBAOneAgentCannotSilenceAnother(t *testing.T) {
	e := newCIBAEnv(t)
	for i := 0; i < 15; i++ {
		status, _ := e.request(t, nil)
		require.Equal(t, http.StatusOK, status)
	}
	_, ctx := createContext(e.ts)
	setAdminCookie(t, e.ts)
	res, err := e.ts.GraphQLProvider.CreateClient(ctx, &model.CreateClientRequest{
		Name: "second-agent", AllowedScopes: []string{"openid", "payments:write"},
		BackchannelTokenDeliveryMode: refs.NewStringRef("poll"),
	})
	require.NoError(t, err)
	other := &cibaEnv{ts: e.ts, srv: e.srv, clientID: res.Client.ClientID, clientSecret: res.ClientSecret, user: e.user, resource: e.resource}
	before := e.emailsSent()
	status, _ := other.request(t, nil)
	require.Equal(t, http.StatusOK, status)
	assert.NotEmpty(t, e.approvalURL(t, before), "the second agent still reaches the user")
}

func TestCIBARequestValidation(t *testing.T) {
	e := newCIBAEnv(t)
	cases := []struct {
		name      string
		overrides map[string]string
		status    int
		code      string
	}{
		{"openid required", map[string]string{"scope": "payments:write"}, 400, "invalid_scope"},
		{"authorizer scopes refused", map[string]string{"scope": "openid authorizer:account:delete"}, 400, "invalid_scope"},
		{"binding_message required", map[string]string{"binding_message": ""}, 400, "invalid_request"},
		{"bidi override refused", map[string]string{"binding_message": "Pay \u202e04$"}, 400, "invalid_binding_message"},
		{"binding_message too long", map[string]string{"binding_message": strings.Repeat("a", 65)}, 400, "invalid_binding_message"},
		{"no hint", map[string]string{"login_hint": ""}, 400, "invalid_request"},
		{"two hints", map[string]string{"id_token_hint": "x"}, 400, "invalid_request"},
		{"login_hint_token unsupported", map[string]string{"login_hint": "", "login_hint_token": "x"}, 400, "invalid_request"},
		{"login_hint must be a user id", map[string]string{"login_hint": "someone@example.com"}, 400, "invalid_request"},
		{"uppercase id refused", map[string]string{"login_hint": strings.ToUpper(e.user.ID)}, 400, "invalid_request"},
		{"forged id_token_hint", map[string]string{"login_hint": "", "id_token_hint": "a.b.c"}, 400, "invalid_request"},
		{"resource required", map[string]string{"resource": ""}, 400, "invalid_target"},
		{"Authorizer itself refused", map[string]string{"resource": e.srv.URL + "/mcp"}, 400, "invalid_target"},
		{"unknown details type", map[string]string{"authorization_details": `[{"type":"account_information"}]`}, 400, "invalid_authorization_details"},
		{"bad requested_expiry", map[string]string{"requested_expiry": "-1"}, 400, "invalid_request"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			status, body := e.request(t, c.overrides)
			assert.Equal(t, c.status, status, body)
			assert.Equal(t, c.code, body["error"], body)
		})
	}

	t.Run("two resources refused", func(t *testing.T) {
		status, body := e.post(t, "/oauth/bc-authorize", url.Values{
			"scope": {"openid"}, "login_hint": {e.user.ID}, "binding_message": {"x"},
			"resource": {"https://a.example", "https://b.example"},
		})
		assert.Equal(t, 400, status)
		assert.Equal(t, "invalid_target", body["error"])
	})

	t.Run("id_token_hint: recently expired accepted, foreign or too old refused", func(t *testing.T) {
		sign := func(aud string, exp time.Time) string {
			tok, err := e.ts.TokenProvider.SignJWTToken(jwt.MapClaims{
				"iss": e.srv.URL, "sub": e.user.ID, "aud": aud, "token_type": constants.TokenTypeIdentityToken,
				"iat": exp.Add(-time.Hour).Unix(), "exp": exp.Unix(),
			})
			require.NoError(t, err)
			return tok
		}
		status, _ := e.request(t, map[string]string{"login_hint": "", "id_token_hint": sign(e.clientID, time.Now().Add(-24*time.Hour))})
		assert.Equal(t, 200, status)
		status, _ = e.request(t, map[string]string{"login_hint": "", "id_token_hint": sign(e.clientID, time.Now().Add(-40*24*time.Hour))})
		assert.Equal(t, 400, status)
		status, _ = e.request(t, map[string]string{"login_hint": "", "id_token_hint": sign("another-client", time.Now())})
		assert.Equal(t, 400, status)
	})

	t.Run("a client not registered for CIBA is refused", func(t *testing.T) {
		_, ctx := createContext(e.ts)
		setAdminCookie(t, e.ts)
		res, err := e.ts.GraphQLProvider.CreateClient(ctx, &model.CreateClientRequest{
			Name: "no-ciba", AllowedScopes: []string{"openid"},
		})
		require.NoError(t, err)
		other := &cibaEnv{ts: e.ts, srv: e.srv, clientID: res.Client.ClientID, clientSecret: res.ClientSecret, user: e.user, resource: e.resource}
		status, body := other.request(t, nil)
		assert.Equal(t, 400, status)
		assert.Equal(t, "unauthorized_client", body["error"])
		status, body = other.poll(t, "anything")
		assert.Equal(t, 400, status)
		assert.Equal(t, "unauthorized_client", body["error"])
	})

	t.Run("another client cannot redeem", func(t *testing.T) {
		_, body := e.request(t, nil)
		_, ctx := createContext(e.ts)
		setAdminCookie(t, e.ts)
		res, err := e.ts.GraphQLProvider.CreateClient(ctx, &model.CreateClientRequest{
			Name: "other-ciba", AllowedScopes: []string{"openid"}, BackchannelTokenDeliveryMode: refs.NewStringRef("poll"),
		})
		require.NoError(t, err)
		other := &cibaEnv{ts: e.ts, srv: e.srv, clientID: res.Client.ClientID, clientSecret: res.ClientSecret}
		_, pb := other.poll(t, body["auth_req_id"].(string))
		assert.Equal(t, "invalid_grant", pb["error"])
	})

	t.Run("wrong client secret", func(t *testing.T) {
		bad := &cibaEnv{ts: e.ts, srv: e.srv, clientID: e.clientID, clientSecret: "wrong", user: e.user, resource: e.resource}
		status, body := bad.request(t, nil)
		assert.Equal(t, http.StatusUnauthorized, status, body)
	})
}

func TestCIBADisabled(t *testing.T) {
	cfg := getTestConfig()
	ts := initTestSetup(t, cfg)
	router := gin.New()
	router.POST("/oauth/token", ts.HttpProvider.TokenHandler())
	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(url.Values{
		"grant_type": {constants.GrantTypeCIBA}, "auth_req_id": {"x"},
	}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "unsupported_grant_type")
}

// TestCIBAOrgBoundary: an organization-scoped agent can only reach members of
// its organization; anyone else gets the normal-looking answer and no email.
func TestCIBAOrgBoundary(t *testing.T) {
	e := newCIBAEnv(t)
	_, ctx := createContext(e.ts)
	org, err := e.ts.StorageProvider.AddOrganization(ctx, &schemas.Organization{Name: "acme-" + uuid.NewString()})
	require.NoError(t, err)
	stored, err := e.ts.StorageProvider.GetClientByClientID(ctx, e.clientID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	stored.OrgID = &org.ID
	_, err = e.ts.StorageProvider.UpdateClient(ctx, stored)
	require.NoError(t, err)

	sent := e.emailsSent()
	status, body := e.request(t, nil)
	require.Equal(t, http.StatusOK, status)
	require.NotEmpty(t, body["auth_req_id"])
	drainBackground()
	assert.Equal(t, sent, e.emailsSent(), "a non-member is never asked")

	_, err = e.ts.StorageProvider.AddOrgMembership(ctx, &schemas.OrgMembership{OrgID: org.ID, UserID: e.user.ID})
	require.NoError(t, err)
	before := e.emailsSent()
	status, _ = e.request(t, nil)
	require.Equal(t, http.StatusOK, status)
	assert.NotEmpty(t, e.approvalURL(t, before), "a member is asked")
}

// TestCIBATimingProbe is the spec's wall-clock probe: a request for a known
// user and one for an unknown user take the same storage path, so their
// response times must not separate. TestCIBAUserCanBeAskedStorageParity is the
// exact guarantee (identical storage calls, in order); this is the coarse
// backstop for anything that check cannot see, such as a synchronous send.
//
// Each request is dominated by the bcrypt check of the agent's client secret
// (~200ms), whose jitter alone is several milliseconds on a small CI runner, so
// the bound scales with the request time: 10% of the median, at least 5ms.
// Samples are interleaved so drift affects both sides equally, and stay under
// the per-client rate limit (60 requests a minute).
func TestCIBATimingProbe(t *testing.T) {
	e := newCIBAEnv(t)
	e.ts.Config.CIBAMaxRequestsPerUser = 1000
	e.ts.Config.CIBAMaxRequestsPerUserTotal = 1000
	const samples = 25
	measure := func(hint string) time.Duration {
		start := time.Now()
		status, _ := e.request(t, map[string]string{"login_hint": hint})
		require.Equal(t, http.StatusOK, status)
		return time.Since(start)
	}
	var known, unknown []time.Duration
	for i := 0; i < samples; i++ {
		known = append(known, measure(e.user.ID))
		unknown = append(unknown, measure(uuid.NewString()))
	}
	median := func(d []time.Duration) time.Duration {
		s := append([]time.Duration(nil), d...)
		sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
		return s[len(s)/2]
	}
	mk, mu := median(known), median(unknown)
	diff := mk - mu
	if diff < 0 {
		diff = -diff
	}
	bound := max(5*time.Millisecond, max(mk, mu)/10)
	t.Logf("median known=%s unknown=%s diff=%s bound=%s", mk, mu, diff, bound)
	assert.Less(t, diff, bound, "known and unknown users must answer in the same time")
}

// TestCIBAOnDatabaseMemoryStore runs the core flow on the database memory
// store, the default without Redis: single-use form token, first decision
// wins, single redemption, slow_down.
func TestCIBAOnDatabaseMemoryStore(t *testing.T) {
	e := newCIBAEnvWith(t, true)
	before := e.emailsSent()
	status, body := e.request(t, nil)
	require.Equal(t, http.StatusOK, status, body)
	authReqID := body["auth_req_id"].(string)

	_, poll := e.poll(t, authReqID)
	assert.Equal(t, "authorization_pending", poll["error"])
	_, poll = e.poll(t, authReqID)
	assert.Equal(t, "slow_down", poll["error"])

	session := e.session(t, e.user, constants.AuthRecipeMethodBasicAuth, 0)
	link, formToken := e.approvalPage(t, before, session)
	status, _ = e.decide(t, formToken, "approve", session, e.srv.URL)
	require.Equal(t, http.StatusOK, status)
	status, _ = e.decide(t, formToken, "deny", session, e.srv.URL)
	assert.Equal(t, http.StatusBadRequest, status, "form token is single use")

	_, second := e.open(t, link, session)
	assert.Contains(t, second, "Already answered")

	status, tokens := e.poll(t, authReqID)
	require.Equal(t, http.StatusOK, status, tokens)
	_, again := e.poll(t, authReqID)
	assert.Equal(t, "invalid_grant", again["error"])
}

// TestCIBAApproveDenyRace: two approval pages for one request, submitted at
// once with opposite decisions. Exactly one wins and the token endpoint
// agrees with it.
func TestCIBAApproveDenyRace(t *testing.T) {
	for _, db := range []bool{false, true} {
		e := newCIBAEnvWith(t, db)
		before := e.emailsSent()
		_, body := e.request(t, nil)
		authReqID := body["auth_req_id"].(string)
		session := e.session(t, e.user, constants.AuthRecipeMethodBasicAuth, 0)
		_, tokenA := e.approvalPage(t, before, session)
		_, tokenB := e.approvalPage(t, before, session)

		var wg sync.WaitGroup
		results := make([]int, 2)
		pages := make([]string, 2)
		for i, d := range []struct{ token, decision string }{{tokenA, "approve"}, {tokenB, "deny"}} {
			wg.Add(1)
			go func(i int, token, decision string) {
				defer wg.Done()
				results[i], pages[i] = e.decide(t, token, decision, session, e.srv.URL)
			}(i, d.token, d.decision)
		}
		wg.Wait()
		ok, conflict := 0, 0
		approved := false
		for i, code := range results {
			switch code {
			case http.StatusOK:
				ok++
				approved = i == 0
			case http.StatusConflict:
				conflict++
			}
		}
		require.Equal(t, 1, ok, "exactly one decision wins (db=%v): %v", db, results)
		require.Equal(t, 1, conflict, "the other is told it was already answered (db=%v)", db)
		status, res := e.poll(t, authReqID)
		if approved {
			assert.Equal(t, http.StatusOK, status, res)
		} else {
			assert.Equal(t, "access_denied", res["error"])
		}
	}
}

// TestCIBAApproveAfterExpiry: a page opened in time but submitted after the
// request expired approves nothing.
func TestCIBAApproveAfterExpiry(t *testing.T) {
	e := newCIBAEnv(t)
	before := e.emailsSent()
	_, body := e.request(t, map[string]string{"requested_expiry": "1"})
	session := e.session(t, e.user, constants.AuthRecipeMethodBasicAuth, 0)
	_, formToken := e.approvalPage(t, before, session)
	time.Sleep(2100 * time.Millisecond)
	status, page := e.decide(t, formToken, "approve", session, e.srv.URL)
	assert.Equal(t, http.StatusGone, status, page)
	_, poll := e.poll(t, body["auth_req_id"].(string))
	assert.Equal(t, "expired_token", poll["error"])
}

// TestCIBADenyBlocks: a plain deny blocks the agent for this user, and a
// later plain deny cannot shorten an earlier "deny and block".
func TestCIBADenyBlocks(t *testing.T) {
	e := newCIBAEnv(t)
	session := e.session(t, e.user, constants.AuthRecipeMethodBasicAuth, 0)
	b1 := e.emailsSent()
	_, r1 := e.request(t, nil)
	_, token1 := e.approvalPage(t, b1, session)
	b2 := e.emailsSent()
	_, r2 := e.request(t, nil)
	_, token2 := e.approvalPage(t, b2, session)

	status, _ := e.decide(t, token1, "deny_block", session, e.srv.URL)
	require.Equal(t, http.StatusOK, status)
	status, _ = e.decide(t, token2, "deny", session, e.srv.URL)
	require.Equal(t, http.StatusOK, status)
	for _, r := range []map[string]interface{}{r1, r2} {
		_, poll := e.poll(t, r["auth_req_id"].(string))
		assert.Equal(t, "access_denied", poll["error"])
	}

	userHash := sha256Hex(e.user.ID)
	strong, err := e.ts.MemoryStoreProvider.GetCache("ciba:block24:" + e.clientID + ":" + userHash)
	require.NoError(t, err)
	assert.Equal(t, "1", strong, "the 24h block is still recorded after the plain deny")
	plain, err := e.ts.MemoryStoreProvider.GetCache("ciba:block:" + e.clientID + ":" + userHash)
	require.NoError(t, err)
	assert.Equal(t, "1", plain)

	drainBackground()
	sent := e.emailsSent()
	status, _ = e.request(t, nil)
	require.Equal(t, http.StatusOK, status)
	drainBackground()
	assert.Equal(t, sent, e.emailsSent(), "a blocked agent cannot reach the user")
}

// TestCIBARevokedUserLooksLikeAnyOther: a revoked user's request answers and
// polls exactly like an unknown user's.
func TestCIBARevokedUserLooksLikeAnyOther(t *testing.T) {
	e := newCIBAEnv(t)
	_, ctx := createContext(e.ts)
	now := time.Now().Unix()
	e.user.RevokedTimestamp = &now
	_, err := e.ts.StorageProvider.UpdateUser(ctx, e.user)
	require.NoError(t, err)

	sent := e.emailsSent()
	rs, rb := e.request(t, nil)
	us, ub := e.request(t, map[string]string{"login_hint": uuid.NewString()})
	require.Equal(t, http.StatusOK, rs)
	assert.Equal(t, rs, us)
	assert.Equal(t, rb["expires_in"], ub["expires_in"])
	_, rp := e.poll(t, rb["auth_req_id"].(string))
	_, up := e.poll(t, ub["auth_req_id"].(string))
	assert.Equal(t, up, rp)
	drainBackground()
	assert.Equal(t, sent, e.emailsSent(), "a revoked user is never asked")
}

// TestCIBAExpiryIsRecordedOnce: the first poll that finds an undecided request
// expired writes ciba.expired and counts it. Later polls record nothing more,
// and a request that could never reach a user records nothing at all.
func TestCIBAExpiryIsRecordedOnce(t *testing.T) {
	e := newCIBAEnv(t)
	expired := func() float64 {
		return testutil.ToFloat64(metrics.CIBAOutcomesTotal.WithLabelValues(e.clientID, metrics.CIBAOutcomeExpired))
	}
	start := expired()
	_, real := e.request(t, map[string]string{"requested_expiry": "1"})
	_, decoy := e.request(t, map[string]string{"requested_expiry": "1", "login_hint": uuid.NewString()})
	time.Sleep(2100 * time.Millisecond)
	for i := 0; i < 2; i++ {
		_, p := e.poll(t, real["auth_req_id"].(string))
		assert.Equal(t, "expired_token", p["error"])
		_, p = e.poll(t, decoy["auth_req_id"].(string))
		assert.Equal(t, "expired_token", p["error"])
	}
	drainBackground()

	logs, _, err := e.ts.StorageProvider.ListAuditLogs(t.Context(), &model.Pagination{Limit: 100, Page: 1},
		map[string]interface{}{"action": constants.AuditCIBAExpiredEvent})
	require.NoError(t, err)
	var mine []*schemas.AuditLog
	for _, l := range logs {
		if l.ResourceID == e.user.ID {
			mine = append(mine, l)
		}
	}
	require.Len(t, mine, 1, "one ciba.expired per request, however often it is polled")
	assert.Equal(t, constants.AuditActorTypeServiceAccount, mine[0].ActorType)
	assert.Contains(t, mine[0].Metadata, sha256Hex(real["auth_req_id"].(string)))
	agentEntries := 0
	for _, l := range logs {
		if l.ActorID == mine[0].ActorID {
			agentEntries++
		}
	}
	assert.Equal(t, 1, agentEntries, "a request that could never reach a user is not recorded")
	assert.Equal(t, start+1, expired())
}

// TestCIBADecisionMetrics: each decision is counted per client and its time
// to decision observed.
func TestCIBADecisionMetrics(t *testing.T) {
	e := newCIBAEnv(t)
	outcomes := func(outcome string) float64 {
		return testutil.ToFloat64(metrics.CIBAOutcomesTotal.WithLabelValues(e.clientID, outcome))
	}
	observed := func(outcome string) uint64 {
		var m dto.Metric
		require.NoError(t, metrics.CIBATimeToDecision.WithLabelValues(outcome).(prometheus.Metric).Write(&m))
		return m.GetHistogram().GetSampleCount()
	}
	approved, denied := observed(metrics.CIBAOutcomeApproved), observed(metrics.CIBAOutcomeDenied)
	session := e.session(t, e.user, constants.AuthRecipeMethodBasicAuth, 0)

	// Approve first: a deny blocks this agent from asking again.
	for _, decision := range []string{"approve", "deny"} {
		before := e.emailsSent()
		status, _ := e.request(t, nil)
		require.Equal(t, http.StatusOK, status)
		_, formToken := e.approvalPage(t, before, session)
		status, page := e.decide(t, formToken, decision, session, e.srv.URL)
		require.Equal(t, http.StatusOK, status, page)
	}

	assert.Equal(t, 1.0, outcomes(metrics.CIBAOutcomeApproved))
	assert.Equal(t, 1.0, outcomes(metrics.CIBAOutcomeDenied))
	assert.Equal(t, 0.0, outcomes(metrics.CIBAOutcomeExpired))
	assert.Equal(t, approved+1, observed(metrics.CIBAOutcomeApproved))
	assert.Equal(t, denied+1, observed(metrics.CIBAOutcomeDenied))
}
