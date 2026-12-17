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

	"github.com/authorizerdev/authorizer/internal/constants"
)

// oidcStartWithNonce starts the OIDC broker flow and returns the upstream
// state and nonce and the binding cookies, without touching the mock IdP's
// nonce (parallel flows each set it just before their callback).
func oidcStartWithNonce(t *testing.T, r *gin.Engine, slug string) (string, string, string) {
	t.Helper()
	w := serveSSO(r, http.MethodGet, "/oauth/sso/"+slug+"/login?redirect_uri="+url.QueryEscape(orgSSOAppRedirect)+"&state=app-state", nil, "")
	require.Equal(t, http.StatusTemporaryRedirect, w.Code, w.Body.String())
	loc, err := url.Parse(w.Header().Get("Location"))
	require.NoError(t, err)
	return loc.Query().Get("state"), loc.Query().Get("nonce"), browserCookies(w)
}

// joinCookies merges the Cookie headers of several responses, as one browser
// holding all of them would send.
func joinCookies(headers ...string) string {
	parts := []string{}
	for _, h := range headers {
		if h != "" {
			parts = append(parts, h)
		}
	}
	return strings.Join(parts, "; ")
}

// Two org SSO logins started in two tabs of the same browser each complete:
// the second start must not overwrite the first one's browser binding. A
// callback still needs its own flow's binding.
func TestOrgSSOParallelTabsOIDC(t *testing.T) {
	cfg := getTestConfig()
	cfg.Env = constants.E2EEnv
	ts := initTestSetup(t, cfg)
	r := orgSSORouter(ts)
	idp := newMockOIDCIdP(t)
	_, slug := orgWithOIDC(t, ts, idp)
	idp.setPrincipal("tabs-"+uuid.NewString(), "tabs_"+uuid.NewString()[:8]+"@tenant-o.example")

	stateA, nonceA, cookiesA := oidcStartWithNonce(t, r, slug)
	stateB, nonceB, cookiesB := oidcStartWithNonce(t, r, slug)
	require.NotEqual(t, stateA, stateB)
	jar := joinCookies(cookiesA, cookiesB)

	callback := func(state, nonce, cookies string) *httptest.ResponseRecorder {
		idp.mu.Lock()
		idp.nonce = nonce
		idp.mu.Unlock()
		return oidcCallback(r, slug, state, cookies)
	}

	t.Run("binding of another tab is refused", func(t *testing.T) {
		w := callback(stateA, nonceA, cookiesB)
		assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), "invalid_state")
		assert.Empty(t, appSessionCookie(w))
	})
	t.Run("no binding is refused", func(t *testing.T) {
		w := callback(stateA, nonceA, "")
		assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), "invalid_state")
	})
	t.Run("both tabs complete", func(t *testing.T) {
		w := callback(stateA, nonceA, jar)
		require.Equal(t, http.StatusFound, w.Code, w.Body.String())
		assert.Equal(t, orgSSOAppRedirect+"?state=app-state", w.Header().Get("Location"))
		assert.NotEmpty(t, appSessionCookie(w))
		w = callback(stateB, nonceB, jar)
		require.Equal(t, http.StatusFound, w.Code, w.Body.String())
		assert.Equal(t, orgSSOAppRedirect+"?state=app-state", w.Header().Get("Location"))
		assert.NotEmpty(t, appSessionCookie(w))
	})
}

func TestOrgSSOParallelTabsSAML(t *testing.T) {
	ts := initTestSetup(t, getTestConfig())
	r := orgSSORouter(ts)
	_, slug, issuer, idp := orgWithSAML(t, ts, false)
	relayA, reqA, wA := samlLoginStart(t, r, slug)
	relayB, reqB, wB := samlLoginStart(t, r, slug)
	jar := joinCookies(browserCookies(wA), browserCookies(wB))
	email := "tabs_" + uuid.NewString()[:8] + "@tenant-a.example"
	sub := "tabs-" + uuid.NewString()

	acs := func(relay, reqID, cookies string) *httptest.ResponseRecorder {
		form := url.Values{}
		form.Set("SAMLResponse", idp.signedResponse(t, issuer, slug, sub, email, reqID))
		form.Set("RelayState", relay)
		return postSAMLACS(r, slug, form, cookies)
	}

	t.Run("binding of another tab is refused", func(t *testing.T) {
		w := acs(relayA, reqA, browserCookies(wB))
		assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), "invalid_state")
		assert.Empty(t, appSessionCookie(w))
	})
	t.Run("no binding is refused", func(t *testing.T) {
		w := acs(relayA, reqA, "")
		assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), "invalid_state")
	})
	t.Run("both tabs complete", func(t *testing.T) {
		w := acs(relayA, reqA, jar)
		require.Equal(t, http.StatusFound, w.Code, w.Body.String())
		assert.Equal(t, orgSSOAppRedirect+"?state=app-state", w.Header().Get("Location"))
		assert.NotEmpty(t, appSessionCookie(w))
		w = acs(relayB, reqB, jar)
		require.Equal(t, http.StatusFound, w.Code, w.Body.String())
		assert.NotEmpty(t, appSessionCookie(w))
	})
}
