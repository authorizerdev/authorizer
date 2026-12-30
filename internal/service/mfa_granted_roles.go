package service

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// mfaGrantedRolesKey holds roles the SERVER granted to a login that an MFA
// challenge interrupted (today: an org SSO login's SCIM-group-derived roles).
// They are not a client request, so they are not re-validated against the
// configured role list the way login's carried roles request is (they are
// never in --roles), only added to the issued token.
//
// dropMFARoles clears this key by name along with mfaRolesKey, so every
// completion endpoint that spends the session also clears these. A new key
// carried with the MFA session must be added there.
func mfaGrantedRolesKey(mfaSession string) string {
	return mfaRolesKey(mfaSession) + ":granted"
}

// carryMFAGrantedRoles stores granted with mfaSession until expiresAt. A
// failed write is returned: losing them would silently mint a token without
// roles the login was entitled to.
func (p *provider) carryMFAGrantedRoles(mfaSession string, granted []string, expiresAt int64) error {
	if mfaSession == "" || len(granted) == 0 {
		return nil
	}
	ttl := mfaSessionExpiry(expiresAt) - time.Now().Unix()
	if ttl <= 0 {
		return nil
	}
	blob, err := json.Marshal(granted)
	if err != nil {
		return err
	}
	return p.MemoryStoreProvider.SetCache(mfaGrantedRolesKey(mfaSession), string(blob), ttl)
}

// loadMFAGrantedRoles returns the roles carryMFAGrantedRoles stored for
// mfaSession, or nil when none were carried.
func (p *provider) loadMFAGrantedRoles(mfaSession string) ([]string, error) {
	if mfaSession == "" {
		return nil, nil
	}
	blob, err := p.MemoryStoreProvider.GetCache(mfaGrantedRolesKey(mfaSession))
	if err != nil {
		return nil, err
	}
	if blob == "" {
		return nil, nil
	}
	var granted []string
	if err := json.Unmarshal([]byte(blob), &granted); err != nil {
		return nil, err
	}
	return granted, nil
}

// withMFAGrantedRoles adds the roles granted with mfaSession to roles, the
// roles a completion endpoint is about to issue. nil roles means "the user's
// stored roles" (issueAuthResponse's fallback), so that is the base the
// grants are added to. With nothing granted, roles is returned unchanged.
func (p *provider) withMFAGrantedRoles(mfaSession string, user *schemas.User, roles []string) ([]string, error) {
	granted, err := p.loadMFAGrantedRoles(mfaSession)
	if err != nil || len(granted) == 0 {
		return roles, err
	}
	base := roles
	if base == nil {
		base = []string{}
		for _, r := range strings.Split(user.Roles, ",") {
			if r = strings.TrimSpace(r); r != "" {
				base = append(base, r)
			}
		}
	}
	out := append([]string{}, base...)
	seen := make(map[string]bool, len(out))
	for _, r := range out {
		seen[r] = true
	}
	for _, r := range granted {
		if r == "" || seen[r] {
			continue
		}
		seen[r] = true
		out = append(out, r)
	}
	return out, nil
}

// copyMFAGrantedRoles hands what the server carried with from — the granted
// roles and the interrupted SSO login — on to to, for a flow that re-arms the
// MFA session mid-login (OTP/TOTP setup, an OTP resend).
func (p *provider) copyMFAGrantedRoles(from, to string, expiresAt int64) error {
	granted, err := p.loadMFAGrantedRoles(from)
	if err != nil {
		return err
	}
	if err := p.carryMFAGrantedRoles(to, granted, expiresAt); err != nil {
		return err
	}
	sso, err := p.loadMFASSOLogin(from)
	if err != nil {
		return err
	}
	return p.carryMFASSOLogin(to, sso, expiresAt)
}

// SSOMFALogin describes an org SSO login (OIDC or SAML) that the MFA gate
// interrupted, as the SSO handler would have recorded it had it issued the
// session itself.
type SSOMFALogin struct {
	// Roles the direct SSO session would carry (user roles plus this org's
	// SCIM-group roles).
	Roles []string
	// IsSignUp: this login JIT-provisioned the account, so completing it is
	// also the account's signup.
	IsSignUp bool
	// AuditAction is the SSO success audit event (sso.callback_success or
	// saml.acs_success) to record when the login completes.
	AuditAction string
	// OrgSlug is the organization the login was for (audit metadata).
	OrgSlug string
}

// mfaSSOLogin is the part of SSOMFALogin carried with the MFA session (roles
// travel separately, through carryMFAGrantedRoles).
type mfaSSOLogin struct {
	IsSignUp    bool   `json:"is_sign_up"`
	AuditAction string `json:"audit_action"`
	OrgSlug     string `json:"org_slug"`
}

// mfaSSOLoginKey holds the interrupted SSO login. Like mfaGrantedRolesKey,
// dropMFARoles clears it by name with the rest of the session's carried state.
func mfaSSOLoginKey(mfaSession string) string {
	return mfaRolesKey(mfaSession) + ":sso"
}

// carryMFASSOLogin stores login with mfaSession until expiresAt. A failed write
// is returned: without it the completed login would be recorded as a password
// login, with the wrong session key, and a first login's signup event lost.
func (p *provider) carryMFASSOLogin(mfaSession string, login *mfaSSOLogin, expiresAt int64) error {
	if mfaSession == "" || login == nil {
		return nil
	}
	ttl := mfaSessionExpiry(expiresAt) - time.Now().Unix()
	if ttl <= 0 {
		return nil
	}
	blob, err := json.Marshal(login)
	if err != nil {
		return err
	}
	return p.MemoryStoreProvider.SetCache(mfaSSOLoginKey(mfaSession), string(blob), ttl)
}

// loadMFASSOLogin returns the SSO login carried with mfaSession, or nil when
// the MFA session did not interrupt an org SSO login.
func (p *provider) loadMFASSOLogin(mfaSession string) (*mfaSSOLogin, error) {
	if mfaSession == "" {
		return nil, nil
	}
	blob, err := p.MemoryStoreProvider.GetCache(mfaSSOLoginKey(mfaSession))
	if err != nil {
		return nil, err
	}
	if blob == "" {
		return nil, nil
	}
	var login mfaSSOLogin
	if err := json.Unmarshal([]byte(blob), &login); err != nil {
		return nil, err
	}
	return &login, nil
}

// mfaCompletionMethod returns the login method a completion endpoint issues
// the token under: sso when mfaSession interrupted an org SSO login, else
// fallback. Must be read before dropMFARoles spends the session's state.
func (p *provider) mfaCompletionMethod(mfaSession, fallback string) (string, *mfaSSOLogin, error) {
	sso, err := p.loadMFASSOLogin(mfaSession)
	if err != nil {
		return "", nil, err
	}
	if sso != nil {
		return constants.AuthRecipeMethodSSO, sso, nil
	}
	return fallback, nil, nil
}

// auditSSOCompletion records the SSO success event the SSO handler would have
// recorded had MFA not interrupted the login. No-op without an SSO login.
func (p *provider) auditSSOCompletion(meta RequestMetadata, user *schemas.User, sso *mfaSSOLogin) {
	if sso == nil || sso.AuditAction == "" {
		return
	}
	p.AuditProvider.LogEvent(audit.Event{
		Action:       sso.AuditAction,
		Protocol:     meta.Protocol,
		ActorID:      user.ID,
		ActorType:    constants.AuditActorTypeUser,
		ActorEmail:   refs.StringValue(user.Email),
		ResourceType: constants.AuditResourceTypeSession,
		ResourceID:   user.ID,
		Metadata:     sso.OrgSlug,
		IPAddress:    meta.IPAddress,
		UserAgent:    meta.UserAgent,
	})
}
