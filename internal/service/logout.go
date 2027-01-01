package service

import (
	"context"

	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/cookie"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/metrics"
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
	for _, c := range cookie.BuildDeleteSessionCookies(meta.HostURL, p.Config.AppCookieSecure, cookie.ParseSameSite(p.Config.AppCookieSameSite)) {
		side.AddCookie(c)
	}
	deleteErr := p.MemoryStoreProvider.DeleteUserSession(sessionKey, tokenData.Nonce)
	status, metadata := metrics.StatusSuccess, ""
	if deleteErr != nil {
		log.Error().Err(deleteErr).Msg("Failed to delete user session")
		status, metadata = metrics.StatusFailure, `{"session_ended":"pending"}`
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
		// The side effects are returned as well: the cookie must go even so, or
		// the next page would renew the session before it can be ended.
		return nil, side, Unavailable("could not end the session yet, please try again")
	}
	return &model.Response{Message: "Logged out successfully"}, side, nil
}
