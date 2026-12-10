// internal/service/oauth_mfa_gate.go
package service

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// EvaluateMFAGateForOAuth is oauth_callback.go's entry point into the same
// gate Login/SignUp/WebauthnLoginVerify use. See interface doc comment on
// Provider.EvaluateMFAGateForOAuth. Also used by the REST VerifyEmailHandler
// (magic-link/email-verification click-through), which needs the same
// gate-then-redirect-with-mfa_required shape - name is a historical
// carryover from its original caller, not OAuth-specific.
//
// Like WebauthnLoginVerify, an OAuth/social login is only one factor
// (something you have — the provider's own session) and does not itself
// satisfy an MFA requirement. Unlike login.go, OAuth has no
// isEmailLogin/isMobileLogin concept to short-circuit into an inline
// "send the OTP now" branch, so a verified Email/SMS-OTP authenticator is
// folded directly into authenticatorVerified here — same enrollment check
// (GetAuthenticatorDetailsByUserId + VerifiedAt) login.go already uses to
// decide whether to take its own email/SMS branches. The frontend resolves
// a mfaGateBlockVerify+email_otp/sms_otp hint via ResendOTP, which sends
// the code and sets the MFA session cookie for the verify step.
func (p *provider) EvaluateMFAGateForOAuth(ctx context.Context, meta RequestMetadata, side *ResponseSideEffects, user *schemas.User) (bool, string, error) {
	return p.evaluateExternalLoginMFAGate(ctx, meta, side, user, externalLoginMFAGateOptions{})
}

// EvaluateMFAGateForSSO is EvaluateMFAGateForOAuth for an org SSO login (OIDC
// or SAML). It enforces only the MFA a user is REQUIRED to pass: their own
// verified factor, --enforce-mfa enrolment and an MFA lock. The skippable
// first-time enrolment offer is not shown, so a user with nothing required
// signs straight in, as org SSO always has.
//
// login.Roles are the server-derived roles the direct SSO session would carry
// (the user's roles plus this org's SCIM-group roles). They, and the rest of
// login, ride the MFA session so the token minted once MFA completes carries
// the same roles and is recorded as the same SSO login (see SSOMFALogin).
func (p *provider) EvaluateMFAGateForSSO(ctx context.Context, meta RequestMetadata, side *ResponseSideEffects, user *schemas.User, login SSOMFALogin) (bool, string, error) {
	return p.evaluateExternalLoginMFAGate(ctx, meta, side, user, externalLoginMFAGateOptions{
		requiredOnly: true,
		grantedRoles: login.Roles,
		ssoLogin: &mfaSSOLogin{
			IsSignUp:    login.IsSignUp,
			AuditAction: login.AuditAction,
			OrgSlug:     login.OrgSlug,
		},
	})
}

// externalLoginMFAGateOptions varies evaluateExternalLoginMFAGate per caller.
// The zero value is the social-login / email-link behaviour.
type externalLoginMFAGateOptions struct {
	// requiredOnly lets the skippable first-time offer (mfaGateOfferAll)
	// through without withholding the session.
	requiredOnly bool
	// grantedRoles are carried with the MFA session and added to the token
	// issued when it completes. See carryMFAGrantedRoles.
	grantedRoles []string
	// ssoLogin, when set, is carried with the MFA session so the completion
	// endpoint records the login as this org SSO login. See carryMFASSOLogin.
	ssoLogin *mfaSSOLogin
}

func (p *provider) evaluateExternalLoginMFAGate(ctx context.Context, meta RequestMetadata, side *ResponseSideEffects, user *schemas.User, opts externalLoginMFAGateOptions) (bool, string, error) {
	if user.MFALockedAt != nil {
		return false, "", FailedPrecondition("your account's multi-factor authentication is locked; contact your administrator to regain access")
	}

	webauthnCreds, _ := p.StorageProvider.ListWebauthnCredentialsByUserID(ctx, user.ID)
	totpAuthenticator, _ := p.StorageProvider.GetAuthenticatorDetailsByUserId(ctx, user.ID, constants.EnvKeyTOTPAuthenticator)
	totpVerified := totpAuthenticator != nil && totpAuthenticator.VerifiedAt != nil
	emailOTPAuthenticator, _ := p.StorageProvider.GetAuthenticatorDetailsByUserId(ctx, user.ID, constants.EnvKeyEmailOTPAuthenticator)
	emailOTPVerified := emailOTPAuthenticator != nil && emailOTPAuthenticator.VerifiedAt != nil
	smsOTPAuthenticator, _ := p.StorageProvider.GetAuthenticatorDetailsByUserId(ctx, user.ID, constants.EnvKeySMSOTPAuthenticator)
	smsOTPVerified := smsOTPAuthenticator != nil && smsOTPAuthenticator.VerifiedAt != nil
	authenticatorVerified := totpVerified || len(webauthnCreds) > 0 || emailOTPVerified || smsOTPVerified

	gate := resolveMFAGate(effectiveMFAEnabled(p.Config, user), p.Config.EnforceMFA, authenticatorVerified, user.HasSkippedMFASetupAt != nil)
	switch gate {
	case mfaGateNone, mfaGateSkippedSetup:
		return false, "", nil
	case mfaGateOfferAll:
		if opts.requiredOnly {
			return false, "", nil
		}
	}

	expiresAt := time.Now().Add(3 * time.Minute).Unix()
	mfaSession, err := p.armMFASession(meta, side, user.ID, constants.MFASessionPurposeVerified, expiresAt, nil)
	if err != nil {
		return false, "", err
	}
	if err := p.carryMFAGrantedRoles(mfaSession, opts.grantedRoles, expiresAt); err != nil {
		return false, "", err
	}
	if err := p.carryMFASSOLogin(mfaSession, opts.ssoLogin, expiresAt); err != nil {
		return false, "", err
	}

	methods := []string{}
	switch gate {
	case mfaGateBlockVerify:
		if totpVerified {
			methods = append(methods, constants.EnvKeyTOTPAuthenticator)
		}
		if len(webauthnCreds) > 0 {
			methods = append(methods, constants.AuthRecipeMethodWebauthn)
		}
		if emailOTPVerified {
			methods = append(methods, constants.EnvKeyEmailOTPAuthenticator)
		}
		if smsOTPVerified {
			methods = append(methods, constants.EnvKeySMSOTPAuthenticator)
		}
	case mfaGateBlockEnroll, mfaGateOfferAll:
		if p.Config.EnableTOTPLogin {
			methods = append(methods, constants.EnvKeyTOTPAuthenticator)
		}
		if p.Config.EnableWebauthnMFA {
			methods = append(methods, constants.AuthRecipeMethodWebauthn)
		}
		if p.Config.EnableEmailOTP && p.Config.IsEmailServiceEnabled {
			methods = append(methods, constants.EnvKeyEmailOTPAuthenticator)
		}
		if p.Config.EnableSMSOTP && p.Config.IsSMSServiceEnabled {
			methods = append(methods, constants.EnvKeySMSOTPAuthenticator)
		}
	}
	q := url.Values{}
	q.Set("mfa_required", "1")
	q.Set("mfa_methods", strings.Join(methods, ","))
	// mfa_gate distinguishes a challenge for an already-configured factor
	// (mfaGateBlockVerify) from a first-time enrollment offer with a Skip
	// option (mfaGateBlockEnroll/mfaGateOfferAll) - the frontend must render
	// the verify (code/passkey-assertion) screen for the former and the setup
	// (enroll-a-method) screen for the latter; they are not interchangeable.
	if gate == mfaGateBlockVerify {
		q.Set("mfa_gate", "verify")
	} else {
		q.Set("mfa_gate", "offer")
	}
	// Deliberately no email/phone_number here: OAuth's continuation calls
	// (verify_otp/skip_mfa_setup/lock_mfa) resolve the account from the MFA
	// session cookie alone when no identifier is supplied — see
	// MemoryStoreProvider.GetMfaSessionOwner. Putting PII in a redirect URL
	// risks referrer leakage to third-party scripts, proxy/CDN access logs,
	// and browser history — avoided entirely by not needing it here.
	return true, q.Encode(), nil
}
