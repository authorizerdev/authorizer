package http_handlers

// Per-organization enterprise OIDC SSO — Authorizer acting as the Relying Party
// (broker). An org configures its upstream OIDC IdP (e.g. Okta, Entra, Google) as a
// sso_oidc TrustedIssuer row; its users log in through that IdP and Authorizer
// JIT-provisions them and issues a normal Authorizer session.
//
// SECURITY MODEL (design §4.4 / §5.2):
//   - PKCE (S256), unguessable `state`, and `nonce` are sent to the upstream and
//     verified on return. `state` is single-use (GetAndRemoveState) — CSRF/replay
//     — and bound to the initiating browser by the SSO state cookie (login CSRF).
//   - Mix-up defense (G3 / RFC 9207): the returned ID token's `iss` MUST equal the
//     issuer the dispatching connection discovered (stored in the per-state flow);
//     an `iss` query parameter, when present, must match too. A response bound to
//     a different connection is rejected.
//   - The ID token is verified against the upstream JWKS (SSRF-hardened fetch),
//     `aud` == our upstream client_id, `nonce` bound, `exp` valid, asymmetric alg.
//   - JIT provisioning is namespaced by (org_id, issuer, sub) via FederatedIdentity
//     — an email that merely collides with an existing account is NEVER linked
//     (account-takeover defense); such a collision is rejected fail-closed.
//   - All upstream fetches (discovery, JWKS, token exchange) use
//     validators.SafeHTTPClient (host-pinned, redirect-refused, size-capped).
//
// ponytail: SAML SP (kind=sso_saml) is intentionally NOT here — its signature-
// wrapping (XSW) validation ships in a separate PR for a focused security review.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	goredis "github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"

	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v4"

	"github.com/authorizerdev/authorizer/internal/asyncutil"
	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/cookie"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/metrics"
	"github.com/authorizerdev/authorizer/internal/parsers"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/service"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/token"
	"github.com/authorizerdev/authorizer/internal/utils"
	"github.com/authorizerdev/authorizer/internal/validators"
)

const (
	// ssoFlowPrefix namespaces the per-state broker flow entry in the shared store.
	// SetState applies the store's short OAuth-state TTL, so the flow expires if
	// the callback never arrives.
	ssoFlowPrefix = "sso_flow:"
	// ssoHTTPTimeout caps a single upstream fetch (discovery/JWKS/token).
	ssoHTTPTimeout = 10 * time.Second
	// ssoMaxRespBytes caps a response body read from an issuer-controlled endpoint.
	ssoMaxRespBytes = 1 << 20 // 1 MiB
	// ssoClockSkew tolerates minor clock drift on the upstream ID token exp/iat.
	ssoClockSkew = 60 * time.Second
)

// ssoAllowedAlgs is the asymmetric ID-token signature allow-list (RFC 8725 §3.1);
// alg:none and every symmetric (HS*) algorithm are absent by construction.
var ssoAllowedAlgs = []string{
	"RS256", "RS384", "RS512",
	"PS256", "PS384", "PS512",
	"ES256", "ES384", "ES512",
}

// ssoFlowState is the per-state broker context, stored single-use in the shared
// store between login and callback. It pins the connection the response must come
// from (ExpectedIssuer) so a mixed-up response is rejected (G3).
type ssoFlowState struct {
	ConnID         string `json:"conn_id"`
	OrgID          string `json:"org_id"`
	OrgSlug        string `json:"org_slug"`
	ExpectedIssuer string `json:"issuer"`
	TokenEndpoint  string `json:"token_endpoint"`
	JWKSURI        string `json:"jwks_uri"`
	CodeVerifier   string `json:"code_verifier"`
	Nonce          string `json:"nonce"`
	CallbackURI    string `json:"callback_uri"`
	AppRedirect    string `json:"app_redirect"`
	AppState       string `json:"app_state"`
}

// oidcDiscovery is the subset of the upstream discovery document we consume.
type oidcDiscovery struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
}

// SSOLoginHandler starts a per-org OIDC broker login: it resolves the org's
// sso_oidc connection, discovers the upstream endpoints, and redirects the
// browser to the upstream /authorize with PKCE + state + nonce.
func (h *httpProvider) SSOLoginHandler() gin.HandlerFunc {
	log := h.Log.With().Str("func", "SSOLoginHandler").Logger()
	return func(c *gin.Context) {
		slug := strings.TrimSpace(c.Param("org_slug"))
		appRedirect := strings.TrimSpace(c.Query("redirect_uri"))
		appState := strings.TrimSpace(c.Query("state"))
		hostname := parsers.GetHost(c)

		if appRedirect == "" || !validators.IsValidRedirectURI(appRedirect, h.Config.AllowedOrigins, hostname) {
			log.Debug().Msg("invalid or missing redirect_uri")
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request", "error_description": "invalid redirect_uri"})
			return
		}
		if h.MemoryStoreProvider == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "internal server error"})
			return
		}

		conn, ok := h.resolveActiveOIDCConnection(c, slug, &log)
		if !ok {
			return
		}

		disc, err := h.fetchOIDCDiscovery(c.Request.Context(), conn.IssuerURL)
		if err != nil {
			log.Debug().Err(err).Msg("failed to fetch upstream OIDC discovery")
			c.JSON(http.StatusBadGateway, gin.H{"error": "sso_upstream_error", "error_description": "could not reach the identity provider"})
			return
		}

		verifier, err := randURLString(64)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "internal server error"})
			return
		}
		state, err := randURLString(32)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "internal server error"})
			return
		}
		nonce, err := randURLString(32)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "internal server error"})
			return
		}
		challenge := pkceS256(verifier)

		callbackURI := strings.TrimSpace(conn.SSORedirectURI)
		if callbackURI == "" {
			callbackURI = strings.TrimRight(hostname, "/") + "/oauth/sso/" + url.PathEscape(slug) + "/callback"
		}

		flow := ssoFlowState{
			ConnID:         conn.ID,
			OrgID:          conn.OrgID,
			OrgSlug:        slug,
			ExpectedIssuer: disc.Issuer,
			TokenEndpoint:  disc.TokenEndpoint,
			JWKSURI:        disc.JWKSURI,
			CodeVerifier:   verifier,
			Nonce:          nonce,
			CallbackURI:    callbackURI,
			AppRedirect:    appRedirect,
			AppState:       appState,
		}
		flowJSON, err := json.Marshal(flow)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "internal server error"})
			return
		}
		if err := h.MemoryStoreProvider.SetState(ssoFlowPrefix+state, string(flowJSON)); err != nil {
			log.Debug().Err(err).Msg("failed to persist sso flow state")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "internal server error"})
			return
		}
		// Bind the flow to this browser; the callback requires it back.
		cookie.SetSSOState(c, state, h.Config.AppCookieSecure)

		scopes := strings.TrimSpace(conn.SSOScopes)
		if scopes == "" {
			scopes = "openid profile email"
		}
		q := url.Values{}
		q.Set("response_type", "code")
		q.Set("client_id", conn.SSOClientID)
		q.Set("redirect_uri", callbackURI)
		q.Set("scope", scopes)
		q.Set("state", state)
		q.Set("nonce", nonce)
		q.Set("code_challenge", challenge)
		q.Set("code_challenge_method", "S256")
		sep := "?"
		if strings.Contains(disc.AuthorizationEndpoint, "?") {
			sep = "&"
		}
		authURL := disc.AuthorizationEndpoint + sep + q.Encode()

		metrics.RecordAuthEvent(metrics.EventOAuthLogin, metrics.StatusSuccess)
		h.AuditProvider.LogEvent(audit.Event{
			Action:       constants.AuditSSOLoginInitiatedEvent,
			ActorType:    constants.AuditActorTypeUser,
			ResourceType: constants.AuditResourceTypeSession,
			Metadata:     slug,
			IPAddress:    utils.GetIP(c.Request),
			UserAgent:    utils.GetUserAgent(c.Request),
		})
		c.Redirect(http.StatusTemporaryRedirect, authURL)
	}
}

// SSOCallbackHandler completes the broker flow: single-use state lookup, code
// exchange, ID-token verification (incl. mix-up defense), JIT provisioning, and
// Authorizer session issuance.
func (h *httpProvider) SSOCallbackHandler() gin.HandlerFunc {
	log := h.Log.With().Str("func", "SSOCallbackHandler").Logger()
	return func(c *gin.Context) {
		ctx := c.Request.Context()
		slug := strings.TrimSpace(c.Param("org_slug"))
		state := strings.TrimSpace(c.Query("state"))
		if state == "" || h.MemoryStoreProvider == nil {
			h.ssoFail(c, &log, slug, "invalid_state", "missing or invalid state")
			return
		}
		// Prove the browser finishing this flow is the one that started it (login
		// CSRF, RFC 9700 §4.7) — the state alone only proves SOME browser did.
		// Checked BEFORE the state is consumed, so a forged callback cannot burn
		// a legitimate pending login; and a mismatch leaves this browser's own
		// binding cookie in place for the same reason.
		if subtle.ConstantTimeCompare([]byte(cookie.GetSSOState(c, state)), []byte(state)) != 1 {
			// Not the slug: nothing has matched it to an organization yet, so as a
			// metric label it would let anyone create series without limit.
			metrics.RecordSecurityEvent("sso_state_not_bound", "oidc")
			h.ssoFail(c, &log, slug, "invalid_state", "login was not started in this browser")
			return
		}
		cookie.DeleteSSOState(c, state, h.Config.AppCookieSecure)
		// Single-use: atomically fetch and delete. A replayed callback finds nothing.
		raw, err := h.MemoryStoreProvider.GetAndRemoveState(ssoFlowPrefix + state)
		if err != nil && !errors.Is(err, goredis.Nil) {
			log.Debug().Err(err).Msg("failed to read sso flow state")
		}
		if strings.TrimSpace(raw) == "" {
			h.ssoFail(c, &log, slug, "invalid_state", "unknown or expired state")
			return
		}
		var flow ssoFlowState
		if err := json.Unmarshal([]byte(raw), &flow); err != nil {
			h.ssoFail(c, &log, slug, "invalid_state", "corrupt state")
			return
		}
		// Bind the callback route to the flow that dispatched it.
		if flow.OrgSlug != slug {
			h.ssoFail(c, &log, slug, "invalid_state", "state/route mismatch")
			return
		}
		// Mix-up defense (RFC 9207): if the IdP echoed an `iss`, it MUST match the
		// issuer the dispatching connection discovered.
		if issParam := strings.TrimSpace(c.Query("iss")); issParam != "" && issParam != flow.ExpectedIssuer {
			metrics.RecordSecurityEvent("sso_mixup_iss_mismatch", slug)
			h.ssoFail(c, &log, slug, "invalid_issuer", "issuer mismatch")
			return
		}
		if upstreamErr := strings.TrimSpace(c.Query("error")); upstreamErr != "" {
			log.Debug().Str("upstream_error", upstreamErr).Msg("upstream idp returned an error")
			h.ssoFail(c, &log, slug, "sso_upstream_error", "identity provider returned an error")
			return
		}
		code := strings.TrimSpace(c.Query("code"))
		if code == "" {
			h.ssoFail(c, &log, slug, "invalid_request", "missing code")
			return
		}

		conn, err := h.StorageProvider.GetTrustedIssuerByID(ctx, flow.ConnID)
		if err != nil || conn == nil || conn.EffectiveKind() != constants.TrustKindSSOOIDC || !conn.IsActive {
			h.ssoFail(c, &log, slug, "sso_not_configured", "connection unavailable")
			return
		}
		// SSOLoginHandler checked org.Enabled at dispatch time (resolveActiveOIDCConnection),
		// but the state TTL window (~30-90s) gives an admin time to disable the org
		// before the callback lands. Re-check here so an in-flight login into a
		// just-disabled org cannot complete.
		org, err := h.StorageProvider.GetOrganizationByID(ctx, conn.OrgID)
		if err != nil || org == nil || !org.Enabled {
			log.Debug().Err(err).Str("org", slug).Msg("organization disabled or missing since login was initiated")
			h.ssoFail(c, &log, slug, "sso_not_configured", "organization disabled")
			return
		}
		secret, err := crypto.DecryptAES(h.Config.ClientSecret, conn.SSOClientSecretEnc)
		if err != nil {
			log.Debug().Err(err).Msg("failed to decrypt upstream client secret")
			h.ssoFail(c, &log, slug, "sso_config_error", "connection misconfigured")
			return
		}

		idToken, err := h.exchangeSSOCode(ctx, flow, conn.SSOClientID, secret, code)
		if err != nil {
			log.Debug().Err(err).Msg("upstream code exchange failed")
			h.ssoFail(c, &log, slug, "sso_exchange_failed", "code exchange failed")
			return
		}
		claims, err := h.verifySSOIDToken(ctx, &flow, conn, idToken)
		if err != nil {
			log.Debug().Err(err).Msg("upstream id_token verification failed")
			metrics.RecordSecurityEvent("sso_id_token_invalid", slug)
			h.ssoFail(c, &log, slug, "sso_id_token_invalid", "id token verification failed")
			return
		}

		user, isSignUp, err := h.jitProvisionSSOUser(ctx, &flow, claims)
		if err != nil {
			var collision *ssoEmailCollisionError
			if errors.As(err, &collision) && h.offerSSOLink(c, collision.existing, claimString(claims, "email"), ssoPendingLink{
				Protocol:      ssoLinkProtocolOIDC,
				ConnID:        conn.ID,
				OrgID:         flow.OrgID,
				OrgSlug:       flow.OrgSlug,
				Issuer:        flow.ExpectedIssuer,
				Subject:       strings.TrimSpace(claimString(claims, "sub")),
				UpstreamNonce: flow.Nonce,
				AppRedirect:   flow.AppRedirect,
				AppState:      flow.AppState,
			}) {
				return
			}
			log.Debug().Err(err).Msg("sso JIT provisioning rejected")
			h.ssoFail(c, &log, slug, "sso_provisioning_failed", publicErrorMessage(&log, err))
			return
		}

		roles := h.ssoSessionRoles(ctx, flow.OrgID, user)
		withheld, err := h.applySSOMFAGate(c, flow.AppRedirect, flow.AppState, user, service.SSOMFALogin{
			Roles:       roles,
			IsSignUp:    isSignUp,
			AuditAction: constants.AuditSSOCallbackSuccessEvent,
			OrgSlug:     flow.OrgSlug,
		})
		if err != nil {
			log.Debug().Err(err).Msg("MFA gate rejected sso login")
			h.ssoFail(c, &log, slug, "sso_mfa_failed", publicErrorMessage(&log, err))
			return
		}
		if withheld {
			return
		}

		if err := h.issueSSOSession(c, &flow, user, roles, isSignUp); err != nil {
			log.Debug().Err(err).Msg("failed to issue session")
			h.ssoFail(c, &log, slug, "sso_session_failed", "could not establish session")
			return
		}
	}
}

// resolveActiveOIDCConnection looks up the org by slug and its active sso_oidc
// connection, writing an error response and returning ok=false on any failure.
func (h *httpProvider) resolveActiveOIDCConnection(c *gin.Context, slug string, log *zerolog.Logger) (*schemas.TrustedIssuer, bool) {
	ctx := c.Request.Context()
	if slug == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request", "error_description": "missing organization"})
		return nil, false
	}
	org, err := h.StorageProvider.GetOrganizationByName(ctx, slug)
	if err != nil || org == nil {
		log.Debug().Err(err).Str("org", slug).Msg("organization not found")
		c.JSON(http.StatusNotFound, gin.H{"error": "sso_not_configured", "error_description": "unknown organization"})
		return nil, false
	}
	if !org.Enabled {
		c.JSON(http.StatusForbidden, gin.H{"error": "sso_not_configured", "error_description": "organization disabled"})
		return nil, false
	}
	conn, err := h.StorageProvider.GetTrustedIssuerByOrgIDAndKind(ctx, org.ID, constants.TrustKindSSOOIDC)
	if err != nil || conn == nil || !conn.IsActive {
		log.Debug().Err(err).Str("org", slug).Msg("no active OIDC connection for org")
		c.JSON(http.StatusNotFound, gin.H{"error": "sso_not_configured", "error_description": "SSO is not configured for this organization"})
		return nil, false
	}
	return conn, true
}

// fetchOIDCDiscovery SSRF-hardened fetches the upstream OpenID configuration.
func (h *httpProvider) fetchOIDCDiscovery(ctx context.Context, issuerURL string) (*oidcDiscovery, error) {
	discoveryURL := strings.TrimRight(issuerURL, "/") + "/.well-known/openid-configuration"
	body, err := ssoSafeGet(ctx, discoveryURL, h.Config.Env == constants.E2EEnv)
	if err != nil {
		return nil, err
	}
	var disc oidcDiscovery
	if err := json.Unmarshal(body, &disc); err != nil {
		return nil, fmt.Errorf("malformed discovery document: %w", err)
	}
	if disc.Issuer == "" || disc.AuthorizationEndpoint == "" || disc.TokenEndpoint == "" || disc.JWKSURI == "" {
		return nil, fmt.Errorf("discovery document missing required fields")
	}
	return &disc, nil
}

// exchangeSSOCode exchanges the authorization code at the upstream token endpoint
// (SSRF-hardened POST) and returns the raw id_token string.
func (h *httpProvider) exchangeSSOCode(ctx context.Context, flow ssoFlowState, clientID, clientSecret, code string) (string, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", flow.CallbackURI)
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("code_verifier", flow.CodeVerifier)

	client, err := ssoHTTPClient(ctx, flow.TokenEndpoint, ssoHTTPTimeout, h.Config.Env == constants.E2EEnv)
	if err != nil {
		return "", err
	}
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, flow.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, ssoMaxRespBytes))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token endpoint returned status %d", resp.StatusCode)
	}
	var tr struct {
		IDToken string `json:"id_token"`
	}
	if err := json.Unmarshal(body, &tr); err != nil {
		return "", fmt.Errorf("malformed token response: %w", err)
	}
	if strings.TrimSpace(tr.IDToken) == "" {
		return "", fmt.Errorf("token response has no id_token")
	}
	return tr.IDToken, nil
}

// verifySSOIDToken fetches the upstream JWKS (SSRF-hardened) then verifies the
// ID token via verifyIDTokenAgainstJWKS.
func (h *httpProvider) verifySSOIDToken(ctx context.Context, flow *ssoFlowState, conn *schemas.TrustedIssuer, rawIDToken string) (jwt.MapClaims, error) {
	jwks, err := h.fetchSSOJWKS(ctx, flow.JWKSURI)
	if err != nil {
		return nil, err
	}
	claims, vk, err := verifyIDTokenKey(flow, conn, rawIDToken, jwks)
	if err != nil {
		return nil, err
	}
	noteWeakSSOKey(h.Log, conn, vk)
	return claims, nil
}

// ssoVerifiedKey is the key an upstream ID token's signature was verified with.
type ssoVerifiedKey struct {
	alg, kid string
	key      interface{}
}

// weakSSOKeyWarned holds the connection|key-class pairs already warned about
// (e.g. "conn-id|RSA-2048"), so a weak upstream key is logged once per process
// rather than on every login. Keyed by the connection and the key's class,
// never by the token's kid: an org admin controls the connection's identity
// provider, and keying by kid would let it grow this set (and the log) on
// every login.
var weakSSOKeyWarned sync.Map

// noteWeakSSOKey counts an ID token verified with a key below current guidance
// (RSA under 3072 bits, P-256), and logs the connection's key once. The token
// is still accepted.
func noteWeakSSOKey(log *zerolog.Logger, conn *schemas.TrustedIssuer, vk ssoVerifiedKey) {
	weak := crypto.WeakJWSKey(vk.key)
	if weak == "" {
		return
	}
	metrics.RecordWeakSignatureVerification("sso_id_token", vk.alg)
	if _, seen := weakSSOKeyWarned.LoadOrStore(conn.ID+"|"+weak, struct{}{}); !seen {
		log.Warn().Str("connection_id", conn.ID).Str("issuer", conn.IssuerURL).Str("kid", crypto.TruncateForLog(vk.kid)).Str("alg", vk.alg).Str("key", weak).
			Msg("SSO connection's identity provider signs ID tokens with a key below current guidance (RSA-3072 or P-384 in NSA's CNSA 1.0 suite). It is still accepted. Ask the provider to rotate to a stronger key.")
	}
}

// verifyIDTokenAgainstJWKS is the pure (no-network) ID-token verifier: asymmetric
// signature against jwks, iss == the flow's expected issuer (mix-up defense),
// aud contains our client_id, nonce bound, exp valid, asymmetric alg only. Kept
// separate from the network fetch so it can be unit-tested exhaustively.
func verifyIDTokenAgainstJWKS(flow *ssoFlowState, conn *schemas.TrustedIssuer, rawIDToken string, jwks *jose.JSONWebKeySet) (jwt.MapClaims, error) {
	claims, _, err := verifyIDTokenKey(flow, conn, rawIDToken, jwks)
	return claims, err
}

// verifyIDTokenKey is verifyIDTokenAgainstJWKS that also reports the key the
// signature was verified with.
func verifyIDTokenKey(flow *ssoFlowState, conn *schemas.TrustedIssuer, rawIDToken string, jwks *jose.JSONWebKeySet) (jwt.MapClaims, ssoVerifiedKey, error) {
	var vk ssoVerifiedKey
	// Enforce the alg allow-list on the header before verifying (defence in depth).
	unverified := jwt.MapClaims{}
	parsed, _, err := jwt.NewParser().ParseUnverified(rawIDToken, unverified)
	if err != nil {
		return nil, vk, fmt.Errorf("unparseable id_token: %w", err)
	}
	headerAlg, _ := parsed.Header["alg"].(string)
	if !ssoIsAllowedAlg(headerAlg) {
		return nil, vk, fmt.Errorf("disallowed id_token alg %q", headerAlg)
	}

	keyfunc := func(t *jwt.Token) (interface{}, error) {
		if !ssoIsAllowedAlg(t.Method.Alg()) {
			return nil, fmt.Errorf("disallowed alg %q", t.Method.Alg())
		}
		kid, _ := t.Header["kid"].(string)
		if kid != "" {
			keys := jwks.Key(kid)
			if len(keys) == 0 {
				return nil, fmt.Errorf("no JWKS key for kid %q", kid)
			}
			return keys[0].Key, nil
		}
		if len(jwks.Keys) != 1 {
			return nil, fmt.Errorf("id_token has no kid and JWKS is not single-key")
		}
		return jwks.Keys[0].Key, nil
	}

	claims := jwt.MapClaims{}
	recordKey := func(t *jwt.Token) (interface{}, error) {
		k, err := keyfunc(t)
		vk.key = k
		return k, err
	}
	verified, err := jwt.NewParser(jwt.WithValidMethods(ssoAllowedAlgs), jwt.WithoutClaimsValidation()).ParseWithClaims(rawIDToken, claims, recordKey)
	if err != nil {
		return nil, vk, fmt.Errorf("signature validation failed: %w", err)
	}
	vk.alg = verified.Method.Alg()
	vk.kid, _ = verified.Header["kid"].(string)

	// iss MUST equal the issuer discovered by the dispatching connection (G3).
	iss, _ := claims["iss"].(string)
	if strings.TrimSpace(iss) == "" || iss != flow.ExpectedIssuer {
		return nil, vk, fmt.Errorf("id_token iss does not match the connection issuer")
	}
	// aud MUST contain our upstream client_id.
	if !ssoAudienceContains(claims["aud"], conn.SSOClientID) {
		return nil, vk, fmt.Errorf("id_token aud does not contain our client_id")
	}
	// OIDC Core §3.1.3.7 step 4: when aud is multi-valued, azp MUST be present and
	// equal our client_id (defends against a token minted for another RP that also
	// lists us in aud).
	if ssoAudMultiValued(claims["aud"]) {
		if azp, _ := claims["azp"].(string); azp != conn.SSOClientID {
			return nil, vk, fmt.Errorf("id_token azp missing or mismatched for a multi-audience token")
		}
	}
	// nonce MUST match the one we sent.
	if n, _ := claims["nonce"].(string); n != flow.Nonce {
		return nil, vk, fmt.Errorf("id_token nonce mismatch")
	}
	// exp present and valid (with skew); iat not absurdly in the future.
	now := time.Now()
	exp, ok := ssoClaimInt64(claims, "exp")
	if !ok || now.Unix() > exp+int64(ssoClockSkew.Seconds()) {
		return nil, vk, fmt.Errorf("id_token is expired or missing exp")
	}
	if iat, ok := ssoClaimInt64(claims, "iat"); ok && iat > now.Unix()+int64(ssoClockSkew.Seconds()) {
		return nil, vk, fmt.Errorf("id_token iat is in the future")
	}
	return claims, vk, nil
}

// fetchSSOJWKS SSRF-hardened fetches and parses the upstream JWKS.
func (h *httpProvider) fetchSSOJWKS(ctx context.Context, jwksURI string) (*jose.JSONWebKeySet, error) {
	body, err := ssoSafeGet(ctx, jwksURI, h.Config.Env == constants.E2EEnv)
	if err != nil {
		return nil, err
	}
	var set jose.JSONWebKeySet
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, fmt.Errorf("malformed JWKS: %w", err)
	}
	if len(set.Keys) == 0 {
		return nil, fmt.Errorf("JWKS contains no keys")
	}
	return &set, nil
}

// jitProvisionSSOUser maps ID-token claims to an Authorizer user, namespaced by
// (org_id, issuer, sub). Returns (user, isSignUp, error).
//
// SECURITY (account-takeover): a returning federated principal is found ONLY via
// the (org_id, issuer, sub) FederatedIdentity row. A first-time principal whose
// email collides with ANY existing account is rejected fail-closed — it is never
// silently linked to that account.
func (h *httpProvider) jitProvisionSSOUser(ctx context.Context, flow *ssoFlowState, claims jwt.MapClaims) (*schemas.User, bool, error) {
	sub, _ := claims["sub"].(string)
	profile := federatedProfile{
		Email:         strings.TrimSpace(claimString(claims, "email")),
		EmailVerified: emailVerifiedClaim(claims),
		GivenName:     claimString(claims, "given_name"),
		FamilyName:    claimString(claims, "family_name"),
		Nickname:      claimString(claims, "name"),
		Picture:       claimString(claims, "picture"),
	}
	return h.jitProvisionFederatedUser(ctx, flow.OrgID, flow.ExpectedIssuer, sub, profile)
}

// federatedProfile carries the optional profile attributes extracted from an
// upstream identity (OIDC ID-token claims or SAML assertion attributes) for JIT
// provisioning. The subject (federated identity) is passed separately.
type federatedProfile struct {
	Email         string
	EmailVerified bool
	GivenName     string
	FamilyName    string
	Nickname      string
	Picture       string
}

// jitProvisionFederatedUser is the shared JIT provisioning core for BOTH the
// OIDC broker and the SAML SP. Federated principals are namespaced by
// (orgID, issuer, subject); the security-critical invariants live here so the
// two brokers cannot drift apart:
//
//   - a returning principal is resolved ONLY via the (orgID, issuer, subject)
//     FederatedIdentity row;
//   - a first-time principal whose email collides with ANY existing account is
//     rejected fail-closed — never silently linked (account-takeover defense);
//   - a partial provisioning (user created, federated-identity insert failed) is
//     rolled back by deleting the orphaned user so a retry is clean;
//   - a new account's email is marked verified only when the upstream attests
//     it AND its domain is one of this org's verified domains
//     (emailDomainVerifiedByOrg).
func (h *httpProvider) jitProvisionFederatedUser(ctx context.Context, orgID, issuer, subject string, profile federatedProfile) (*schemas.User, bool, error) {
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return nil, false, fmt.Errorf("missing subject")
	}

	// Returning principal?
	if fi, err := h.StorageProvider.GetFederatedIdentity(ctx, orgID, issuer, subject); err == nil && fi != nil {
		user, err := h.StorageProvider.GetUserByID(ctx, fi.UserID)
		if err != nil || user == nil {
			return nil, false, fmt.Errorf("federated identity references an unknown user")
		}
		if user.RevokedTimestamp != nil {
			return nil, false, fmt.Errorf("user access has been revoked")
		}
		// RevokedTimestamp is no longer sufficient on its own. A SCIM deprovision
		// scoped to ONE organization deliberately leaves the global row untouched
		// when the user is still active elsewhere, so a returning principal whose
		// membership of THIS org was deprovisioned would otherwise log straight
		// back in here and be issued a fresh session for it — carrying this org's
		// group-derived roles. The membership is the authority for org access.
		membership, mErr := h.StorageProvider.GetOrgMembership(ctx, orgID, user.ID)
		if mErr != nil || !membership.Active() {
			return nil, false, fmt.Errorf("user is not an active member of this organization")
		}
		return user, false, nil
	}

	if !h.Config.EnableSignup {
		return nil, false, fmt.Errorf("signup is disabled for this instance")
	}

	email := strings.TrimSpace(profile.Email)
	// Account-takeover defense: never link to an existing account by email.
	// The caller may offer the account's owner an explicit link instead
	// (offerSSOLink); the typed error carries the account for that.
	if email != "" {
		if existing, err := h.StorageProvider.GetUserByEmail(ctx, email); err == nil && existing != nil {
			return nil, false, &ssoEmailCollisionError{existing: existing}
		}
	}

	now := time.Now().Unix()
	user := &schemas.User{
		SignupMethods: constants.AuthRecipeMethodSSO,
		Roles:         strings.Join(h.Config.DefaultRoles, ","),
	}
	if email != "" {
		user.Email = refs.NewStringRef(email)
		// The IdP's own attestation is necessary but not sufficient. An org's
		// IdP is configured by that org's admin and can assert ANY address, so
		// it is trusted to vouch only for addresses in a domain THIS org has
		// verified. Anything else is provisioned unverified: the login still
		// succeeds, but the account is not a verified identity for that
		// address, so it cannot be presented as one to relying apps or be
		// picked up by a later social login for the same address.
		if profile.EmailVerified && h.emailDomainVerifiedByOrg(ctx, orgID, email) {
			user.EmailVerifiedAt = &now
		}
	}
	if profile.GivenName != "" {
		user.GivenName = refs.NewStringRef(profile.GivenName)
	}
	if profile.FamilyName != "" {
		user.FamilyName = refs.NewStringRef(profile.FamilyName)
	}
	if profile.Nickname != "" {
		user.Nickname = refs.NewStringRef(profile.Nickname)
	}
	if profile.Picture != "" {
		user.Picture = refs.NewStringRef(profile.Picture)
	}

	user, err := h.StorageProvider.AddUser(ctx, user)
	if err != nil {
		return nil, false, fmt.Errorf("failed to provision user")
	}
	if _, err := h.StorageProvider.AddFederatedIdentity(ctx, &schemas.FederatedIdentity{
		OrgID:   orgID,
		Issuer:  issuer,
		Subject: subject,
		UserID:  user.ID,
	}); err != nil {
		// Compensating action (LOW-1): the user we just created now has an email on
		// record but NO federated-identity mapping. Left in place, the next login
		// would hit the email-collision guard and lock this principal out forever,
		// and the orphan would pollute email lookups. Delete it so a retry is clean.
		if delErr := h.StorageProvider.DeleteUser(ctx, user); delErr != nil {
			h.Log.Debug().Err(delErr).Msg("failed to delete orphaned user after federated-identity insert failure")
		}
		return nil, false, fmt.Errorf("failed to record federated identity")
	}
	h.addJITMembership(ctx, orgID, user.ID)
	return user, true, nil
}

// addJITMembership is the org membership a federated identity brings with it
// (JIT provisioning, or a confirmed link). Best-effort: the (org_id, user_id)
// uniqueness guard rejects a pre-existing row, which is left exactly as it is
// (a deprovisioned membership stays deprovisioned). A failure here must not
// block the login; the returning-principal check then decides.
func (h *httpProvider) addJITMembership(ctx context.Context, orgID, userID string) {
	if _, err := h.StorageProvider.AddOrgMembership(ctx, &schemas.OrgMembership{
		OrgID:  orgID,
		UserID: userID,
	}); err != nil {
		h.Log.Debug().Err(err).Msg("failed to add org membership (non-fatal)")
	}
}

// emailDomainVerifiedByOrg reports whether email's domain is one of orgID's
// verified domains, by the exact-domain rule in service.EmailDomainVerifiedOrg:
// a verified "corp.example" does not cover "eu.corp.example" — each subdomain an
// org wants its IdP to vouch for must be verified on its own, and a pending
// (unproven) claim never matches. Any lookup failure reports false, which
// leaves the account unverified rather than blocking the login.
func (h *httpProvider) emailDomainVerifiedByOrg(ctx context.Context, orgID, email string) bool {
	if orgID == "" {
		return false
	}
	domainOrg, err := service.EmailDomainVerifiedOrg(ctx, h.StorageProvider, email)
	if err != nil {
		h.Log.Debug().Err(err).Msg("org domain lookup failed during SSO provisioning; provisioning email as unverified")
		return false
	}
	return domainOrg == orgID
}

// applySSOMFAGate runs the MFA gate every other interactive login path applies
// (password, passkey, social login, magic link) before an org SSO login (OIDC
// or SAML) mints a session. An upstream IdP login is one factor, like a social
// login: it does not satisfy the user's own enrolled second factor,
// --enforce-mfa, or an MFA lock.
//
// Only MFA the user is required to pass is applied (their own verified
// factor, --enforce-mfa enrolment, an MFA lock). The skippable first-time
// enrolment offer that password and social logins show is not: a user with
// nothing required signs straight in, as org SSO always has.
//
// A gate error (e.g. MFA locked) is returned for the caller to refuse the
// login. A withheld outcome sets the MFA session cookie and sends the browser
// to the hosted login UI (<host>/app) with the gate parameters (mfa_required,
// mfa_gate, mfa_methods) plus the app's redirect_uri and state: the login UI
// completes MFA (verify_otp / passkey) and then returns to redirect_uri with
// state, exactly where the direct SSO login would have landed. With the login
// page disabled there is no hosted UI, and the gate parameters are appended to
// the app's redirect_uri instead (the authorizer-react contract).
// withheld=true means the response is written.
//
// login describes this SSO login (roles from ssoSessionRoles, signup, audit
// event). It rides the MFA session, so the session issued once MFA completes
// is an sso session carrying this org's roles, and a first login still
// records its signup.
func (h *httpProvider) applySSOMFAGate(c *gin.Context, appRedirect, appState string, user *schemas.User, login service.SSOMFALogin) (bool, error) {
	side := &service.ResponseSideEffects{}
	hostname := parsers.GetHost(c)
	meta := service.RequestMetadata{
		HostURL:   hostname,
		IPAddress: utils.GetIP(c.Request),
		UserAgent: utils.GetUserAgent(c.Request),
		Request:   c.Request,
	}
	withheld, redirectSuffix, err := h.ServiceProvider.EvaluateMFAGateForSSO(c.Request.Context(), meta, side, user, login)
	if err != nil {
		return false, err
	}
	if !withheld {
		return false, nil
	}
	service.ApplyToGin(c, side)
	c.Redirect(http.StatusFound, ssoMFARedirectURL(h.Config.EnableLoginPage, hostname, appRedirect, appState, redirectSuffix))
	return true, nil
}

// ssoMFARedirectURL is where a withheld org SSO login sends the browser. See
// applySSOMFAGate.
func ssoMFARedirectURL(loginPageEnabled bool, hostname, appRedirect, appState, gateQuery string) string {
	if !loginPageEnabled {
		if strings.Contains(appRedirect, "?") {
			return appRedirect + "&" + gateQuery
		}
		return appRedirect + "?" + gateQuery
	}
	q, err := url.ParseQuery(gateQuery)
	if err != nil {
		q = url.Values{}
	}
	q.Set("redirect_uri", appRedirect)
	if appState != "" {
		q.Set("state", appState)
	}
	return strings.TrimRight(hostname, "/") + "/app?" + q.Encode()
}

// ssoSessionRoles is the role set an org SSO login mints: the user's roles
// augmented with any role granted in THIS org through SCIM group membership
// (issue #692). Additive and org-namespaced — see orgGroupDerivedRoles.
func (h *httpProvider) ssoSessionRoles(ctx context.Context, orgID string, user *schemas.User) []string {
	return unionRoles(splitRoles(user.Roles), h.orgGroupDerivedRoles(ctx, orgID, user, h.Log))
}

// issueSSOSession mints the Authorizer session/tokens, sets the session cookie,
// records the session, and redirects to the app's redirect_uri. roles come from
// ssoSessionRoles.
func (h *httpProvider) issueSSOSession(c *gin.Context, flow *ssoFlowState, user *schemas.User, roles []string, isSignUp bool) error {
	hostname := parsers.GetHost(c)
	authToken, err := h.TokenProvider.CreateAuthToken(c, &token.AuthTokenConfig{
		User:        user,
		Roles:       roles,
		Scope:       []string{"openid", "profile", "email"},
		LoginMethod: constants.AuthRecipeMethodSSO,
		Nonce:       flow.Nonce,
		HostName:    hostname,
	})
	if err != nil {
		return err
	}

	sessionKey := constants.AuthRecipeMethodSSO + ":" + user.ID
	cookie.SetSession(c, authToken.FingerPrintHash, h.Config.AppCookieSecure, cookie.ParseSameSite(h.Config.AppCookieSameSite))
	_ = h.MemoryStoreProvider.SetUserSession(sessionKey, constants.TokenTypeSessionToken+"_"+authToken.FingerPrint, crypto.HashSessionValue(authToken.FingerPrintHash), authToken.SessionTokenExpiresAt)
	_ = h.MemoryStoreProvider.SetUserSession(sessionKey, constants.TokenTypeAccessToken+"_"+authToken.FingerPrint, crypto.HashSessionValue(authToken.AccessToken.Token), authToken.AccessToken.ExpiresAt)
	if authToken.RefreshToken != nil {
		_ = h.MemoryStoreProvider.SetUserSession(sessionKey, constants.TokenTypeRefreshToken+"_"+authToken.FingerPrint, crypto.HashSessionValue(authToken.RefreshToken.Token), authToken.RefreshToken.ExpiresAt)
	}

	bgCtx := context.WithoutCancel(c.Request.Context())
	userAgent := utils.GetUserAgent(c.Request)
	ip := utils.GetIP(c.Request)
	asyncutil.Go(h.Log, func() {
		if isSignUp {
			_ = h.EventsProvider.RegisterEvent(bgCtx, constants.UserSignUpWebhookEvent, constants.AuthRecipeMethodSSO, user)
		}
		_ = h.EventsProvider.RegisterEvent(bgCtx, constants.UserLoginWebhookEvent, constants.AuthRecipeMethodSSO, user)
		if err := h.StorageProvider.AddSession(bgCtx, &schemas.Session{UserID: user.ID, UserAgent: userAgent, IP: ip}); err != nil {
			h.Log.Debug().Err(err).Msg("failed to add session")
		}
	})

	params := "state=" + url.QueryEscape(flow.AppState)
	redirectURL := flow.AppRedirect
	if strings.Contains(redirectURL, "?") {
		redirectURL = redirectURL + "&" + params
	} else {
		redirectURL = redirectURL + "?" + params
	}
	metrics.RecordAuthEvent(metrics.EventOAuthCallback, metrics.StatusSuccess)
	metrics.ActiveSessions.Inc()
	h.AuditProvider.LogEvent(audit.Event{
		Action:       constants.AuditSSOCallbackSuccessEvent,
		ActorID:      user.ID,
		ActorType:    constants.AuditActorTypeUser,
		ActorEmail:   refs.StringValue(user.Email),
		ResourceType: constants.AuditResourceTypeSession,
		ResourceID:   user.ID,
		Metadata:     flow.OrgSlug,
		IPAddress:    ip,
		UserAgent:    userAgent,
	})
	c.Redirect(http.StatusFound, redirectURL)
	return nil
}

// ssoFail writes a uniform OAuth-style error response and records the failure as
// a metric and an audit event, as samlFail does for SAML.
func (h *httpProvider) ssoFail(c *gin.Context, log *zerolog.Logger, slug, code, desc string) {
	metrics.RecordAuthEvent(metrics.EventOAuthCallback, metrics.StatusFailure)
	slug = auditableSlug(slug)
	log.Debug().Str("error", code).Str("org", slug).Msg("sso callback failed")
	h.AuditProvider.LogEvent(audit.Event{
		Action:       constants.AuditSSOCallbackFailedEvent,
		ActorType:    constants.AuditActorTypeUser,
		ResourceType: constants.AuditResourceTypeSession,
		Metadata:     slug + ":" + code,
		IPAddress:    utils.GetIP(c.Request),
		UserAgent:    utils.GetUserAgent(c.Request),
	})
	c.JSON(http.StatusBadRequest, gin.H{"error": code, "error_description": desc})
}

// auditableSlug makes an org slug taken from the URL, before any organization
// was matched, safe to store: Postgres refuses NUL and invalid UTF-8, so an
// anonymous caller could otherwise make the audit write fail.
func auditableSlug(slug string) string {
	slug = strings.ReplaceAll(strings.ToValidUTF8(slug, "?"), "\x00", "?")
	if r := []rune(slug); len(r) > 100 {
		return string(r[:100])
	}
	return slug
}

// ssoHTTPClient builds the SSRF-hardened *http.Client for an SSO-broker
// outbound fetch. allowPrivate (Config.Env == constants.E2EEnv) is the ONLY
// thing that switches this to validators.SafeHTTPClientAllowPrivate — see that
// function's doc comment for why it exists (e2e-playground's mock IdP only).
func ssoHTTPClient(ctx context.Context, rawURL string, timeout time.Duration, allowPrivate bool) (*http.Client, error) {
	if allowPrivate {
		return validators.SafeHTTPClientAllowPrivate(ctx, rawURL, timeout)
	}
	return validators.SafeHTTPClient(ctx, rawURL, timeout)
}

// ssoSafeGet performs an SSRF-hardened GET (host-pinned, redirects refused,
// size-capped) against an issuer-controlled URL.
func ssoSafeGet(ctx context.Context, rawURL string, allowPrivate bool) ([]byte, error) {
	client, err := ssoHTTPClient(ctx, rawURL, ssoHTTPTimeout, allowPrivate)
	if err != nil {
		return nil, err
	}
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %d fetching %s", resp.StatusCode, rawURL)
	}
	return io.ReadAll(io.LimitReader(resp.Body, ssoMaxRespBytes))
}

// randURLString returns n bytes of crypto-random data, base64url-encoded.
func randURLString(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// pkceS256 derives the RFC 7636 S256 code challenge from a verifier.
func pkceS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func ssoIsAllowedAlg(alg string) bool {
	for _, a := range ssoAllowedAlgs {
		if a == alg {
			return true
		}
	}
	return false
}

func ssoAudienceContains(aud interface{}, expected string) bool {
	switch v := aud.(type) {
	case string:
		return v == expected
	case []interface{}:
		for _, a := range v {
			if s, ok := a.(string); ok && s == expected {
				return true
			}
		}
	case []string:
		for _, s := range v {
			if s == expected {
				return true
			}
		}
	}
	return false
}

// ssoAudMultiValued reports whether the aud claim carries more than one audience.
func ssoAudMultiValued(aud interface{}) bool {
	switch v := aud.(type) {
	case []interface{}:
		return len(v) > 1
	case []string:
		return len(v) > 1
	}
	return false
}

func ssoClaimInt64(claims jwt.MapClaims, key string) (int64, bool) {
	switch v := claims[key].(type) {
	case float64:
		return int64(v), true
	case json.Number:
		n, err := v.Int64()
		return n, err == nil
	case int64:
		return v, true
	case string:
		n, err := strconv.ParseInt(v, 10, 64)
		return n, err == nil
	}
	return 0, false
}

func claimString(claims jwt.MapClaims, key string) string {
	s, _ := claims[key].(string)
	return s
}

// splitRoles parses a comma-separated role string, trimming and dropping empties.
func splitRoles(roles string) []string {
	out := []string{}
	for _, r := range strings.Split(roles, ",") {
		if r = strings.TrimSpace(r); r != "" {
			out = append(out, r)
		}
	}
	return out
}

// emailVerifiedClaim reads the OIDC email_verified claim (bool or "true").
func emailVerifiedClaim(claims jwt.MapClaims) bool {
	switch v := claims["email_verified"].(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(v, "true")
	}
	return false
}
