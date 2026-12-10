package cookie

import (
	"net/http"
	"net/url"

	"github.com/gin-gonic/gin"
)

// SSOStateCookieName is the cookie binding an in-flight org SSO login (OIDC
// broker `state`, or SAML SP-initiated RelayState) to the browser that started
// it. Separate from the social-login state cookie so the two flows cannot
// overwrite each other's binding.
const SSOStateCookieName = "authorizer-sso-state"

// ssoStateCookieMaxAge bounds how long a half-finished SSO login stays
// resumable; it comfortably outlives the server-side flow entry.
const ssoStateCookieMaxAge = 15 * 60

// SetSSOState binds an in-flight org SSO login to the browser that started it.
//
// The server-side flow entry alone cannot do this: its key travels through the
// IdP, so the callback/ACS could only check that SOME browser started a flow,
// not that THIS one did. Without the binding, an attacker completes the IdP
// login as themselves and delivers the resulting callback URL (OIDC) or
// auto-posting form (SAML) to a victim, silently signing the victim into the
// attacker's account (login CSRF, RFC 9700 §4.7). Same defence as
// SetOAuthState for social login.
//
// See BuildSSOStateCookie for why SameSite differs from the session cookie.
func SetSSOState(gc *gin.Context, value string, appCookieSecure bool) {
	c := BuildSSOStateCookie(value, appCookieSecure)
	gc.SetSameSite(c.SameSite)
	gc.SetCookie(c.Name, c.Value, c.MaxAge, c.Path, c.Domain, c.Secure, c.HttpOnly)
}

// BuildSSOStateCookie returns the SSO binding cookie.
//
// The SAML ACS is reached by a cross-site, top-level POST from the IdP's
// auto-submitting form, and a SameSite=Lax cookie is NOT sent on that request.
// So:
//
//   - Secure (--app-cookie-secure=true, the default): SameSite=None; Secure.
//     Sent on the cross-site POST in every browser.
//   - Not Secure (plain-http development): browsers refuse SameSite=None
//     without Secure, so the attribute is omitted and the browser default
//     applies. Firefox and Safari then send it cross-site; Chromium treats it
//     as Lax but still sends a cookie WITHOUT an explicit SameSite on a
//     top-level cross-site POST within two minutes of it being set. A SAML
//     login on plain http that is slower than that, or a browser without that
//     allowance, fails closed with "login was not started in this browser"
//     and must simply be retried — the check itself is never skipped. Setups
//     where the IdP and Authorizer share a site (e.g. both on localhost) are
//     unaffected.
//
// The OIDC callback is a top-level GET redirect, for which either value works.
// The binding does not depend on SameSite for its security: an attacker cannot
// plant a cookie for this host in the victim's browser. Like the social-login
// cookie it deliberately ignores --app-cookie-same-site (Strict would withhold
// it on every IdP return) and is host-only.
func BuildSSOStateCookie(value string, appCookieSecure bool) *http.Cookie {
	sameSite := http.SameSiteDefaultMode
	if appCookieSecure {
		sameSite = http.SameSiteNoneMode
	}
	return &http.Cookie{
		Name:     SSOStateCookieName,
		Value:    value,
		MaxAge:   ssoStateCookieMaxAge,
		Path:     "/",
		Secure:   appCookieSecure,
		HttpOnly: true,
		SameSite: sameSite,
	}
}

// GetSSOState reads the SSO binding cookie off the request ("" when absent).
// Unescaped for the same reason as GetOAuthState: gin escapes on write.
func GetSSOState(gc *gin.Context) string {
	c, err := gc.Request.Cookie(SSOStateCookieName)
	if err != nil {
		return ""
	}
	decoded, err := url.QueryUnescape(c.Value)
	if err != nil {
		return ""
	}
	return decoded
}

// DeleteSSOState clears the binding once its flow has been consumed, so the
// same browser cannot replay it.
func DeleteSSOState(gc *gin.Context, appCookieSecure bool) {
	c := BuildSSOStateCookie("", appCookieSecure)
	c.MaxAge = -1
	gc.SetSameSite(c.SameSite)
	gc.SetCookie(c.Name, c.Value, c.MaxAge, c.Path, c.Domain, c.Secure, c.HttpOnly)
}
