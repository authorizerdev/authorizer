package http_handlers

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/codestate"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/cookie"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/metrics"
	"github.com/authorizerdev/authorizer/internal/parsers"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/service/clientauth"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/token"
	"github.com/authorizerdev/authorizer/internal/utils"
)

type RequestBody struct {
	CodeVerifier string `form:"code_verifier" json:"code_verifier"`
	Code         string `form:"code" json:"code"`
	ClientID     string `form:"client_id" json:"client_id"`
	ClientSecret string `form:"client_secret" json:"client_secret"`
	GrantType    string `form:"grant_type" json:"grant_type"`
	RefreshToken string `form:"refresh_token" json:"refresh_token"`
	RedirectURI  string `form:"redirect_uri" json:"redirect_uri"`
	// Scope is the space-delimited OAuth2 scope parameter (RFC 6749 §3.3),
	// used by the client_credentials grant to request a subset of the service
	// account's allowed scopes.
	Scope string `form:"scope" json:"scope"`
	// ClientAssertion / ClientAssertionType carry the RFC 7523 JWT-bearer client
	// credential — the secretless workload-identity path (K8s SA tokens etc.).
	ClientAssertion     string `form:"client_assertion" json:"client_assertion"`
	ClientAssertionType string `form:"client_assertion_type" json:"client_assertion_type"`
	// RFC 8693 token-exchange parameters. SubjectToken carries the authority
	// being exercised (the user's token); ActorToken carries the actor (the
	// agent's token) — its presence selects the delegation profile. The `resource`
	// parameter (RFC 8707) is read separately via PostFormArray so a repeated
	// value can be rejected.
	SubjectToken     string `form:"subject_token" json:"subject_token"`
	SubjectTokenType string `form:"subject_token_type" json:"subject_token_type"`
	ActorToken       string `form:"actor_token" json:"actor_token"`
	ActorTokenType   string `form:"actor_token_type" json:"actor_token_type"`
	// AuthReqID is the CIBA auth_req_id (OpenID CIBA Core 1.0 §10.1).
	AuthReqID string `form:"auth_req_id" json:"auth_req_id"`
}

// formURLDecodeOrKeep undoes the application/x-www-form-urlencoded encoding
// RFC 6749 §2.3.1 requires clients to apply to client_id/client_secret before
// placing them in the HTTP Basic Authorization header. Returns the decoded
// value, or the original string unchanged if it isn't validly encoded (a raw
// secret may legitimately contain a literal "%").
func formURLDecodeOrKeep(s string) string {
	if decoded, err := url.QueryUnescape(s); err == nil {
		return decoded
	}
	return s
}

// refreshFamilyKeyPrefix namespaces the per-lineage reuse-detection index in
// the session store. The full sub-key is refreshFamilyKeyPrefix+<familyID>,
// stored under the same session key ("<loginMethod>:<userID>") as the token
// entries. It can never collide with a token entry (those are
// "<type>_<nonce>", e.g. "refresh_token_<nonce>") because the literal prefix
// differs ("refresh_family_" vs "refresh_token_"). DeleteAllUserSessions still
// sweeps it, because the sweep matches on the session key (the user id) and not
// on the sub-key, so logout/reset clear it.
const refreshFamilyKeyPrefix = "refresh_family_"

// refreshReuseGraceWindow is how long after a rotation a replay of the
// just-rotated-away (immediate-predecessor) token is treated as a benign
// double-submit (multi-tab SPA, network retry) rather than a breach. Kept
// short: long enough to absorb a client retrying with the token it already
// swapped, short enough that a stolen predecessor replayed later still trips
// revocation.
// ponytail: fixed 10s window; make it a CLI flag only if a real client needs longer.
const refreshReuseGraceWindow = 10 * time.Second

// refreshFamilyRecord is the reuse-detection index for one refresh-token
// lineage. LiveNonce is the current live token's nonce (the one revoked on a
// genuine reuse); PrevNonce is the nonce it was just rotated from (the benign
// double-submit candidate); RotatedAt bounds the grace window.
type refreshFamilyRecord struct {
	LiveNonce string `json:"live"`
	PrevNonce string `json:"prev"`
	RotatedAt int64  `json:"rotated_at"`
}

// setRefreshFamilyRecord persists (overwrites) the family index for a lineage.
// Best-effort: a failure only degrades reuse detection for this family, it must
// not fail the token issuance the caller just completed.
func (h *httpProvider) setRefreshFamilyRecord(sessionKey, familyID string, rec refreshFamilyRecord, expiresAt int64) {
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	if err := h.MemoryStoreProvider.SetUserSession(sessionKey, refreshFamilyKeyPrefix+familyID, string(b), expiresAt); err != nil {
		h.Log.Debug().Err(err).Str("session_key", sessionKey).Msg("Failed to persist refresh family record")
	}
}

// handleRefreshTokenReuse applies OAuth 2.1 §6.1 / RFC 9700 §4.14.2 reuse
// revocation, scoped to the compromised refresh token's own lineage (family)
// rather than the whole user. This closes the unauthenticated forced-logout
// DoS: replaying any single retired token can no longer wipe a user's other
// sessions/login-methods. It also applies the benign double-submit grace
// window so a legitimate multi-tab / retry race does not self-revoke.
//
// It returns false if nothing was revoked, nor will be, because the store was
// unreachable. The caller must then let the client retry: if the token is discarded
// instead, the theft may never show again.
func (h *httpProvider) handleRefreshTokenReuse(gc *gin.Context, claims map[string]interface{}) bool {
	log := h.Log.With().Str("func", "handleRefreshTokenReuse").Logger()

	sub, _ := claims["sub"].(string)
	if sub == "" {
		return true
	}
	sessionKey := sub
	if lm, _ := claims["login_method"].(string); lm != "" {
		sessionKey = lm + ":" + sub
	}
	familyID, _ := claims["family_id"].(string)
	replayedNonce, _ := claims["nonce"].(string)

	// Legacy tokens (issued before family tracking) carry no family_id, so there
	// is no lineage to scope to. Do NOT fall back to nuking the whole user —
	// that is exactly the DoS this fix removes. A family-less replay revokes
	// nothing; the token is still rejected (invalid_grant) by the caller.
	if familyID == "" {
		metrics.RecordSecurityEvent("refresh_token_reuse_no_family", "token_endpoint")
		log.Warn().Str("user_id", sub).Msg("refresh token reuse detected on a family-less (legacy) token — no lineage to revoke")
		return true
	}

	recRaw, err := h.MemoryStoreProvider.GetUserSession(sessionKey, refreshFamilyKeyPrefix+familyID)
	if err != nil && !memory_store.IsNotFound(err) {
		log.Error().Err(err).Str("user_id", sub).Str("family_id", familyID).Msg("refresh token reuse detected, but its family cannot be looked up — nothing revoked")
		metrics.RecordSecurityEvent("refresh_token_reuse_unchecked", "token_endpoint")
		return false
	}
	if err != nil || recRaw == "" {
		// No live lineage backing this family: it was never rotated, or was
		// logged out / expired. Nothing live to revoke — and crucially, no other
		// session or login-method for this user is touched.
		metrics.RecordSecurityEvent("refresh_token_reuse_no_live_family", "token_endpoint")
		return true
	}
	var rec refreshFamilyRecord
	if err := json.Unmarshal([]byte(recRaw), &rec); err != nil {
		log.Debug().Err(err).Msg("Failed to decode refresh family record")
		return true
	}

	// The presented nonce IS the family's current live token: this is not a
	// rotated-away token being replayed at all — ValidateRefreshToken's own
	// session lookup for this exact live nonce must have hit a transient store
	// error (a timeout, a momentary blip) rather than a genuine "key absent"
	// (the store layer can't distinguish the two, see GetUserSession). Treat it
	// as an ordinary failed validation, not a breach: revoking here would nuke
	// the user's own still-legitimate session over a retryable fault, which is
	// strictly worse than the plain invalid_grant the caller already returns.
	if replayedNonce == rec.LiveNonce {
		metrics.RecordSecurityEvent("refresh_token_reuse_transient", "token_endpoint")
		log.Debug().Msg("presented nonce matches the family's live token — likely a transient session-store error, not reuse; not revoking")
		return true
	}

	// Benign double-submit grace window: only when the replayed token is the
	// IMMEDIATE predecessor of the current live token (rec.PrevNonce) AND the
	// rotation was within the window. An immediate-predecessor replay means the
	// live token has not itself been used since (had it been used, the chain
	// would have advanced and rec.PrevNonce would no longer equal the replayed
	// nonce) — that is a multi-tab/retry race, not theft. Any older nonce, or a
	// predecessor replayed after the window, is treated as genuine reuse.
	if replayedNonce == rec.PrevNonce && time.Now().Unix()-rec.RotatedAt <= int64(refreshReuseGraceWindow.Seconds()) {
		metrics.RecordSecurityEvent("refresh_token_double_submit", "token_endpoint")
		log.Debug().Msg("refresh token double-submit within grace window — treated as race, family not revoked")
		return true
	}

	// Genuine reuse: revoke only this family's live session (session + access +
	// refresh entries for the current live nonce). DeleteUserSession is scoped to
	// this exact (sessionKey, nonce), so other lineages/login-methods survive.
	revoked := "family"
	if err := h.MemoryStoreProvider.DeleteUserSession(sessionKey, rec.LiveNonce); err != nil {
		// A later retry is for this nonce, and whoever holds the live token can
		// move the family to a new one before it. Ending all of the user's
		// sessions reaches that too, and is itself retried with Redis.
		revoked = "all_sessions"
		if allErr := h.MemoryStoreProvider.DeleteAllUserSessions(sub); allErr != nil {
			revoked = "pending"
			if !errors.Is(allErr, memory_store.ErrRetryScheduled) {
				revoked = "failed"
			}
			err = errors.Join(err, allErr)
		}
		log.Error().Err(err).Str("session_key", sessionKey).Str("revoked", revoked).Msg("Failed to revoke live session on refresh token reuse")
	}
	metrics.RecordSecurityEvent("refresh_token_reuse", "token_endpoint")
	clientID, _ := claims["aud"].(string)
	log.Warn().Str("user_id", sub).Str("client_id", clientID).Str("family_id", familyID).
		Str("revoked", revoked).Msg("refresh token reuse detected")
	meta := map[string]string{"client_id": clientID, "family_id": familyID}
	if revoked != "family" {
		meta["revoked"] = revoked
	}
	metadata, _ := json.Marshal(meta)
	h.AuditProvider.LogEvent(audit.Event{
		Action:       constants.AuditRefreshTokenReuseEvent,
		ActorID:      sub,
		ActorType:    constants.AuditActorTypeUser,
		ResourceType: constants.AuditResourceTypeToken,
		ResourceID:   sub,
		Metadata:     string(metadata),
		IPAddress:    utils.GetIP(gc.Request),
		UserAgent:    utils.GetUserAgent(gc.Request),
	})
	return revoked != "failed"
}

// TokenHandler to handle /oauth/token requests
// grant type required
func (h *httpProvider) TokenHandler() gin.HandlerFunc {
	log := h.Log.With().Str("func", "TokenHandler").Logger()
	return func(gc *gin.Context) {
		// RFC 6749 §5.1: token endpoint responses must not be cached.
		gc.Writer.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, private")
		gc.Writer.Header().Set("Pragma", "no-cache")

		var reqBody RequestBody
		if err := gc.Bind(&reqBody); err != nil {
			log.Debug().Err(err).Msg("failed to bind request body")
			gc.JSON(http.StatusBadRequest, gin.H{
				"error":             "invalid_request",
				"error_description": "Failed to parse request body",
			})
			return
		}

		codeVerifier := strings.TrimSpace(reqBody.CodeVerifier)
		code := strings.TrimSpace(reqBody.Code)
		grantType := strings.TrimSpace(reqBody.GrantType)
		refreshToken := strings.TrimSpace(reqBody.RefreshToken)
		bodyClientSecret := strings.TrimSpace(reqBody.ClientSecret)
		scopeParam := strings.TrimSpace(reqBody.Scope)

		if grantType == "" {
			grantType = "authorization_code"
		}

		isRefreshTokenGrant := grantType == "refresh_token"
		isAuthorizationCodeGrant := grantType == "authorization_code"
		isClientCredentialsGrant := grantType == constants.GrantTypeClientCredentials
		isTokenExchangeGrant := grantType == constants.GrantTypeTokenExchange
		// The CIBA grant exists only while CIBA is enabled; otherwise it is
		// unsupported_grant_type like any unknown grant.
		isCIBAGrant := grantType == constants.GrantTypeCIBA && h.Config.EnableCIBA

		if !isRefreshTokenGrant && !isAuthorizationCodeGrant && !isClientCredentialsGrant && !isTokenExchangeGrant && !isCIBAGrant {
			log.Debug().Str("grant_type", grantType).Msg("Invalid grant type")
			gc.JSON(http.StatusBadRequest, gin.H{
				"error":             "unsupported_grant_type",
				"error_description": "grant_type is not supported",
			})
			return
		}

		// Authenticate the client through the shared resolver (RFC 6749 §2.3):
		// it extracts the credential from client_secret_basic (Authorization
		// header) or client_secret_post (body), rejects presenting more than one
		// method, looks the client up by its public client_id, and verifies the
		// secret. client_credentials always requires a secret; authorization_code
		// / refresh_token treat a missing secret as "no secret presented" and let
		// the PKCE checks below gate the request. secretPresented drives the
		// no-PKCE "secret required" rule further down.
		// RFC 6749 §2.3.1: the client_id and client_secret carried in HTTP Basic
		// credentials MUST each be encoded with the application/x-www-form-urlencoded
		// algorithm before being placed in the Authorization header. Go's
		// BasicAuth() only base64-decodes the header — it does not undo that
		// encoding — so a secret containing a character the encoder escapes
		// (e.g. "!", "*", "'", "(", ")", space) arrives here still percent-encoded
		// and fails comparison against the stored plaintext/hash. Undo it here.
		basicClientID, basicClientSecret, hasBasicAuth := gc.Request.BasicAuth()
		basicClientID = formURLDecodeOrKeep(basicClientID)
		basicClientSecret = formURLDecodeOrKeep(basicClientSecret)
		secretPresented := bodyClientSecret != "" || (hasBasicAuth && basicClientSecret != "")
		clientAssertion := strings.TrimSpace(reqBody.ClientAssertion)
		clientAssertionType := strings.TrimSpace(reqBody.ClientAssertionType)
		resolvedClient, authErr := h.clientAuthProvider.ResolveClient(gc, clientauth.ResolveParams{
			BodyClientID:  strings.TrimSpace(reqBody.ClientID),
			BodySecret:    bodyClientSecret,
			BasicClientID: basicClientID,
			BasicSecret:   basicClientSecret,
			HasBasicAuth:  hasBasicAuth,
			// RFC 7523 client_assertion: when present the resolver authenticates the
			// client by verifying the JWT against a registered TrustedIssuer instead
			// of a secret. Presenting it alongside a secret is rejected as multiple
			// auth methods (RFC 6749 §2.3).
			ClientAssertion:     clientAssertion,
			ClientAssertionType: clientAssertionType,
			// client_credentials always requires a secret; authorization_code
			// and refresh_token verify a presented secret (PKCE gates a
			// secret-less authorization_code request; a public client's
			// refresh_token request presents no secret and is unaffected —
			// VerifyPresentedSecret only checks when one is actually
			// presented, so a confidential/service_account client that does
			// send its secret on refresh now has it checked instead of
			// silently ignored).
			RequireSecret:         isClientCredentialsGrant || isTokenExchangeGrant || isCIBAGrant,
			VerifyPresentedSecret: isAuthorizationCodeGrant || isRefreshTokenGrant,
			// client_credentials and token-exchange are machine-only: the calling
			// client is the agent's service account (design §4.1 / §3). The resolver
			// rejects a non-service_account client before verifying the secret, so an
			// interactive client_id cannot confirm a guessed secret on these grants.
			RequireServiceAccountKind: isClientCredentialsGrant || isTokenExchangeGrant || isCIBAGrant,
		})
		if authErr != nil {
			h.respondClientAuthError(gc, authErr, resolvedClient, isClientCredentialsGrant)
			return
		}

		// RFC 6749 §4.4 client_credentials: machine identity. The resolver has
		// already authenticated the service_account; issue its scoped token here.
		if isClientCredentialsGrant {
			// RFC 8707: an optional single `resource` binds the machine token to
			// one resource server (it becomes the `aud`). PostFormArray (not
			// Request.PostForm, which is only populated as a side effect of an
			// earlier bind) returns every repeated value, so a repeated parameter
			// is rejected rather than silently taking the first — same accessor
			// and same shape as the token-exchange path.
			ccResources := gc.PostFormArray("resource")
			if len(ccResources) > 1 {
				log.Debug().Str("client_id", resolvedClient.ClientID).Msg("rejected: repeated resource parameter")
				gc.JSON(http.StatusBadRequest, gin.H{
					"error":             "invalid_target",
					"error_description": "only one resource parameter is supported",
				})
				return
			}
			ccResource := ""
			if len(ccResources) == 1 {
				ccResource = strings.TrimSpace(ccResources[0])
			}
			if ccResource != "" && !isValidResourceIndicator(ccResource) {
				log.Debug().Str("client_id", resolvedClient.ClientID).Str("resource", ccResource).Msg("rejected: invalid resource indicator")
				gc.JSON(http.StatusBadRequest, gin.H{
					"error":             "invalid_target",
					"error_description": "resource must be an absolute URI without a fragment",
				})
				return
			}
			h.handleClientCredentialsGrant(gc, resolvedClient, scopeParam, ccResource)
			return
		}

		// RFC 8693 token-exchange (delegation): the resolver has already
		// authenticated the calling agent's service_account. Mint the delegated,
		// attenuated, resource-bound token carrying the nested `act` chain.
		if isTokenExchangeGrant {
			h.handleTokenExchangeGrant(gc, resolvedClient, &reqBody, scopeParam)
			return
		}

		// OpenID CIBA poll (CIBA Core 1.0 §10.1).
		if isCIBAGrant {
			h.handleCIBAGrant(gc, resolvedClient, strings.TrimSpace(reqBody.AuthReqID))
			return
		}

		var userID string
		var roles, scope []string
		loginMethod := ""
		sessionKey := ""
		var watch *memory_store.RevocationWatch
		resource := ""       // RFC 8707 resource bound to the auth code; becomes the access token aud
		oidcNonce := ""      // OIDC nonce from the original /authorize request
		authTime := int64(0) // End-User's actual last authentication (OIDC Core §2 auth_time); 0 = unknown, CreateIDToken falls back to time.Now()
		// Refresh-token family tracking for reuse detection (OAuth 2.1 §6.1).
		// Populated only on the refresh_token grant: refreshFamilyID is the
		// lineage id carried forward into the rotated token, oldRefreshNonce is
		// the nonce being rotated away (recorded as the family's prev_nonce).
		refreshFamilyID := ""
		oldRefreshNonce := ""

		if isAuthorizationCodeGrant {
			if code == "" {
				log.Debug().Msg("Code is missing")
				gc.JSON(http.StatusBadRequest, gin.H{
					"error":             "invalid_request",
					"error_description": "The code parameter is required for authorization_code grant type",
				})
				return
			}

			// RFC 6749 §4.1.2: Authorization codes MUST be single-use.
			// GetAndRemoveState atomically retrieves and deletes the code
			// to prevent replay via TOCTOU race.
			var sessionData string
			var err error
			if codestate.IsCode(code) {
				sessionData, err = h.MemoryStoreProvider.GetAndRemoveState(code)
			}
			if err != nil && !memory_store.IsNotFound(err) {
				// The code may still be there, so the client can try again with it.
				log.Error().Err(err).Msg("Could not look up the authorization code")
				answerUnavailable(gc)
				return
			}
			if sessionData == "" || err != nil {
				log.Debug().Err(err).Msg("Error getting session data")
				gc.JSON(http.StatusBadRequest, gin.H{
					"error":             "invalid_grant",
					"error_description": "The authorization code is invalid or has expired",
				})
				return
			}

			// One owner for this positional format — see internal/codestate.
			// Blobs written by an older build decode with the trailing fields
			// empty, so codes issued before a deploy stay redeemable across it.
			storedCode := codestate.DecodeCode(sessionData)

			// RFC 6749 §4.1.3: "ensure that the authorization code was issued to
			// the authenticated confidential client". Without this the code is
			// bound to a redirect_uri but not to an identity, so two clients
			// sharing a redirect origin can redeem each other's codes — the
			// mix-up shape this clause exists to prevent. Constant-time because
			// the comparison is against a value the caller supplies.
			// Compared against the AUTHENTICATED client (the clientauth resolver's
			// result), not the raw body field — the client may authenticate via
			// HTTP Basic or a client assertion and send no body client_id at all.
			if storedCode.ClientID != "" {
				if subtle.ConstantTimeCompare([]byte(resolvedClient.ClientID), []byte(storedCode.ClientID)) != 1 {
					metrics.RecordSecurityEvent("token_exchange_client_mismatch", "token_endpoint")
					log.Warn().Str("client_id", resolvedClient.ClientID).Msg("rejected: authorization code was issued to a different client")
					gc.JSON(http.StatusBadRequest, gin.H{
						"error":             "invalid_grant",
						"error_description": "The authorization code was not issued to this client",
					})
					return
				}
			}

			// RFC 6749 §4.1.3: If redirect_uri was included in the authorization
			// request, the token request MUST include the identical redirect_uri.
			storedRedirectURI := storedCode.RedirectURI
			requestRedirectURI := strings.TrimSpace(reqBody.RedirectURI)
			if storedRedirectURI != "" {
				if requestRedirectURI == "" {
					gc.JSON(http.StatusBadRequest, gin.H{
						"error":             "invalid_request",
						"error_description": "redirect_uri is required when it was included in the authorization request",
					})
					return
				}
				if subtle.ConstantTimeCompare([]byte(requestRedirectURI), []byte(storedRedirectURI)) != 1 {
					gc.JSON(http.StatusBadRequest, gin.H{
						"error":             "invalid_grant",
						"error_description": "redirect_uri does not match the one used in the authorization request",
					})
					return
				}
			}

			// RFC 8707 resource binding: storedCode.Resource holds the resource
			// the client bound at /authorize, empty when none was
			// supplied. When bound, the token request MUST echo exactly one
			// matching resource (same enforcement shape as the PKCE
			// code_verifier and redirect_uri checks). When present it becomes
			// the access token's `aud` (see CreateAuthToken / AuthTokenConfig).
			// When unbound the request `resource` is ignored — clients that
			// don't use resource indicators are unaffected.
			resource = storedCode.Resource
			if resource != "" {
				requestResources := gc.PostFormArray("resource")
				if len(requestResources) != 1 || strings.TrimSpace(requestResources[0]) != resource {
					// A mismatched resource here is more than a client bug: it's the
					// shape of an audience-confusion / token-substitution attempt
					// against the exact binding RFC 8707 exists to enforce.
					metrics.RecordSecurityEvent("token_exchange_resource_mismatch", "token_endpoint")
					log.Warn().Str("client_id", strings.TrimSpace(reqBody.ClientID)).Msg("rejected: resource parameter does not match the authorization request")
					gc.JSON(http.StatusBadRequest, gin.H{
						"error":             "invalid_grant",
						"error_description": "The resource parameter does not match the authorization request",
					})
					return
				}
			}

			// Parse code_challenge and method from stored state.
			// Format: "challenge::method" or just "challenge" (legacy, defaults to plain per RFC 7636 §4.2)
			// or empty string (no PKCE — confidential client).
			storedChallenge := storedCode.Challenge
			storedMethod := "plain"
			if idx := strings.LastIndex(storedChallenge, "::"); idx >= 0 {
				storedMethod = storedChallenge[idx+2:]
				storedChallenge = storedChallenge[:idx]
			}

			// OAuth 2.1 strict mode: reject a "plain" PKCE code. /authorize
			// already refuses to mint one under strict mode; this closes the
			// window where the flag was flipped on between authorize and
			// exchange for a code already in flight.
			if h.Config.OAuth21Strict && storedChallenge != "" && storedMethod == "plain" {
				gc.JSON(http.StatusBadRequest, gin.H{
					"error":             "invalid_request",
					"error_description": "code_challenge_method=plain is not allowed; use S256",
				})
				return
			}

			// RFC 7636 §4.5: If PKCE was used at /authorize, the token request
			// MUST include code_verifier. This is orthogonal to client authentication.
			if storedChallenge != "" && codeVerifier != "" {
				// PKCE was used — verify code_verifier against stored challenge
				switch storedMethod {
				case "S256":
					hash := sha256.New()
					hash.Write([]byte(codeVerifier))
					computed := base64.RawURLEncoding.EncodeToString(hash.Sum(nil))
					// RFC 7636 Appendix B: code_challenge uses BASE64URL without padding.
					// Tolerate clients that send padding ('=') by stripping it before comparison.
					normalizedChallenge := strings.TrimRight(storedChallenge, "=")
					if subtle.ConstantTimeCompare([]byte(computed), []byte(normalizedChallenge)) != 1 {
						gc.JSON(http.StatusBadRequest, gin.H{
							"error":             "invalid_grant",
							"error_description": "The code_verifier does not match the code_challenge",
						})
						return
					}
				case "plain":
					// RFC 7636 §4.6: plain method — code_verifier == code_challenge
					if subtle.ConstantTimeCompare([]byte(codeVerifier), []byte(storedChallenge)) != 1 {
						gc.JSON(http.StatusBadRequest, gin.H{
							"error":             "invalid_grant",
							"error_description": "The code_verifier does not match the code_challenge",
						})
						return
					}
				default:
					gc.JSON(http.StatusBadRequest, gin.H{
						"error":             "invalid_request",
						"error_description": "Unsupported code_challenge_method",
					})
					return
				}
			} else if storedChallenge != "" && codeVerifier == "" {
				// PKCE was used at /authorize but client didn't send code_verifier
				gc.JSON(http.StatusBadRequest, gin.H{
					"error":             "invalid_request",
					"error_description": "code_verifier is required when code_challenge was used",
				})
				return
			} else if storedChallenge == "" && codeVerifier != "" {
				// code_verifier sent but no code_challenge was registered at /authorize.
				// Reject to prevent an attacker from bypassing client_secret by
				// supplying an arbitrary code_verifier.
				gc.JSON(http.StatusBadRequest, gin.H{
					"error":             "invalid_request",
					"error_description": "code_verifier was provided but no code_challenge was registered",
				})
				return
			}

			// RFC 6749 §4.1.3: Confidential clients MUST authenticate regardless
			// of whether PKCE was used. PKCE protects against authorization code
			// interception; client authentication is a separate concern.
			// When no PKCE was used, client_secret is the sole proof of identity.
			// The secret itself was already verified by the client-auth resolver
			// above; here we only enforce that one was presented.
			if storedChallenge == "" && codeVerifier == "" {
				// No PKCE — a client secret is required.
				if !secretPresented {
					gc.JSON(http.StatusBadRequest, gin.H{
						"error":             "invalid_request",
						"error_description": "Either code_verifier or client_secret is required",
					})
					return
				}
			}

			// validate session
			claims, err := h.TokenProvider.ValidateBrowserSession(gc, storedCode.Session)
			if errors.Is(err, token.ErrTemporarilyUnavailable) {
				answerUnavailable(gc)
				return
			}
			if err != nil {
				log.Debug().Err(err).Msg("Error validating session")
				gc.JSON(http.StatusUnauthorized, gin.H{
					"error":             "unauthorized",
					"error_description": "Invalid session data",
				})
				return
			}

			userID = claims.Subject
			roles = claims.Roles
			scope = claims.Scope
			loginMethod = claims.LoginMethod
			authTime = claims.EffectiveAuthTime()

			oidcNonce = storedCode.Nonce

			sessionKey = userID
			if loginMethod != "" {
				sessionKey = loginMethod + ":" + userID
			}

			if watch = h.watchSession(gc, userID, sessionKey, constants.TokenTypeSessionToken+"_"+claims.Nonce); watch == nil {
				return
			}

			// NOTE: Do NOT delete the user's browser session here. The
			// /authorize endpoint already performed session rollover when it
			// created the authorization code. The /oauth/token endpoint is
			// called server-to-server by the RP (e.g. Auth0, Okta, Keycloak), not
			// by the user's browser. Deleting the session here would
			// invalidate the cookie the user's browser holds, breaking
			// subsequent session lookups (e.g., GraphQL session query).

		} else {
			// validate refresh token
			if refreshToken == "" {
				log.Debug().Msg("Refresh token is missing")
				gc.JSON(http.StatusBadRequest, gin.H{
					"error":             "invalid_request",
					"error_description": "The refresh_token parameter is required for refresh_token grant type",
				})
				return
			}

			// RFC 6749 §5.2: an invalid_grant error (expired/tampered token, or
			// — via the audience check inside ValidateRefreshToken — a token
			// bound to a different client, RFC 6749 §6) MUST be returned with
			// HTTP 400, not 401.
			claims, err := h.TokenProvider.ValidateRefreshToken(gc, refreshToken, resolvedClient.ClientID)
			if errors.Is(err, token.ErrTemporarilyUnavailable) {
				// Not a verdict on the token. invalid_grant would make the client
				// discard it and sign the user out.
				log.Error().Err(err).Msg("Could not validate refresh token")
				gc.JSON(http.StatusServiceUnavailable, gin.H{
					"error":             "temporarily_unavailable",
					"error_description": "Could not complete token issuance",
				})
				return
			}
			if err != nil {
				// OAuth 2.1 §6.1 / RFC 9700 §4.14.2 refresh-token reuse
				// response: a genuine, already-rotated refresh token was
				// replayed. Revoke ONLY the compromised token's lineage
				// (family) — not the whole user — so replaying one retired
				// token cannot force-log-out the user's other sessions and
				// login-methods (an unauthenticated DoS). handleRefreshTokenReuse
				// also applies the benign double-submit grace window.
				if errors.Is(err, token.ErrRefreshTokenReuse) {
					if !h.handleRefreshTokenReuse(gc, claims) {
						answerUnavailable(gc)
						return
					}
				} else {
					log.Debug().Err(err).Msg("Error validating refresh token")
				}
				// Same opaque response either way — never reveal to the caller
				// whether reuse was detected (no oracle).
				gc.JSON(http.StatusBadRequest, gin.H{
					"error":             "invalid_grant",
					"error_description": "The refresh token is invalid or has expired",
				})
				return
			}

			sub, ok := claims["sub"].(string)
			if !ok || sub == "" {
				log.Debug().Msg("Invalid subject in refresh token")
				gc.JSON(http.StatusUnauthorized, gin.H{
					"error":             "unauthorized",
					"error_description": "Invalid refresh token",
				})
				return
			}
			userID = sub

			claimLoginMethod := claims["login_method"]
			if rolesVal, ok := claims["roles"].([]interface{}); ok {
				for _, v := range rolesVal {
					roleStr, ok := v.(string)
					if !ok || roleStr == "" {
						log.Debug().Msg("Invalid role claim in refresh token")
						gc.JSON(http.StatusUnauthorized, gin.H{
							"error":             "unauthorized",
							"error_description": "Invalid refresh token",
						})
						return
					}
					roles = append(roles, roleStr)
				}
			} else {
				log.Debug().Msg("Missing roles claim in refresh token")
				gc.JSON(http.StatusUnauthorized, gin.H{
					"error":             "unauthorized",
					"error_description": "Invalid refresh token",
				})
				return
			}

			if scopeVal, ok := claims["scope"].([]interface{}); ok {
				for _, v := range scopeVal {
					scopeStr, ok := v.(string)
					if !ok || scopeStr == "" {
						log.Debug().Msg("Invalid scope claim in refresh token")
						gc.JSON(http.StatusUnauthorized, gin.H{
							"error":             "unauthorized",
							"error_description": "Invalid refresh token",
						})
						return
					}
					scope = append(scope, scopeStr)
				}
			} else {
				log.Debug().Msg("Missing scope claim in refresh token")
				gc.JSON(http.StatusUnauthorized, gin.H{
					"error":             "unauthorized",
					"error_description": "Invalid refresh token",
				})
				return
			}

			sessionKey = userID
			if lm, ok := claimLoginMethod.(string); ok && lm != "" {
				sessionKey = lm + ":" + sessionKey
				loginMethod = lm
			}

			// auth_time survives token refresh unchanged — a refresh must
			// not reset "when the user last actually authenticated".
			// JWT numeric claims decode as float64.
			if at, ok := claims["auth_time"].(float64); ok {
				authTime = int64(at)
			}

			// RFC 8707 §2.2: the rotated access token stays bound to the resource
			// the original grant named. The claim is stamped on the refresh token
			// at mint time (CreateRefreshToken) because by now the authorization
			// code that carried the binding is long gone.
			//
			// Carrying it is not a nicety. Without it `resource` stays empty on
			// this branch, accessTokenAudience falls back to the client id, and a
			// token the user deliberately scoped to one resource server comes back
			// usable at Authorizer's own API — the audience restriction undone by
			// the act of refreshing. It also failed silently in the direction that
			// hides it: the FIRST token works, only the refreshed one is wrong.
			boundResource, _ := claims["resource"].(string)

			// A client that names a resource on refresh must name the one the
			// grant was bound to. RFC 8707 §2.2 allows a refresh request to
			// restrict the resource, never to switch to a different one, and
			// silently ignoring a mismatch would hand back a token for a resource
			// the caller did not ask for. Mirrors the same enforcement the
			// authorization_code branch applies to the echoed resource.
			//
			// PostFormArray, not PostForm: a repeated parameter must be rejected
			// rather than silently resolved to the first value — same reasoning as
			// the authorization_code branch above.
			//
			// Enforced only when the grant WAS bound, mirroring the
			// authorization_code branch above. A refresh token minted before this
			// change carries no `resource` claim, and the MCP spec has clients
			// send `resource` on every token request including refresh — so
			// comparing against an empty binding would turn every pre-upgrade
			// refresh into a permanent invalid_target the moment the deployment
			// upgraded. An unbound grant stays unbound: the supplied value is
			// ignored rather than honoured, because letting a refresh ADD a
			// binding would let a client mint an audience nobody authorized.
			if requestResources := gc.PostFormArray("resource"); len(requestResources) > 0 && boundResource != "" {
				if len(requestResources) != 1 || strings.TrimSpace(requestResources[0]) != boundResource {
					metrics.RecordSecurityEvent("refresh_resource_mismatch", "token_endpoint")
					log.Warn().Msg("rejected: resource parameter does not match the resource bound to this grant")
					gc.JSON(http.StatusBadRequest, gin.H{
						"error":             "invalid_target",
						"error_description": "The resource parameter does not match the resource bound to this grant",
					})
					return
				}
			}
			resource = boundResource

			nonce, ok := claims["nonce"].(string)
			if !ok || nonce == "" {
				log.Debug().Msg("Invalid nonce in refresh token")
				gc.JSON(http.StatusUnauthorized, gin.H{
					"error":             "unauthorized",
					"error_description": "Invalid refresh token",
				})
				return
			}

			// Carry the refresh-token family forward across this rotation. A
			// legacy token issued before family tracking has no family_id claim —
			// mint a fresh one so the rotated token (and its family record) are
			// consistent from here on. oldRefreshNonce becomes the family's
			// prev_nonce, used by the reuse grace window.
			refreshFamilyID, _ = claims["family_id"].(string)
			if refreshFamilyID == "" {
				refreshFamilyID = uuid.New().String()
			}
			oldRefreshNonce = nonce

			// RFC 6749 §6: "the authorization server MUST verify the binding
			// between the refresh token and client identity whenever
			// possible." Enforced above via ValidateRefreshToken's audience
			// check (the token's "aud" claim, set to the issuing client, must
			// match resolvedClient.ClientID) — a token issued to one client
			// is rejected before reaching this point if presented by another.

			// Consume the presented refresh token BEFORE issuing its replacement,
			// and proceed only if this request is the one that consumed it.
			//
			// ValidateRefreshToken above only READ the entry. Two concurrent
			// redemptions of the same token both pass that read, so without an
			// atomic claim here both would mint an independent, separately-rotating
			// token family from one refresh token — defeating rotation and its
			// OAuth 2.1 §6.1 reuse detection outright. ClaimRefreshToken decides
			// the race in a single storage operation; the loser is rejected with
			// the same opaque invalid_grant a replay gets, so it is no oracle.
			//
			// Distinct from the refreshReuseGraceWindow below: that tolerates a
			// SEQUENTIAL double-submit (multi-tab retry) by declining to revoke the
			// family, but still refuses the second request. This is the concurrent
			// case, where both requests are in flight at once.
			// FAULT TOLERANCE, two deliberate choices here:
			//
			// (a) A claim ERROR aborts with a retryable 503 rather than continuing.
			// The previous code only logged a failed delete and issued the token
			// anyway, which was more available but meant an unverifiable single-use
			// gate silently became no gate at all. Failing closed on a gate whose
			// outcome is unknown is the correct direction; 503 +
			// temporarily_unavailable (not invalid_grant) tells a well-behaved
			// client this is worth retrying and does not falsely brand the token
			// as permanently bad.
			//
			// (b) Claiming BEFORE minting means a failure later in this handler
			// (user lookup, signing, or persisting the new tokens) leaves the old
			// refresh token already consumed and no replacement issued — the client
			// must re-authenticate. That window is pre-existing (the delete sat at
			// exactly this point before) and is inherent to rotation: minting first
			// would let two concurrent requests both mint before either claimed,
			// which is the very defect this closes. A rare forced re-auth is the
			// right trade against handing one refresh token to two holders.
			if watch = h.watchSession(gc, userID, sessionKey, constants.TokenTypeRefreshToken+"_"+nonce); watch == nil {
				return
			}
			claimed, claimErr := h.MemoryStoreProvider.ClaimRefreshToken(sessionKey, nonce)
			if claimErr != nil {
				log.Debug().Err(claimErr).Str("session_key", sessionKey).Msg("Failed to claim refresh token during rotation")
				gc.JSON(http.StatusServiceUnavailable, gin.H{
					"error":             "temporarily_unavailable",
					"error_description": "Could not complete token issuance",
				})
				return
			}
			if !claimed {
				// Another request consumed this refresh token first.
				metrics.RecordSecurityEvent("refresh_token_concurrent_redemption", "token_endpoint")
				log.Debug().Str("session_key", sessionKey).Msg("refresh token already consumed by a concurrent request")
				gc.JSON(http.StatusBadRequest, gin.H{
					"error":             "invalid_grant",
					"error_description": "The refresh token is invalid or has expired",
				})
				return
			}

			// The refresh entry is now gone; clear the session/access entries that
			// shared its nonce so the old fingerprint is fully retired.
			if err := h.MemoryStoreProvider.DeleteUserSession(sessionKey, nonce); err != nil {
				log.Debug().Err(err).Str("session_key", sessionKey).Msg("Failed to delete old session during token refresh")
			}
		}

		if sessionKey == "" {
			log.Debug().Str("session_key", sessionKey).Str("login_method", loginMethod).Msg("Session key not found")
			gc.JSON(http.StatusUnauthorized, gin.H{
				"error":             "unauthorized",
				"error_description": "User not found",
			})
			return
		}

		user, err := h.StorageProvider.GetUserByID(gc, userID)
		if err != nil {
			log.Debug().Err(err).Str("user_id", userID).Msg("Error getting user")
			gc.JSON(http.StatusUnauthorized, gin.H{
				"error":             "unauthorized",
				"error_description": "User not found",
			})
			return
		}
		// Defense-in-depth for deprovisioning: a revoked user (SCIM active:false,
		// account deactivation) must never renew a token, even if a session-store
		// delete was missed on some instance. RevokedTimestamp is the reliable
		// signal — it is explicitly stamped on revocation and nil otherwise, so it
		// is correct across every provider. IsActive is NOT used here: on the NoSQL
		// providers a normally-signed-up user is stored with is_active=false (no
		// GORM column default), so gating on it would reject legitimate refreshes.
		if user.RevokedTimestamp != nil {
			log.Debug().Str("user_id", userID).Msg("refresh rejected: user revoked")
			metrics.RecordSecurityEvent("account_revoked", "token_endpoint")
			metadata, _ := json.Marshal(map[string]string{"reason": "account_revoked", "grant_type": grantType})
			h.AuditProvider.LogEvent(audit.Event{
				Action:       constants.AuditLoginFailedEvent,
				ActorID:      user.ID,
				ActorType:    constants.AuditActorTypeUser,
				ActorEmail:   refs.StringValue(user.Email),
				ResourceType: constants.AuditResourceTypeToken,
				ResourceID:   user.ID,
				Metadata:     string(metadata),
				IPAddress:    utils.GetIP(gc.Request),
				UserAgent:    utils.GetUserAgent(gc.Request),
			})
			gc.JSON(http.StatusUnauthorized, gin.H{
				"error":             "unauthorized",
				"error_description": "User is not active",
			})
			return
		}
		// KNOWN GAP — stale roles on refresh (privilege revocation).
		//
		// `roles` is carried forward from the presented refresh token's claims and
		// is NOT re-derived here, so a role an admin strips from a user keeps
		// being minted into every rotated access token. Because rotation extends
		// the lineage indefinitely, that revocation never takes effect for a
		// client that keeps refreshing. The token is also internally inconsistent:
		// `allowed_roles` is read from the live user record at signing time while
		// `roles` is the stale carried set.
		//
		// Do NOT "fix" this by intersecting `roles` with user.Roles. That looks
		// right and is wrong: oauth_sso.go and saml_sp.go build a session's roles
		// as unionRoles(splitRoles(user.Roles), orgGroupDerivedRoles(...)), where
		// the derived half comes from the FGA engine and is never written to the
		// user record. Intersecting against user.Roles therefore silently strips
		// every org-group-derived role on the first refresh, and for a
		// SCIM-provisioned user — created with no Roles field at all, see
		// service/scim CreateUser — it strips ALL of them and the grant is
		// rejected outright. That breaks exactly the enterprise SSO/SCIM
		// deployments this matters most to. (Verified: intersecting
		// ["user","org_admin"] against "user" yields ["user"].)
		//
		// The correct fix is to re-derive the EFFECTIVE role set at refresh the
		// same way login does — user record ∪ current group-derived roles — which
		// needs the org context available at this point (the refresh token carries
		// no org claim today) plus an FGA lookup. That is a design change, not a
		// patch, and is deliberately left undone rather than half-done.
		//
		// What IS safe to drop here is a role the user record holds that is no
		// longer configured (#425): it can only have come from the record, so
		// org-group-derived roles are untouched. CreateAuthToken applies the
		// same filter to the token claims; doing it here as well keeps the
		// "roles" field of the JSON response in step with the tokens.
		roles = h.Config.WithoutStaleUserRoles(roles, user.Roles)
		hostname := parsers.GetHost(gc)
		nonce := uuid.New().String()
		authToken, err := h.TokenProvider.CreateAuthToken(gc, &token.AuthTokenConfig{
			User:                 user,
			Roles:                roles,
			Scope:                scope,
			LoginMethod:          loginMethod,
			Nonce:                nonce,
			OIDCNonce:            oidcNonce,
			HostName:             hostname,
			AuthTime:             authTime,
			ClientID:             resolvedClient.ClientID,
			Resource:             resource,
			RefreshTokenFamilyID: refreshFamilyID,
		})
		if err != nil {
			log.Debug().Err(err).Msg("Error creating auth token")
			gc.JSON(http.StatusUnauthorized, gin.H{
				"error":             "unauthorized",
				"error_description": "User not found",
			})
			return
		}

		// For authorization_code grant the user's browser session was already
		// created by /authorize. The token endpoint is called server-to-server
		// by the RP — creating a new browser session here would be orphaned
		// (the cookie goes to the RP, not the user's browser) and deleting /
		// replacing the existing one would invalidate the user's cookie.
		//
		// A refresh by the server's own client (the hosted UI and the browser
		// SDK) comes from the user's browser, so its session rolls over with the
		// tokens. Any other client is an application the user granted some
		// scopes to, and a resource-bound grant is for that resource only: a
		// session cookie would give either one the user's whole account.
		setsBrowserSession := isRefreshTokenGrant && resolvedClient.ClientID == h.Config.ClientID && resource == ""
		if setsBrowserSession {
			if err := h.MemoryStoreProvider.SetUserSession(sessionKey, constants.TokenTypeSessionToken+"_"+authToken.FingerPrint, crypto.HashSessionValue(authToken.FingerPrintHash), authToken.SessionTokenExpiresAt); err != nil {
				log.Debug().Err(err).Msg("Error persisting session token")
				gc.JSON(http.StatusServiceUnavailable, gin.H{
					"error":             "temporarily_unavailable",
					"error_description": "Could not complete token issuance",
				})
				return
			}
		}

		if err := h.MemoryStoreProvider.SetUserSession(sessionKey, constants.TokenTypeAccessToken+"_"+authToken.FingerPrint, crypto.HashSessionValue(authToken.AccessToken.Token), authToken.AccessToken.ExpiresAt); err != nil {
			log.Debug().Err(err).Msg("Error persisting access token")
			gc.JSON(http.StatusServiceUnavailable, gin.H{
				"error":             "temporarily_unavailable",
				"error_description": "Could not complete token issuance",
			})
			return
		}

		expiresIn := authToken.AccessToken.ExpiresAt - time.Now().Unix()
		if expiresIn <= 0 {
			expiresIn = 1
		}

		res := map[string]interface{}{
			"access_token": authToken.AccessToken.Token,
			"token_type":   "Bearer",
			"id_token":     authToken.IDToken.Token,
			"scope":        strings.Join(scope, " "),
			"roles":        roles,
			"expires_in":   expiresIn,
		}
		if authToken.RefreshToken != nil {
			res["refresh_token"] = authToken.RefreshToken.Token
			if err := h.MemoryStoreProvider.SetUserSession(sessionKey, constants.TokenTypeRefreshToken+"_"+authToken.FingerPrint, crypto.HashSessionValue(authToken.RefreshToken.Token), authToken.RefreshToken.ExpiresAt); err != nil {
				log.Debug().Err(err).Msg("Error persisting refresh token")
				gc.JSON(http.StatusServiceUnavailable, gin.H{
					"error":             "temporarily_unavailable",
					"error_description": "Could not complete token issuance",
				})
				return
			}
			// Record/refresh the family index on rotation so reuse detection can
			// (a) find and revoke only this lineage's live session and (b) tell a
			// benign double-submit of the just-rotated token from genuine theft.
			// Only written on the refresh grant — first issuance needs no record
			// (reuse can only be detected after a rotation or expiry, and a
			// replay of a never-rotated / logged-out token has no live lineage to
			// protect, which is exactly when the old whole-user nuke did harm).
			if isRefreshTokenGrant && refreshFamilyID != "" {
				h.setRefreshFamilyRecord(sessionKey, refreshFamilyID, refreshFamilyRecord{
					LiveNonce: authToken.FingerPrint,
					PrevNonce: oldRefreshNonce,
					RotatedAt: time.Now().Unix(),
				}, authToken.RefreshToken.ExpiresAt)
			}
		}
		if err := watch.EndIfRevoked(sessionKey, authToken.FingerPrint); err != nil {
			if setsBrowserSession {
				cookie.DeleteSession(gc, h.Config.AppCookieSecure, cookie.ParseSameSite(h.Config.AppCookieSameSite))
			}
			h.respondWatchError(gc, err)
			return
		}
		if setsBrowserSession {
			cookie.SetSession(gc, authToken.FingerPrintHash, h.Config.AppCookieSecure, cookie.ParseSameSite(h.Config.AppCookieSameSite))
		}
		if isRefreshTokenGrant {
			metrics.RecordAuthEvent(metrics.EventTokenRefresh, metrics.StatusSuccess)
		} else {
			metrics.RecordAuthEvent(metrics.EventTokenIssued, metrics.StatusSuccess)
		}
		issuedMetadata, _ := json.Marshal(map[string]string{
			"grant_type": grantType,
			"client_id":  resolvedClient.ClientID,
			"scope":      strings.Join(scope, " "),
		})
		auditAction := constants.AuditTokenIssuedEvent
		if isRefreshTokenGrant {
			auditAction = constants.AuditTokenRefreshedEvent
		}
		h.AuditProvider.LogEvent(audit.Event{
			Action:       auditAction,
			ActorID:      user.ID,
			ActorType:    constants.AuditActorTypeUser,
			ActorEmail:   refs.StringValue(user.Email),
			ResourceType: constants.AuditResourceTypeToken,
			ResourceID:   user.ID,
			Metadata:     string(issuedMetadata),
			IPAddress:    utils.GetIP(gc.Request),
			UserAgent:    utils.GetUserAgent(gc.Request),
		})
		gc.JSON(http.StatusOK, res)
	}
}

// watchSession starts a revocation watch on the session entry a grant is
// exchanging for new tokens. It answers the request and returns nil when that
// session is revoked or cannot be checked.
func (h *httpProvider) watchSession(gc *gin.Context, userID, sessionKey, entryKey string) *memory_store.RevocationWatch {
	watch, err := memory_store.WatchSession(h.MemoryStoreProvider, userID, sessionKey, entryKey)
	if err != nil {
		h.respondWatchError(gc, err)
		return nil
	}
	return watch
}

// respondWatchError answers a grant whose session was revoked with the opaque
// error a replayed token gets, and a store fault with a retryable one.
func (h *httpProvider) respondWatchError(gc *gin.Context, err error) {
	h.Log.Debug().Err(err).Str("func", "respondWatchError").Msg("Session is revoked or cannot be checked")
	if errors.Is(err, memory_store.ErrRevoked) {
		metrics.RecordSecurityEvent("session_revoked_during_grant", "token_endpoint")
		gc.JSON(http.StatusBadRequest, gin.H{
			"error":             "invalid_grant",
			"error_description": "The grant is invalid or has expired",
		})
		return
	}
	gc.JSON(http.StatusServiceUnavailable, gin.H{
		"error":             "temporarily_unavailable",
		"error_description": "Could not complete token issuance",
	})
}

// respondClientAuthError maps a clientauth resolver error to the RFC 6749 §5.2
// token-endpoint error response. Dual-method and missing-client_id map to
// invalid_request (400); everything else is invalid_client (401 when the client
// authenticated via HTTP Basic per §5.2, else 400). For a failed
// client_credentials attempt against a *resolved* client it also writes the
// token.client_credentials_failed audit event — mirroring the historical
// behavior, which audited only known-client failures (not unknown client_ids).
func (h *httpProvider) respondClientAuthError(gc *gin.Context, err error, resolved *schemas.Client, isClientCredentials bool) {
	log := h.Log.With().Str("func", "respondClientAuthError").Logger()

	switch {
	case errors.Is(err, clientauth.ErrMultipleAuthMethods):
		gc.JSON(http.StatusBadRequest, gin.H{
			"error":             "invalid_request",
			"error_description": "Only one client authentication method may be used per request",
		})
		return
	case errors.Is(err, clientauth.ErrMissingClientID):
		gc.JSON(http.StatusBadRequest, gin.H{
			"error":             "invalid_request",
			"error_description": "The client_id parameter is required",
		})
		return
	case errors.Is(err, clientauth.ErrUnsupportedAssertionType):
		gc.JSON(http.StatusBadRequest, gin.H{
			"error":             "invalid_request",
			"error_description": "Unsupported client_assertion_type",
		})
		return
	case errors.Is(err, clientauth.ErrUnauthorizedClient):
		// Client is authenticated-or-not but simply not allowed to use this grant
		// (an interactive client on client_credentials). Returned before secret
		// verification, so this response is identical for any secret — no oracle.
		gc.JSON(http.StatusBadRequest, gin.H{
			"error":             "unauthorized_client",
			"error_description": "This client is not authorized to use this grant type",
		})
		return
	case errors.Is(err, clientauth.ErrClientLookupFailed):
		// A storage error (e.g. transient SQLITE_BUSY under contention), not bad
		// credentials — must NOT be reported as invalid_client (that tells the
		// caller their credentials are permanently wrong and non-retryable,
		// which is false) and must NOT count as a security event (it isn't an
		// attack signal). 503 + temporarily_unavailable tells a well-behaved
		// OAuth client this is worth retrying, unlike a 400.
		log.Warn().Err(err).Msg("client lookup failed (storage error)")
		gc.JSON(http.StatusServiceUnavailable, gin.H{
			"error":             "temporarily_unavailable",
			"error_description": "The authorization server is temporarily unable to handle the request",
		})
		return
	}

	// invalid_client (clientauth.ErrInvalidClient, or any unexpected error).
	metrics.RecordSecurityEvent("invalid_client", "token_endpoint")

	// Audit only a known-client failure on the client_credentials path — mirrors
	// the historical behavior (login.go audits bad_password but not user-not-
	// found). resolved.ID == "" is the synthesized reserved-client fallback,
	// which is not a service_account and must not be audited as one.
	if isClientCredentials && resolved != nil && resolved.ID != "" {
		h.AuditProvider.LogEvent(audit.Event{
			Action:       constants.AuditTokenClientCredentialsFailedEvent,
			ActorID:      resolved.ID,
			ActorType:    constants.AuditActorTypeServiceAccount,
			ResourceType: constants.AuditResourceTypeToken,
			ResourceID:   resolved.ID,
			Metadata:     constants.GrantTypeClientCredentials,
			IPAddress:    utils.GetIP(gc.Request),
			UserAgent:    utils.GetUserAgent(gc.Request),
		})
	}

	log.Debug().Err(err).Msg("client authentication failed")
	// Status selection reproduces the pre-registry behavior exactly:
	//   - HTTP Basic auth failure → 401 + WWW-Authenticate (RFC 6749 §5.2).
	//   - authorization_code with a wrong secret on a resolved (known) client →
	//     401 without WWW-Authenticate (the old confidential-client path).
	//   - everything else (unknown client_id via body, client_credentials
	//     non-Basic) → 400.
	_, _, hasBasicAuth := gc.Request.BasicAuth()
	status := http.StatusBadRequest
	if hasBasicAuth {
		gc.Header("WWW-Authenticate", "Basic realm=\"authorizer\"")
		status = http.StatusUnauthorized
	} else if !isClientCredentials && resolved != nil {
		status = http.StatusUnauthorized
	}
	gc.JSON(status, gin.H{
		"error":             "invalid_client",
		"error_description": "Client authentication failed",
	})
}

// handleClientCredentialsGrant implements the RFC 6749 §4.4 client_credentials
// grant. The client (a service_account) is already authenticated by the
// clientauth resolver; sa is that resolved, active client. This issues a
// stateful access token scoped to a subset of the account's allowed scopes. No
// id_token and no refresh_token are issued — machines re-authenticate on expiry
// (RFC 6749 §4.4.3).
func (h *httpProvider) handleClientCredentialsGrant(gc *gin.Context, sa *schemas.Client, scope, resource string) {
	log := h.Log.With().Str("func", "handleClientCredentialsGrant").Logger()

	// Scope handling (RFC 6749 §3.3 / §5.2). An empty AllowedScopes is DENY-ALL
	// (schema § AllowedScopes comment) — reject rather than issue a scopeless
	// token. The service layer already forbids creating such accounts; this is
	// defense-in-depth.
	allowedScopes := sa.ParsedAllowedScopes()
	if len(allowedScopes) == 0 {
		log.Debug().Msg("service account has no authorized scopes")
		gc.JSON(http.StatusBadRequest, gin.H{
			"error":             "invalid_scope",
			"error_description": "The service account has no authorized scopes",
		})
		return
	}
	allowedSet := make(map[string]struct{}, len(allowedScopes))
	for _, s := range allowedScopes {
		allowedSet[s] = struct{}{}
	}

	var grantedScopes []string
	requestedScopes := strings.Fields(scope)
	if len(requestedScopes) == 0 {
		// No scope requested — grant the full authorized set. This repo's spec
		// does not mandate a default; granting the full authorized set on an
		// omitted scope param is the common client_credentials convention.
		grantedScopes = allowedScopes
	} else {
		// Every requested scope MUST be authorized; reject the whole request
		// otherwise (RFC 6749 §5.2 invalid_scope) rather than silently
		// downgrading, which would hide a client misconfiguration.
		for _, rs := range requestedScopes {
			if _, ok := allowedSet[rs]; !ok {
				log.Debug().Str("scope", rs).Msg("requested scope exceeds allowed scopes")
				gc.JSON(http.StatusBadRequest, gin.H{
					"error":             "invalid_scope",
					"error_description": "The requested scope exceeds the scopes authorized for this service account",
				})
				return
			}
		}
		grantedScopes = requestedScopes
	}

	hostname := parsers.GetHost(gc)
	nonce := uuid.New().String()
	// Namespace the session key so it can never collide with a human user's
	// session key (a bare or login-method-prefixed UUID). ValidateAccessToken
	// reconstructs this exact key from the token's login_method + sub claims.
	sessionKey := constants.AuthRecipeMethodServiceAccount + ":" + sa.ID

	// RFC 8707 audience binding: when the caller supplied a `resource` it becomes
	// the token's `aud`, restricting it to that one resource server. Validated by
	// the caller as an absolute URI. When omitted the audience stays the
	// deployment's global client ID (previous behavior).
	authToken, err := h.TokenProvider.CreateMachineAuthToken(&token.AuthTokenConfig{
		ServiceAccountID: sa.ID,
		ClientID:         sa.ClientID,
		Scope:            grantedScopes,
		Nonce:            nonce,
		LoginMethod:      constants.AuthRecipeMethodServiceAccount,
		HostName:         hostname,
		Resource:         resource,
	})
	if err != nil {
		log.Debug().Err(err).Msg("failed to create machine access token")
		gc.JSON(http.StatusInternalServerError, gin.H{
			"error":             "server_error",
			"error_description": "Could not complete token issuance",
		})
		return
	}

	// Access tokens in this codebase are stateful: register in the memory store
	// or ValidateAccessToken (GraphQL context, gRPC interceptor, profile
	// endpoints) rejects a cryptographically-valid-but-unregistered token.
	if err := h.MemoryStoreProvider.SetUserSession(sessionKey, constants.TokenTypeAccessToken+"_"+nonce, authToken.Token, authToken.ExpiresAt); err != nil {
		log.Debug().Err(err).Msg("failed to persist machine access token")
		gc.JSON(http.StatusServiceUnavailable, gin.H{
			"error":             "temporarily_unavailable",
			"error_description": "Could not complete token issuance",
		})
		return
	}

	expiresIn := authToken.ExpiresAt - time.Now().Unix()
	if expiresIn <= 0 {
		expiresIn = 1
	}

	metrics.RecordAuthEvent(metrics.EventTokenIssued, metrics.StatusSuccess)
	h.AuditProvider.LogEvent(audit.Event{
		Action:       constants.AuditTokenClientCredentialsEvent,
		ActorID:      sa.ID,
		ActorType:    constants.AuditActorTypeServiceAccount,
		ResourceType: constants.AuditResourceTypeToken,
		ResourceID:   sa.ID,
		Metadata:     constants.GrantTypeClientCredentials,
		IPAddress:    utils.GetIP(gc.Request),
		UserAgent:    utils.GetUserAgent(gc.Request),
	})

	// RFC 6749 §5.1: no refresh_token and no id_token for client_credentials.
	gc.JSON(http.StatusOK, gin.H{
		"access_token": authToken.Token,
		"token_type":   "Bearer",
		"expires_in":   expiresIn,
		"scope":        strings.Join(grantedScopes, " "),
	})
}
