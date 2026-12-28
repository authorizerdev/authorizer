package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// EmailDomainVerifiedOrg returns the org that has verified email's domain, or
// "" when no org has. The domain goes through the same canonical normalizer as
// domain verification (lowercase, punycode) and the match is EXACT: a verified
// "corp.example" does not cover "eu.corp.example". Only verified rows exist in
// storage (a pending challenge lives in the memory store), so a claimed but
// unproven domain never matches. A malformed email is "" with no error; a
// storage failure is returned.
//
// This is the one rule for "may org X vouch for this address": org SSO JIT
// provisioning uses it to decide whether to trust the IdP's email
// verification, and pruneUnvouchedFederatedIdentities uses it to decide which
// SSO links survive a proof of mailbox ownership.
func EmailDomainVerifiedOrg(ctx context.Context, store storage.Provider, email string) (string, error) {
	domain, err := NormalizeEmailDomain(email)
	if err != nil {
		return "", nil
	}
	row, err := store.GetOrgDomainByDomain(ctx, domain)
	if err != nil {
		if storage.IsNotFound(err) {
			return "", nil
		}
		return "", err
	}
	if row == nil {
		return "", nil
	}
	return row.OrgID, nil
}

// pruneUnvouchedFederatedIdentities runs once a caller has proven control of
// user's mailbox (a password reset or email verification completed through
// the emailed token, a magic-link login, an email OTP). It unlinks every org
// SSO identity on the account whose org has not verified the email's domain.
//
// Such a link can only have been made by an org IdP asserting an address that
// org does not own (JIT provisioning, or a link made before domain checks
// existed). Once the real mailbox owner has taken the account over, that IdP
// must not keep a way into it. Links from the org that owns the domain are
// kept. After removal, the next login of that upstream principal is treated as
// a first-time one and meets the usual email-collision refusal, unless the
// account owner, freshly signed in with their own credential in that browser,
// explicitly confirms re-linking it (http_handlers offerSSOLink).
//
// Every failure is logged and returned. Callers acting for an address that was
// already verified ignore it, so a storage fault cannot block a user from
// resetting their password; dropUnvouchedCredentials does not.
func (p *provider) pruneUnvouchedFederatedIdentities(ctx context.Context, meta RequestMetadata, user *schemas.User) error {
	email := refs.StringValue(user.Email)
	if user.ID == "" || email == "" {
		return nil
	}
	log := p.Log.With().Str("func", "pruneUnvouchedFederatedIdentities").Str("user_id", user.ID).Logger()
	identities, err := p.StorageProvider.ListFederatedIdentitiesByUserID(ctx, user.ID)
	if err != nil {
		log.Error().Err(err).Msg("failed to list federated identities after email ownership proof")
		return err
	}
	if len(identities) == 0 {
		return nil
	}
	domainOrg, err := EmailDomainVerifiedOrg(ctx, p.StorageProvider, email)
	if err != nil {
		log.Error().Err(err).Msg("failed to look up email domain owner after email ownership proof")
		return err
	}
	var errs []error
	for _, identity := range identities {
		if domainOrg != "" && identity.OrgID == domainOrg {
			continue
		}
		if err := p.StorageProvider.DeleteFederatedIdentity(ctx, identity); err != nil {
			log.Error().Err(err).Str("org_id", identity.OrgID).Msg("failed to remove federated identity")
			errs = append(errs, err)
			continue
		}
		log.Info().Str("org_id", identity.OrgID).Msg("removed federated identity from an org that has not verified the account's email domain")
		p.AuditProvider.LogEvent(audit.Event{
			Action:       constants.AuditFederatedIdentityRemovedEvent,
			Protocol:     meta.Protocol,
			ActorID:      user.ID,
			ActorType:    constants.AuditActorTypeUser,
			ActorEmail:   email,
			ResourceType: constants.AuditResourceTypeUser,
			ResourceID:   user.ID,
			IPAddress:    meta.IPAddress,
			UserAgent:    meta.UserAgent,
			Metadata:     fmt.Sprintf(`{"org_id":%q}`, identity.OrgID),
		})
	}
	return errors.Join(errs...)
}
