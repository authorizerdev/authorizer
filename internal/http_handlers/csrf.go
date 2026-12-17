package http_handlers

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/authorizerdev/authorizer/internal/parsers"
	"github.com/authorizerdev/authorizer/internal/validators"
)

// CSRFMiddleware protects against CSRF on state-changing requests
// (POST, PUT, PATCH, DELETE).
//
// Two layers of defence are required because either alone is bypassable:
//
//  1. Origin / Referer must be present and match a non-wildcard allowlist
//     entry, OR (when AllowedOrigins == ["*"]) match the request Host.
//     A wildcard CORS policy must NOT translate to "skip CSRF checks" — the
//     attacker controls the Origin header from a malicious page, so we
//     enforce same-origin in wildcard mode.
//
//  2. Either Content-Type: application/json or X-Requested-With must be
//     present. These are non-CORS-safelisted, so a browser cannot send
//     them cross-origin without a successful preflight, which the Origin
//     check above already covers.
//
// OAuth callback POST routes and the token endpoint are exempt because they
// either originate from provider redirects or use bearer credentials, not
// cookies, so CSRF is not applicable.
func (h *httpProvider) CSRFMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		method := c.Request.Method
		if method == "GET" || method == "HEAD" || method == "OPTIONS" {
			c.Next()
			return
		}

		// Exempt OAuth callback routes (provider POST redirects)
		if strings.HasPrefix(c.Request.URL.Path, "/oauth_callback/") {
			c.Next()
			return
		}

		// Exempt /oauth/token and /oauth/revoke (client credentials flow,
		// authenticated via bearer or client_secret, not cookies)
		if c.Request.URL.Path == "/oauth/token" || c.Request.URL.Path == "/oauth/revoke" || c.Request.URL.Path == "/oauth/introspect" {
			c.Next()
			return
		}

		// Exempt RFC 7591 dynamic client registration. The endpoint is
		// unauthenticated by design (RFC 7591 §5: the server "SHOULD allow
		// registration requests with no authorization"), so there is no ambient
		// credential for a cross-site request to abuse — which is the only thing
		// CSRF protection defends. The caller is a CLI or SDK making a
		// programmatic POST with no Origin or Referer, so the generic check
		// would reject every legitimate request and none of the illegitimate
		// ones. Abuse is bounded by the per-IP rate limiter and the registry
		// ceiling instead; see RegisterClientHandler.
		if c.Request.URL.Path == "/oauth/register" {
			c.Next()
			return
		}

		// Exempt the inbound SCIM 2.0 surface. SCIM requests are machine-to-
		// machine, authenticated by a per-org bearer token (never cookies), so
		// CSRF does not apply — same rationale as /oauth/token above.
		if strings.HasPrefix(c.Request.URL.Path, "/scim/v2/") {
			c.Next()
			return
		}

		// Exempt the consent form POST.
		//
		// This is NOT a hole, because the flow already carries a stronger
		// synchronizer token than the generic middleware would check. The form's
		// consent_id is a random UUID that exists only inside a page this server
		// rendered for one specific session; it is single-use, and
		// ConsentHandler additionally verifies the submitting session is the one
		// it was issued to. An attacker cannot forge a submission without first
		// reading a value they have no way to obtain — which is precisely the
		// property CSRF protection exists to create.
		//
		// The exemption is necessary rather than convenient: the generic check
		// demands `Content-Type: application/json` or `X-Requested-With`, and a
		// plain HTML form can send neither. The alternative would be to drive the
		// form with JavaScript, which would make consent — the one screen a user
		// must be able to read and trust — silently fail with JS disabled.
		//
		// Found by the e2e browser test; every unit-level test called the handler
		// directly and so never saw the middleware.
		if c.Request.URL.Path == "/authorize/consent" {
			c.Next()
			return
		}

		// Exempt the CIBA endpoints. /oauth/bc-authorize is a client-
		// authenticated machine endpoint, like /oauth/token. The approval form
		// POST carries a synchronizer token in the same way as the consent form
		// (a single-use id that exists only inside a page this server rendered,
		// bound to the session it was rendered for) and CIBAApproveHandler also
		// requires a same-origin Origin header.
		if c.Request.URL.Path == "/oauth/bc-authorize" || c.Request.URL.Path == "/oauth/bc-approve" {
			c.Next()
			return
		}

		// Exempt the org SSO link confirmation form (POST /oauth/sso/link), for
		// the same reason as the consent and CIBA approval forms: it is a plain
		// HTML form, so it can send neither header the generic check demands.
		// SSOLinkHandler carries its own synchronizer token: a single-use
		// form_token that exists only in the page this server rendered, bound
		// to the pending login it was issued for, and it also requires a
		// same-origin Origin header.
		if c.Request.URL.Path == "/oauth/sso/link" {
			c.Next()
			return
		}

		// Exempt the MCP surface. Same rationale, and it holds structurally
		// rather than by convention: MCPAuthMiddleware authenticates only a
		// bearer token whose audience names this MCP server, the interceptor
		// behind it accepts nothing else (no cookie, no admin secret), and the
		// bridge to that interceptor forwards only the Authorization header. A
		// cookie riding along on a cross-site request therefore cannot
		// authenticate anything here, which is exactly the condition CSRF
		// protection exists to create.
		if c.Request.URL.Path == "/mcp" {
			c.Next()
			return
		}

		// Exempt POST /userinfo (OIDC Core §5.3.1 requires the UserInfo
		// endpoint to accept POST). Authenticated via a bearer access token,
		// not cookies, so CSRF does not apply — same rationale as
		// /oauth/token above.
		if c.Request.URL.Path == "/userinfo" {
			c.Next()
			return
		}

		// Exempt POST /authorize (RFC 6749 §3.1 / OIDC Core §3.1.2.1 require
		// the authorization endpoint to accept POST). This endpoint is
		// reached via top-level navigation/form-submit from arbitrary
		// third-party RPs — the request is not cookie-authenticated the way
		// GraphQL/admin mutations are (an existing session cookie is only
		// consulted to skip re-login; anonymous requests are the common
		// case), so CSRF does not apply.
		if c.Request.URL.Path == "/authorize" {
			c.Next()
			return
		}

		// Exempt the SAML ACS endpoint (POST /oauth/saml/:org_slug/acs). The
		// SAML POST binding delivers the assertion via an auto-submitting form
		// from the IdP's origin — a legitimate cross-origin POST that Origin
		// allow-listing would always reject. The handler protects itself with
		// XML signature validation, InResponseTo binding, and the assertion
		// replay cache — same rationale as /oauth_callback/ above.
		if strings.HasPrefix(c.Request.URL.Path, "/oauth/saml/") &&
			strings.HasSuffix(c.Request.URL.Path, "/acs") {
			c.Next()
			return
		}

		// The logout confirmation page (logout_confirm.tmpl) is a plain HTML
		// form, so it can send neither header the check below demands, and its
		// "Sign out" button was refused on every click. Let it through only
		// when the Origin header (not the Referer fallback) names this server
		// itself: browsers set Origin on every form POST, and a page on any
		// other origin, an allow-listed one included, still cannot sign a
		// visitor out. It runs before the allow-list check because this
		// server's own origin need not be on --allowed-origins.
		if c.Request.URL.Path == "/logout" && sameOrigin(c.Request.Header.Get("Origin"), parsers.GetHost(c)) {
			c.Next()
			return
		}

		// === Origin / Referer enforcement ===
		// Browsers always send Origin on cross-origin POST. A missing
		// Origin header on a state-changing request is suspicious and
		// indicates either a same-origin tool or an attacker; require at
		// least Referer as a fallback.
		origin := c.Request.Header.Get("Origin")
		if origin == "" {
			// Try to derive an origin from the Referer header
			if ref := c.Request.Header.Get("Referer"); ref != "" {
				if u, err := url.Parse(ref); err == nil && u.Scheme != "" && u.Host != "" {
					origin = u.Scheme + "://" + u.Host
				}
			}
		}
		if origin == "" {
			c.JSON(http.StatusForbidden, gin.H{
				"error":             "csrf_validation_failed",
				"error_description": "Origin or Referer header is required for state-changing requests",
			})
			c.Abort()
			return
		}

		if !csrfOriginAllowed(origin, c.Request, h.Config.AllowedOrigins) {
			c.JSON(http.StatusForbidden, gin.H{
				"error":             "csrf_validation_failed",
				"error_description": "Origin not allowed",
			})
			c.Abort()
			return
		}

		// === Custom-header enforcement ===
		// Require Content-Type: application/json or X-Requested-With.
		// Browsers cannot set these cross-origin without preflight.
		contentType := c.Request.Header.Get("Content-Type")
		xRequestedWith := c.Request.Header.Get("X-Requested-With")
		if !strings.Contains(contentType, "application/json") && xRequestedWith == "" {
			c.JSON(http.StatusForbidden, gin.H{
				"error":             "csrf_validation_failed",
				"error_description": "State-changing requests must include Content-Type: application/json or X-Requested-With header",
			})
			c.Abort()
			return
		}

		c.Next()
	}
}

// csrfOriginAllowed enforces a stricter rule than CORS: when AllowedOrigins
// is the wildcard ["*"], state-changing requests must come from the same
// origin as the server (matching Host). Wildcard CORS does NOT mean wildcard
// CSRF — the attacker controls the Origin header from a malicious page.
func csrfOriginAllowed(origin string, r *http.Request, allowedOrigins []string) bool {
	// Wildcard mode: require same-origin
	if isWildcardOrigins(allowedOrigins) {
		// Compare scheme://host[:port] of origin to the request's own host
		u, err := url.Parse(origin)
		if err != nil || u.Host == "" {
			return false
		}
		// Trust the Host header for same-origin comparison. SetTrustedProxies
		// (handled separately) ensures Host has not been spoofed via XFF.
		return strings.EqualFold(u.Host, r.Host)
	}
	// Explicit allowlist: defer to existing matcher
	return validators.IsValidOrigin(origin, allowedOrigins)
}

func isWildcardOrigins(allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	for _, o := range allowed {
		// validators.IsWildcardOrigin, not o == "*": pflag does not trim the
		// elements of a comma-separated flag, so --allowed-origins
		// "https://app.acme.com, *" yields " *". A raw comparison called that
		// NOT a wildcard while validators called it one, so CORS took the
		// explicit-allowlist branch and reflected any origin back with
		// Access-Control-Allow-Credentials — the exact pairing this file exists
		// to prevent. One shared predicate, one answer.
		if validators.IsWildcardOrigin(o) {
			return true
		}
	}
	return false
}
