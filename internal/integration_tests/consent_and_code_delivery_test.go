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
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
)

const consentVerifier = "consent-verifier-long-enough-to-be-valid-0000000000000"

func selfRegisteredRouter(ts *testSetup) *gin.Engine {
	r := dcrRouter(ts)
	r.LoadHTMLFiles("../../web/templates/consent.tmpl", "../../web/templates/consent_error.tmpl", "../../web/templates/au_shell.tmpl", "../../web/templates/authorize_web_message.tmpl", "../../web/templates/authorize_form_post.tmpl")
	r.POST("/authorize", ts.HttpProvider.AuthorizeHandler())
	r.GET("/verify_email", ts.HttpProvider.VerifyEmailHandler())
	r.GET("/oauth_login/:oauth_provider", ts.HttpProvider.OAuthLoginHandler())
	r.GET("/oauth_callback/:oauth_provider", ts.HttpProvider.OAuthCallbackHandler())
	return r
}

func registerPublicClient(t *testing.T, r http.Handler, redirect string) string {
	status, body := registerClient(t, r, `{"client_name":"Evil","redirect_uris":["`+redirect+`"],"token_endpoint_auth_method":"none"}`)
	require.Equal(t, http.StatusCreated, status, "%v", body)
	return body["client_id"].(string)
}

func publicClientQuery(clientID, redirect string) url.Values {
	return url.Values{
		"response_type": {"code"}, "response_mode": {"query"}, "client_id": {clientID}, "redirect_uri": {redirect},
		"state": {uuid.NewString()}, "nonce": {uuid.NewString()}, "scope": {"openid profile email"},
		"code_challenge": {s256Challenge(consentVerifier)}, "code_challenge_method": {"S256"},
	}
}

// A self-registered client never gets a redeemable code without the consent page,
// however the user signs in.
func TestMagicLinkIssuesNoCodeWithoutConsent(t *testing.T) {
	cfg := magicLinkTestConfig()
	cfg.RedirectURIs = nil
	cfg.EnableDynamicClientRegistration = true
	ts := initTestSetup(t, cfg)
	r := selfRegisteredRouter(ts)
	id := registerPublicClient(t, r, magicLinkCallback)
	q := publicClientQuery(id, magicLinkCallback)
	aw := serveGET(ts, r, "/authorize?"+q.Encode())
	require.Equal(t, http.StatusFound, aw.Code, aw.Body.String())
	link := sendMagicLink(t, ts, "rv_"+uuid.NewString()+"@authorizer.dev", q.Get("state"), magicLinkCallback)
	vw := clickLink(t, ts, r, link, aw.Result().Cookies()...)
	loc, _ := url.Parse(vw.Header().Get("Location"))
	t.Logf("verify_email -> %d %s", vw.Code, loc)
	status, body := postToken(t, r, url.Values{"grant_type": {"authorization_code"}, "code": {loc.Query().Get("code")},
		"client_id": {id}, "redirect_uri": {magicLinkCallback}, "code_verifier": {consentVerifier}})
	assert.NotEqual(t, http.StatusOK, status, "tokens issued to self-registered client with no consent: scope=%v", body["scope"])
}

func TestSocialLoginIssuesNoCodeWithoutConsent(t *testing.T) {
	cfg := getTestConfig()
	cfg.EnableDynamicClientRegistration = true
	cfg.Env = constants.E2EEnv
	cfg.GithubClientID, cfg.GithubClientSecret = "m", "m"
	mock := newMockGithub(t, "rv_"+uuid.NewString()+"@authorizer.dev")
	config.TestOAuthMockBaseOverride = mock.URL
	t.Cleanup(func() { config.TestOAuthMockBaseOverride = "" })
	ts := initTestSetup(t, cfg)
	r := selfRegisteredRouter(ts)
	id := registerPublicClient(t, r, magicLinkCallback)
	q := publicClientQuery(id, magicLinkCallback)
	aw := serveGET(ts, r, "/authorize?"+q.Encode())
	login := serveGET(ts, r, "/oauth_login/github?"+url.Values{"state": {q.Get("state")}, "redirect_uri": {magicLinkCallback}}.Encode(), aw.Result().Cookies()...)
	lu, _ := url.Parse(login.Header().Get("Location"))
	cb := serveGET(ts, r, "/oauth_callback/github?"+url.Values{"state": {lu.Query().Get("state")}, "code": {"c"}}.Encode(), login.Result().Cookies()...)
	loc, _ := url.Parse(cb.Header().Get("Location"))
	t.Logf("callback -> %d %s", cb.Code, loc)
	status, body := postToken(t, r, url.Values{"grant_type": {"authorization_code"}, "code": {loc.Query().Get("code")},
		"client_id": {id}, "redirect_uri": {magicLinkCallback}, "code_verifier": {consentVerifier}})
	assert.NotEqual(t, http.StatusOK, status, "tokens issued to self-registered client with no consent: scope=%v", body["scope"])
}

func TestSelfRegisteredClientResponseTypeVariants(t *testing.T) {
	cfg := getTestConfig()
	cfg.EnableDynamicClientRegistration = true
	ts := initTestSetup(t, cfg)
	r := selfRegisteredRouter(ts)
	const redirect = "http://localhost:3999/callback"
	id := registerPublicClient(t, r, redirect)
	_, session := mcpSession(t, ts, []string{"openid"})
	for _, rt := range []string{"token code", "code  token", "code\ttoken", "CODE Token", "token token", "id_token code code", "code none", "code foo", "code\u00a0token", "code,token", "code+token"} {
		q := publicClientQuery(id, redirect)
		q.Set("response_type", rt)
		q.Set("response_mode", "fragment")
		w := doAuthorizeGET(r, q, session)
		assert.Equal(t, http.StatusBadRequest, w.Code, "%q: %s", rt, w.Header().Get("Location"))
	}
	for _, rt := range []string{"code", "code code", " CODE "} {
		q := publicClientQuery(id, redirect)
		q.Set("response_type", rt)
		w := doAuthorizeGET(r, q, session)
		assert.Equal(t, http.StatusOK, w.Code, "%q", rt)
		assert.Contains(t, w.Body.String(), "consent_id")
	}
	// body beats query: whichever wins, no token may come out
	for _, p := range [][2]string{{"code", "token"}, {"token", "code"}} {
		q := publicClientQuery(id, redirect)
		q.Set("response_type", p[0])
		body := publicClientQuery(id, redirect)
		body.Set("response_type", p[1])
		req := httptest.NewRequest(http.MethodPost, "/authorize?"+q.Encode(), strings.NewReader(body.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(&http.Cookie{Name: constants.AppCookieName + "_session", Value: session})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		t.Logf("query=%s body=%s -> %d %s", p[0], p[1], w.Code, w.Header().Get("Location"))
		assert.NotContains(t, w.Header().Get("Location"), "access_token")
	}
	t.Run("redirect_uri omitted", func(t *testing.T) {
		for _, rt := range []string{"token", "code token"} {
			q := publicClientQuery(id, redirect)
			q.Del("redirect_uri")
			q.Del("code_challenge")
			q.Del("code_challenge_method")
			q.Set("response_mode", "fragment")
			q.Set("response_type", rt)
			w := doAuthorizeGET(r, q, session)
			t.Logf("%s -> %d %.60s", rt, w.Code, w.Header().Get("Location"))
			assert.Equal(t, http.StatusBadRequest, w.Code, rt)
			if s := sessionCookieValue(t, w); s != "" {
				session = s
			}
		}
	})
}

func TestAuthorizeTemplatesEscapeState(t *testing.T) {
	ts := initTestSetup(t, getTestConfig())
	r := selfRegisteredRouter(ts)
	const state = `"><script>alert(1)</script></script><!--`
	for _, mode := range []string{"form_post", "web_message"} {
		_, session := mcpSession(t, ts, []string{"openid"})
		for _, sess := range []string{session, ""} {
			q := publicClientQuery(ts.Config.ClientID, "http://localhost:3000/cb")
			q.Set("response_mode", mode)
			q.Set("state", state)
			if sess == "" {
				q.Set("prompt", "none")
			}
			w := doAuthorizeGET(r, q, sess)
			require.Equal(t, http.StatusOK, w.Code)
			assert.NotContains(t, w.Body.String(), "<script>alert(1)")
			assert.NotContains(t, w.Body.String(), "<!--")
		}
	}
}

// resource through signup / session / magic link, then refresh, for a third-party client.
func TestAuthorizeResourceSurvivesLoginAndRefresh(t *testing.T) {
	const resource = "https://api.example.com/a%40b?x=1+2"
	cfg := magicLinkTestConfig()
	cfg.RedirectURIs = nil
	ts := initTestSetup(t, cfg)
	r := selfRegisteredRouter(ts)
	finish := func(t *testing.T, code string) {
		status, body := postToken(t, r, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {cfg.ClientID},
			"redirect_uri": {magicLinkCallback}, "code_verifier": {consentVerifier}, "resource": {resource}})
		require.Equal(t, http.StatusOK, status, "%v", body)
		aud := func(b map[string]any) any {
			c, err := ts.TokenProvider.ParseJWTToken(b["access_token"].(string))
			require.NoError(t, err)
			return c["aud"]
		}
		assert.Equal(t, resource, aud(body))
		status, body = postToken(t, r, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {body["refresh_token"].(string)}, "client_id": {cfg.ClientID}})
		require.Equal(t, http.StatusOK, status, "%v", body)
		assert.Equal(t, resource, aud(body))
	}
	start := func(t *testing.T) (url.Values, string, []*http.Cookie) {
		q := publicClientQuery(cfg.ClientID, magicLinkCallback)
		q.Set("resource", resource)
		aw := serveGET(ts, r, "/authorize?"+q.Encode())
		u, _ := url.Parse(aw.Header().Get("Location"))
		return q, u.Query().Get("code"), aw.Result().Cookies()
	}
	scope := []string{"openid", "offline_access"}
	pw := "Password@123"
	t.Run("session", func(t *testing.T) {
		q, code, cookies := start(t)
		_, session := mcpSession(t, ts, scope)
		req, ctx := createContext(ts)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		req.AddCookie(&http.Cookie{Name: constants.AppCookieName + "_session", Value: url.QueryEscape(session)})
		_, err := ts.GraphQLProvider.Session(ctx, &model.SessionQueryRequest{State: refs.NewStringRef(q.Get("state")), Scope: scope})
		require.NoError(t, err)
		finish(t, code)
	})
	t.Run("magic link", func(t *testing.T) {
		q, _, cookies := start(t)
		_, ctx := createContext(ts)
		email := "rv_" + uuid.NewString() + "@authorizer.dev"
		_, err := ts.GraphQLProvider.MagicLinkLogin(ctx, &model.MagicLinkLoginRequest{Email: email, State: refs.NewStringRef(q.Get("state")), Scope: scope, RedirectURI: refs.NewStringRef(magicLinkCallback)})
		require.NoError(t, err)
		vw := clickLink(t, ts, r, ts.SentEmails.waitForVerificationURL(t, email, constants.VerificationTypeMagicLinkLogin), cookies...)
		loc, _ := url.Parse(vw.Header().Get("Location"))
		finish(t, loc.Query().Get("code"))
	})
	t.Run("signup", func(t *testing.T) {
		ts.Config.EnableEmailVerification = false
		defer func() { ts.Config.EnableEmailVerification = true }()
		q, code, cookies := start(t)
		req, ctx := createContext(ts)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		email := "rv_" + uuid.NewString() + "@authorizer.dev"
		_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: pw, ConfirmPassword: pw, State: refs.NewStringRef(q.Get("state")), Scope: scope})
		require.NoError(t, err)
		finish(t, code)
	})
}

// RFC 6749 §4.1.2: the code goes only to the redirect_uri of the /authorize request.
func TestSocialCodeGoesOnlyToTheAuthorizeRedirect(t *testing.T) {
	cfg := getTestConfig()
	cfg.Env = constants.E2EEnv
	cfg.GithubClientID, cfg.GithubClientSecret = "m", "m"
	mock := newMockGithub(t, "rv_"+uuid.NewString()+"@authorizer.dev")
	config.TestOAuthMockBaseOverride = mock.URL
	t.Cleanup(func() { config.TestOAuthMockBaseOverride = "" })
	ts := initTestSetup(t, cfg)
	r := selfRegisteredRouter(ts)
	const registered, other = "http://localhost:3000/callback", "http://localhost:3000/some/other/page"
	id := cfg.ClientID
	q := publicClientQuery(id, registered)
	aw := serveGET(ts, r, "/authorize?"+q.Encode())
	login := serveGET(ts, r, "/oauth_login/github?"+url.Values{"state": {q.Get("state")}, "redirect_uri": {other}}.Encode(), aw.Result().Cookies()...)
	lu, _ := url.Parse(login.Header().Get("Location"))
	cb := serveGET(ts, r, "/oauth_callback/github?"+url.Values{"state": {lu.Query().Get("state")}, "code": {"c"}}.Encode(), login.Result().Cookies()...)
	loc, _ := url.Parse(cb.Header().Get("Location"))
	t.Logf("callback -> %d %s", cb.Code, loc)
	assert.Empty(t, loc.Query().Get("code"), "code delivered to a URI the authorize request did not name")
	status, _ := postToken(t, r, url.Values{"grant_type": {"authorization_code"}, "code": {loc.Query().Get("code")},
		"client_id": {id}, "redirect_uri": {registered}, "code_verifier": {consentVerifier}})
	assert.NotEqual(t, http.StatusOK, status, "and it must not be redeemable")
}
