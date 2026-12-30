// internal/service/otp_mfa_setup.go
package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/authorizerdev/authorizer/internal/asyncutil"
	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/cookie"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/token"
	"github.com/authorizerdev/authorizer/internal/utils"
)

// resolveOTPSetupCaller resolves the caller for EmailOTPMFASetup /
// SMSOTPMFASetup / TOTPMFASetup under either of two auth modes:
//
//  1. Bearer token / session (unchanged, existing behavior) — an
//     already-logged-in user adding a second factor from account settings.
//     Any email/phone_number param is ignored; the token already identifies
//     the user.
//  2. MFA session cookie — a caller in the token-withheld first-time-offer
//     state (mfaGateOfferAll, or mfaGateBlockEnroll under --enforce-mfa) has
//     no bearer token yet. Refused in any other gate state, notably
//     mfaGateBlockVerify (see mfaSessionMayEnrollFactor). Falls back to the
//     same cookie + email/phone_number identity-resolution pattern already
//     used by SkipMFASetup/LockMFA: resolve the user by the given
//     email/phone_number, then validate the MFA session cookie is actually
//     theirs.
//
// Either way, re-arms a fresh MFA session before returning: verify_otp
// requires a valid MFA session cookie unconditionally, and a bearer-token
// caller (the realistic settings-screen path) has no MFA session at all
// yet — without this, setup would succeed but the immediately-following
// verify_otp call would fail with "invalid session" for anyone who isn't
// still holding a live session from a recent login-time MFA gate. A
// cookie-mode caller already has a valid session, but re-arming it too
// keeps both modes uniform and refreshes a session that may be close to
// its original expiry.
//
// The two modes arm different purposes. Cookie mode is mid-login and stays
// Verified. Bearer mode arms a factor-setup session for method, so VerifyOTP
// can tell a signed-in user confirming a new factor from a login that still
// owes an existing one.
//
// Returns Unauthenticated if neither mode resolves a caller.
func (p *provider) resolveOTPSetupCaller(ctx context.Context, meta RequestMetadata, side *ResponseSideEffects, params *model.OtpMfaSetupRequest, method string) (*schemas.User, error) {
	user, oldSession, err := p.resolveOTPSetupCallerIdentity(ctx, meta, params)
	if err != nil {
		return nil, err
	}
	purpose := constants.MFASessionPurposeVerified
	if oldSession == "" {
		purpose = constants.MFASessionPurposeFactorSetup + ":" + method
	}
	// The original cookie stays redeemable exactly as before (clients that do
	// not adopt the new one keep working).
	if oldSession == "" {
		// The session is armed from the caller's own token instead.
		watch, err := memory_store.WatchLive(p.MemoryStoreProvider, user.ID, func() error {
			// Not callerTokenData: over gRPC and REST that returns the caller
			// resolved before the watch started.
			tokenData, err := p.TokenProvider.GetUserIDFromSessionOrAccessToken(&gin.Context{Request: meta.Request})
			if errors.Is(err, token.ErrTemporarilyUnavailable) {
				return err
			}
			if err != nil || tokenData == nil || tokenData.UserID != user.ID {
				return memory_store.ErrRevoked
			}
			return nil
		})
		if errors.Is(err, memory_store.ErrRevoked) || errors.Is(err, token.ErrTemporarilyUnavailable) {
			return nil, callerError(err)
		}
		if err != nil {
			return nil, err
		}
		side.revocations = watch
	}
	if err := p.rearmMFASession(meta, side, oldSession, user.ID, purpose, time.Now().Add(3*time.Minute).Unix()); err != nil {
		return nil, err
	}
	return user, nil
}

// rearmMFASession arms a new MFA session that continues from, the session in
// hand ("" for none). from carries the login's scope and roles request (issue
// #301) and what the server granted it; without them a verify_otp on the new
// cookie would mint a token with every stored role and the default scope.
// They are copied, not moved: whichever session completes first spends only
// its own copy.
func (p *provider) rearmMFASession(meta RequestMetadata, side *ResponseSideEffects, from, userID, purpose string, expiresAt int64) error {
	if side.revocations == nil {
		if err := p.watchMFASession(side, userID, from); err != nil {
			return err
		}
	}
	// nil when nothing was carried, which armMFASession keeps that way.
	roles, _, err := p.loadMFARoles(from)
	if err != nil {
		return err
	}
	session, err := p.armMFASession(meta, side, userID, purpose, expiresAt, roles, p.loadMFAScope(from)...)
	if err != nil {
		return err
	}
	if err := p.copyMFAGrantedRoles(from, session, expiresAt); err != nil {
		return err
	}
	return p.endMFASessionIfRevoked(side, userID, session, `invalid session`)
}

// factorSetupMethod returns the authenticator method a factor-setup session
// was armed for, or "" for a session of any other purpose.
func factorSetupMethod(purpose string) string {
	method, ok := strings.CutPrefix(purpose, constants.MFASessionPurposeFactorSetup+":")
	if !ok {
		return ""
	}
	return method
}

// resolveOTPSetupCallerIdentity is resolveOTPSetupCaller's identity-only
// half, split out so the MFA-session re-arming above has a single call site
// rather than being duplicated across every return branch below.
func (p *provider) resolveOTPSetupCallerIdentity(ctx context.Context, meta RequestMetadata, params *model.OtpMfaSetupRequest) (*schemas.User, string, error) {
	if tokenData, err := p.callerTokenData(ctx, meta); err == nil && tokenData != nil && tokenData.UserID != "" {
		// A machine identity has no user behind it: a client_credentials token's
		// `sub` is a Client row id, so the lookup below misses and the caller
		// gets Internal/500 for what is really a rejected credential. Rejecting
		// it here is explicit, fails closed, and returns the right status.
		//
		// The miss is not a security control either — it holds only as long as
		// no service account has a user row. Enrolling a second factor "for" a
		// service account is meaningless in any case.
		if tokenData.LoginMethod == constants.AuthRecipeMethodServiceAccount {
			return nil, "", Unauthenticated(`unauthorized`)
		}
		// The session armed below completes at VerifyOTP as a full first-party
		// login, so an agent's delegated token (RFC 8693) must not reach it.
		// The transports refuse it already; this holds if one ever forgets.
		if strings.TrimSpace(tokenData.ActorID) != "" {
			return nil, "", PermissionDenied("a delegated token may not change multi-factor authentication")
		}
		// Bearer mode: no MFA session is being continued, so none is returned.
		user, err := p.StorageProvider.GetUserByID(ctx, tokenData.UserID)
		return user, "", err
	}

	gc := &gin.Context{Request: meta.Request}
	mfaSession, err := cookie.GetMfaSession(gc)
	if err != nil {
		return nil, "", Unauthenticated(`unauthorized`)
	}

	var email, phoneNumber string
	if params != nil {
		email = strings.TrimSpace(refs.StringValue(params.Email))
		phoneNumber = strings.TrimSpace(refs.StringValue(params.PhoneNumber))
	}
	if email == "" && phoneNumber == "" {
		// No identifier supplied (OAuth-return first-time-offer): resolve the
		// account from the session cookie alone. Only a Verified session may
		// enroll a new MFA factor here — same restriction
		// resolveWebauthnSetupCaller applies for passkey enrollment. Without
		// this, a password_reset-purpose session (meant only to authorize a
		// password change via ResetPassword) could be redeemed here to plant
		// a new email/SMS/TOTP authenticator on the account instead.
		ownerID, purpose, oErr := p.MemoryStoreProvider.GetMfaSessionOwner(mfaSession)
		if oErr != nil || purpose != constants.MFASessionPurposeVerified {
			return nil, "", Unauthenticated(`unauthorized`)
		}
		user, uErr := p.StorageProvider.GetUserByID(ctx, ownerID)
		if user == nil || uErr != nil {
			return nil, "", Unauthenticated(`unauthorized`)
		}
		if !p.mfaSessionMayEnrollFactor(ctx, user) {
			return nil, "", FailedPrecondition("cannot set up a second factor in the current state")
		}
		return user, mfaSession, nil
	}

	var user *schemas.User
	if email != "" {
		user, err = p.StorageProvider.GetUserByEmail(ctx, email)
	} else {
		user, err = p.StorageProvider.GetUserByPhoneNumber(ctx, phoneNumber)
	}
	if user == nil || err != nil {
		return nil, "", Unauthenticated(`unauthorized`)
	}

	// Same Verified-only restriction as the no-identifier branch above.
	if purpose, err := p.MemoryStoreProvider.GetMfaSession(user.ID, mfaSession); err != nil || purpose != constants.MFASessionPurposeVerified {
		return nil, "", Unauthenticated(`unauthorized`)
	}
	if !p.mfaSessionMayEnrollFactor(ctx, user) {
		return nil, "", FailedPrecondition("cannot set up a second factor in the current state")
	}

	return user, mfaSession, nil
}

// mfaSessionMayEnrollFactor reports whether a caller authenticated only by an
// MFA session cookie (no bearer token) may enroll a NEW second factor for
// user. A Verified MFA session proves just the first factor, so enrollment is
// allowed only while the recomputed gate is a genuine enrollment offer
// (mfaGateOfferAll) or an enforced enrollment (mfaGateBlockEnroll).
//
// Every other state is refused — above all mfaGateBlockVerify: that user
// already has a verified factor, and letting a password-only caller stage a
// fresh one (TOTP secret, OTP authenticator, passkey) would let them complete
// the login with it instead of the factor they were challenged for.
//
// "Verified factor" means exactly what Login's gate means by it
// (usableMFAFactors): an email/SMS-OTP factor whose channel is switched off is
// not one, so a user Login sent to setup because of it may enrol here.
//
// Shared by resolveOTPSetupCallerIdentity (TOTP / email-OTP / SMS-OTP) and
// resolveWebauthnSetupCaller (passkeys) so the two cannot drift. The
// bearer-token (settings page) path never reaches it: a fully signed-in user
// may add or re-enroll a factor.
func (p *provider) mfaSessionMayEnrollFactor(ctx context.Context, user *schemas.User) bool {
	factors, err := p.lookupMFAFactors(ctx, user)
	if err != nil {
		p.Log.Debug().Err(err).Msg("Failed to look up mfa factors")
		return false
	}
	gate := resolveMFAGate(
		effectiveMFAEnabled(p.Config, user),
		p.Config.EnforceMFA,
		factors.any(),
		user.HasSkippedMFASetupAt != nil,
	)
	return gate == mfaGateOfferAll || gate == mfaGateBlockEnroll
}

// EmailOTPMFASetup sends a one-time code to the caller's own email and
// creates (or refreshes) an unverified email-OTP Authenticator row.
// Permissions: authenticated caller (bearer token) — the settings-screen
// "add a second factor" action — OR, absent a token, the MFA session cookie
// plus params.email/phone_number for a caller in the withheld first-time-
// offer state. See resolveOTPSetupCaller.
func (p *provider) EmailOTPMFASetup(ctx context.Context, meta RequestMetadata, params *model.OtpMfaSetupRequest) (*model.Response, *ResponseSideEffects, error) {
	log := p.Log.With().Str("func", "EmailOTPMFASetup").Logger()
	side := &ResponseSideEffects{}

	user, err := p.resolveOTPSetupCaller(ctx, meta, side, params, constants.EnvKeyEmailOTPAuthenticator)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to resolve caller")
		return nil, nil, err
	}

	if !p.Config.EnableEmailOTP || !p.Config.IsEmailServiceEnabled {
		return nil, nil, FailedPrecondition("email OTP is not available on this server")
	}

	email := strings.TrimSpace(refs.StringValue(user.Email))
	if email == "" {
		return nil, nil, FailedPrecondition("account has no email address to send an OTP to")
	}

	expiresAt := time.Now().Add(1 * time.Minute).Unix()
	otpData, err := p.generateAndStoreOTP(ctx, user, constants.EnvKeyEmailOTPAuthenticator, expiresAt)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to generate otp")
		return nil, nil, err
	}

	if err := p.upsertUnverifiedAuthenticator(ctx, user.ID, constants.EnvKeyEmailOTPAuthenticator); err != nil {
		log.Debug().Err(err).Msg("Failed to record pending enrollment")
		return nil, nil, err
	}

	asyncutil.Go(p.Log, func() {
		if err := p.EmailProvider.SendEmail([]string{email}, constants.VerificationTypeOTP, map[string]any{
			"user":         user.ToMap(),
			"organization": utils.GetOrganization(p.Config),
			"otp":          otpData.Otp,
		}); err != nil {
			log.Debug().Msg("Failed to send otp email")
		}
	})

	p.AuditProvider.LogEvent(audit.Event{
		Action:   constants.AuditMFAEnabledEvent,
		Protocol: meta.Protocol, ActorID: user.ID,
		ActorType:    constants.AuditActorTypeUser,
		ActorEmail:   email,
		ResourceType: constants.AuditResourceTypeUser,
		ResourceID:   user.ID,
		IPAddress:    meta.IPAddress,
		UserAgent:    meta.UserAgent,
	})

	return &model.Response{Message: "Check your email for the verification code"}, side, nil
}

// SMSOTPMFASetup is EmailOTPMFASetup's SMS twin.
func (p *provider) SMSOTPMFASetup(ctx context.Context, meta RequestMetadata, params *model.OtpMfaSetupRequest) (*model.Response, *ResponseSideEffects, error) {
	log := p.Log.With().Str("func", "SMSOTPMFASetup").Logger()
	side := &ResponseSideEffects{}

	user, err := p.resolveOTPSetupCaller(ctx, meta, side, params, constants.EnvKeySMSOTPAuthenticator)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to resolve caller")
		return nil, nil, err
	}

	if !p.Config.EnableSMSOTP || !p.Config.IsSMSServiceEnabled {
		return nil, nil, FailedPrecondition("SMS OTP is not available on this server")
	}

	phone := strings.TrimSpace(refs.StringValue(user.PhoneNumber))
	if phone == "" {
		return nil, nil, FailedPrecondition("account has no phone number to send an OTP to")
	}

	expiresAt := time.Now().Add(1 * time.Minute).Unix()
	otpData, err := p.generateAndStoreOTP(ctx, user, constants.EnvKeySMSOTPAuthenticator, expiresAt)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to generate otp")
		return nil, nil, err
	}

	if err := p.upsertUnverifiedAuthenticator(ctx, user.ID, constants.EnvKeySMSOTPAuthenticator); err != nil {
		log.Debug().Err(err).Msg("Failed to record pending enrollment")
		return nil, nil, err
	}

	asyncutil.Go(p.Log, func() {
		smsBody := strings.Builder{}
		smsBody.WriteString("Your verification code is: ")
		smsBody.WriteString(otpData.Otp)
		if err := p.SMSProvider.SendSMS(phone, smsBody.String()); err != nil {
			log.Debug().Msg("Failed to send sms")
		}
	})

	p.AuditProvider.LogEvent(audit.Event{
		Action:   constants.AuditMFAEnabledEvent,
		Protocol: meta.Protocol, ActorID: user.ID,
		ActorType:    constants.AuditActorTypeUser,
		ActorEmail:   refs.StringValue(user.Email),
		ResourceType: constants.AuditResourceTypeUser,
		ResourceID:   user.ID,
		IPAddress:    meta.IPAddress,
		UserAgent:    meta.UserAgent,
	})

	return &model.Response{Message: "Check your phone for the verification code"}, side, nil
}

// TOTPMFASetup generates a fresh TOTP secret/QR/recovery-codes for the
// caller to enroll as an MFA method. Unlike EmailOTPMFASetup/SMSOTPMFASetup,
// nothing is sent anywhere - generateTOTPEnrollment (login.go) already
// persists the unverified Authenticator row itself (via
// AuthenticatorProvider.Generate), so the enrollment payload is simply
// returned to the caller to scan/enter, then completed via
// VerifyOTP(is_totp: true) same as the login-gate TOTP flow.
// Permissions: same dual mode as EmailOTPMFASetup/SMSOTPMFASetup - see
// resolveOTPSetupCaller.
func (p *provider) TOTPMFASetup(ctx context.Context, meta RequestMetadata, params *model.OtpMfaSetupRequest) (*model.AuthResponse, *ResponseSideEffects, error) {
	log := p.Log.With().Str("func", "TOTPMFASetup").Logger()
	side := &ResponseSideEffects{}

	user, err := p.resolveOTPSetupCaller(ctx, meta, side, params, constants.EnvKeyTOTPAuthenticator)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to resolve caller")
		return nil, nil, err
	}

	if !p.Config.EnableTOTPLogin {
		return nil, nil, FailedPrecondition("authenticator app MFA is not available on this server")
	}

	enrollment, err := p.generateTOTPEnrollment(ctx, user.ID)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to generate totp enrollment")
		return nil, nil, err
	}

	p.AuditProvider.LogEvent(audit.Event{
		Action:   constants.AuditMFAEnabledEvent,
		Protocol: meta.Protocol, ActorID: user.ID,
		ActorType:    constants.AuditActorTypeUser,
		ActorEmail:   refs.StringValue(user.Email),
		ResourceType: constants.AuditResourceTypeUser,
		ResourceID:   user.ID,
		IPAddress:    meta.IPAddress,
		UserAgent:    meta.UserAgent,
	})

	return &model.AuthResponse{
		Message:                    `Proceed to totp verification screen`,
		ShouldShowTotpScreen:       refs.NewBoolRef(true),
		AuthenticatorScannerImage:  refs.NewStringRef(enrollment.ScannerImage),
		AuthenticatorSecret:        refs.NewStringRef(enrollment.Secret),
		AuthenticatorRecoveryCodes: enrollment.RecoveryCodes,
	}, side, nil
}

// generateAndStoreOTP is the single OTP-generation implementation shared by
// login.go's email/SMS-verification and TOTP-alternative branches,
// resend_otp.go, and this file's Email/SMS-OTP-as-MFA setup: generates a
// plaintext OTP, persists its HMAC digest via UpsertOTP (keyed by the user's
// email/phone), and returns the plaintext on the returned struct for the
// caller's email/SMS body. method is the channel the caller sends it over
// (email or SMS OTP); it is stored with the digest because the row is found by
// either contact, and VerifyOTP must know which one the code proves. Callers
// log their own error context at the call site rather than this method logging
// internally.
func (p *provider) generateAndStoreOTP(ctx context.Context, user *schemas.User, method string, expiresAt int64) (*schemas.OTP, error) {
	otp, err := utils.GenerateOTP()
	if err != nil {
		return nil, err
	}
	otpData, err := p.StorageProvider.UpsertOTP(ctx, &schemas.OTP{
		Email:       refs.StringValue(user.Email),
		PhoneNumber: refs.StringValue(user.PhoneNumber),
		Otp:         crypto.HashOTPFor(method, otp, p.Config.EncryptionKey),
		ExpiresAt:   expiresAt,
	})
	if err != nil {
		return nil, err
	}
	otpData.Otp = otp
	return otpData, nil
}

// upsertUnverifiedAuthenticator creates the (user, method) Authenticator row
// if absent, or leaves an existing unverified one in place (a fresh OTP was
// just sent for it — the row's Secret field is unused for OTP methods, only
// VerifiedAt matters). Never touches an already-verified row: re-running
// setup after enrollment is a no-op enrollment-wise, only the send-a-code
// side effect repeats.
func (p *provider) upsertUnverifiedAuthenticator(ctx context.Context, userID, method string) error {
	existing, err := p.StorageProvider.GetAuthenticatorDetailsByUserId(ctx, userID, method)
	if err == nil && existing != nil {
		return nil // already exists (verified or not) — nothing to create
	}
	_, err = p.StorageProvider.AddAuthenticator(ctx, &schemas.Authenticator{
		UserID: userID,
		Method: method,
	})
	return err
}
