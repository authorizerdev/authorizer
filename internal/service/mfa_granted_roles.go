package service

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// mfaGrantedRolesKey holds roles the SERVER granted to a login that an MFA
// challenge interrupted (today: an org SSO login's SCIM-group-derived roles).
// They are not a client request, so they are not re-validated against the
// configured role list the way login's carried roles request is (they are
// never in --roles), only added to the issued token.
//
// The key sits under mfaRolesKey's prefix on purpose: dropMFARoles clears
// by that prefix, so every completion endpoint that spends the session also
// clears these, with no extra call to forget.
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
	ttl := expiresAt - time.Now().Unix()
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

// copyMFAGrantedRoles hands the roles granted with from on to to, for a flow
// that re-arms the MFA session mid-login (OTP/TOTP setup).
func (p *provider) copyMFAGrantedRoles(from, to string, expiresAt int64) error {
	granted, err := p.loadMFAGrantedRoles(from)
	if err != nil {
		return err
	}
	return p.carryMFAGrantedRoles(to, granted, expiresAt)
}
