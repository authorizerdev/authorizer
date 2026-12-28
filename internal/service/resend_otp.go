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
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/utils"
)

// resendSessionErrMsg answers a resend without a login, sign-up or factor setup
// in progress for the named account.
const resendSessionErrMsg = "your session has expired, please sign in again"

// ResendOTP re-issues a one-time passcode for an email/SMS MFA or pending
// verification challenge. Transport-agnostic port of graphqlProvider.ResendOTP.
//
// Permissions: none, but the caller must hold the MFA session of the login,
// sign-up or factor setup that is waiting for the code. A code sent to somebody
// who only named the account would stand in for its password.
func (p *provider) ResendOTP(ctx context.Context, meta RequestMetadata, params *model.ResendOTPRequest) (*model.Response, *ResponseSideEffects, error) {
	// Trimmed, not lower-cased: storage resolves the address case-insensitively,
	// and an older account stored in mixed case is only found by its exact form.
	email := strings.TrimSpace(refs.StringValue(params.Email))
	phoneNumber := strings.Trim(refs.StringValue(params.PhoneNumber), " ")
	log := p.Log.With().Str("func", "ResendOTP").Str("email", email).Str("phone_number", phoneNumber).Logger()
	side := &ResponseSideEffects{}
	// Resolve the account from the session, never from the identifier alone.
	previousSession, err := cookie.GetMfaSession(&gin.Context{Request: meta.Request})
	var ownerID, purpose string
	if err == nil {
		ownerID, purpose, err = p.MemoryStoreProvider.GetMfaSessionOwner(previousSession)
	}
	if email == "" && phoneNumber == "" {
		// An OAuth-return caller has a Verified session but no identifier
		// (email/phone never travels in the redirect, to avoid referrer/log/
		// history leakage), and the settings page sends none while a signed-in
		// user confirms a new factor.
		if err != nil || (purpose != constants.MFASessionPurposeVerified && factorSetupMethod(purpose) == "") {
			log.Debug().Err(err).Msg("Email or phone number is required")
			return nil, nil, InvalidArgument("email or phone number is required")
		}
	} else if err != nil || (purpose != constants.MFASessionPurposeVerified && purpose != constants.MFASessionPurposeChallenge && factorSetupMethod(purpose) == "") {
		// A password_reset session is never continued: it must stay worth less
		// than a session VerifyOTP accepts.
		log.Debug().Err(err).Msg("No mfa session to continue")
		return nil, nil, Unauthenticated(resendSessionErrMsg)
	}
	user, err := p.StorageProvider.GetUserByID(ctx, ownerID)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to get the user of the mfa session")
		if storage.IsNotFound(err) {
			return nil, nil, Unauthenticated(resendSessionErrMsg)
		}
		return nil, nil, err
	}
	// The same answer whether the named account is another one or none at all.
	userEmail, userPhone := refs.StringValue(user.Email), refs.StringValue(user.PhoneNumber)
	if (email != "" && schemas.NormalizeEmail(email) != schemas.NormalizeEmail(userEmail)) ||
		(email == "" && phoneNumber != "" && phoneNumber != userPhone) {
		log.Debug().Msg("Mfa session belongs to another account")
		return nil, nil, Unauthenticated(resendSessionErrMsg)
	}
	// Send to the account's stored contact, preferring email when none is named.
	if email != "" || (phoneNumber == "" && userEmail != "") {
		email, phoneNumber = userEmail, ""
	} else {
		email, phoneNumber = "", userPhone
	}
	email, phoneNumber = p.resendContact(ctx, user, purpose, email, phoneNumber)
	if email != "" && !p.Config.IsEmailServiceEnabled {
		log.Debug().Msg("Email service not enabled")
		return nil, nil, FailedPrecondition("email service not enabled")
	}
	if email == "" && !p.Config.IsSMSServiceEnabled {
		log.Debug().Msg("SMS service not enabled")
		return nil, nil, FailedPrecondition("SMS service not enabled")
	}
	if user.RevokedTimestamp != nil {
		log.Debug().Msg("User access has been revoked")
		return &model.Response{
			Message: "If an account exists, an OTP has been sent",
		}, nil, nil
	}
	if user.MFALockedAt != nil {
		// VerifyOTP would refuse the code.
		log.Debug().Msg("User's MFA is locked")
		return &model.Response{
			Message: "If an account exists, an OTP has been sent",
		}, nil, nil
	}
	isMFAEnabled := p.Config.EnableMFA
	if !isMFAEnabled {
		log.Debug().Msg("Multi factor authentication is disabled for this instance")
		return nil, nil, FailedPrecondition("multi factor authentication is disabled for this instance")
	}

	otpData, err := p.pendingOTP(ctx, user)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to get pending otp")
		return nil, nil, err
	}
	if otpData == nil {
		log.Debug().Msg("Failed to get otp for given email")
		return &model.Response{
			Message: "Failed to get for given email",
		}, nil, errors.New("failed to get otp for given email")
	}
	expiresAt := time.Now().Add(1 * time.Minute).Unix()
	method := constants.EnvKeyEmailOTPAuthenticator
	if email == "" {
		method = constants.EnvKeySMSOTPAuthenticator
	}
	otpData, err = p.generateAndStoreOTP(ctx, user, method, expiresAt)
	if err != nil {
		log.Debug().Msg("Failed to generate otp")
		return nil, nil, err
	}
	// The re-armed session keeps its purpose: a resend proves nothing more.
	if err := p.rearmMFASession(meta, side, previousSession, user.ID, purpose, expiresAt); err != nil {
		log.Debug().Err(err).Msg("Failed to set mfa session")
		return nil, nil, err
	}
	if email != "" {
		asyncutil.Go(p.Log, func() {
			ctx := context.WithoutCancel(ctx)
			// exec it as go routine so that we can reduce the api latency
			if err := p.EmailProvider.SendEmail([]string{email}, constants.VerificationTypeOTP, map[string]any{
				"user":         user.ToMap(),
				"organization": utils.GetOrganization(p.Config),
				"otp":          otpData.Otp,
			}); err != nil {
				log.Debug().Err(err).Msg("Failed to send email")
			}
			_ = p.EventsProvider.RegisterEvent(ctx, constants.UserLoginWebhookEvent, constants.AuthRecipeMethodBasicAuth, user)
		})
	} else {
		asyncutil.Go(p.Log, func() {
			ctx := context.WithoutCancel(ctx)
			smsBody := strings.Builder{}
			smsBody.WriteString("Your verification code is: ")
			smsBody.WriteString(otpData.Otp)
			_ = p.EventsProvider.RegisterEvent(ctx, constants.UserLoginWebhookEvent, constants.AuthRecipeMethodMobileBasicAuth, user)
			if err := p.SMSProvider.SendSMS(phoneNumber, smsBody.String()); err != nil {
				log.Debug().Err(err).Msg("Failed to send sms")
			}
		})
	}
	p.AuditProvider.LogEvent(audit.Event{
		Action:   constants.AuditOTPResentEvent,
		Protocol: meta.Protocol, ActorID: user.ID,
		ActorType:    constants.AuditActorTypeUser,
		ActorEmail:   refs.StringValue(user.Email),
		ResourceType: constants.AuditResourceTypeUser,
		ResourceID:   user.ID,
		IPAddress:    meta.IPAddress,
		UserAgent:    meta.UserAgent,
	})
	log.Info().Msg("OTP has been sent")
	return &model.Response{
		Message: `OTP has been sent. Please check your inbox`,
	}, side, nil
}

// resendContact picks the contact a resend on a held MFA session goes to: the
// one of the factor being set up or, mid-login, the one of the user's verified
// OTP factor. The caller names the account, usually by the identifier typed at
// login, which is not always where that factor's code is sent; a code for the
// other contact would not complete the login. Without such a factor, or when
// the given contact is one, email and phoneNumber are returned unchanged.
func (p *provider) resendContact(ctx context.Context, user *schemas.User, purpose, email, phoneNumber string) (string, string) {
	wantEmail := purpose == constants.MFASessionPurposeFactorSetup+":"+constants.EnvKeyEmailOTPAuthenticator
	wantPhone := purpose == constants.MFASessionPurposeFactorSetup+":"+constants.EnvKeySMSOTPAuthenticator
	if purpose == constants.MFASessionPurposeVerified {
		factors := p.usableMFAFactors(ctx, user)
		wantEmail, wantPhone = factors.emailOTP, factors.smsOTP
	}
	userEmail := strings.TrimSpace(refs.StringValue(user.Email))
	userPhone := strings.TrimSpace(refs.StringValue(user.PhoneNumber))
	switch {
	case email != "" && !wantEmail && wantPhone && userPhone != "":
		return "", userPhone
	case email == "" && !wantPhone && wantEmail && userEmail != "":
		return userEmail, ""
	}
	return email, phoneNumber
}
