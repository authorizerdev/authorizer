package service

import (
	"encoding/json"

	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// Values of the "reason" metadata key of user.login_failed and user.otp_failed.
const (
	auditReasonBadPassword    = "bad_password"
	auditReasonAccountRevoked = "account_revoked"
	auditReasonMFALocked      = "mfa_locked"
	auditReasonInvalidCode    = "invalid_code"
	auditReasonCodeExpired    = "code_expired"
	auditReasonCodeNotFound   = "code_not_found"
)

// Values of the "factor" metadata key: what the user completed the login with.
const (
	auditFactorTOTP         = "totp"
	auditFactorRecoveryCode = "recovery_code"
	auditFactorEmailOTP     = "email_otp"
	auditFactorSMSOTP       = "sms_otp"
	auditFactorWebauthn     = "webauthn"
	auditFactorSkipped      = "skipped"
)

// auditUser records an event a user caused on their own account. metadata must
// never hold a password, a code or a token.
func (p *provider) auditUser(meta RequestMetadata, user *schemas.User, action, resourceType string, metadata map[string]string) {
	var blob string
	if len(metadata) > 0 {
		b, _ := json.Marshal(metadata)
		blob = string(b)
	}
	p.AuditProvider.LogEvent(audit.Event{
		Action:       action,
		Protocol:     meta.Protocol,
		ActorID:      user.ID,
		ActorType:    constants.AuditActorTypeUser,
		ActorEmail:   refs.StringValue(user.Email),
		ResourceType: resourceType,
		ResourceID:   user.ID,
		IPAddress:    meta.IPAddress,
		UserAgent:    meta.UserAgent,
		Metadata:     blob,
	})
}

// auditLoginFailed records a refused login of a known account. The reason is
// for the operator only; callers keep answering with their generic error.
// loginMethod may be empty where the caller cannot tell it.
func (p *provider) auditLoginFailed(meta RequestMetadata, user *schemas.User, loginMethod, reason string) {
	metadata := map[string]string{"reason": reason}
	if loginMethod != "" {
		metadata["login_method"] = loginMethod
	}
	p.auditUser(meta, user, constants.AuditLoginFailedEvent, constants.AuditResourceTypeUser, metadata)
}

// auditMFALogin records the login that an MFA or verification step completed.
// An org SSO login is recorded by auditSSOCompletion instead, as it is when no
// MFA step interrupts it.
func (p *provider) auditMFALogin(meta RequestMetadata, user *schemas.User, sso *mfaSSOLogin, factor string) {
	if sso != nil && sso.AuditAction != "" {
		return
	}
	p.auditUser(meta, user, constants.AuditLoginSuccessEvent, constants.AuditResourceTypeSession,
		map[string]string{"factor": factor})
}

// auditLockout records that failed attempts locked a check, once per lockout:
// attempts is the counter after this attempt, and only the first one over max
// writes a row. Later ones are counted by the security event metric, so a
// running brute force cannot flood the audit log.
func (p *provider) auditLockout(meta RequestMetadata, user *schemas.User, action, factor string, attempts, max int64) {
	if attempts != max+1 {
		return
	}
	p.auditUser(meta, user, action, constants.AuditResourceTypeUser, map[string]string{"factor": factor})
}
