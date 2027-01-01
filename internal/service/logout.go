package service

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/gin-gonic/gin"

	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/cookie"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/metrics"
	"github.com/authorizerdev/authorizer/internal/token"
)

// Logout ends the caller's current session: drops the memory-store session
// entry, emits expired Set-Cookie headers, records audit + metrics events.
// Transport-agnostic port of graphqlProvider.Logout.
//
// Permissions: authenticated user.
func (p *provider) Logout(ctx context.Context, meta RequestMetadata) (*model.Response, *ResponseSideEffects, error) {
	log := p.Log.With().Str("func", "Logout").Logger()
	side := &ResponseSideEffects{}

	tokenData, err := p.callerTokenData(ctx, meta)
	if errors.Is(err, token.ErrTemporarilyUnavailable) {
		if sd := p.sessionFromCookie(meta); sd != nil {
			tokenData, err = sd, nil
		}
	}
	if err != nil {
		log.Debug().Err(err).Msg("Failed to get user id from session or access token")
		return nil, nil, callerError(err)
	}
	if tokenData == nil || tokenData.UserID == "" {
		return nil, nil, Unauthenticated("unauthorized")
	}

	sessionKey := tokenData.UserID
	if tokenData.LoginMethod != "" {
		sessionKey = tokenData.LoginMethod + ":" + tokenData.UserID
	}
	deleteErr := p.MemoryStoreProvider.DeleteUserSession(sessionKey, tokenData.Nonce)
	// Also after a failure, or the next page would renew the session before it
	// can be ended. But if nothing will retry, the cookie is the only way left.
	if deleteErr == nil || errors.Is(deleteErr, memory_store.ErrRetryScheduled) {
		for _, c := range cookie.BuildDeleteSessionCookies(meta.HostURL, p.Config.AppCookieSecure, cookie.ParseSameSite(p.Config.AppCookieSameSite)) {
			side.AddCookie(c)
		}
	}
	status, metadata := metrics.StatusSuccess, ""
	if deleteErr != nil {
		log.Error().Err(deleteErr).Msg("Failed to delete user session")
		status, metadata = metrics.StatusFailure, `{"session_ended":"pending"}`
		if !errors.Is(deleteErr, memory_store.ErrRetryScheduled) {
			metadata = `{"session_ended":"failed"}`
		}
	} else {
		metrics.ActiveSessions.Dec()
	}
	metrics.RecordAuthEvent(metrics.EventLogout, status)
	p.AuditProvider.LogEvent(applyDelegationActor(tokenData, audit.Event{
		Action:   constants.AuditLogoutEvent,
		Protocol: meta.Protocol, ActorID: tokenData.UserID,
		ActorType:    constants.AuditActorTypeUser,
		ResourceType: constants.AuditResourceTypeSession,
		ResourceID:   tokenData.UserID,
		Metadata:     metadata,
		IPAddress:    meta.IPAddress,
		UserAgent:    meta.UserAgent,
	}))

	if deleteErr != nil {
		// The session may still be valid, so the user must not be told otherwise.
		return nil, side, Unavailable("could not end the session yet, please try again")
	}
	return &model.Response{Message: "Logged out successfully"}, side, nil
}

// sessionFromCookie reads the session out of the browser's cookie without
// looking it up. It proves only that this server issued the cookie, which is
// enough to end that session and for nothing else.
func (p *provider) sessionFromCookie(meta RequestMetadata) *token.SessionOrAccessTokenData {
	raw, err := cookie.GetSession(&gin.Context{Request: meta.Request})
	if err != nil || raw == "" {
		return nil
	}
	plain, err := crypto.DecryptAES(p.Config.ClientSecret, raw)
	if err != nil {
		return nil
	}
	var sd token.SessionData
	if json.Unmarshal([]byte(plain), &sd) != nil || sd.Subject == "" || sd.Nonce == "" {
		return nil
	}
	return &token.SessionOrAccessTokenData{UserID: sd.Subject, LoginMethod: sd.LoginMethod, Nonce: sd.Nonce}
}
