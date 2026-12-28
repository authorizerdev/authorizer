package integration_tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// refreshSuite runs the code and refresh grants of one client for one signed-in
// user, on a router with every endpoint that consumes the resulting tokens.
type refreshSuite struct {
	ts           *testSetup
	router       http.Handler
	clientID     string
	clientSecret string
	redirect     string
	session      string
}

func newRefreshSuite(t *testing.T, cfg *config.Config) *refreshSuite {
	t.Helper()
	ts := initTestSetup(t, cfg)
	router := dcrRouter(ts)
	router.GET("/userinfo", ts.HttpProvider.UserInfoHandler())
	router.POST("/oauth/introspect", ts.HttpProvider.IntrospectHandler())
	router.POST("/oauth/revoke", ts.HttpProvider.RevokeRefreshTokenHandler())
	_, session := mcpSession(t, ts, []string{"openid", "offline_access"})
	return &refreshSuite{ts: ts, router: router, clientID: cfg.ClientID, redirect: "http://localhost:3000/callback", session: session}
}

func (s *refreshSuite) post(t *testing.T, path string, form url.Values) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	form.Set("client_id", s.clientID)
	if s.clientSecret != "" {
		form.Set("client_secret", s.clientSecret)
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Authorizer-URL", testAuthorizerHost(s.ts))
	s.router.ServeHTTP(w, req)
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w, body
}

// signIn runs /authorize, consent when asked for, and the code grant. It
// returns the tokens and asserts that the code grant sets no session.
func (s *refreshSuite) signIn(t *testing.T, resource string) (access, refresh string) {
	t.Helper()
	app := &selfRegisteredApp{ts: s.ts, router: s.router, clientID: s.clientID, redirect: s.redirect, session: s.session}
	q := app.query("openid offline_access", "")
	form := url.Values{"grant_type": {"authorization_code"}, "redirect_uri": {s.redirect}, "code_verifier": {dcrVerifier}}
	if resource != "" {
		q.Set("resource", resource)
		form.Set("resource", resource)
	}
	if w := doAuthorizeGET(s.router, q, s.session); w.Code == http.StatusFound {
		form.Set("code", app.codeFrom(t, w))
	} else {
		form.Set("code", app.approve(t, q))
	}
	s.session = app.session
	w, body := s.post(t, "/oauth/token", form)
	require.Equal(t, http.StatusOK, w.Code, "%v", body)
	assert.Empty(t, w.Result().Cookies(), "the code grant answers the application, not the user's browser")
	access, _ = body["access_token"].(string)
	refresh, _ = body["refresh_token"].(string)
	require.NotEmpty(t, refresh)
	return access, refresh
}

func (s *refreshSuite) refresh(t *testing.T, refreshToken string) (w *httptest.ResponseRecorder, access, rotated string) {
	t.Helper()
	w, body := s.post(t, "/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}})
	access, _ = body["access_token"].(string)
	rotated, _ = body["refresh_token"].(string)
	return w, access, rotated
}

func (s *refreshSuite) userinfo(access string) int {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/userinfo", nil)
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("X-Authorizer-URL", testAuthorizerHost(s.ts))
	s.router.ServeHTTP(w, req)
	return w.Code
}

// sessionEntries counts the user's stored browser sessions.
func (s *refreshSuite) sessionEntries(t *testing.T) int {
	t.Helper()
	all, err := s.ts.MemoryStoreProvider.GetAllData()
	require.NoError(t, err)
	n := 0
	for k := range all {
		if strings.Contains(k, constants.TokenTypeSessionToken+"_") {
			n++
		}
	}
	return n
}

// TestRefreshGivesApplicationsNoBrowserSession pins that refreshing a token
// yields tokens only. The refresh grant used to store a new browser session and
// return its cookie to whoever refreshed, so an application the user had granted
// "openid" held a first-party session: the user's whole account.
func TestRefreshGivesApplicationsNoBrowserSession(t *testing.T) {
	clients := map[string]func(t *testing.T) *refreshSuite{
		"self-registered client": func(t *testing.T) *refreshSuite {
			cfg := getTestConfig()
			cfg.EnableDynamicClientRegistration = true
			s := newRefreshSuite(t, cfg)
			s.redirect = "http://localhost:3999/callback"
			status, body := registerClient(t, s.router,
				`{"client_name":"X","redirect_uris":["`+s.redirect+`"],"token_endpoint_auth_method":"none"}`)
			require.Equal(t, http.StatusCreated, status)
			s.clientID = body["client_id"].(string)
			return s
		},
		"metadata document client": func(t *testing.T) *refreshSuite {
			cfg := getTestConfig()
			cfg.EnableClientIDMetadataDocument = true
			s := newRefreshSuite(t, cfg)
			var docURL string
			doc := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprintf(w, `{"client_id":"%s/client.json","client_name":"X","redirect_uris":["%s/callback"],"token_endpoint_auth_method":"none"}`, docURL, docURL)
			}))
			t.Cleanup(doc.Close)
			docURL = doc.URL
			s.ts.ClientMetadataProvider.SetHTTPClientForTest(doc.Client())
			s.clientID, s.redirect = docURL+"/client.json", docURL+"/callback"
			return s
		},
		"operator-registered client": func(t *testing.T) *refreshSuite {
			s := newRefreshSuite(t, getTestConfig())
			hash, err := bcrypt.GenerateFromPassword([]byte("app-secret"), bcrypt.MinCost)
			require.NoError(t, err)
			client, err := s.ts.StorageProvider.AddClient(context.Background(), &schemas.Client{
				Name: "app-" + uuid.NewString(), Kind: constants.ClientKindInteractive, RedirectURIs: s.redirect,
				ClientSecret: string(hash), AllowedScopes: "openid,offline_access",
				GrantTypes: "authorization_code,refresh_token", IsActive: true,
			})
			require.NoError(t, err)
			s.clientID, s.clientSecret = client.ClientID, "app-secret"
			return s
		},
	}
	for name, setup := range clients {
		t.Run(name, func(t *testing.T) {
			s := setup(t)
			access, first := s.signIn(t, "")
			// /userinfo refuses every token of a metadata document client,
			// whose audience is a URL, so compare with the code grant's token.
			live := s.userinfo(access)
			if !strings.HasPrefix(s.clientID, "https:") {
				require.Equal(t, http.StatusOK, live)
			}
			sessions := s.sessionEntries(t)

			w, access, second := s.refresh(t, first)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			assert.Empty(t, w.Result().Cookies(), "a refresh must not hand the application a session cookie")
			assert.Equal(t, sessions, s.sessionEntries(t), "nor store a session nobody asked for")

			// Everything the application may do with the tokens still works.
			assert.Equal(t, live, s.userinfo(access))
			if s.clientSecret != "" { // introspection requires a confidential client
				_, body := s.post(t, "/oauth/introspect", url.Values{"token": {access}})
				assert.Equal(t, true, body["active"], "%v", body)
			}
			w, access, third := s.refresh(t, second)
			require.Equal(t, http.StatusOK, w.Code, "refreshing again: %s", w.Body.String())
			assert.Equal(t, live, s.userinfo(access))

			// An agent can still act for the user with the refreshed token.
			agentID, agentSecret := newDelegationAgent(t, s.ts, "openid")
			exchange := func(subject string) int {
				return postTokenExchange(s.ts, s.router, url.Values{
					"grant_type":    {tokenExchangeGrant},
					"subject_token": {subject}, "subject_token_type": {accessTokenType},
					"actor_token": {agentAccessToken(t, s.ts, s.router, agentID, agentSecret)}, "actor_token_type": {accessTokenType},
					"resource": {"https://api.example.com/v1"},
				}, agentID, agentSecret).Code
			}
			assert.Equal(t, http.StatusOK, exchange(access), "token exchange")

			// Reuse detection: replaying a token from two rotations ago revokes
			// the live one, with its access token.
			w, _, _ = s.refresh(t, first)
			require.Equal(t, http.StatusBadRequest, w.Code)
			w, _, _ = s.refresh(t, third)
			assert.Equal(t, http.StatusBadRequest, w.Code, "the family is revoked")
			assert.Equal(t, http.StatusUnauthorized, s.userinfo(access))
			assert.Equal(t, http.StatusBadRequest, exchange(access), "a revoked grant seeds no delegation")

			// Revocation of a refreshed grant.
			_, first = s.signIn(t, "")
			w, access, last := s.refresh(t, first)
			require.Equal(t, http.StatusOK, w.Code)
			w, _ = s.post(t, "/oauth/revoke", url.Values{"token": {last}})
			require.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, http.StatusUnauthorized, s.userinfo(access))
			w, _, _ = s.refresh(t, last)
			assert.Equal(t, http.StatusBadRequest, w.Code)
		})
	}
}

// TestRefreshByTheServersOwnClient pins what the browser SDK relies on: its
// refresh rolls the browser session over. A resource-bound grant is not for this
// server, so it gets no session even there.
func TestRefreshByTheServersOwnClient(t *testing.T) {
	s := newRefreshSuite(t, getTestConfig())
	_, refreshToken := s.signIn(t, "")
	w, _, _ := s.refresh(t, refreshToken)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	value := sessionCookieValue(t, w)
	require.NotEmpty(t, value, "the browser session rolls over")
	req, _ := createContext(s.ts)
	gc, _ := gin.CreateTestContext(httptest.NewRecorder())
	gc.Request = req
	_, err := s.ts.TokenProvider.ValidateBrowserSession(gc, value)
	assert.NoError(t, err)

	const resource = "https://api.example.com"
	_, refreshToken = s.signIn(t, resource)
	w, access, _ := s.refresh(t, refreshToken)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Empty(t, sessionCookieValue(t, w), "a resource-bound refresh gets no session")
	claims, err := s.ts.TokenProvider.ParseJWTToken(access)
	require.NoError(t, err)
	assert.Equal(t, resource, claims["aud"])
}
