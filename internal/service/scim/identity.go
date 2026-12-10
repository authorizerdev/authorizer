package scim

import (
	"context"
	"errors"
	"strings"

	"golang.org/x/net/idna"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// EmailInVerifiedOrgDomain reports whether email's domain is one of orgID's
// verified domains (exact, case-insensitive match on the normalized domain; a
// subdomain of a verified domain does not match). An address that cannot be
// parsed or normalized is reported as not in the domain, never as an error, so
// callers fail closed. Only a storage failure other than not-found is returned.
//
// A verified domain is the one durable signal that an organization controls a
// mailbox namespace: the org proved DNS control of it. It is what entitles an
// org to act on an existing account it did not create itself.
func EmailInVerifiedOrgDomain(ctx context.Context, sp storage.Provider, orgID, email string) (bool, error) {
	domain, ok := emailDomain(email)
	if !ok || strings.TrimSpace(orgID) == "" {
		return false, nil
	}
	row, err := sp.GetOrgDomainByDomain(ctx, domain)
	if err != nil {
		if storage.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return row != nil && row.OrgID == orgID, nil
}

// emailDomain extracts and normalizes the domain of an email address the same
// way verified domains are stored (lower-case, no trailing dot, punycode).
func emailDomain(email string) (string, bool) {
	email = strings.TrimSpace(email)
	at := strings.LastIndex(email, "@")
	if at <= 0 || at == len(email)-1 {
		return "", false
	}
	d := strings.TrimSuffix(strings.ToLower(email[at+1:]), ".")
	if d == "" || strings.ContainsAny(d, "/*:@ \t\r\n?#") {
		return "", false
	}
	ascii, err := idna.Lookup.ToASCII(d)
	if err != nil || !strings.Contains(ascii, ".") {
		return "", false
	}
	return ascii, true
}

// scimProvisioned reports whether the account was created by SCIM. SCIM
// CreateUser is the only writer of the "scim" signup method, and nothing a SCIM
// token or an org-admin can send changes signup methods, so it is a reliable
// provenance marker. (The namespaced external id is NOT one: any member's
// externalId can be rewritten through PATCH.)
func scimProvisioned(user *schemas.User) bool {
	for _, m := range strings.Split(user.SignupMethods, ",") {
		if strings.TrimSpace(m) == signupMethodSCIM {
			return true
		}
	}
	return false
}

// signupMethodSCIM is the signup method stamped on SCIM-provisioned users.
const signupMethodSCIM = "scim"

// orgManagesIdentity reports whether this organization's SCIM connection may
// change the account's global login/recovery identifiers (email, phone) or take
// the global account down. It is required on top of requireSoleMembership,
// because sole membership alone is not ownership: a membership can be created
// for an account the org has no claim to.
//
// The org manages the account when any of
//   - the account was provisioned by SCIM (and, with requireSoleMembership, this
//     org is the only one it belongs to), or
//   - the account's current email is in one of this org's verified domains (the
//     org already controls that mailbox namespace), or
//   - the account exists only through this org's SSO (orgSSOOnlyAccount).
//
// A failed lookup answers "not managed": every caller then takes the lesser
// action (refuse the identifier change, leave the global account alone), so an
// outage can only withhold authority, never grant it.
func (p *provider) orgManagesIdentity(ctx context.Context, orgID string, user *schemas.User) bool {
	if user == nil {
		return false
	}
	if scimProvisioned(user) {
		return true
	}
	if p.inVerifiedOrgDomain(ctx, orgID, refs.StringValue(user.Email)) {
		return true
	}
	return p.orgSSOOnlyAccount(ctx, orgID, user)
}

// orgSSOOnlyAccount reports whether the account can only be signed into
// through this organization's SSO, so the org's IdP is already the sole
// authority over it. All three must hold:
//
//   - its only sign-in method is SSO (signup methods are nothing but "sso": no
//     password, magic link, social login or passkey the user set up themselves);
//   - it has a federated identity at THIS org (it was JIT-provisioned, or
//     linked, by this org's SSO connection — not another org's);
//   - this org is its only organization (no membership, active or not,
//     anywhere else).
//
// An account that also has a credential of its own, or that another
// organization relies on, is never managed through this rule.
func (p *provider) orgSSOOnlyAccount(ctx context.Context, orgID string, user *schemas.User) bool {
	if !ssoOnlySignup(user) {
		return false
	}
	log := p.Log.With().Str("func", "scim.orgSSOOnlyAccount").Str("org_id", orgID).Str("user_id", user.ID).Logger()
	identities, err := p.StorageProvider.ListFederatedIdentitiesByUserID(ctx, user.ID)
	if err != nil {
		log.Warn().Err(err).Msg("federated identity lookup failed; treating the account as not managed by the org")
		return false
	}
	linked := false
	for _, fi := range identities {
		if fi != nil && fi.OrgID == orgID {
			linked = true
			break
		}
	}
	if !linked {
		return false
	}
	if err := p.requireSoleMembership(ctx, orgID, user.ID); err != nil {
		if !errors.Is(err, ErrSharedIdentifier) {
			log.Warn().Err(err).Msg("membership lookup failed; treating the account as not managed by the org")
		}
		return false
	}
	return true
}

// ssoOnlySignup reports whether every signup method on the account is SSO.
func ssoOnlySignup(user *schemas.User) bool {
	found := false
	for _, m := range strings.Split(user.SignupMethods, ",") {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		if m != constants.AuthRecipeMethodSSO {
			return false
		}
		found = true
	}
	return found
}

// inVerifiedOrgDomain is EmailInVerifiedOrgDomain with a lookup failure logged
// and treated as "no" (fail closed).
func (p *provider) inVerifiedOrgDomain(ctx context.Context, orgID, email string) bool {
	ok, err := EmailInVerifiedOrgDomain(ctx, p.StorageProvider, orgID, email)
	if err != nil {
		p.Log.Warn().Err(err).Str("org_id", orgID).Msg("verified-domain lookup failed; treating the address as outside the org's domains")
		return false
	}
	return ok
}
