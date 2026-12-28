package service

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// dropUnvouchedCredentials removes every way into an account that was set up
// while its email address was unverified. Call it when a caller proves control
// of that mailbox for the first time through a flow that does not itself rely
// on those credentials (a magic link, a password reset), BEFORE marking the
// address verified.
//
// Until that proof, anybody can have created the account: sign-up accepts any
// address. Verifying it with the creator's password, phone number, factors or
// sessions still in place hands the mailbox owner's account to whoever
// registered the address first (account pre-hijacking, GHSA-9wr9-x6gx-487x;
// http_handlers' OAuth callback handles the same case by replacing the
// account). The account row itself is kept, since it may hold memberships and
// grants.
//
// Fail closed: any error must stop the caller from verifying the address. The
// account is then still unverified and redeemed is untouched, so the same link
// can be retried and every step runs again. The row is written first, so that
// nothing removed after it can be re-created with the old credentials. Callers
// must write the returned user when they verify the address: that overwrites
// whatever a session still alive in between may have put back.
//
// redeemed is the verification request being completed; it is left for the
// caller to delete.
func (p *provider) dropUnvouchedCredentials(ctx context.Context, meta RequestMetadata, user *schemas.User, redeemed *schemas.VerificationRequest) (*schemas.User, error) {
	log := p.Log.With().Str("func", "dropUnvouchedCredentials").Str("user_id", user.ID).Logger()
	email := refs.StringValue(user.Email)
	phone := refs.StringValue(user.PhoneNumber)

	removed := []string{}
	// Deferred so that a removal is on record even when a later step fails.
	defer func() {
		if len(removed) == 0 {
			return
		}
		log.Info().Strs("removed", removed).Msg("removed credentials set up before the account's email was verified")
		p.auditUnvouchedRemoval(meta, user.ID, email, removed)
	}()

	// Before the phone number is cleared: a retry could not find its OTP.
	if err := p.deletePendingOTPs(ctx, email, phone); err != nil {
		log.Debug().Err(err).Msg("Failed to delete pending OTPs")
		return nil, err
	}

	var cleared []string
	if user.Password != nil {
		cleared = append(cleared, "password")
	}
	if user.PhoneNumber != nil {
		cleared = append(cleared, "phone_number")
	}
	methods := vouchedSignupMethods(user.SignupMethods)
	// An opt-out of MFA and a declined MFA offer are choices of whoever held the
	// account, and would weaken it for its owner. What only ever denies access
	// stays: an opt-in (true), which may be the operator's (--enforce-mfa,
	// _update_user), and MFALockedAt, which only an admin may clear.
	mfaOptOut := user.IsMultiFactorAuthEnabled != nil && !*user.IsMultiFactorAuthEnabled
	if len(cleared) > 0 || methods != user.SignupMethods || mfaOptOut ||
		user.PhoneNumberVerifiedAt != nil || user.HasSkippedMFASetupAt != nil {
		user.Password = nil
		user.PhoneNumber = nil
		user.PhoneNumberVerifiedAt = nil
		user.SignupMethods = methods
		user.HasSkippedMFASetupAt = nil
		if mfaOptOut {
			user.IsMultiFactorAuthEnabled = nil
		}
		updated, err := p.StorageProvider.UpdateUser(ctx, user)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to clear credentials")
			return nil, err
		}
		user = updated
		removed = append(removed, cleared...)
	}

	// Sessions before factors: a live session could enrol a new factor.
	if err := p.MemoryStoreProvider.DeleteAllUserSessions(user.ID); err != nil {
		log.Debug().Err(err).Msg("Failed to revoke sessions")
		return nil, err
	}

	enrolled, err := p.hasAuthenticator(ctx, user.ID)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to look up authenticators")
		return nil, err
	}
	if enrolled {
		if err := p.StorageProvider.DeleteAuthenticatorsByUserID(ctx, user.ID); err != nil {
			log.Debug().Err(err).Msg("Failed to delete authenticators")
			return nil, err
		}
		removed = append(removed, "authenticators")
	}

	passkeys, err := p.StorageProvider.ListWebauthnCredentialsByUserID(ctx, user.ID)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to list passkeys")
		return nil, err
	}
	for i, passkey := range passkeys {
		if err := p.StorageProvider.DeleteWebauthnCredential(ctx, passkey); err != nil && !storage.IsNotFound(err) {
			log.Debug().Err(err).Msg("Failed to delete passkey")
			return nil, err
		}
		if i == 0 {
			removed = append(removed, "passkeys")
		}
	}

	if err := p.pruneUnvouchedFederatedIdentities(ctx, meta, user); err != nil {
		return nil, err
	}

	// Other links mailed to this address, the creator's sign-up link among
	// them, were requested by whoever held the account and carry the redirect
	// target they chose.
	for _, identifier := range constants.VerificationTypes {
		req, err := p.StorageProvider.GetVerificationRequestByEmail(ctx, email, identifier)
		if storage.IsNotFound(err) {
			continue
		}
		if err != nil {
			log.Debug().Err(err).Msg("Failed to look up verification request")
			return nil, err
		}
		if req == nil || req.Token == redeemed.Token {
			continue
		}
		if err := p.StorageProvider.DeleteVerificationRequest(ctx, req); err != nil && !storage.IsNotFound(err) {
			log.Debug().Err(err).Msg("Failed to delete verification request")
			return nil, err
		}
	}
	return user, nil
}

// unconfirmedEmail returns the user's email address if a password reset by SMS
// must remove it: nobody ever confirmed it, so it may belong to a stranger who
// signed up with this phone number, and it could reset the password again.
//
// An address with a verified email OTP factor stays. Enrolling that factor
// proved a mailbox, and removing the address would switch the factor off for
// anyone who takes over the phone number.
func (p *provider) unconfirmedEmail(ctx context.Context, user *schemas.User) (string, error) {
	email := refs.StringValue(user.Email)
	if email == "" || user.EmailVerifiedAt != nil {
		return "", nil
	}
	factor, err := p.StorageProvider.GetAuthenticatorDetailsByUserId(ctx, user.ID, constants.EnvKeyEmailOTPAuthenticator)
	if err != nil && !storage.IsNotFound(err) {
		return "", err
	}
	if err == nil && factor != nil && factor.VerifiedAt != nil {
		return "", nil
	}
	return email, nil
}

// auditUnvouchedRemoval records what a first proof of a mailbox or phone number
// removed from the account. email is the address the account had before.
func (p *provider) auditUnvouchedRemoval(meta RequestMetadata, userID, email string, removed []string) {
	metadata, _ := json.Marshal(map[string][]string{"removed": removed})
	p.AuditProvider.LogEvent(audit.Event{
		Action:       constants.AuditUnvouchedCredentialsRemovedEvent,
		Protocol:     meta.Protocol,
		ActorID:      userID,
		ActorType:    constants.AuditActorTypeUser,
		ActorEmail:   email,
		ResourceType: constants.AuditResourceTypeUser,
		ResourceID:   userID,
		IPAddress:    meta.IPAddress,
		UserAgent:    meta.UserAgent,
		Metadata:     string(metadata),
	})
}

// vouchedSignupMethods keeps the methods that depend on the mailbox itself or
// on a federated identity (pruned separately). An allow-list, so that a method
// added later is dropped by default. A social provider is dropped too: under
// --oauth-allow-unverified-provider-email the stored method alone lets that
// provider's unattested address back in, and an attested login re-adds it.
func vouchedSignupMethods(methods string) string {
	return strings.Join(slices.DeleteFunc(strings.Split(methods, ","), func(m string) bool {
		return m != constants.AuthRecipeMethodMagicLinkLogin && m != constants.AuthRecipeMethodSSO
	}), ",")
}

// deletePendingOTPs deletes the pending codes sent to email and phone. An empty
// identifier is skipped, never looked up: rows store the identifier they lack
// as "", so it would match another account's code.
func (p *provider) deletePendingOTPs(ctx context.Context, email, phone string) error {
	for _, lookup := range []struct {
		identifier string
		get        func(context.Context, string) (*schemas.OTP, error)
	}{
		{email, p.StorageProvider.GetOTPByEmail},
		{phone, p.StorageProvider.GetOTPByPhoneNumber},
	} {
		if lookup.identifier == "" {
			continue
		}
		otp, err := lookup.get(ctx, lookup.identifier)
		if storage.IsNotFound(err) || (err == nil && otp == nil) {
			continue
		}
		if err != nil {
			return err
		}
		if err := p.StorageProvider.DeleteOTP(ctx, otp); err != nil && !storage.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// hasAuthenticator reports whether userID has any authenticator row, verified
// or not.
func (p *provider) hasAuthenticator(ctx context.Context, userID string) (bool, error) {
	for _, method := range []string{
		constants.EnvKeyTOTPAuthenticator,
		constants.EnvKeyEmailOTPAuthenticator,
		constants.EnvKeySMSOTPAuthenticator,
	} {
		a, err := p.StorageProvider.GetAuthenticatorDetailsByUserId(ctx, userID, method)
		if storage.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if a != nil {
			return true, nil
		}
	}
	return false, nil
}
