package integration_tests

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
)

// TestAuthorizeResourceBindsEveryResponseType pins RFC 8707 for the response
// types that answer from /authorize directly: the access token's aud must be
// the requested resource, not the client, while the id_token's aud stays the
// client. Hybrid codes must carry the binding to /oauth/token too.
func TestAuthorizeResourceBindsEveryResponseType(t *testing.T) {
	const (
		resource = "https://api.example.com"
		redirect = "http://localhost:3000/callback"
		verifier = "resource-binding-verifier-long-enough-to-be-valid-00"
	)
	ts := initTestSetup(t, getTestConfig())

	authorize := func(t *testing.T, responseType, resource string) (http.Handler, url.Values) {
		t.Helper()
		router, sess := mcpSession(t, ts, []string{"openid"})
		q := url.Values{
			"client_id": {ts.Config.ClientID}, "response_type": {responseType}, "redirect_uri": {redirect},
			"state": {uuid.NewString()}, "nonce": {uuid.NewString()}, "response_mode": {"fragment"}, "scope": {"openid"},
		}
		if strings.Contains(responseType, "code") {
			q.Set("code_challenge", s256Challenge(verifier))
			q.Set("code_challenge_method", "S256")
		}
		if resource != "" {
			q.Set("resource", resource)
		}
		w := doAuthorizeGET(router, q, sess)
		require.Equal(t, http.StatusFound, w.Code, w.Body.String())
		_, fragment, _ := strings.Cut(w.Header().Get("Location"), "#")
		v, err := url.ParseQuery(fragment)
		require.NoError(t, err)
		return router, v
	}
	aud := func(t *testing.T, tok string) any {
		t.Helper()
		require.NotEmpty(t, tok)
		claims, err := ts.TokenProvider.ParseJWTToken(tok)
		require.NoError(t, err)
		return claims["aud"]
	}

	for _, tc := range []struct {
		responseType                string
		accessToken, idToken, coded bool
	}{
		{"token", true, false, false},
		{"id_token token", true, true, false},
		{"code token", true, false, true},
		{"code id_token", false, true, true},
		{"code id_token token", true, true, true},
	} {
		t.Run(tc.responseType, func(t *testing.T) {
			router, v := authorize(t, tc.responseType, resource)
			if tc.accessToken {
				assert.Equal(t, resource, aud(t, v.Get("access_token")), "access token must be bound to the resource")
			}
			if tc.idToken {
				assert.Equal(t, ts.Config.ClientID, aud(t, v.Get("id_token")), "id_token audience is the client")
			}
			if tc.coded {
				form := url.Values{
					"grant_type": {"authorization_code"}, "code": {v.Get("code")}, "client_id": {ts.Config.ClientID},
					"redirect_uri": {redirect}, "code_verifier": {verifier}, "resource": {resource},
				}
				status, body := postToken(t, router, form)
				require.Equal(t, http.StatusOK, status, "%v", body)
				assert.Equal(t, resource, aud(t, body["access_token"].(string)), "the code must carry the resource")

				_, v = authorize(t, tc.responseType, resource)
				form.Set("code", v.Get("code"))
				form.Set("resource", "https://other.example.com")
				status, body = postToken(t, router, form)
				assert.Equal(t, http.StatusBadRequest, status, "a different resource must be refused: %v", body)
			}
		})
		t.Run(tc.responseType+" without resource", func(t *testing.T) {
			_, v := authorize(t, tc.responseType, "")
			if tc.accessToken {
				assert.Equal(t, ts.Config.ClientID, aud(t, v.Get("access_token")))
			}
		})
	}
}

// TestSocialLoginNonResumeKeepsResource covers the deprecated social-login path
// that issues the /authorize code from the callback itself: the resource bound
// at /authorize must reach the code, or /oauth/token would mint an unbound token.
func TestSocialLoginNonResumeKeepsResource(t *testing.T) {
	const (
		resource = "https://api.example.com"
		verifier = "social-resource-verifier-long-enough-to-be-valid-000"
	)
	cfg := getTestConfig()
	cfg.Env = constants.E2EEnv // enables the test-only OAuth mock override
	cfg.GithubClientID = "mock-github-client"
	cfg.GithubClientSecret = "mock-github-secret"
	mock := newMockGithub(t, "social_resource_"+uuid.NewString()+"@authorizer.dev")
	config.TestOAuthMockBaseOverride = mock.URL
	t.Cleanup(func() { config.TestOAuthMockBaseOverride = "" })

	ts := initTestSetup(t, cfg)
	r := gin.New()
	r.GET("/authorize", ts.HttpProvider.AuthorizeHandler())
	r.POST("/oauth/token", ts.HttpProvider.TokenHandler())
	r.GET("/oauth_login/:oauth_provider", ts.HttpProvider.OAuthLoginHandler())
	r.GET("/oauth_callback/:oauth_provider", ts.HttpProvider.OAuthCallbackHandler())
	location := func(w *httptest.ResponseRecorder) url.Values {
		t.Helper()
		u, err := url.Parse(w.Header().Get("Location"))
		require.NoError(t, err)
		require.NotEmpty(t, w.Header().Get("Location"), w.Body.String())
		return u.Query()
	}

	state := uuid.NewString()
	aw := serveGET(ts, r, "/authorize?"+url.Values{
		"response_type": {"code"}, "response_mode": {"query"}, "client_id": {cfg.ClientID}, "redirect_uri": {magicLinkCallback},
		"state": {state}, "scope": {"openid"}, "resource": {resource},
		"code_challenge": {s256Challenge(verifier)}, "code_challenge_method": {"S256"},
	}.Encode())
	require.Equal(t, resource, location(aw).Get("resource"), "the login UI URL carries the resource")

	login := serveGET(ts, r, "/oauth_login/github?"+url.Values{
		"state": {state}, "redirect_uri": {magicLinkCallback},
	}.Encode(), aw.Result().Cookies()...)
	cb := serveGET(ts, r, "/oauth_callback/github?"+url.Values{
		"state": {location(login).Get("state")}, "code": {"mock-provider-code"},
	}.Encode(), login.Result().Cookies()...)
	code := location(cb).Get("code")
	require.NotEmpty(t, code)

	status, body := postToken(t, r, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "client_id": {cfg.ClientID},
		"redirect_uri": {magicLinkCallback}, "code_verifier": {verifier}, "resource": {resource},
	})
	require.Equal(t, http.StatusOK, status, "%v", body)
	claims, err := ts.TokenProvider.ParseJWTToken(body["access_token"].(string))
	require.NoError(t, err)
	assert.Equal(t, resource, claims["aud"])
}
