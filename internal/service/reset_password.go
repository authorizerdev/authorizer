package service

import (
	"context"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/cookie"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/metrics"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/token"
	"github.com/authorizerdev/authorizer/internal/validators"
)

// resetOTPAttemptsCachePrefix namespaces the failed-code counter of one password
// reset session. The threshold and window are VerifyOTP's.
const resetOTPAttemptsCachePrefix = "reset_otp_failed_attempts:"

// ResetPassword resets a user's password using either an email verification
// token or a mobile OTP. Transport-agnostic port of
// graphqlProvider.ResetPassword.
//
// Permissions: none.
func (p *provider) ResetPassword(ctx context.Context, meta RequestMetadata, params *model.ResetPasswordRequest) (*model.Response, *ResponseSideEffects, error) {
	log := p.Log.With().Str("func", "ResetPassword").Logger()
	side := &ResponseSideEffects{}

	verifyingToken := refs.StringValue(params.Token)
	otp := refs.StringValue(params.Otp)
	if verifyingToken == "" && otp == "" {
		log.Debug().Msg("Token or otp is required")
		return nil, nil, InvalidArgument(`token or otp is required`)
	}
	isTokenVerification := verifyingToken != ""
	isOtpVerification := otp != ""
	if isOtpVerification && refs.StringValue(params.PhoneNumber) == "" {
		log.Debug().Msg("Phone number is required")
		return nil, nil, InvalidArgument(`phone number is required`)
	}
	isBasicAuthEnabled := p.Config.EnableBasicAuthentication
	isMobileBasicAuthEnabled := p.Config.EnableMobileBasicAuthentication
	if isTokenVerification && !isBasicAuthEnabled {
		log.Debug().Msg("Basic authentication is disabled")
		return nil, nil, FailedPrecondition(`basic authentication is disabled for this instance`)
	}
	if isOtpVerification && !isMobileBasicAuthEnabled {
		log.Debug().Msg("Mobile basic authentication is disabled")
		return nil, nil, FailedPrecondition(`mobile basic authentication is disabled for this instance`)
	}
	email := ""
	phoneNumber := refs.StringValue(params.PhoneNumber)
	var user *schemas.User
	var verificationRequest *schemas.VerificationRequest
	var otpRequest *schemas.OTP
	var err error
	if isTokenVerification {
		verificationRequest, err = p.StorageProvider.GetVerificationRequestByToken(ctx, verifyingToken)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to get verification request")
			return nil, nil, InvalidArgument(`invalid token`)
		}
		// verify if token exists in db
		hostname := meta.HostURL
		claim, err := p.TokenProvider.ParseJWTToken(verifyingToken)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to parse token")
			return nil, nil, InvalidArgument(`invalid token`)
		}

		if ok, err := p.TokenProvider.ValidateJWTClaims(claim, &token.AuthTokenConfig{
			HostName: hostname,
			Nonce:    verificationRequest.Nonce,
			User: &schemas.User{
				ID:    "",
				Email: refs.NewStringRef(verificationRequest.Email),
			},
		}); !ok || err != nil {
			log.Debug().Err(err).Msg("Failed to validate jwt claims")
			return nil, nil, InvalidArgument(`invalid token`)
		}
		// Purpose binding: a magic-link or signup token must not be redeemable
		// here. Same generic error as every other failure so this is not an
		// oracle for which flow a leaked token belongs to.
		if !verificationPurposeAllowed(verificationRequest, claim, verificationPurposesResetPassword) {
			log.Debug().Str("identifier", verificationRequest.Identifier).Msg("Verification token used for the wrong purpose")
			return nil, nil, InvalidArgument(`invalid token`)
		}
		email = claim["sub"].(string)
		user, err = p.StorageProvider.GetUserByEmail(ctx, email)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to get user")
			return nil, nil, err
		}
	}
	if isOtpVerification {
		// cookie.GetMfaSession reads the MFA cookie off the inbound request;
		// synthesize a minimal gin.Context wrapping it for both gin and
		// non-gin transports.
		gc := &gin.Context{Request: meta.Request}
		mfaSession, err := cookie.GetMfaSession(gc)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to get mfa session cookie")
			return nil, nil, Unauthenticated(`invalid session`)
		}
		// Get user by phone number
		user, err = p.StorageProvider.GetUserByPhoneNumber(ctx, phoneNumber)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to get user by phone number")
			return nil, nil, NotFound(`user not found`)
		}
		// Only a password_reset-purpose session (minted exclusively by
		// ForgotPassword's mobile leg) may complete a password change here.
		// Verified/Challenge sessions from unrelated flows (login, signup,
		// resend-OTP) must not be redeemable for a password change.
		purpose, err := p.MemoryStoreProvider.GetMfaSession(user.ID, mfaSession)
		if err != nil || purpose != constants.MFASessionPurposePasswordReset {
			log.Debug().Err(err).Msg("Failed to get mfa session")
			return nil, nil, Unauthenticated(`invalid session`)
		}
		failed := func(reason string) {
			metrics.RecordAuthEvent(metrics.EventResetPwd, metrics.StatusFailure)
			p.auditUser(meta, user, constants.AuditOTPFailedEvent, constants.AuditResourceTypeUser,
				map[string]string{"factor": auditFactorSMSOTP, "reason": reason, "purpose": "password_reset"})
		}
		// Reserve this attempt before checking the code (increment-then-check;
		// see VerifyOTP for why). Keyed by the session, not by the user as in
		// VerifyOTP: ForgotPassword hands out these sessions without any
		// credential, so a per-user lockout would let anyone who knows a phone
		// number stop its owner from resetting the password. Guessing stays
		// bounded because every new session also replaces the code.
		lockKey := resetOTPAttemptsCachePrefix + mfaSession
		attempts, incErr := p.MemoryStoreProvider.IncrementCache(lockKey, totpLockoutWindowSeconds)
		if incErr != nil {
			// Fail open on a store fault, like VerifyOTP.
			log.Debug().Err(incErr).Msg("Failed to increment reset otp failed-attempt counter")
		} else if attempts > totpMaxFailedAttempts {
			metrics.RecordSecurityEvent("otp_verification_locked", "reset_password")
			log.Warn().Str("user_id", user.ID).Int64("attempts", attempts).Str("ip", meta.IPAddress).Msg("Password reset code locked: too many failed attempts")
			p.auditLockout(meta, user, constants.AuditOTPLockedEvent, auditFactorSMSOTP, attempts, totpMaxFailedAttempts)
			return nil, nil, TooManyRequests(`too many failed attempts, please try again later`)
		}
		otpRequest, err = p.pendingOTP(ctx, user)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to get otp request")
			return nil, nil, err
		}
		if otpRequest == nil {
			log.Debug().Msg("No pending otp request for user")
			failed(auditReasonCodeNotFound)
			return nil, nil, InvalidArgument(`invalid otp`)
		}
		// OTPs are stored as HMAC-SHA256 digests; we deliberately do NOT
		// fall back to literal equality so the stored digest cannot be
		// replayed as a credential by anyone with DB read access.
		if !crypto.VerifyOTPHash(otp, otpRequest.Otp, p.Config.EncryptionKey) {
			log.Debug().Msg("Failed to verify otp request: Incorrect value")
			failed(auditReasonInvalidCode)
			return nil, nil, InvalidArgument(`invalid otp`)
		}
		// The reset proves the phone number, so only a code texted to it will
		// do. "" is a row from a release that did not record the method.
		if method := crypto.OTPMethod(otpRequest.Otp); method != "" && method != constants.EnvKeySMSOTPAuthenticator {
			log.Debug().Msg("Pending otp was not sent by SMS")
			failed(auditReasonInvalidCode)
			return nil, nil, InvalidArgument(`invalid otp`)
		}
		if otpRequest.ExpiresAt < time.Now().Unix() {
			log.Debug().Msg("OTP has expired")
			failed(auditReasonCodeExpired)
			return nil, nil, InvalidArgument("otp expired")
		}
		// The code is right: a password rejected below must not use up attempts.
		if cErr := p.MemoryStoreProvider.DeleteCache(lockKey); cErr != nil {
			log.Debug().Err(cErr).Msg("Failed to reset reset-otp failed-attempt counter")
		}
	}
	if params.Password != params.ConfirmPassword {
		log.Debug().Msg("Passwords do not match")
		return nil, nil, InvalidArgument(`passwords don't match`)
	}
	if err := validators.IsValidPassword(params.Password, !p.Config.EnableStrongPassword); err != nil {
		log.Debug().Msg("Invalid password")
		return nil, nil, InvalidArgument(err.Error())
	}
	log = log.With().Str("email", email).Str("phone_number", phoneNumber).Logger()
	// This reset is the first proof of the mailbox: replacing the password is
	// not enough, since whoever registered the address may also have left a
	// phone number that resets it again, a passkey or a session. Only where
	// addresses are verified at all: with email verification off an unverified
	// one is no sign of a stranger, and the owner would lose real credentials.
	if isTokenVerification && user.EmailVerifiedAt == nil && p.Config.EnableEmailVerification {
		user, err = p.dropUnvouchedCredentials(ctx, meta, user, verificationRequest)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to drop unvouched credentials")
			return nil, nil, err
		}
	}
	// The mirror case: the texted code proves the phone number, and whoever
	// signed up with it may have left their own email address on the account.
	unconfirmedEmail := ""
	if isOtpVerification {
		unconfirmedEmail, err = p.unconfirmedEmail(ctx, user)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to look up the email factor")
			return nil, nil, err
		}
		if unconfirmedEmail != "" {
			user.Email = nil
		}
	}
	password, err := crypto.HashPassword(p.PasswordHash, params.Password)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to hash password")
		return nil, nil, err
	}
	user.Password = &password
	signupMethod := user.SignupMethods
	if !strings.Contains(signupMethod, constants.AuthRecipeMethodBasicAuth) && isTokenVerification {
		signupMethod = strings.TrimPrefix(signupMethod+","+constants.AuthRecipeMethodBasicAuth, ",")
	}
	// Completing a token reset proves control of the mailbox: the token was
	// emailed to this address, is single-use, and is nonce-bound. So it verifies
	// the address, whatever the account's existing signup methods are.
	//
	// This used to be nested inside the branch above, so it only ever fired for
	// an account that did NOT already have basic_auth — meaning an unverified
	// password account could complete a reset and still be left unverified, with
	// no self-service way out. That matters now that an unverified account
	// blocks a federated login for the same address: forgot-password is the one
	// recovery path the rightful mailbox owner can drive alone.
	if isTokenVerification && user.EmailVerifiedAt == nil {
		now := time.Now().Unix()
		user.EmailVerifiedAt = &now
	}
	if !strings.Contains(signupMethod, constants.AuthRecipeMethodMobileOTP) && isOtpVerification {
		signupMethod = signupMethod + "," + constants.AuthRecipeMethodMobileOTP
		// helpful if user has not signed up with basic auth
		if user.PhoneNumberVerifiedAt == nil {
			now := time.Now().Unix()
			user.PhoneNumberVerifiedAt = &now
		}
	}
	user.SignupMethods = signupMethod
	isMFAEnforced := p.Config.EnforceMFA
	if isMFAEnforced {
		user.IsMultiFactorAuthEnabled = refs.NewBoolRef(true)
	}
	_, err = p.StorageProvider.UpdateUser(ctx, user)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to update user")
		return nil, nil, err
	}
	if unconfirmedEmail != "" {
		p.auditUnvouchedRemoval(meta, user.ID, unconfirmedEmail, []string{"email"})
	}
	if isTokenVerification {
		// The emailed token proved control of the mailbox: an org IdP that
		// does not own the address loses its way into the account.
		_ = p.pruneUnvouchedFederatedIdentities(ctx, meta, user)
		// delete from verification table
		err = p.StorageProvider.DeleteVerificationRequest(ctx, verificationRequest)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to delete verification request")
			return nil, nil, err
		}
	}
	if isOtpVerification {
		// delete from otp table
		err = p.StorageProvider.DeleteOTP(ctx, otpRequest)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to delete otp request")
			return nil, nil, err
		}
	}
	// A password reset must terminate every pre-existing session and refresh
	// token before the caller is told it succeeded: the whole point is to
	// lock out anyone who held the old credential. Synchronous (not
	// fire-and-forget like UpdateProfile/DeactivateAccount) to close the
	// window where an attacker's pre-existing token could still be used
	// between the response going out and the goroutine actually running.
	// Logged rather than silently ignored: a memory-store fault here means
	// old sessions may still be live even though the reset "succeeded".
	if err := p.MemoryStoreProvider.DeleteAllUserSessions(user.ID); err != nil {
		log.Debug().Err(err).Msg("Failed to revoke existing sessions after password reset")
	}
	p.AuditProvider.LogEvent(audit.Event{
		Action:   constants.AuditPasswordResetEvent,
		Protocol: meta.Protocol, ActorID: user.ID,
		ActorType:    constants.AuditActorTypeUser,
		ActorEmail:   refs.StringValue(user.Email),
		ResourceType: constants.AuditResourceTypeUser,
		ResourceID:   user.ID,
		IPAddress:    meta.IPAddress,
		UserAgent:    meta.UserAgent,
	})
	metrics.RecordAuthEvent(metrics.EventResetPwd, metrics.StatusSuccess)
	return &model.Response{
		Message: `Password updated successfully.`,
	}, side, nil
}
