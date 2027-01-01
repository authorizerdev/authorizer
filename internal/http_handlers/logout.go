package http_handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/authorizerdev/authorizer/internal/asyncutil"
	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/cookie"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/metrics"
	"github.com/authorizerdev/authorizer/internal/parsers"
	"github.com/authorizerdev/authorizer/internal/token"
	"github.com/authorizerdev/authorizer/internal/utils"
	"github.com/authorizerdev/authorizer/internal/validators"
)

// logoutConfirmTemplate is the gin template name for the OIDC RP-initiated
// logout confirmation page. The template lives at
// web/templates/logout_confirm.tmpl and is loaded by NewRouter() via
// LoadHTMLGlob, the same way the other authorize_* templates are.
const logoutConfirmTemplate = "logout_confirm.tmpl"

// Handler to logout user
func (h *httpProvider) LogoutHandler() gin.HandlerFunc {
	log := h.Log.With().Str("func", "LogoutHandler").Logger()
	return func(gc *gin.Context) {
		// OIDC RP-initiated logout uses GET on the end_session_endpoint.
		// Without protection, an attacker can place <img src="/logout">
		// on a page they control and the victim's browser will silently
		// terminate their session via the cookie. Defence-in-depth:
		//
		//   - GET with an id_token_hint issued to the SIGNED-IN user →
		//     proceed. A valid signature alone is not enough: anyone can
		//     obtain a genuine ID token for their own account and embed it
		//     in <img src="/logout?id_token_hint=..."> to sign out every
		//     visitor, so the hint's sub must match the session's.
		//   - GET without id_token_hint → render an HTML confirmation
		//     page; only the POST that follows actually deletes the
		//     session
		//   - POST → proceed unconditionally (existing behaviour; CSRF
		//     middleware enforces Origin/Referer for all POSTs)
		if gc.Request.Method == http.MethodGet {
			idTokenHint := strings.TrimSpace(gc.Query("id_token_hint"))
			if idTokenHint == "" || !h.idTokenHintMatchesSession(gc, idTokenHint) {
				log.Debug().Bool("had_hint", idTokenHint != "").Msg("serving logout confirmation page")
				gc.Header("Cache-Control", "no-store")
				gc.HTML(http.StatusOK, logoutConfirmTemplate, gin.H{
					"redirect_uri":             gc.Query("redirect_uri"),
					"post_logout_redirect_uri": gc.Query("post_logout_redirect_uri"),
					"state":                    gc.Query("state"),
				})
				return
			}
			// Valid id_token_hint — fall through to the normal logout flow.
		}

		// OIDC RP-Initiated Logout 1.0 §3 uses post_logout_redirect_uri.
		// Fall back to the legacy redirect_uri for backward compatibility.
		redirectURL := strings.TrimSpace(gc.Query("post_logout_redirect_uri"))
		if redirectURL == "" {
			redirectURL = strings.TrimSpace(gc.PostForm("post_logout_redirect_uri"))
		}
		if redirectURL == "" {
			redirectURL = strings.TrimSpace(gc.Query("redirect_uri"))
		}
		if redirectURL == "" {
			redirectURL = strings.TrimSpace(gc.PostForm("redirect_uri"))
		}

		// state, when present, MUST be echoed on the final redirect per
		// OIDC RP-Initiated Logout §3.
		state := strings.TrimSpace(gc.Query("state"))
		if state == "" {
			state = strings.TrimSpace(gc.PostForm("state"))
		}
		// get fingerprint hash
		fingerprintHash, err := cookie.GetSession(gc)
		if err != nil {
			log.Debug().Err(err).Msg("failed GetSession")
			gc.JSON(http.StatusUnauthorized, gin.H{
				"error": "unauthorized",
			})
			return
		}

		decryptedFingerPrint, err := crypto.DecryptAES(h.ClientSecret, fingerprintHash)
		if err != nil {
			log.Debug().Err(err).Msg("failed to decrypt fingerprint")
			gc.JSON(http.StatusUnauthorized, gin.H{
				"error": "unauthorized",
			})
			return
		}

		var sessionData token.SessionData
		err = json.Unmarshal([]byte(decryptedFingerPrint), &sessionData)
		if err != nil {
			log.Debug().Err(err).Msg("failed to unmarshal session data")
			gc.JSON(http.StatusUnauthorized, gin.H{
				"error": "unauthorized",
			})
			return
		}

		userID := sessionData.Subject
		loginMethod := sessionData.LoginMethod
		sessionToken := userID
		if loginMethod != "" {
			sessionToken = loginMethod + ":" + userID
		}

		// A failure changes the answer, not the rest: the other applications must
		// still hear of it, and this browser must forget the session, unless the
		// cookie is the only way left to end it.
		deleteErr := h.MemoryStoreProvider.DeleteUserSession(sessionToken, sessionData.Nonce)
		status, metadata := metrics.StatusSuccess, ""
		if deleteErr != nil {
			log.Error().Err(deleteErr).Msg("failed to delete user session")
			status, metadata = metrics.StatusFailure, `{"session_ended":"pending"}`
			if !errors.Is(deleteErr, memory_store.ErrRetryScheduled) {
				metadata = `{"session_ended":"failed"}`
			}
		}
		if deleteErr == nil || errors.Is(deleteErr, memory_store.ErrRetryScheduled) {
			cookie.DeleteSession(gc, h.Config.AppCookieSecure, cookie.ParseSameSite(h.Config.AppCookieSameSite))
		}
		metrics.RecordAuthEvent(metrics.EventLogout, status)
		if deleteErr == nil {
			metrics.ActiveSessions.Dec()
		}
		h.AuditProvider.LogEvent(audit.Event{
			Action:       constants.AuditSessionTerminatedEvent,
			ActorID:      userID,
			ActorType:    constants.AuditActorTypeUser,
			ResourceType: constants.AuditResourceTypeSession,
			ResourceID:   userID,
			Metadata:     metadata,
			IPAddress:    utils.GetIP(gc.Request),
			UserAgent:    utils.GetUserAgent(gc.Request),
		})

		// OIDC Back-Channel Logout 1.0: when configured, fire a signed
		// logout_token POST to the operator-supplied URI. Done in a
		// goroutine with a 5-second HTTP timeout so the user-facing
		// logout response is never blocked by a slow receiver.
		if strings.TrimSpace(h.Config.BackchannelLogoutURI) != "" {
			hostname := parsers.GetHost(gc)
			uri, host, sub, sid := h.Config.BackchannelLogoutURI, hostname, userID, sessionData.Nonce
			asyncutil.Go(h.Log, func() {
				if err := h.TokenProvider.NotifyBackchannelLogout(context.Background(), uri, &token.BackchannelLogoutConfig{
					HostName:  host,
					Subject:   sub,
					SessionID: sid,
				}); err != nil {
					log.Debug().Err(err).Msg("backchannel logout notification failed")
				}
			})
		}

		if deleteErr != nil {
			gc.JSON(http.StatusServiceUnavailable, gin.H{
				"error":             "temporarily_unavailable",
				"error_description": "The session could not be ended yet; please retry",
			})
			return
		}

		if redirectURL != "" {
			hostname := parsers.GetHost(gc)
			if !validators.IsValidRedirectURI(redirectURL, h.Config.AllowedOrigins, hostname) {
				// OIDC RP-Initiated Logout §2: invalid post_logout_redirect_uri
				// MUST NOT redirect there; silently ignore and use default.
				// https://openid.net/specs/openid-connect-rpinitiated-1_0.html#RPLogout
				log.Debug().Msg("Invalid post_logout_redirect_uri, ignoring")
				redirectURL = ""
			}
		}
		if redirectURL != "" {
			// Append state if supplied (OIDC RP-Initiated Logout §3).
			finalURL := redirectURL
			if state != "" {
				if strings.Contains(finalURL, "?") {
					finalURL = finalURL + "&state=" + url.QueryEscape(state)
				} else {
					finalURL = finalURL + "?state=" + url.QueryEscape(state)
				}
			}
			gc.Redirect(http.StatusFound, finalURL)
		} else {
			gc.JSON(http.StatusOK, gin.H{
				"message": "Logged out successfully",
			})
		}
	}
}

// idTokenHintMatchesSession reports whether a logout id_token_hint is a valid
// ID token for the user signed in on this browser. Without the subject match a
// hint only proves that SOME account exists, which any visitor can arrange.
func (h *httpProvider) idTokenHintMatchesSession(gc *gin.Context, idTokenHint string) bool {
	if !h.isValidIDTokenHint(idTokenHint) {
		return false
	}
	claims, err := h.TokenProvider.ParseJWTToken(idTokenHint)
	if err != nil {
		return false
	}
	hintSub, _ := claims["sub"].(string)
	sessionCookie, err := cookie.GetSession(gc)
	if err != nil || hintSub == "" {
		return false
	}
	decrypted, err := crypto.DecryptAES(h.ClientSecret, sessionCookie)
	if err != nil {
		return false
	}
	var sd token.SessionData
	if err := json.Unmarshal([]byte(decrypted), &sd); err != nil {
		return false
	}
	return sd.Subject == hintSub
}

// isValidIDTokenHint verifies a logout id_token_hint by parsing the JWT
// against the server's own signing key. The token does not need to be
// unexpired (the OIDC spec explicitly allows expired ID tokens as logout
// hints) — only that the signature is valid and the token claims to have
// been issued by this server. This is enough to defeat the
// <img src="/logout"> CSRF vector because an attacker on a third-party
// page cannot synthesise a valid signature.
func (h *httpProvider) isValidIDTokenHint(idTokenHint string) bool {
	if idTokenHint == "" {
		return false
	}
	claims, err := h.TokenProvider.ParseJWTToken(idTokenHint)
	if err != nil || claims == nil {
		return false
	}
	// Sanity-check that this looks like an ID token (not, say, a refresh
	// token someone tried to slip through).
	if tt, ok := claims["token_type"].(string); ok && tt != "" && tt != "id_token" {
		return false
	}
	return true
}
