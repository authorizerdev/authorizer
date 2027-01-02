package http_handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/memory_store"
)

// The memory-store session entry IS the revocation record in this codebase.
// Logout, password reset, admin session-wipe and /oauth/revoke all revoke by
// deleting it, and nothing else records revocation anywhere. Every surface that
// needs to answer "is this token still live?" therefore has to read it:
// token.validateStatefulAccessToken does so on every authenticated request, and
// the two token-facing endpoints in this package do so through the helpers here.
//
// They exist as one definition rather than two inline copies because
// /oauth/introspect and /oauth/revoke now ask exactly the same question, and a
// second copy is a second place for the answer to drift.

// sessionEntryMatches reports whether the memory store still holds this exact
// token under the given entry key.
//
// The VALUE is compared, not merely the entry's existence, to stay identical to
// token.validateStatefulAccessToken — one definition of "this token is the live
// one", not two.
//
// Note it does NOT demote a merely superseded token: the refresh grant mints a
// fresh nonce and leaves the previous nonce's entries alone, so a still-unexpired
// predecessor legitimately keeps its own live entry until it expires.
//
// An error means that the store could not answer, so the token may be live.
func (h *httpProvider) sessionEntryMatches(sessionKey, entryKey, presented string) (bool, error) {
	stored, err := h.MemoryStoreProvider.GetUserSession(sessionKey, entryKey)
	if memory_store.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// Dual-read against the stored digest — see crypto.VerifySessionValue. The
	// client_credentials path writes the raw token rather than a digest, which
	// that function's legacy branch handles.
	return crypto.VerifySessionValue(presented, stored), nil
}

// claimsSessionKey derives the memory-store session key a token addresses.
// Mirrors token.validateStatefulAccessToken and RevokeRefreshTokenHandler: the
// shape is "<login_method>:<sub>", or a bare "<sub>" when the token carries no
// login_method.
func claimsSessionKey(claims map[string]interface{}) string {
	sub, _ := claims["sub"].(string)
	if sub == "" {
		return ""
	}
	if lm, _ := claims["login_method"].(string); lm != "" {
		return lm + ":" + sub
	}
	return sub
}

// answerUnavailable is the answer to a credential whose session could not be
// looked up (token.ErrTemporarilyUnavailable). Calling it invalid would make the
// client discard it.
func answerUnavailable(gc *gin.Context) {
	gc.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{
		"error":             "temporarily_unavailable",
		"error_description": "The request could not be checked; please retry",
	})
}

// tokenIssuedTo reports whether the token was issued to this client.
//
// A token's aud is its client's client_id, except for client_credentials
// tokens. Their aud is the deployment's client_id (see
// machineAccessTokenAudience), and client_id names the service account.
// A resource-bound token still belongs to no client here.
func (h *httpProvider) tokenIssuedTo(claims map[string]interface{}, clientID string) bool {
	if audienceMatchesIntrospect(claims["aud"], clientID) {
		return true
	}
	issuedTo, _ := claims["client_id"].(string)
	return issuedTo != "" && issuedTo == clientID && audienceMatchesIntrospect(claims["aud"], h.Config.ClientID)
}
