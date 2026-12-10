package server

import (
	"net/http"
	"path"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/authorizerdev/authorizer/gen/openapi"
	"github.com/authorizerdev/authorizer/internal/http_handlers"
	"github.com/authorizerdev/authorizer/internal/utils"
)

// spaBuildCacheMiddleware sets cache headers for SPA build assets:
//   - the unhashed entry points the shell HTML loads by name → no-cache, so
//     browsers always pick up new chunk references after a deploy. Shared
//     across web/app and web/dashboard, whose Vite configs disagree on the
//     entry CSS filename: web/dashboard emits main.css, web/app emits
//     index.css (its assetFileNames names the CSS after the entry chunk,
//     "index", not a fixed "main") — both must be listed, or the app whose
//     name doesn't match falls into the immutable branch below and its CSS
//     gets cached for a year past any style fix.
//   - everything else (content-hashed chunks, immutable assets) → long-lived
//     immutable cache, since a content change produces a new filename.
func spaBuildCacheMiddleware() gin.HandlerFunc {
	noCacheEntryFiles := map[string]bool{
		"index.js":  true,
		"index.css": true,
		"main.css":  true,
	}
	return func(c *gin.Context) {
		base := path.Base(c.Request.URL.Path)
		if noCacheEntryFiles[base] {
			c.Header("Cache-Control", "no-cache, must-revalidate")
		} else {
			c.Header("Cache-Control", "public, max-age=31536000, immutable")
		}
		c.Next()
	}
}

// NewRouter creates new gin router
func (s *server) NewRouter() *gin.Engine {
	router := gin.New()
	// Restrict the set of proxies whose forwarded headers are honoured.
	// When TrustedProxies is empty/nil, gin trusts NO proxies and falls back
	// to RemoteAddr — preventing X-Forwarded-For spoofing for rate limiting,
	// audit logs, and CSRF same-origin comparisons.
	var trustedProxies []string
	if s.Dependencies.AppConfig != nil {
		trustedProxies = s.Dependencies.AppConfig.TrustedProxies
	}
	if err := router.SetTrustedProxies(trustedProxies); err != nil {
		s.Dependencies.Log.Warn().Err(err).Msg("failed to apply trusted proxies; falling back to gin defaults")
	}
	// utils.GetIP feeds the admin-secret lockout bucket and every audit event's
	// IPAddress, and it MUST resolve the client the same way the router just
	// did. Configuring the two independently is what allowed
	// GHSA-93hc-xq3w-xw87: the router trusted no proxies while GetIP read
	// X-Forwarded-For unconditionally, so the lockout bucketed on an
	// attacker-chosen label. Keep these two calls adjacent.
	if err := utils.SetTrustedProxies(trustedProxies); err != nil {
		s.Dependencies.Log.Warn().Err(err).Msg("failed to apply trusted proxies to client-IP resolution; forwarded headers will be ignored")
	}
	if len(trustedProxies) == 0 {
		// Loud because the failure mode is silent and expensive: a deployment
		// that IS behind a proxy but never set the flag attributes every
		// request to the proxy's address, so one attacker's failed admin
		// guesses fill the single shared bucket and lock out every operator.
		// The flag is already load-bearing for rate limiting, which keys on
		// gin's ClientIP — this makes client-IP resolution consistent with it
		// rather than newly dependent on it.
		s.Dependencies.Log.Warn().Msg("no --trusted-proxies configured: X-Forwarded-For and X-Real-Ip are IGNORED and the connection peer address is used as the client IP. If this server sits behind a reverse proxy or load balancer, set --trusted-proxies to its CIDR(s) — list every hop (CDN and load balancer both), or client IPs will be recorded as the outermost unlisted proxy")
	}
	router.Use(gin.Recovery())

	router.Use(s.Dependencies.HTTPProvider.SecurityHeadersMiddleware())
	router.Use(s.Dependencies.HTTPProvider.LoggerMiddleware())
	router.Use(s.Dependencies.HTTPProvider.MetricsMiddleware())
	router.Use(s.Dependencies.HTTPProvider.ContextMiddleware())
	router.Use(s.Dependencies.HTTPProvider.CORSMiddleware())
	router.Use(s.Dependencies.HTTPProvider.RateLimitMiddleware())
	router.Use(s.Dependencies.HTTPProvider.CSRFMiddleware())
	router.Use(s.Dependencies.HTTPProvider.ClientCheckMiddleware())

	router.GET("/", s.Dependencies.HTTPProvider.RootHandler())
	router.GET("/health", s.Dependencies.HTTPProvider.HealthHandler())
	router.GET("/healthz", s.Dependencies.HTTPProvider.HealthHandler())
	router.GET("/readyz", s.Dependencies.HTTPProvider.ReadyHandler())
	router.POST("/graphql", s.Dependencies.HTTPProvider.GraphqlHandler())
	router.GET("/playground", s.Dependencies.HTTPProvider.PlaygroundHandler())
	router.GET("/oauth_login/:oauth_provider", s.Dependencies.HTTPProvider.OAuthLoginHandler())
	router.GET("/oauth_callback/:oauth_provider", s.Dependencies.HTTPProvider.OAuthCallbackHandler())
	router.POST("/oauth_callback/:oauth_provider", s.Dependencies.HTTPProvider.OAuthCallbackHandler())
	// Per-organization enterprise OIDC SSO broker (Authorizer as Relying Party)
	router.GET("/oauth/sso/:org_slug/login", s.Dependencies.HTTPProvider.SSOLoginHandler())
	router.GET("/oauth/sso/:org_slug/callback", s.Dependencies.HTTPProvider.SSOCallbackHandler())
	// Confirmation of linking an org SSO identity to an existing account.
	router.POST("/oauth/sso/link", s.Dependencies.HTTPProvider.SSOLinkHandler())
	// Per-organization enterprise SAML 2.0 SSO (Authorizer as Service Provider)
	router.GET("/oauth/saml/:org_slug/metadata", s.Dependencies.HTTPProvider.SAMLMetadataHandler())
	router.GET("/oauth/saml/:org_slug/login", s.Dependencies.HTTPProvider.SAMLLoginHandler())
	router.POST("/oauth/saml/:org_slug/acs", s.Dependencies.HTTPProvider.SAMLACSHandler())
	// Per-organization enterprise SAML 2.0 SSO (Authorizer as Identity Provider):
	// serves IdP metadata, SP-initiated SSO (GET redirect / POST bindings), and
	// IdP-initiated SSO to a registered SP (/sso/:sp_id).
	router.GET("/saml/idp/:org_slug/metadata", s.Dependencies.HTTPProvider.SAMLIDPMetadataHandler())
	router.GET("/saml/idp/:org_slug/sso", s.Dependencies.HTTPProvider.SAMLIDPSSOHandler())
	router.POST("/saml/idp/:org_slug/sso", s.Dependencies.HTTPProvider.SAMLIDPSSOHandler())
	router.GET("/saml/idp/:org_slug/sso/:sp_id", s.Dependencies.HTTPProvider.SAMLIDPInitiatedHandler())
	router.GET("/verify_email", s.Dependencies.HTTPProvider.VerifyEmailHandler())
	// Public home-realm discovery: maps a login email's verified domain to the
	// owning org's SSO login URL (routing hint only; unauthenticated).
	router.GET("/api/v1/org-discovery", s.Dependencies.HTTPProvider.OrgDiscoveryHandler())
	// OPEN ID routes
	router.GET("/.well-known/openid-configuration", s.Dependencies.HTTPProvider.OpenIDConfigurationHandler())
	// RFC 8414 OAuth 2.0 Authorization Server Metadata. MCP clients probe this
	// path first; the OIDC discovery document already satisfies RFC 8414's MUSTs,
	// so serve the same handler as a thin alias (cheap interop win).
	router.GET("/.well-known/oauth-authorization-server", s.Dependencies.HTTPProvider.OpenIDConfigurationHandler())
	router.GET("/.well-known/jwks.json", s.Dependencies.HTTPProvider.JWKsHandler())
	// RFC 9728 OAuth 2.0 Protected Resource Metadata for the MCP surface.
	// Registered only when MCP is enabled — advertising a protected resource that
	// does not exist would send clients through a discovery chain ending in 404.
	//
	// ONE path, per RFC 9728 §3.1: the well-known segment is inserted between the
	// host and the resource identifier's PATH, so this URL is the one that denotes
	// "<url>/mcp". The bare /.well-known/oauth-protected-resource denotes the
	// origin instead, and §3.3 has clients reject a document whose `resource` does
	// not match the identifier they used — so serving it there as well would hand
	// strict clients a mismatch. Discovery reaches this URL through the
	// `WWW-Authenticate: Bearer resource_metadata="…"` header on /mcp's 401, which
	// §5.1 defines as the primary mechanism.
	if s.Dependencies.AppConfig != nil && s.Dependencies.AppConfig.MCPEnabled {
		router.GET("/.well-known/oauth-protected-resource/mcp",
			s.Dependencies.HTTPProvider.ProtectedResourceMetadataHandler())

		// The MCP surface itself. Any method, not just POST: an unauthenticated
		// GET must still receive the 401 challenge that starts discovery, and an
		// authenticated one is answered 405 by the transport (no SSE stream —
		// see mcp.Server.Handler). Registering POST alone would return gin's 404
		// instead, which tells a client nothing.
		//
		// Mounted on the main router deliberately, so it inherits CORS, security
		// headers, rate limiting, trusted-proxy handling, request logging and
		// metrics rather than re-implementing them behind a second listener.
		if s.Dependencies.MCPHandler != nil {
			router.Any("/mcp",
				s.Dependencies.HTTPProvider.MCPAuthMiddleware(),
				gin.WrapH(s.Dependencies.MCPHandler))
		}
	}
	// RFC 6749 §3.1 / OIDC Core §3.1.2.1: the authorization endpoint MUST
	// support GET and MAY support POST.
	router.GET("/authorize", s.Dependencies.HTTPProvider.AuthorizeHandler())
	router.POST("/authorize", s.Dependencies.HTTPProvider.AuthorizeHandler())
	// OIDC Core §5.3.1: the UserInfo Endpoint MUST support both GET and POST.
	router.GET("/userinfo", s.Dependencies.HTTPProvider.UserInfoHandler())
	router.POST("/userinfo", s.Dependencies.HTTPProvider.UserInfoHandler())
	router.GET("/logout", s.Dependencies.HTTPProvider.LogoutHandler())
	router.POST("/logout", s.Dependencies.HTTPProvider.LogoutHandler())
	router.POST("/oauth/token", s.Dependencies.HTTPProvider.TokenHandler())
	// Consent decision for a self-asserted (CIMD) client. Registered
	// unconditionally: the handler is only ever reached from a page this server
	// rendered, and a 400 for an unknown consent_id is a better answer than a
	// 404 that varies with configuration.
	router.POST("/authorize/consent", s.Dependencies.HTTPProvider.ConsentHandler())
	router.POST("/oauth/revoke", s.Dependencies.HTTPProvider.RevokeRefreshTokenHandler())
	router.POST("/oauth/introspect", s.Dependencies.HTTPProvider.IntrospectHandler())

	// OpenID CIBA (poll mode). Mounted only when enabled, like DCR: an
	// unconfigured deployment must not have the endpoints reachable, and
	// discovery advertises them under the same condition.
	if s.Dependencies.AppConfig != nil && s.Dependencies.AppConfig.EnableCIBA {
		router.POST("/oauth/bc-authorize", s.Dependencies.HTTPProvider.BackchannelAuthenticationHandler())
		router.GET("/oauth/bc-approve", s.Dependencies.HTTPProvider.CIBAApproveHandler())
		router.POST("/oauth/bc-approve", s.Dependencies.HTTPProvider.CIBAApproveHandler())
	}

	// RFC 7591 dynamic client registration. Mounted ONLY when enabled, which
	// matters more here than for a read-only endpoint: this one writes to the
	// registry without authenticating the caller, so an unconfigured deployment
	// must not have it reachable at all. `registration_endpoint` is advertised
	// under the same condition, so discovery and reality cannot disagree.
	if s.Dependencies.AppConfig != nil && s.Dependencies.AppConfig.EnableDynamicClientRegistration {
		router.POST("/oauth/register", s.Dependencies.HTTPProvider.RegisterClientHandler())
	}

	// Inbound SCIM 2.0 (per-org user provisioning). Its own route group with a
	// bearer-token auth middleware; the org is derived only from the token, so
	// there is no org segment in the path (design §4.4 H6). CSRF is exempted for
	// /scim/v2/ in the CSRF middleware (bearer-authenticated, cookieless).
	if s.Dependencies.ScimHandler != nil {
		s.Dependencies.ScimHandler.Register(router.Group("/scim/v2"))
	}

	// gRPC-gateway REST surface at /v1/*. Mounted only when the gRPC
	// server is configured. Shares all gin middleware (CORS, security
	// headers, rate limit, logging) automatically since the route group
	// inherits them from `router.Use(...)` above.
	if s.gatewayHandler != nil {
		// The gateway's routes are registered with their full /v1/... path
		// (driven by google.api.http annotations). Mount it as a catch-all
		// under /v1 so gin matches the prefix and hands the full request
		// path to grpc-gateway untouched.
		gw := gin.WrapH(s.gatewayHandler)
		router.Any("/v1/*path", gw)

		// OpenAPI spec — generated alongside the gRPC stubs by buf and
		// embedded into the binary (so it works regardless of cwd: tests,
		// containers, etc.). Path is intentionally separate from the
		// gateway mux so it doesn't fight a /v1/openapi.json gateway route.
		router.GET("/openapi.json", func(c *gin.Context) {
			c.Data(http.StatusOK, "application/json", openapi.Spec())
		})
	}

	// Template functions (json escaping for inline <script> blocks); shared
	// with the handler tests so they exercise the production escaping.
	router.SetFuncMap(http_handlers.TemplateFuncMap())
	router.LoadHTMLGlob("web/templates/*")
	// // login page app related routes.
	app := router.Group("/app")
	{
		app.Static("/favicon_io", "web/app/favicon_io")
		appBuild := app.Group("/build")
		appBuild.Use(spaBuildCacheMiddleware())
		appBuild.Static("", "web/app/build")
		app.GET("/", s.Dependencies.HTTPProvider.AppHandler())
		app.GET("/:page", s.Dependencies.HTTPProvider.AppHandler())
	}

	// // dashboard related routes
	dashboard := router.Group("/dashboard")
	{
		dashboard.Static("/favicon_io", "web/dashboard/favicon_io")
		dashboardBuild := dashboard.Group("/build")
		dashboardBuild.Use(spaBuildCacheMiddleware())
		dashboardBuild.Static("", "web/dashboard/build")
		dashboard.Static("/public", "web/dashboard/public")
		dashboard.GET("/", s.Dependencies.HTTPProvider.DashboardHandler())
		dashboard.GET("/:page", s.Dependencies.HTTPProvider.DashboardHandler())
	}

	// SPA fallback: any unmatched GET inside /app/ or /dashboard/ serves the
	// SPA shell so deep links and browser refresh on multi-segment routes
	// (e.g. /dashboard/authorization/resources) don't return 404. Static
	// routes (/build, /favicon_io, /public) and the explicit /, /:page
	// handlers above take precedence; this only catches the multi-segment
	// gap. Non-GET methods and other paths fall through to gin's default
	// 404 handler.
	dashboardHandler := s.Dependencies.HTTPProvider.DashboardHandler()
	appHandler := s.Dependencies.HTTPProvider.AppHandler()
	router.NoRoute(func(c *gin.Context) {
		if c.Request.Method != "GET" {
			c.AbortWithStatus(404)
			return
		}
		path := c.Request.URL.Path
		switch {
		case strings.HasPrefix(path, "/dashboard/"):
			dashboardHandler(c)
		case strings.HasPrefix(path, "/app/"):
			appHandler(c)
		default:
			c.AbortWithStatus(404)
		}
	})
	return router
}
