package cookie

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/authorizerdev/authorizer/internal/constants"
)

// authorizeBindingCookieMaxAge outlives the authorize state it binds (10
// minutes in the memory store) and the magic link that completes it is useless
// once that state has expired, so nothing is gained by keeping it longer.
const authorizeBindingCookieMaxAge = 15 * 60

// SetAuthorizeBinding binds an /authorize request that detours through the
// login UI to the browser that made it.
//
// Every way back from that detour takes a caller-supplied `state`, and whoever
// ran /authorize already holds that state's code (the login-UI URL carries it).
// Authenticating the USER (a password, a social callback checked against
// SetOAuthState, a magic link) says nothing about whether this is the browser
// that made the /authorize request, so every path that issues the pending code
// — /verify_email, /oauth_login→/oauth_callback, and the login/signup/session
// service methods — issues it only when this cookie's digest matches the one
// stored in the authorize state (codestate.Authorize.BoundToBrowser,
// GHSA-pfmh-jvpm-mfww).
//
// SameSite=Lax regardless of --app-cookie-same-site: the click arrives as a
// top-level cross-site GET navigation from a mail client or webmail, which Lax
// allows and Strict would withhold. Host-only for the same reasons as the OAuth
// state cookie: /authorize and /verify_email run on this exact host.
func SetAuthorizeBinding(gc *gin.Context, value string, appCookieSecure bool) {
	c := BuildAuthorizeBindingCookie(value, appCookieSecure)
	gc.SetSameSite(c.SameSite)
	gc.SetCookie(c.Name, c.Value, c.MaxAge, c.Path, c.Domain, c.Secure, c.HttpOnly)
}

// BuildAuthorizeBindingCookie returns the authorize-binding cookie.
func BuildAuthorizeBindingCookie(value string, appCookieSecure bool) *http.Cookie {
	return &http.Cookie{
		Name:     constants.AuthorizeBindingCookieName,
		Value:    value,
		MaxAge:   authorizeBindingCookieMaxAge,
		Path:     "/",
		Secure:   appCookieSecure,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	}
}

// GetAuthorizeBinding reads the authorize-binding cookie off the request, or
// "" when absent. The value is URL-safe, so no unescaping is needed.
func GetAuthorizeBinding(gc *gin.Context) string {
	return GetAuthorizeBindingFromRequest(gc.Request)
}

// GetAuthorizeBindingFromRequest is GetAuthorizeBinding for callers holding
// only the *http.Request (the service layer). Returns "" for a nil request.
func GetAuthorizeBindingFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	c, err := r.Cookie(constants.AuthorizeBindingCookieName)
	if err != nil {
		return ""
	}
	return c.Value
}

// DeleteAuthorizeBinding clears the binding once a code has been issued.
func DeleteAuthorizeBinding(gc *gin.Context, appCookieSecure bool) {
	c := BuildAuthorizeBindingCookie("", appCookieSecure)
	c.MaxAge = -1
	gc.SetSameSite(c.SameSite)
	gc.SetCookie(c.Name, c.Value, c.MaxAge, c.Path, c.Domain, c.Secure, c.HttpOnly)
}
