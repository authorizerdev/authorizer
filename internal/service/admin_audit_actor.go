package service

import (
	"context"

	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/refs"
)

// logAdminEvent records an audit event for an operation on the admin surface
// that an org-admin may also perform (organizations, members, SCIM endpoints,
// verified domains, per-org SSO connections, SAML IdP config).
//
// It stamps the actor from the caller, the same way requireOrgAdmin decided who
// the caller is:
//
//   - a super-admin (admin secret or dashboard session) is recorded exactly as
//     before: ActorType admin with no ActorID. Super-admin has no per-person
//     identity to record.
//   - an org-admin (a user access/session token) is recorded as ActorType admin
//     with that user's id and email. Before this, an org-admin's action was
//     indistinguishable from the platform super-admin's.
//
// Protocol, IP address and user agent are always taken from meta.
func (p *provider) logAdminEvent(ctx context.Context, meta RequestMetadata, ev audit.Event) {
	ev.ActorType = constants.AuditActorTypeAdmin
	ev.ActorID, ev.ActorEmail = p.orgAdminActor(ctx, meta)
	ev.Protocol = meta.Protocol
	ev.IPAddress = meta.IPAddress
	ev.UserAgent = meta.UserAgent
	p.AuditProvider.LogEvent(ev)
}

// orgAdminActor returns the id and email of the user behind a non-super-admin
// admin call, or empty strings for a super-admin or an unresolvable caller.
// Super-admin is checked first so a request carrying both an admin credential
// and a user token is attributed to the credential that authorized it.
func (p *provider) orgAdminActor(ctx context.Context, meta RequestMetadata) (string, string) {
	if p.requireSuperAdmin(ctx, meta) == nil {
		return "", ""
	}
	tokenData, err := p.callerTokenData(ctx, meta)
	if err != nil || tokenData == nil || tokenData.UserID == "" {
		return "", ""
	}
	email := ""
	if user, uErr := p.StorageProvider.GetUserByID(ctx, tokenData.UserID); uErr == nil && user != nil {
		email = refs.StringValue(user.Email)
	}
	return tokenData.UserID, email
}
