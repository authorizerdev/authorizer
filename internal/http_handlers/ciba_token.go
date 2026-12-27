package http_handlers

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/metrics"
	"github.com/authorizerdev/authorizer/internal/parsers"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/token"
	"github.com/authorizerdev/authorizer/internal/utils"
)

// handleCIBAGrant serves grant_type=urn:openid:params:grant-type:ciba (CIBA
// Core 1.0 §10.1, poll mode). client is the authenticated service account.
//
// An approval is final: once the user approved before expiry, the client can
// redeem it once, even if its next poll lands after expires_at (the record is
// kept for a grace period). Undecided requests expire at expires_at.
func (h *httpProvider) handleCIBAGrant(gc *gin.Context, client *schemas.Client, authReqID string) {
	log := h.Log.With().Str("func", "handleCIBAGrant").Logger()
	fail := func(status int, code, desc string) {
		metrics.RecordSecurityEvent("ciba_token", code)
		gc.JSON(status, gin.H{"error": code, "error_description": desc})
	}

	if !client.HasGrantType(constants.GrantTypeCIBA) {
		fail(http.StatusBadRequest, "unauthorized_client", "This client is not registered for CIBA")
		return
	}
	if authReqID == "" {
		fail(http.StatusBadRequest, "invalid_request", "auth_req_id is required")
		return
	}
	reqHash := cibaHash(authReqID)
	req, err := h.loadCIBARequest(reqHash)
	if err != nil {
		log.Debug().Err(err).Msg("could not load CIBA request")
		fail(http.StatusInternalServerError, "server_error", "Could not process the request")
		return
	}
	if req == nil || req.ClientID != client.ClientID {
		fail(http.StatusBadRequest, "invalid_grant", "auth_req_id is invalid")
		return
	}

	decision, err := h.loadCIBADecision(reqHash)
	if err != nil {
		log.Debug().Err(err).Msg("could not load CIBA decision")
		fail(http.StatusInternalServerError, "server_error", "Could not process the request")
		return
	}
	now := time.Now().Unix()
	if decision == nil {
		if now > req.ExpiresAt {
			h.recordCIBAExpiry(gc, client, req, reqHash, now)
			fail(http.StatusBadRequest, "expired_token", "The request has expired")
			return
		}
		// Polling faster than the interval: slow_down, and the interval grows
		// by 5 seconds for this request (CIBA §11). The poll marker lives one
		// second less than the interval, because the in-memory store treats an
		// entry as live through its expiry second.
		slowdowns := int64(0)
		if v, err := h.MemoryStoreProvider.GetCache(cibaSlowdownsKey(reqHash)); err == nil && v != "" {
			slowdowns, _ = strconv.ParseInt(v, 10, 64)
		}
		interval := req.Interval + cibaSlowDownStep*slowdowns
		markerTTL := interval - 1
		if markerTTL < 1 {
			markerTTL = 1
		}
		claimed, err := h.MemoryStoreProvider.SetCacheNX(cibaPollKey(reqHash), "1", markerTTL)
		if err != nil {
			fail(http.StatusInternalServerError, "server_error", "Could not process the request")
			return
		}
		if !claimed {
			_, _ = h.MemoryStoreProvider.IncrementCache(cibaSlowdownsKey(reqHash), cibaRemainingTTL(req, now))
			fail(http.StatusBadRequest, "slow_down", "Polling too fast; increase the interval by 5 seconds")
			return
		}
		gc.JSON(http.StatusBadRequest, gin.H{
			"error":             "authorization_pending",
			"error_description": "The user has not yet approved the request",
		})
		return
	}
	if !decision.Approved {
		fail(http.StatusBadRequest, "access_denied", "The user denied the request")
		return
	}

	// Single redemption (CIBA §10.1.1): claimed before minting.
	claimed, err := h.MemoryStoreProvider.SetCacheNX(cibaRedeemedKey(reqHash), "1", cibaRemainingTTL(req, now))
	if err != nil {
		fail(http.StatusInternalServerError, "server_error", "Could not process the request")
		return
	}
	if !claimed {
		fail(http.StatusBadRequest, "invalid_grant", "auth_req_id has already been used")
		return
	}

	// The user approved, but may have been revoked since.
	user, err := h.StorageProvider.GetUserByID(gc, req.UserID)
	switch {
	case storage.IsNotFound(err):
		fail(http.StatusBadRequest, "access_denied", "The user is no longer active")
		return
	case err != nil:
		log.Debug().Err(err).Msg("could not load the approving user")
		fail(http.StatusInternalServerError, "server_error", "Could not process the request")
		return
	}
	if user.RevokedTimestamp != nil {
		fail(http.StatusBadRequest, "access_denied", "The user is no longer active")
		return
	}

	hostname := parsers.GetHost(gc)
	details := decodeAuthorizationDetails(req.AuthorizationDetails)
	// No SessionID: a token without `sid` cannot authenticate at Authorizer's
	// own API (delegationSessionIsLive), which with the resource and
	// authorizer: scope refusals keeps CIBA tokens to external resource servers.
	accessToken, err := h.TokenProvider.CreateDelegatedAccessToken(&token.DelegationTokenConfig{
		Subject:              user.ID,
		Actor:                map[string]interface{}{"sub": client.ClientID},
		Audience:             req.Resource,
		Scope:                req.Scopes,
		ClientID:             client.ClientID,
		HostName:             hostname,
		AuthorizationDetails: details,
		CIBA: map[string]interface{}{
			"req":         cibaHash(authReqID),
			"msg":         cibaHash(req.BindingMessage),
			"approved_at": decision.DecidedAt,
		},
	})
	if err != nil {
		log.Debug().Err(err).Msg("failed to mint CIBA access token")
		fail(http.StatusInternalServerError, "server_error", "Could not complete token issuance")
		return
	}
	idToken, _, err := h.TokenProvider.CreateIDToken(&token.AuthTokenConfig{
		User:        cibaIDTokenUser(user, req.Scopes),
		HostName:    hostname,
		ClientID:    client.ClientID,
		Scope:       req.Scopes,
		AuthTime:    decision.AuthTime,
		LoginMethod: decision.LoginMethod,
	})
	if err != nil {
		log.Debug().Err(err).Msg("failed to mint CIBA ID token")
		fail(http.StatusInternalServerError, "server_error", "Could not complete token issuance")
		return
	}

	metadata, _ := json.Marshal(map[string]string{
		"grant_type": constants.GrantTypeCIBA,
		"request":    reqHash,
		"resource":   req.Resource,
		"scope":      strings.Join(req.Scopes, " "),
		"token_id":   accessToken.ID,
	})
	h.AuditProvider.LogEvent(audit.Event{
		Action:       constants.AuditCIBATokenIssuedEvent,
		ActorID:      client.ID,
		ActorType:    constants.AuditActorTypeServiceAccount,
		ResourceType: constants.AuditResourceTypeToken,
		ResourceID:   user.ID,
		Metadata:     string(metadata),
		IPAddress:    utils.GetIP(gc.Request),
		UserAgent:    utils.GetUserAgent(gc.Request),
	})
	metrics.RecordAuthEvent(metrics.EventTokenIssued, metrics.StatusSuccess)

	expiresIn := accessToken.ExpiresAt - time.Now().Unix()
	if expiresIn <= 0 {
		expiresIn = 1
	}
	// OIDC Core §3.1.3.3 token response, no refresh token. scope is always
	// returned (RFC 6749 §5.1 requires it whenever it differs from the
	// request). authorization_details is returned as granted (RFC 9396 §7).
	resp := gin.H{
		"access_token": accessToken.Token,
		"token_type":   "Bearer",
		"expires_in":   expiresIn,
		"id_token":     idToken,
		"scope":        strings.Join(req.Scopes, " "),
	}
	if len(details) > 0 {
		resp["authorization_details"] = details
	}
	gc.JSON(http.StatusOK, resp)
}

// recordCIBAExpiry writes the ciba.expired audit event and metric the first
// time a poll finds an undecided request expired. Every expired request makes
// the same store call, so a request that could never reach a user (UserID
// empty) cannot be told apart by timing; only real ones are recorded.
func (h *httpProvider) recordCIBAExpiry(gc *gin.Context, client *schemas.Client, req *cibaRequest, reqHash string, now int64) {
	first, err := h.MemoryStoreProvider.SetCacheNX(cibaExpiredKey(reqHash), "1", cibaRemainingTTL(req, now))
	if err != nil {
		h.Log.Debug().Err(err).Msg("could not record CIBA expiry")
		return
	}
	if !first || req.UserID == "" {
		return
	}
	h.AuditProvider.LogEvent(audit.Event{
		Action:       constants.AuditCIBAExpiredEvent,
		ActorID:      client.ID,
		ActorType:    constants.AuditActorTypeServiceAccount,
		ResourceType: constants.AuditResourceTypeUser,
		ResourceID:   req.UserID,
		Metadata:     cibaAuditMetadata(reqHash, req.Resource, req.BindingMessage),
		IPAddress:    utils.GetIP(gc.Request),
		UserAgent:    utils.GetUserAgent(gc.Request),
	})
	metrics.RecordCIBAOutcome(client.ClientID, metrics.CIBAOutcomeExpired, -1)
}

// cibaRemainingTTL is how long state tied to req must live: until its record
// expires. Never below 1 second, because a TTL of 0 means "no expiry" to Redis.
func cibaRemainingTTL(req *cibaRequest, now int64) int64 {
	if ttl := req.ExpiresAt - now + cibaGraceSeconds; ttl > 1 {
		return ttl
	}
	return 1
}

// cibaIDTokenUser is the user as the CIBA ID token may describe them: the id
// and roles, plus only the profile fields the approved scopes allow.
// CreateIDToken copies every field of the user it is given into claims, so
// the redaction happens here rather than in a second ID token builder.
func cibaIDTokenUser(u *schemas.User, scopes []string) *schemas.User {
	out := &schemas.User{ID: u.ID, Roles: u.Roles, IsActive: u.IsActive}
	for _, s := range scopes {
		switch s {
		case "email":
			out.Email = u.Email
			out.EmailVerifiedAt = u.EmailVerifiedAt
		case "profile":
			out.GivenName = u.GivenName
			out.FamilyName = u.FamilyName
			out.MiddleName = u.MiddleName
			out.Nickname = u.Nickname
			out.Picture = u.Picture
			out.Gender = u.Gender
			out.Birthdate = u.Birthdate
			out.UpdatedAt = u.UpdatedAt
		case "phone":
			out.PhoneNumber = u.PhoneNumber
			out.PhoneNumberVerifiedAt = u.PhoneNumberVerifiedAt
		}
	}
	return out
}
