package http_handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/authorizerdev/authorizer/internal/token"
)

// Claim name lists for each OIDC Core §5.4 scope group. Kept as []string
// rather than map sets because the only operation performed on them is
// iteration, and slices are immutable when used this way (no accidental
// delete/assign during iteration can corrupt the shared state across
// requests). MUST NOT be mutated at runtime.
var (
	userInfoProfileClaims = []string{
		"name",
		"family_name",
		"given_name",
		"middle_name",
		"nickname",
		"preferred_username",
		"profile",
		"picture",
		"website",
		"gender",
		"birthdate",
		"zoneinfo",
		"locale",
		"updated_at",
	}
	userInfoEmailClaims = []string{
		"email",
		"email_verified",
	}
	userInfoPhoneClaims = []string{
		"phone_number",
		"phone_number_verified",
	}
	userInfoAddressClaims = []string{
		"address",
	}
)

// extractScopesFromAccessToken returns the lowercase scope set encoded in
// the access token. It accepts both the OAuth 2.0 RFC 6749 §3.3 space-
// delimited string form ("openid profile email") and the JSON array form
// produced by `jwt.MapClaims` when the token's `scope` claim is a JSON
// array. It is nil-safe.
func extractScopesFromAccessToken(claims map[string]interface{}) map[string]struct{} {
	out := map[string]struct{}{}
	if claims == nil {
		return out
	}
	switch v := claims["scope"].(type) {
	case string:
		for _, s := range strings.Fields(v) {
			out[strings.ToLower(s)] = struct{}{}
		}
	case []interface{}:
		for _, item := range v {
			if s, ok := item.(string); ok {
				out[strings.ToLower(s)] = struct{}{}
			}
		}
	}
	return out
}

// filterUserInfoByScopes implements OIDC Core §5.4: only the claims
// permitted by the requested scope groups are returned. The "sub" claim
// is always returned. Standard scope groups are profile, email, phone,
// address. Custom or unknown claims are not returned in strict mode.
func filterUserInfoByScopes(full map[string]interface{}, scopes map[string]struct{}) map[string]interface{} {
	filtered := map[string]interface{}{
		"sub": full["sub"],
	}
	// allow copies every claim key from the granted scope group into the
	// filtered response, but only when there's an actual value. Per OIDC
	// Core §5.3.2/§5.1 a claim with no value must be OMITTED, not emitted
	// as JSON null or an empty string — conformance validators reject both
	// as "not a string with content".
	allow := func(group []string) {
		for _, k := range group {
			v, ok := full[k]
			if !ok || v == nil {
				continue
			}
			if s, isStr := v.(string); isStr && strings.TrimSpace(s) == "" {
				continue
			}
			filtered[k] = v
		}
	}
	if _, ok := scopes["profile"]; ok {
		allow(userInfoProfileClaims)
	}
	if _, ok := scopes["email"]; ok {
		allow(userInfoEmailClaims)
	}
	if _, ok := scopes["phone"]; ok {
		allow(userInfoPhoneClaims)
	}
	if _, ok := scopes["address"]; ok {
		allow(userInfoAddressClaims)
	}
	return filtered
}

func (h *httpProvider) UserInfoHandler() gin.HandlerFunc {
	log := h.Log.With().Str("func", "UserInfoHandler").Logger()
	return func(gc *gin.Context) {
		accessToken, err := h.TokenProvider.GetAccessToken(gc)
		if err != nil {
			log.Debug().Msg("Error getting access token")
			// RFC 6750 §3: No credentials - return 401 with WWW-Authenticate
			gc.Header("WWW-Authenticate", `Bearer realm="authorizer"`)
			gc.JSON(http.StatusUnauthorized, gin.H{
				"error":             "invalid_request",
				"error_description": "No access token provided",
			})
			return
		}
		// Not ValidateAccessToken: /userinfo must also answer third-party
		// (including self-registered) clients, and its response is filtered
		// by the token's scopes below.
		claims, err := h.TokenProvider.ValidateUserInfoAccessToken(gc, accessToken)
		if errors.Is(err, token.ErrTemporarilyUnavailable) {
			answerUnavailable(gc)
			return
		}
		if err != nil {
			log.Debug().Msg("Error validating access token")
			// RFC 6750 §3.1: Invalid token - return 401 with error details
			gc.Header("WWW-Authenticate", `Bearer realm="authorizer", error="invalid_token", error_description="The access token is invalid or has expired"`)
			gc.JSON(http.StatusUnauthorized, gin.H{
				"error":             "invalid_token",
				"error_description": "The access token is invalid or has expired",
			})
			return
		}
		userID, _ := claims["sub"].(string)
		user, err := h.StorageProvider.GetUserByID(gc, userID)
		if err != nil {
			log.Debug().Msg("Error getting user by ID")
			gc.Header("WWW-Authenticate", `Bearer realm="authorizer", error="invalid_token", error_description="The user associated with this token was not found"`)
			gc.JSON(http.StatusUnauthorized, gin.H{
				"error":             "invalid_token",
				"error_description": "The user associated with this token was not found",
			})
			return
		}
		apiUser := user.AsAPIUser()
		userBytes, err := json.Marshal(apiUser)
		if err != nil {
			log.Debug().Msg("Error marshalling user")
			gc.JSON(http.StatusInternalServerError, gin.H{
				"error":             "server_error",
				"error_description": "Failed to process user data",
			})
			return
		}
		full := map[string]interface{}{}
		if err := json.Unmarshal(userBytes, &full); err != nil {
			log.Debug().Msg("Error unmarshalling user")
			gc.JSON(http.StatusInternalServerError, gin.H{
				"error":             "server_error",
				"error_description": "Failed to process user data",
			})
			return
		}
		// OIDC Core §5.3.2: sub claim MUST always be returned.
		full["sub"] = userID

		// OIDC Core §5.4: the returned claims MUST be filtered by the scope
		// set encoded in the access token. Always strict — no lenient mode.
		scopes := extractScopesFromAccessToken(claims)
		gc.JSON(http.StatusOK, filterUserInfoByScopes(full, scopes))
	}
}
