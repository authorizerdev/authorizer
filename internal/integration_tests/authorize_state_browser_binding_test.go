package integration_tests

import (
	"net/http"
	"net/http/httptest"
	"net/url"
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

// TestAuthorizeCodeIssuedOnlyToInitiatingBrowser pins GHSA-pfmh-jvpm-mfww: an
// /authorize request started in the ATTACKER's browser must not have its
// pre-generated code activated by a login the VICTIM completes in another
// browser. The attacker holds the code (the /app URL /authorize returns
// carries it) and the PKCE verifier, so an activated code is the victim's
// tokens.
func TestAuthorizeCodeIssuedOnlyToInitiatingBrowser(t *testing.T) {
	cfg := getTestConfig()
	cfg.Env = constants.E2EEnv // enables the test-only OAuth mock override
	cfg.GithubClientID = "mock-github-client"
	cfg.GithubClientSecret = "mock-github-secret"
	cfg.AllowedOrigins = []string{"http://localhost:3000"}
	// Exact redirect URIs for the deployment's client: the attack does not
	// depend on an attacker-observable path, the initiator already holds C.
	cfg.RedirectURIs = []string{magicLinkCallback}

	victimEmail := "pfmh_victim_" + uuid.NewString() + "@authorizer.dev"
	mock := newMockGithub(t, victimEmail)
	config.TestOAuthMockBaseOverride = mock.URL
	t.Cleanup(func() { config.TestOAuthMockBaseOverride = "" })

	ts := initTestSetup(t, cfg)
	host := testAuthorizerHost(ts)

	r := gin.New()
	r.GET("/authorize", ts.HttpProvider.AuthorizeHandler())
	r.POST("/oauth/token", ts.HttpProvider.TokenHandler())
	r.GET("/oauth_login/:oauth_provider", ts.HttpProvider.OAuthLoginHandler())
	r.GET("/oauth_callback/:oauth_provider", ts.HttpProvider.OAuthCallbackHandler())

	get := func(target string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("X-Authorizer-URL", host)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		r.ServeHTTP(w, req)
		return w
	}
	cookieNamed := func(w *httptest.ResponseRecorder, name string) *http.Cookie {
		for _, c := range w.Result().Cookies() {
			if c.Name == name && c.Value != "" {
				return c
			}
		}
		return nil
	}

	const verifier = "pfmh-attacker-verifier-long-enough-to-be-valid-00000"

	t.Run("social login via oauth_callback (non-resume path)", func(t *testing.T) {
		// 1. Attacker, in their own browser, starts /authorize with their PKCE.
		flow := startAuthorize(t, ts, r, verifier)
		require.NotEmpty(t, flow.LoginUICode, "the initiator already sees the pre-minted code")

		// 2. Victim's browser (NO attacker cookies) follows the crafted link.
		login := get("/oauth_login/github?" + url.Values{
			"state":        {flow.State},
			"redirect_uri": {magicLinkCallback}, // the legitimate app callback
		}.Encode())
		require.Equal(t, http.StatusTemporaryRedirect, login.Code, login.Body.String())
		idp, err := url.Parse(login.Header().Get("Location"))
		require.NoError(t, err)
		victimStateCookie := cookieNamed(login, constants.OAuthStateCookieName)
		require.NotNil(t, victimStateCookie)

		// 3. Victim completes the (mock) GitHub login; callback in victim's browser.
		cb := get("/oauth_callback/github?"+url.Values{
			"state": {idp.Query().Get("state")},
			"code":  {"mock-provider-code"},
		}.Encode(), victimStateCookie)
		require.Equal(t, http.StatusFound, cb.Code, cb.Body.String())
		loc, err := url.Parse(cb.Header().Get("Location"))
		require.NoError(t, err)
		t.Logf("callback Location: %s", loc)
		deliveredCode := loc.Query().Get("code")
		if deliveredCode != "" {
			assert.Equal(t, flow.LoginUICode, deliveredCode)
		}

		// 4. Attacker redeems the code they already held — no victim cookie.
		status, body := redeemCode(ts, r, flow.LoginUICode, verifier, magicLinkCallback)
		t.Logf("redeem status=%d body=%v", status, body)
		assert.NotEqual(t, http.StatusOK, status, "attacker redeemed the victim's social-login code")
		assert.Empty(t, deliveredCode, "callback delivered a code to a browser that did not run /authorize")
	})

	t.Run("GraphQL login with the attacker's state", func(t *testing.T) {
		email := "pfmh_pw_" + uuid.NewString() + "@authorizer.dev"
		password := "Password@123"
		_, ctx := createContext(ts)
		_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{
			Email: &email, Password: password, ConfirmPassword: password,
		})
		require.NoError(t, err)

		flow := startAuthorize(t, ts, r, verifier)

		// Victim logs in on /app opened from the attacker's link (state=S), in
		// a browser that holds no binding cookie.
		_, ctx = createContext(ts)
		_, err = ts.GraphQLProvider.Login(ctx, &model.LoginRequest{
			Email: &email, Password: password, State: refs.NewStringRef(flow.State),
		})
		require.NoError(t, err)

		status, body := redeemCode(ts, r, flow.LoginUICode, verifier, magicLinkCallback)
		t.Logf("redeem status=%d body=%v", status, body)
		if status == http.StatusOK {
			idTok, _ := body["id_token"].(string)
			t.Logf("attacker got id_token for victim (len=%d)", len(idTok))
		}
		assert.NotEqual(t, http.StatusOK, status, "attacker redeemed the code activated by the victim's GraphQL login")
	})

	t.Run("legit: same browser, social login non-resume path still gets a redeemable code", func(t *testing.T) {
		flow := startAuthorize(t, ts, r, verifier)
		login := get("/oauth_login/github?"+url.Values{
			"state":        {flow.State},
			"redirect_uri": {magicLinkCallback},
		}.Encode(), flow.Cookies...)
		require.Equal(t, http.StatusTemporaryRedirect, login.Code, login.Body.String())
		idp, err := url.Parse(login.Header().Get("Location"))
		require.NoError(t, err)
		// Callback presents ONLY the oauth state cookie (as an Apple
		// cross-site form_post would: the Lax binding cookie is withheld).
		cb := get("/oauth_callback/github?"+url.Values{
			"state": {idp.Query().Get("state")},
			"code":  {"mock-provider-code"},
		}.Encode(), cookieNamed(login, constants.OAuthStateCookieName))
		require.Equal(t, http.StatusFound, cb.Code, cb.Body.String())
		loc, err := url.Parse(cb.Header().Get("Location"))
		require.NoError(t, err)
		require.Equal(t, flow.LoginUICode, loc.Query().Get("code"))
		status, body := redeemCode(ts, r, loc.Query().Get("code"), verifier, magicLinkCallback)
		assert.Equal(t, http.StatusOK, status, "%v", body)
	})

	t.Run("legit: same browser, GraphQL login still binds the code", func(t *testing.T) {
		email := "pfmh_pw_ok_" + uuid.NewString() + "@authorizer.dev"
		password := "Password@123"
		_, ctx := createContext(ts)
		_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{
			Email: &email, Password: password, ConfirmPassword: password,
		})
		require.NoError(t, err)
		flow := startAuthorize(t, ts, r, verifier)
		req, ctx := createContext(ts)
		for _, c := range flow.Cookies {
			req.AddCookie(c)
		}
		_, err = ts.GraphQLProvider.Login(ctx, &model.LoginRequest{
			Email: &email, Password: password, State: refs.NewStringRef(flow.State),
		})
		require.NoError(t, err)
		status, body := redeemCode(ts, r, flow.LoginUICode, verifier, magicLinkCallback)
		assert.Equal(t, http.StatusOK, status, "%v", body)
	})
}
