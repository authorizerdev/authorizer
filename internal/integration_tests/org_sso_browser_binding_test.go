package integration_tests

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/cookie"
)

// Org SSO logins are bound to the browser that started them: the OIDC callback
// and the SP-initiated SAML ACS require the SSO state cookie set at login start
// (login CSRF, RFC 9700 §4.7). A mismatch is refused without consuming the
// pending flow, so the legitimate browser can still finish.

// ssoStateCookie is the binding cookie for the flow keyed by state, carrying
// value (normally the state itself).
func ssoStateCookie(state, value string) string {
	return cookie.SSOStateCookieName(state) + "=" + value
}

func TestOrgSSOOIDCCallbackRequiresInitiatingBrowser(t *testing.T) {
	cfg := getTestConfig()
	cfg.Env = constants.E2EEnv
	ts := initTestSetup(t, cfg)
	idp := newMockOIDCIdP(t)
	_, slug := orgWithOIDC(t, ts, idp)
	r := orgSSORouter(ts)
	idp.setPrincipal("oidc-binding-"+uuid.NewString(), "binding_"+uuid.NewString()[:8]+"@tenant-o.example")

	state, lw := oidcLoginStart(t, r, idp, slug)
	require.Equal(t, state, setCookieValue(lw, cookie.SSOStateCookieName(state)), "login start binds the flow to this browser")
	assert.NotContains(t, setCookieHeader(lw, cookie.SSOStateCookieName(state)), "SameSite", "plain http: browser-default SameSite")

	for name, cookieHeader := range map[string]string{
		"another browser (no cookie)":    "",
		"another flow's binding cookie":  ssoStateCookie("some-other-state", "some-other-state"),
		"wrong value under this name":    ssoStateCookie(state, "some-other-state"),
		"empty binding cookie":           ssoStateCookie(state, ""),
		"cookie of a different instance": "authorizer-oauth-state=" + state,
	} {
		t.Run(name, func(t *testing.T) {
			w := oidcCallback(r, slug, state, cookieHeader)
			assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), "invalid_state")
			assert.Empty(t, appSessionCookie(w), "no session may be issued to a browser that did not start the login")
		})
	}

	// The refused attempts did not burn the flow: the initiating browser still
	// completes it, and its binding cookie is cleared.
	w := oidcCallback(r, slug, state, browserCookies(lw))
	require.Equal(t, http.StatusFound, w.Code, w.Body.String())
	assert.NotEmpty(t, appSessionCookie(w))
	assert.Empty(t, setCookieValue(w, cookie.SSOStateCookieName(state)))
	assert.Contains(t, setCookieHeader(w, cookie.SSOStateCookieName(state)), "Max-Age=0")

	// Replay of the spent state, even with the binding cookie re-supplied.
	w = oidcCallback(r, slug, state, ssoStateCookie(state, state))
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Empty(t, appSessionCookie(w))
}

func TestOrgSSOSAMLACSRequiresInitiatingBrowser(t *testing.T) {
	ts := initTestSetup(t, getTestConfig())
	_, slug, issuer, idp := orgWithSAML(t, ts, false)
	r := orgSSORouter(ts)
	sub := "saml-binding-" + uuid.NewString()
	email := "binding_" + uuid.NewString()[:8] + "@tenant-a.example"

	relayState, requestID, lw := samlLoginStart(t, r, slug)
	require.Equal(t, relayState, setCookieValue(lw, cookie.SSOStateCookieName(relayState)))
	form := url.Values{}
	form.Set("SAMLResponse", idp.signedResponse(t, issuer, slug, sub, email, requestID))
	form.Set("RelayState", relayState)

	for name, cookieHeader := range map[string]string{
		"another browser (no cookie)":   "",
		"another flow's binding cookie": ssoStateCookie("some-other-relay-state", "some-other-relay-state"),
		"wrong value under this name":   ssoStateCookie(relayState, "some-other-relay-state"),
	} {
		t.Run(name, func(t *testing.T) {
			w := postSAMLACS(r, slug, form, cookieHeader)
			assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), "invalid_state")
			assert.Empty(t, appSessionCookie(w))
		})
	}

	w := postSAMLACS(r, slug, form, browserCookies(lw))
	require.Equal(t, http.StatusFound, w.Code, w.Body.String())
	assert.NotEmpty(t, appSessionCookie(w))
	assert.Contains(t, setCookieHeader(w, cookie.SSOStateCookieName(relayState)), "Max-Age=0")

	// Replay: the pending request is spent; the response then counts as
	// IdP-initiated, which this connection does not allow.
	w = postSAMLACS(r, slug, form, ssoStateCookie(relayState, relayState))
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Empty(t, appSessionCookie(w))
}

// With Secure cookies the binding must be SameSite=None: the SAML ACS is a
// cross-site POST from the IdP, on which a Lax cookie is not sent.
func TestOrgSSOBindingCookieSecureIsSameSiteNone(t *testing.T) {
	cfg := getTestConfig()
	cfg.Env = constants.E2EEnv
	cfg.AppCookieSecure = true
	ts := initTestSetup(t, cfg)
	r := orgSSORouter(ts)

	_, samlSlug, _, _ := orgWithSAML(t, ts, false)
	relayState, _, lw := samlLoginStart(t, r, samlSlug)
	idp := newMockOIDCIdP(t)
	_, oidcSlug := orgWithOIDC(t, ts, idp)
	state, ow := oidcLoginStart(t, r, idp, oidcSlug)

	for _, h := range []string{setCookieHeader(lw, cookie.SSOStateCookieName(relayState)), setCookieHeader(ow, cookie.SSOStateCookieName(state))} {
		require.NotEmpty(t, h)
		assert.Contains(t, h, "SameSite=None")
		assert.Contains(t, h, "Secure")
		assert.Contains(t, h, "HttpOnly")
		assert.False(t, strings.Contains(strings.ToLower(h), "domain="), "host-only")
	}
}

// IdP-initiated SAML (connection opt-in) has no login start in the browser and
// therefore no binding; it keeps working, with or without an IdP-supplied
// RelayState that is not one of ours.
func TestOrgSSOSAMLIdPInitiatedUnaffectedByBinding(t *testing.T) {
	ts := initTestSetup(t, getTestConfig())
	_, slug, issuer, idp := orgWithSAML(t, ts, true)
	r := orgSSORouter(ts)

	w := samlIdPInitiatedLogin(t, r, idp, issuer, slug, "idp-init-"+uuid.NewString(), "idpinit_"+uuid.NewString()[:8]+"@tenant-a.example")
	require.Equal(t, http.StatusFound, w.Code, w.Body.String())
	assert.NotEmpty(t, appSessionCookie(w))

	form := url.Values{}
	form.Set("SAMLResponse", idp.signedResponse(t, issuer, slug, "idp-init-rs-"+uuid.NewString(), "idpinit_rs_"+uuid.NewString()[:8]+"@tenant-a.example", ""))
	form.Set("RelayState", "https://app.example/landing")
	form.Set("redirect_uri", orgSSOAppRedirect)
	w = postSAMLACS(r, slug, form, "")
	require.Equal(t, http.StatusFound, w.Code, w.Body.String())
	assert.NotEmpty(t, appSessionCookie(w))

	// But a response solicited by a request of ours cannot be replayed into
	// another browser through the IdP-initiated path.
	relayState, requestID, _ := samlLoginStart(t, r, slug)
	form = url.Values{}
	form.Set("SAMLResponse", idp.signedResponse(t, issuer, slug, "solicited-"+uuid.NewString(), "solicited_"+uuid.NewString()[:8]+"@tenant-a.example", requestID))
	form.Set("redirect_uri", orgSSOAppRedirect)
	for _, rs := range []string{"", relayState} {
		form.Set("RelayState", rs)
		w = postSAMLACS(r, slug, form, "")
		assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		assert.Empty(t, appSessionCookie(w))
	}
}
