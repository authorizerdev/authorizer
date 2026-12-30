package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/authorizerdev/authorizer/internal/asyncutil"
	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/cookie"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/metrics"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/utils"
)

const (
	// totpMaxFailedAttempts is the number of failed TOTP/recovery-code
	// verifications tolerated for a single user before verification is
	// locked. The global per-IP rate limiter does not stop an attacker
	// spreading brute-force guesses for one account across many IPs, so we
	// additionally cap failures per user.
	totpMaxFailedAttempts = 5
	// totpLockoutWindowSeconds is both the sliding window over which
	// failures accumulate and the duration verification stays locked once
	// the threshold is hit (15 minutes).
	totpLockoutWindowSeconds = 15 * 60
	// totpLockoutCachePrefix namespaces the per-user failed-attempt counter
	// in the memory store. This is transient state, deliberately kept out
	// of the DB schema so no storage provider needs a new column.
	totpLockoutCachePrefix = "totp_failed_attempts:"
	// otpLockoutCachePrefix namespaces the per-user email/SMS OTP
	// failed-attempt counter, mirroring totpLockoutCachePrefix. The email/SMS
	// OTP branch reuses the TOTP threshold/window policy constants above
	// (totpMaxFailedAttempts / totpLockoutWindowSeconds) — same brute-force
	// exposure past the per-IP limiter, same mitigation — but on its own cache
	// key so the two factors' counters never collide.
	otpLockoutCachePrefix = "otp_failed_attempts:"
)

// VerifyOTP verifies a one-time passcode (email/SMS OTP, TOTP, or recovery
// code) for a pending MFA session and, on success, issues an auth token.
// Transport-agnostic port of graphqlProvider.VerifyOTP.
//
// Permissions: none — completes an in-progress authentication identified by the
// MFA session cookie.
func (p *provider) VerifyOTP(ctx context.Context, meta RequestMetadata, params *model.VerifyOTPRequest) (*model.AuthResponse, *ResponseSideEffects, error) {
	log := p.Log.With().Str("func", "VerifyOTP").Logger()
	side := &ResponseSideEffects{}

	// The MFA session lives in a request cookie; cookie.GetMfaSession still
	// reads from a gin.Context, so wrap the inbound *http.Request.
	gc := &gin.Context{Request: meta.Request}
	mfaSession, err := cookie.GetMfaSession(gc)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to get mfa session")
		return nil, nil, Unauthenticated(`invalid session`)
	}

	email := strings.TrimSpace(refs.StringValue(params.Email))
	phoneNumber := strings.TrimSpace(refs.StringValue(params.PhoneNumber))
	isEmailVerification := email != ""
	isMobileVerification := phoneNumber != ""
	log = log.With().Str("email", email).Str("phone_number", phoneNumber).Logger()
	// Get user by email or phone number
	var user *schemas.User
	// sessionResolved is true when the caller supplied no identifier and the
	// account was resolved from the MFA session cookie alone (OAuth-return MFA
	// continuation, where the frontend never learns the account's email/phone).
	// Session ownership is then already proven by GetMfaSessionOwner, so the
	// later GetMfaSession re-check is skipped for this path.
	sessionResolved := false
	// purpose is what the MFA session proves about the caller.
	purpose := ""
	if email == "" && phoneNumber == "" {
		// No identifier supplied: only a Verified session (OAuth-return MFA
		// continuation) or a factor-setup one (the settings page) may resolve
		// an account this way — every legitimate no-identifier caller
		// (oauth_mfa_gate.go, resend_otp.go's session-only fallback, bearer-mode
		// *_mfa_setup) already holds one of them before reaching here.
		var ownerID string
		var oErr error
		ownerID, purpose, oErr = p.MemoryStoreProvider.GetMfaSessionOwner(mfaSession)
		if oErr != nil || (purpose != constants.MFASessionPurposeVerified && factorSetupMethod(purpose) == "") {
			log.Debug().Err(oErr).Msg("Failed to resolve mfa session owner")
			return nil, nil, Unauthenticated(`invalid session`)
		}
		user, err = p.StorageProvider.GetUserByID(ctx, ownerID)
		if user == nil || err != nil {
			log.Debug().Err(err).Msg("Failed to resolve user from mfa session")
			return nil, nil, Unauthenticated(`invalid session`)
		}
		email = strings.TrimSpace(refs.StringValue(user.Email))
		phoneNumber = strings.TrimSpace(refs.StringValue(user.PhoneNumber))
		isEmailVerification = email != ""
		isMobileVerification = !isEmailVerification && phoneNumber != ""
		sessionResolved = true
	} else if isEmailVerification {
		user, err = p.StorageProvider.GetUserByEmail(ctx, refs.StringValue(params.Email))
		if err != nil {
			log.Debug().Err(err).Msg("Failed to get user by email")
		}
	} else {
		user, err = p.StorageProvider.GetUserByPhoneNumber(ctx, refs.StringValue(params.PhoneNumber))
		if err != nil {
			log.Debug().Err(err).Msg("Failed to get user by phone number")
		}
	}
	if user == nil || err != nil {
		log.Debug().Err(err).Msg("User not found")
		return nil, nil, NotFound("invalid verification request")
	}
	// Rebuild the logger from scratch (not derived from the email/phone_number
	// context above) now that user.ID is known: every remaining log line in
	// this function — including the lockout Warn below, which is enabled by
	// default in production unlike the Debug lines above — must not carry raw
	// PII. user_id is an opaque internal identifier, not personal data.
	log = p.Log.With().Str("func", "VerifyOTP").Str("user_id", user.ID).Logger()

	if user.RevokedTimestamp != nil {
		log.Debug().Msg("User access has been revoked")
		metrics.RecordSecurityEvent("account_revoked", "verify_otp")
		loginMethod := constants.AuthRecipeMethodBasicAuth
		if isMobileVerification {
			loginMethod = constants.AuthRecipeMethodMobileOTP
		}
		p.auditLoginFailed(meta, user, loginMethod, auditReasonAccountRevoked)
		return nil, nil, FailedPrecondition("invalid verification request")
	}

	// Validate the MFA session before doing ANY code/lockout-counter work.
	// This must run first: the TOTP lockout counter below is keyed by
	// user.ID alone, resolvable from a bare email with no proof the caller
	// ever completed the password step. Checking the session first means an
	// attacker who only knows a victim's email - with no valid session - is
	// rejected before they can touch (and so exhaust) the victim's lockout
	// counter, closing an unauthenticated account-lockout DoS.
	if !sessionResolved {
		// Verified (real login/signup/OAuth MFA challenge), Challenge
		// (ResendOTP's identifier-supplied hand-off) and factor-setup (a
		// signed-in user confirming a new factor) are legitimate here.
		// PasswordReset is deliberately excluded: a forgot-password OTP session
		// must only ever be redeemable through ResetPassword, never through
		// VerifyOTP for a token — see constants.MFASessionPurposePasswordReset.
		purpose, err = p.MemoryStoreProvider.GetMfaSession(user.ID, mfaSession)
		if err != nil || (purpose != constants.MFASessionPurposeVerified && purpose != constants.MFASessionPurposeChallenge && factorSetupMethod(purpose) == "") {
			log.Debug().Err(err).Msg("Failed to get mfa session")
			return nil, nil, Unauthenticated(`invalid session`)
		}
	}

	if err := p.watchMFASession(side, user.ID, mfaSession); err != nil {
		log.Debug().Err(err).Msg("Mfa session is revoked or cannot be checked")
		return nil, nil, err
	}

	// A TOTP or recovery code is a second factor, so it needs a session that
	// proves a first one. A Challenge session proves only that a code was sent
	// to the account.
	if refs.BoolValue(params.IsTotp) && purpose == constants.MFASessionPurposeChallenge {
		log.Debug().Msg("TOTP submitted with a challenge session")
		return nil, nil, Unauthenticated(`invalid session`)
	}

	// There is no TOTP provider while the server has TOTP switched off.
	if refs.BoolValue(params.IsTotp) && p.AuthenticatorProvider == nil {
		log.Debug().Msg("TOTP submitted while TOTP login is disabled")
		return nil, nil, InvalidArgument(`invalid otp`)
	}

	// A locked account completes no login. A Challenge caller has proved
	// nothing yet and is told only once the code matches (below), as login
	// tells only a caller who knows the password.
	if user.MFALockedAt != nil && purpose != constants.MFASessionPurposeChallenge {
		log.Debug().Msg("User's MFA is locked, refusing verification")
		p.auditLoginFailed(meta, user, "", auditReasonMFALocked)
		return nil, nil, FailedPrecondition(mfaLockedErrMsg)
	}

	// Which second factors the user has decides what this code may complete.
	// Unlike login, a failed lookup must not read as "none": that would issue
	// the token.
	factors, err := p.lookupMFAFactors(ctx, user)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to look up mfa factors")
		return nil, nil, err
	}
	setupMethod := factorSetupMethod(purpose)
	if refs.BoolValue(params.IsTotp) && !factors.totp && factors.any() && setupMethod != constants.EnvKeyTOTPAuthenticator {
		// The authenticator app was never confirmed, and the account has
		// another factor that was. Whoever staged it knew at most the password,
		// so it must not stand in for the confirmed one.
		log.Debug().Msg("TOTP authenticator is not confirmed and another factor is")
		return nil, nil, InvalidArgument(`invalid otp`)
	}

	// Load the roles request carried from login (issue #301) BEFORE spending
	// the code, so a store read fault fails retryably instead of burning the
	// OTP. It is only resolved against the user after the code is proven,
	// below, so "invalid roles" is never shown to a caller who has not.
	rolesRequest, rolesCarried, err := p.loadMFARoles(mfaSession)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to load carried mfa roles")
		return nil, nil, err
	}

	// codeMethod is the contact an email/SMS code was sent to; "" for TOTP.
	codeMethod := ""

	// factor names what the user is verifying with, for the audit log.
	factor := auditFactorTOTP
	failed := func(reason string) {
		metrics.RecordAuthEvent(metrics.EventVerifyOTP, metrics.StatusFailure)
		p.auditUser(meta, user, constants.AuditOTPFailedEvent, constants.AuditResourceTypeUser,
			map[string]string{"factor": factor, "reason": reason})
	}

	// Verify OTP based on TOPT or OTP
	if refs.BoolValue(params.IsTotp) {
		// Per-user lockout: atomically reserve this attempt's slot BEFORE
		// validating, then check whether it exceeded the budget. This is
		// deliberately increment-then-check rather than check-then-increment:
		// under concurrent requests, IncrementCache still hands out strictly
		// increasing, unique counts (1,2,3,...), so at most
		// totpMaxFailedAttempts requests can ever reach validation in a
		// window no matter how many arrive simultaneously. A
		// check-then-increment design (read count, compare, validate, then
		// write count+1) lets arbitrarily many concurrent requests all read
		// the same pre-increment count and all pass the check, defeating the
		// lockout entirely - parallelizing the exact brute-force attack this
		// exists to stop.
		lockKey := totpLockoutCachePrefix + user.ID
		attempts, incErr := p.MemoryStoreProvider.IncrementCache(lockKey, totpLockoutWindowSeconds)
		if incErr != nil {
			// A memory-store fault must not be counted as a user failure or
			// block a legitimate user (avoids self-lockout on outage) - same
			// fail-open philosophy already used below for
			// ValidateRecoveryCode's storage-fault case.
			log.Debug().Err(incErr).Msg("Failed to increment totp failed-attempt counter")
		} else if attempts > totpMaxFailedAttempts {
			metrics.RecordSecurityEvent("totp_verification_locked", "verify_otp")
			log.Warn().Int64("attempts", attempts).Str("ip", meta.IPAddress).Msg("TOTP verification locked: too many failed attempts")
			p.auditLockout(meta, user, constants.AuditOTPLockedEvent, factor, attempts, totpMaxFailedAttempts)
			return nil, nil, TooManyRequests(`too many failed attempts, please try again later`)
		}

		verified, err := p.AuthenticatorProvider.Validate(ctx, params.Otp, user.ID)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to validate passcode")
			return nil, nil, errors.New("error while validating passcode")
		}
		usedRecoveryCode := false
		// Recovery codes stand in for a confirmed app only.
		if !verified && factors.totp {
			log.Info().Msg("TOTP passcode invalid, checking if it is a recovery code")
			// ValidateRecoveryCode returns (false, nil) for an invalid or
			// already-used code; a non-nil error is a storage fault and must
			// not be counted as a user failure (avoids self-lockout on outage).
			verified, err = p.AuthenticatorProvider.ValidateRecoveryCode(ctx, params.Otp, user.ID)
			if err != nil {
				log.Debug().Err(err).Msg("Failed to validate recovery code")
				return nil, nil, errors.New("error while validating recovery code")
			}
			usedRecoveryCode = verified
			if usedRecoveryCode {
				factor = auditFactorRecoveryCode
			}
		}
		if !verified {
			log.Debug().Msg("Failed to verify otp request: Incorrect value")
			failed(auditReasonInvalidCode)
			return nil, nil, InvalidArgument(`invalid otp`)
		}
		// Successful verification clears the failed-attempt counter for this user.
		if cErr := p.MemoryStoreProvider.DeleteCache(lockKey); cErr != nil {
			log.Debug().Err(cErr).Msg("Failed to reset totp failed-attempt counter")
		}
		// A recovery code means the authenticator app is likely lost (issue
		// #442): instead of issuing tokens, hand back a fresh secret, QR and
		// recovery codes so the user sets the app up again. Generate stages
		// them as a pending re-enrollment, so the old secret and the remaining
		// old codes keep working until a code from the new secret is
		// confirmed. That confirmation is the next VerifyOTP call on this same
		// MFA session, which is therefore left in place, and it completes the
		// login. A user who still has the old app can enter its code instead.
		// If the enrollment cannot be generated, the login completes as before
		// rather than failing after the recovery code was spent.
		//
		// The same goes when that was the user's last unused recovery code:
		// the pending secret expires, and if setup were not finished in time
		// nothing would be left to log in with — the old app is gone, the old
		// codes are spent and the new ones were never confirmed.
		if usedRecoveryCode {
			reenrollment := "skipped"
			if p.Config.EnableTOTPLogin && p.hasUnusedRecoveryCode(ctx, user.ID) {
				enrollment, gErr := p.generateTOTPEnrollment(ctx, user.ID)
				if gErr == nil {
					p.logRecoveryCodeUsed(meta, user, "started")
					return &model.AuthResponse{
						Message:                    `Recovery code accepted, proceed to totp setup`,
						ShouldShowTotpScreen:       refs.NewBoolRef(true),
						AuthenticatorScannerImage:  refs.NewStringRef(enrollment.ScannerImage),
						AuthenticatorSecret:        refs.NewStringRef(enrollment.Secret),
						AuthenticatorRecoveryCodes: enrollment.RecoveryCodes,
					}, side, nil
				}
				log.Debug().Err(gErr).Msg("Failed to start totp re-enrollment after recovery code")
			}
			p.logRecoveryCodeUsed(meta, user, reenrollment)
		}
	} else {
		otp, err := p.pendingOTP(ctx, user)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to get otp request")
			return nil, nil, err
		}
		// The code proves the contact it was sent to, which is not always the
		// identifier the caller named the account by: a row holds both, and an
		// email+password login may be challenged by SMS. A row without the
		// method (phone signup, or an older release) has only the identifier to
		// go by.
		if otp != nil {
			codeMethod = crypto.OTPMethod(otp.Otp)
		}
		if codeMethod == "" {
			codeMethod = constants.EnvKeyEmailOTPAuthenticator
			if isMobileVerification {
				codeMethod = constants.EnvKeySMSOTPAuthenticator
			}
		}
		factor = auditFactorEmailOTP
		if codeMethod == constants.EnvKeySMSOTPAuthenticator {
			factor = auditFactorSMSOTP
		}

		// Per-user lockout for email/SMS OTP, identical in shape to the TOTP
		// branch above: atomically reserve this attempt's slot BEFORE
		// validating, then check whether it exceeded the budget. Increment-
		// then-check (not check-then-increment) so concurrent requests get
		// strictly increasing unique counts and at most totpMaxFailedAttempts
		// can ever reach validation in a window. The MFA session was already
		// validated above, so an attacker who only knows the victim's email
		// cannot reach here to exhaust this counter (no unauthenticated
		// account-lockout DoS).
		otpLockKey := otpLockoutCachePrefix + user.ID
		attempts, incErr := p.MemoryStoreProvider.IncrementCache(otpLockKey, totpLockoutWindowSeconds)
		if incErr != nil {
			// A memory-store fault must not be counted as a user failure or
			// lock out a legitimate user (fail-open, matching the TOTP branch).
			log.Debug().Err(incErr).Msg("Failed to increment otp failed-attempt counter")
		} else if attempts > totpMaxFailedAttempts {
			metrics.RecordSecurityEvent("otp_verification_locked", "verify_otp")
			log.Warn().Int64("attempts", attempts).Str("ip", meta.IPAddress).Msg("OTP verification locked: too many failed attempts")
			p.auditLockout(meta, user, constants.AuditOTPLockedEvent, factor, attempts, totpMaxFailedAttempts)
			return nil, nil, TooManyRequests(`too many failed attempts, please try again later`)
		}

		if otp == nil {
			log.Debug().Msg("OTP not found")
			failed(auditReasonCodeNotFound)
			return nil, nil, NotFound(`OTP not found`)
		}
		// OTPs are stored as HMAC-SHA256 digests so an offline DB dump no
		// longer reveals usable codes. We deliberately do NOT fall back
		// to literal equality — accepting the stored value verbatim
		// would turn the digest itself into a usable credential.
		if !crypto.VerifyOTPHash(params.Otp, otp.Otp, p.Config.EncryptionKey) {
			log.Debug().Msg("Failed to verify otp request: OTP mismatch")
			failed(auditReasonInvalidCode)
			return nil, nil, InvalidArgument(`invalid otp`)
		}
		expiresIn := otp.ExpiresAt - time.Now().Unix()
		if expiresIn < 0 {
			log.Debug().Msg("OTP expired")
			failed(auditReasonCodeExpired)
			return nil, nil, InvalidArgument("otp expired")
		}
		if user.MFALockedAt != nil {
			log.Debug().Msg("User's MFA is locked, refusing verification")
			p.auditLoginFailed(meta, user, "", auditReasonMFALocked)
			return nil, nil, FailedPrecondition(mfaLockedErrMsg)
		}
		// Successful verification clears the failed-attempt counter for this user.
		if cErr := p.MemoryStoreProvider.DeleteCache(otpLockKey); cErr != nil {
			log.Debug().Err(cErr).Msg("Failed to reset otp failed-attempt counter")
		}
		if err := p.StorageProvider.DeleteOTP(ctx, otp); err != nil {
			log.Debug().Err(err).Msg("Failed to delete otp")
		}

		// The user has a verified factor and this code is not it, so the code
		// proves the contact but completes nothing: hand the login on to the
		// factor it still owes instead of issuing a token.
		if codeMethod != setupMethod && p.owesAnotherFactor(user, factors, codeMethod) {
			var verified bool
			user, verified, err = p.markContactVerified(ctx, user, codeMethod)
			if err != nil {
				log.Debug().Err(err).Msg("Failed to update user")
				return nil, nil, err
			}
			p.recordOTPVerified(meta, user, codeMethod, verified)
			res, err := p.challengeOwedFactor(ctx, meta, side, user, factors, mfaSession)
			if err != nil {
				log.Debug().Err(err).Msg("Failed to challenge the owed factor")
				return nil, nil, err
			}
			return res, side, nil
		}

		// Mark the corresponding email/SMS-OTP MFA enrollment verified, but
		// ONLY when a pending (unverified) Authenticator row already exists
		// for this method — i.e. the caller went through
		// EmailOTPMFASetup/SMSOTPMFASetup first. A plain login-time OTP
		// send/verify (login.go's pre-enrollment challenge, or a signup
		// email/phone verification) never created that row, so this is a
		// no-op for those: routine login-time OTP must not silently
		// "enroll" anyone as MFA.
		if authenticator, aErr := p.StorageProvider.GetAuthenticatorDetailsByUserId(ctx, user.ID, codeMethod); aErr == nil && authenticator != nil && authenticator.VerifiedAt == nil {
			now := time.Now().Unix()
			authenticator.VerifiedAt = &now
			// Narrow write, matching totp.Validate: marking a factor verified
			// must not carry a whole stale row back to the server. Email/SMS
			// OTP rows hold no recovery codes today, so nothing is at risk
			// here yet — but the shape is the bug, and the two writers to an
			// authenticator row are meant to stay on disjoint columns.
			if err := p.StorageProvider.UpdateAuthenticatorSecretAndVerifiedAt(ctx, authenticator.ID, authenticator.Secret, now); err != nil {
				log.Debug().Err(err).Msg("Failed to mark otp authenticator verified")
			}
		}
	}

	// The code is proven: resolve the carried roles request exactly as login
	// does. A request the user does not (or no longer) satisfy ends the
	// attempt and spends the session, like any other completed verification.
	roles, err := p.resolveCarriedRoles(user, rolesRequest, rolesCarried)
	if err != nil {
		log.Debug().Msg("Carried roles are invalid for this user")
		p.dropMFARoles(mfaSession)
		_ = p.MemoryStoreProvider.DeleteMfaSession(user.ID, mfaSession)
		return nil, nil, err
	}
	// Server-granted roles (an org SSO login's org roles) are added on top.
	roles, err = p.withMFAGrantedRoles(mfaSession, user, roles)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to load granted mfa roles")
		return nil, nil, err
	}
	loginMethod := constants.AuthRecipeMethodBasicAuth
	if isMobileVerification {
		loginMethod = constants.AuthRecipeMethodMobileOTP
	}
	// An org SSO login interrupted by the MFA gate completes as that SSO login.
	loginMethod, ssoLogin, err := p.mfaCompletionMethod(mfaSession, loginMethod)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to load carried sso login")
		return nil, nil, err
	}

	// A code sent to the email/phone proves that address; a TOTP or recovery
	// code proves nothing about it, so it never marks one verified (an SSO
	// account provisioned with an unverified address stays unverified).
	contactVerified := false
	if codeMethod != "" {
		user, contactVerified, err = p.markContactVerified(ctx, user, codeMethod)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to update user")
			return nil, nil, err
		}
	}
	// A first-time verification is the account's signup, except for a signed-in
	// user setting up a factor, and for an SSO login, whose signup is the JIT
	// provisioning the gate interrupted.
	isSignUp := contactVerified && setupMethod == ""
	if ssoLogin != nil {
		isSignUp = ssoLogin.IsSignUp
	}
	p.recordOTPVerified(meta, user, codeMethod, contactVerified)

	// Single-use: the OTP is verified, so drop the session to prevent replay of
	// a captured cookie within its remaining TTL.
	_ = p.MemoryStoreProvider.DeleteMfaSession(user.ID, mfaSession)
	p.dropMFARoles(mfaSession)

	res, err := p.issueAuthResponse(ctx, meta, side, user, loginMethod, `OTP verified successfully.`, params.State, isSignUp, p.consumeMFAScope(mfaSession), roles)
	if err != nil {
		return nil, nil, err
	}
	p.auditMFALogin(meta, user, ssoLogin, factor)
	p.auditSSOCompletion(meta, user, ssoLogin)
	return res, side, nil
}

// owesAnotherFactor reports whether a login by user still has to pass a second
// factor that an email/SMS code sent by codeMethod is not. It holds exactly
// when Login's gate would challenge a verified factor (mfaGateBlockVerify) and
// codeMethod is not one of them.
func (p *provider) owesAnotherFactor(user *schemas.User, factors mfaFactorSet, codeMethod string) bool {
	if codeMethod == constants.EnvKeyEmailOTPAuthenticator && factors.emailOTP ||
		codeMethod == constants.EnvKeySMSOTPAuthenticator && factors.smsOTP {
		return false
	}
	return p.Config.EnableMFA && resolveMFAGate(
		effectiveMFAEnabled(p.Config, user),
		p.Config.EnforceMFA,
		factors.any(),
		user.HasSkippedMFASetupAt != nil,
	) == mfaGateBlockVerify
}

// challengeOwedFactor answers a code that proved a contact but not the second
// factor the user owes. It replaces mfaSession with a Verified one carrying the
// same login, and asks for the factor the way Login does: a verified OTP factor
// first (sending its code), else TOTP and/or a passkey.
//
// Verified is no more than a login with a password would hold: every endpoint
// that enrols or skips a factor refuses it while the user has a verified one
// (mfaGateBlockVerify).
func (p *provider) challengeOwedFactor(ctx context.Context, meta RequestMetadata, side *ResponseSideEffects, user *schemas.User, factors mfaFactorSet, mfaSession string) (*model.AuthResponse, error) {
	log := p.Log.With().Str("func", "challengeOwedFactor").Str("user_id", user.ID).Logger()
	res := &model.AuthResponse{}
	expiresAt := time.Now().Add(1 * time.Minute).Unix()
	var send func() error
	switch {
	case factors.emailOTP:
		otpData, err := p.generateAndStoreOTP(ctx, user, constants.EnvKeyEmailOTPAuthenticator, expiresAt)
		if err != nil {
			return nil, err
		}
		send = func() error {
			return p.EmailProvider.SendEmail([]string{refs.StringValue(user.Email)}, constants.VerificationTypeOTP, map[string]any{
				"user":         user.ToMap(),
				"organization": utils.GetOrganization(p.Config),
				"otp":          otpData.Otp,
			})
		}
		res.Message = "Please check email inbox for the OTP"
		res.ShouldShowEmailOtpScreen = refs.NewBoolRef(true)
	case factors.smsOTP:
		otpData, err := p.generateAndStoreOTP(ctx, user, constants.EnvKeySMSOTPAuthenticator, expiresAt)
		if err != nil {
			return nil, err
		}
		send = func() error {
			return p.SMSProvider.SendSMS(refs.StringValue(user.PhoneNumber), "Your verification code is: "+otpData.Otp)
		}
		res.Message = "Please check text message for the OTP"
		res.ShouldShowMobileOtpScreen = refs.NewBoolRef(true)
	default:
		expiresAt = time.Now().Add(3 * time.Minute).Unix()
		res.Message = `Proceed to mfa verification`
		if factors.totp && p.Config.EnableTOTPLogin {
			res.ShouldShowTotpScreen = refs.NewBoolRef(true)
		}
	}
	if factors.webauthn {
		res.ShouldOfferWebauthnMfaVerify = refs.NewBoolRef(true)
	}
	if err := p.rearmMFASession(meta, side, mfaSession, user.ID, constants.MFASessionPurposeVerified, expiresAt); err != nil {
		return nil, err
	}
	// The code is spent, so the session it was redeemed on is too.
	_ = p.MemoryStoreProvider.DeleteMfaSession(user.ID, mfaSession)
	p.dropMFARoles(mfaSession)
	_ = p.consumeMFAScope(mfaSession)
	if send != nil {
		asyncutil.Go(p.Log, func() {
			if err := send(); err != nil {
				log.Debug().Err(err).Msg("Failed to send otp")
			}
		})
	}
	return res, nil
}

// markContactVerified records that the code sent by codeMethod proved the
// user's email address or phone number. verified is false when it already was.
func (p *provider) markContactVerified(ctx context.Context, user *schemas.User, codeMethod string) (updated *schemas.User, verified bool, err error) {
	now := time.Now().Unix()
	switch {
	case codeMethod == constants.EnvKeyEmailOTPAuthenticator && user.EmailVerifiedAt == nil:
		user.EmailVerifiedAt = &now
	case codeMethod == constants.EnvKeySMSOTPAuthenticator && user.PhoneNumberVerifiedAt == nil:
		user.PhoneNumberVerifiedAt = &now
	default:
		return user, false, nil
	}
	updated, err = p.StorageProvider.UpdateUser(ctx, user)
	return updated, err == nil, err
}

// recordOTPVerified records a verified code in the metrics, and in the audit
// log when it proved a contact that was not verified before.
func (p *provider) recordOTPVerified(meta RequestMetadata, user *schemas.User, codeMethod string, contactVerified bool) {
	metrics.RecordAuthEvent(metrics.EventVerifyOTP, metrics.StatusSuccess)
	if !contactVerified {
		return
	}
	action := constants.AuditPhoneVerifiedEvent
	if codeMethod == constants.EnvKeyEmailOTPAuthenticator {
		action = constants.AuditEmailVerifiedEvent
	}
	p.auditUser(meta, user, action, constants.AuditResourceTypeUser, nil)
}

// hasUnusedRecoveryCode reports whether the user's live TOTP authenticator
// still holds a recovery code that has not been spent. A read or decode
// failure answers false, which makes VerifyOTP complete the login instead of
// starting a re-enrollment the user might not be able to recover from.
func (p *provider) hasUnusedRecoveryCode(ctx context.Context, userID string) bool {
	authenticator, err := p.StorageProvider.GetAuthenticatorDetailsByUserId(ctx, userID, constants.EnvKeyTOTPAuthenticator)
	if err != nil || authenticator == nil {
		return false
	}
	codes := map[string]bool{}
	if err := json.Unmarshal([]byte(refs.StringValue(authenticator.RecoveryCodes)), &codes); err != nil {
		return false
	}
	for _, used := range codes {
		if !used {
			return true
		}
	}
	return false
}

// logRecoveryCodeUsed records that a TOTP recovery code was spent, and whether
// it started a re-enrollment ("started") or completed the login directly
// ("skipped"). A spent code whose re-enrollment is never confirmed leaves no
// other trace.
func (p *provider) logRecoveryCodeUsed(meta RequestMetadata, user *schemas.User, reenrollment string) {
	p.AuditProvider.LogEvent(audit.Event{
		Action:   constants.AuditMFARecoveryCodeUsedEvent,
		Protocol: meta.Protocol, ActorID: user.ID,
		ActorType:    constants.AuditActorTypeUser,
		ActorEmail:   refs.StringValue(user.Email),
		ResourceType: constants.AuditResourceTypeUser,
		ResourceID:   user.ID,
		IPAddress:    meta.IPAddress,
		UserAgent:    meta.UserAgent,
		Metadata:     fmt.Sprintf(`{"reenrollment":%q}`, reenrollment),
	})
}
