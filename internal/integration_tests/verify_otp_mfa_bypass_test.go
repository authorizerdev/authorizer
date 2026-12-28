package integration_tests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/gateway"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/grpcsrv"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/service"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// mailedOTP waits for the OTP mail sent to addr after the first skip mails.
func mailedOTP(t *testing.T, ts *testSetup, addr string, skip int) string {
	t.Helper()
	code := ""
	require.Eventually(t, func() bool {
		ts.SentEmails.mu.Lock()
		defer ts.SentEmails.mu.Unlock()
		for i := len(ts.SentEmails.sent) - 1; i >= skip; i-- {
			if m := ts.SentEmails.sent[i]; m.Event == constants.VerificationTypeOTP && m.To[0] == addr {
				code, _ = m.Data["otp"].(string)
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "no OTP mail to %s", addr)
	return code
}

func sentMailCount(ts *testSetup) int {
	ts.SentEmails.mu.Lock()
	defer ts.SentEmails.mu.Unlock()
	return len(ts.SentEmails.sent)
}

func emailVerified(u *schemas.User) { u.EmailVerifiedAt = refs.NewInt64Ref(time.Now().Unix()) }

func requireServiceErrorKind(t *testing.T, err error, kind service.ErrorKind, msg string) {
	t.Helper()
	var svcErr *service.Error
	require.True(t, errors.As(err, &svcErr), "expected a *service.Error, got %T: %v", err, err)
	assert.Equal(t, kind, svcErr.Kind)
	assert.Contains(t, svcErr.Error(), msg)
}

// TestResendOTPNeedsALoginInProgress: naming an account must not get anybody a
// code for it. The code would stand in for the password: alone where it is the
// account's own factor or the first proof of a contact, and next to a TOTP or
// recovery code otherwise.
func TestResendOTPNeedsALoginInProgress(t *testing.T) {
	for _, store := range []string{"in-memory store", "database store"} {
		t.Run(store, func(t *testing.T) {
			setup := func() *testSetup { return initTestSetup(t, unverifiedLoginTestConfig()) }
			var ts *testSetup
			if store == "database store" {
				ts = withDBMemoryStore(t, setup)
			} else {
				ts = setup()
			}
			req, ctx := createContext(ts)
			other := newOTPPolicyUser(t, ts, ctx, nil)
			unknown := "nobody_" + uuid.NewString() + "@authorizer.dev"

			for _, factor := range []string{"none", "totp", emailOTPMethod, smsOTPMethod} {
				t.Run(factor, func(t *testing.T) {
					u := newOTPPolicyUser(t, ts, ctx, func(u *schemas.User) {
						if factor != "none" {
							emailVerified(u)
						}
						u.IsMultiFactorAuthEnabled = refs.NewBoolRef(true)
					})
					if factor != "none" {
						u.enrol(t, ts, ctx, factor)
					}
					// Leaves a pending code behind, without a credential.
					req.Header.Set("Cookie", "")
					_, err := ts.GraphQLProvider.ForgotPassword(ctx, &model.ForgotPasswordRequest{PhoneNumber: &u.phone})
					require.NoError(t, err)
					resetSession := latestMfaSessionCookie(ts)
					before, err := ts.StorageProvider.GetOTPByPhoneNumber(ctx, u.phone)
					require.NoError(t, err)

					for name, arm := range map[string]func(){
						"no session":              func() { req.Header.Set("Cookie", "") },
						"unknown session":         func() { setMfaCookie(req, uuid.NewString()) },
						"password reset session":  func() { setMfaCookie(req, resetSession) },
						"another account's login": func() { armMFASessionFor(t, ts, req, other.ID, constants.MFASessionPurposeVerified) },
					} {
						arm()
						for _, by := range []*model.ResendOTPRequest{{Email: &u.email}, {PhoneNumber: &u.phone}, {Email: &unknown}} {
							res, err := ts.GraphQLProvider.ResendOTP(ctx, by)
							requireServiceErrorKind(t, err, service.KindUnauthenticated, "please sign in again")
							assert.Nil(t, res, name)
						}
					}
					after, err := ts.StorageProvider.GetOTPByPhoneNumber(ctx, u.phone)
					require.NoError(t, err)
					assert.Equal(t, before.Otp, after.Otp, "no new code may be issued")
					assert.Equal(t, resetSession, latestMfaSessionCookie(ts), "no session may be handed out")
				})
			}

			// A login that did pass the password still owes TOTP after the code.
			t.Run("password and mailed code", func(t *testing.T) {
				req.Header.Set("Cookie", "")
				u := newOTPPolicyUser(t, ts, ctx, emailVerified).enrol(t, ts, ctx, "totp")
				u.seedCode(t, ts, ctx, smsOTPMethod)
				login, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &u.email, Password: otpPolicyPassword})
				require.NoError(t, err)
				require.Nil(t, login.AccessToken)
				adoptMFASession(t, ts, req, u.ID)
				n := sentMailCount(ts)
				_, err = ts.GraphQLProvider.ResendOTP(ctx, &model.ResendOTPRequest{Email: &u.email})
				require.NoError(t, err)
				adoptMFASession(t, ts, req, u.ID)
				res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Email: &u.email, Otp: mailedOTP(t, ts, u.email, n)})
				require.NoError(t, err)
				assert.Nil(t, res.AccessToken)
				assert.True(t, refs.BoolValue(res.ShouldShowTotpScreen))
				adoptMFASession(t, ts, req, u.ID)
				assertNoFactorBypass(t, ts, ctx, u)
			})
		})
	}
}

// TestOTPCodeCountsForTheContactItWasSentTo: the stored code can be looked up
// by either contact of the account, so naming the email address with a code
// that arrived by SMS must not pass for a mailed code.
func TestOTPCodeCountsForTheContactItWasSentTo(t *testing.T) {
	ts := initTestSetup(t, unverifiedLoginTestConfig())
	req, ctx := createContext(ts)
	u := newOTPPolicyUser(t, ts, ctx, nil).enrol(t, ts, ctx, emailOTPMethod)

	_, err := ts.GraphQLProvider.ForgotPassword(ctx, &model.ForgotPasswordRequest{PhoneNumber: &u.phone})
	require.NoError(t, err)
	row, err := ts.StorageProvider.GetOTPByEmail(ctx, u.email)
	require.NoError(t, err)
	assert.Equal(t, smsOTPMethod, crypto.OTPMethod(row.Otp), "forgot_password sends its code by SMS")

	u.seedCode(t, ts, ctx, smsOTPMethod)
	armMFASessionFor(t, ts, req, u.ID, constants.MFASessionPurposeChallenge)
	res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Email: &u.email, Otp: otpPolicyCode})
	require.NoError(t, err)
	assert.Nil(t, res.AccessToken, "an SMS code is not the email factor")
	after, err := ts.StorageProvider.GetUserByID(ctx, u.ID)
	require.NoError(t, err)
	assert.Nil(t, after.EmailVerifiedAt, "an SMS code proves nothing about the mailbox")
	assert.NotNil(t, after.PhoneNumberVerifiedAt)
}

// TestUnconfirmedTOTPDoesNotReplaceConfirmedFactor: an authenticator app that
// somebody with the password staged before the owner enrolled mailed codes must
// not complete a later login.
func TestUnconfirmedTOTPDoesNotReplaceConfirmedFactor(t *testing.T) {
	ts := initTestSetup(t, unverifiedLoginTestConfig())
	req, ctx := createContext(ts)
	u := newOTPPolicyUser(t, ts, ctx, emailVerified)

	staged, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &u.email, Password: otpPolicyPassword})
	require.NoError(t, err)
	secret := refs.StringValue(staged.AuthenticatorSecret)
	require.NotEmpty(t, secret)
	require.NotEmpty(t, staged.AuthenticatorRecoveryCodes)
	u.enrol(t, ts, ctx, emailOTPMethod)

	req.Header.Set("Cookie", "")
	login, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &u.email, Password: otpPolicyPassword})
	require.NoError(t, err)
	require.True(t, refs.BoolValue(login.ShouldShowEmailOtpScreen))
	adoptMFASession(t, ts, req, u.ID)

	code, err := totp.GenerateCode(secret, time.Now())
	require.NoError(t, err)
	for _, otp := range []string{code, refs.StringValue(staged.AuthenticatorRecoveryCodes[0])} {
		res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Email: &u.email, Otp: otp, IsTotp: refs.NewBoolRef(true)})
		requireServiceErrorKind(t, err, service.KindInvalidArgument, "invalid otp")
		assert.Nil(t, res)
	}
	a, err := ts.StorageProvider.GetAuthenticatorDetailsByUserId(ctx, u.ID, totpMethod)
	require.NoError(t, err)
	assert.Nil(t, a.VerifiedAt)
}

// TestMFALockedAccountGetsNoCodeAndNoToken: a locked account completes no
// login through resend_otp/verify_otp, and a caller who has not proved the
// contact yet does not learn that it is locked.
func TestMFALockedAccountGetsNoCodeAndNoToken(t *testing.T) {
	ts := initTestSetup(t, unverifiedLoginTestConfig())
	req, ctx := createContext(ts)
	u := newOTPPolicyUser(t, ts, ctx, func(u *schemas.User) { u.MFALockedAt = refs.NewInt64Ref(1) })
	u.seedCode(t, ts, ctx, emailOTPMethod)
	before, err := ts.StorageProvider.GetOTPByEmail(ctx, u.email)
	require.NoError(t, err)

	armMFASessionFor(t, ts, req, u.ID, constants.MFASessionPurposeChallenge)
	res, err := ts.GraphQLProvider.ResendOTP(ctx, &model.ResendOTPRequest{Email: &u.email})
	require.NoError(t, err)
	assert.Equal(t, "If an account exists, an OTP has been sent", res.Message)
	assert.Empty(t, latestMfaSessionCookie(ts))
	after, err := ts.StorageProvider.GetOTPByEmail(ctx, u.email)
	require.NoError(t, err)
	assert.Equal(t, before.Otp, after.Otp)

	armMFASessionFor(t, ts, req, u.ID, constants.MFASessionPurposeChallenge)
	_, err = ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Email: &u.email, Otp: "000000"})
	requireServiceErrorKind(t, err, service.KindInvalidArgument, "invalid otp")
	_, err = ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Email: &u.email, Otp: otpPolicyCode})
	requireServiceErrorKind(t, err, service.KindFailedPrecondition, "multi-factor authentication is locked")
	armMFASessionFor(t, ts, req, u.ID, constants.MFASessionPurposeVerified)
	_, err = ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Email: &u.email, Otp: "000000"})
	requireServiceErrorKind(t, err, service.KindFailedPrecondition, "multi-factor authentication is locked")
}

// TestUnverifiedPhoneLoginContinuesToTOTP: a TOTP user whose phone number is
// not verified can still sign in with it: SMS code, then TOTP code. The scope
// and roles the login asked for survive both steps.
func TestUnverifiedPhoneLoginContinuesToTOTP(t *testing.T) {
	ts := initTestSetup(t, unverifiedLoginTestConfig())
	req, ctx := createContext(ts)
	u := newOTPPolicyUser(t, ts, ctx, emailVerified).enrol(t, ts, ctx, "totp")

	login, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{
		PhoneNumber: &u.phone, Password: otpPolicyPassword,
		Roles: []string{"user"}, Scope: []string{"openid", "custom:read"},
	})
	require.NoError(t, err)
	require.True(t, refs.BoolValue(login.ShouldShowMobileOtpScreen))
	require.Equal(t, constants.MFASessionPurposeChallenge, adoptMFASession(t, ts, req, u.ID))

	u.seedCode(t, ts, ctx, smsOTPMethod)
	res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{PhoneNumber: &u.phone, Otp: otpPolicyCode})
	require.NoError(t, err)
	require.Nil(t, res.AccessToken)
	require.True(t, refs.BoolValue(res.ShouldShowTotpScreen))
	assert.Equal(t, "Proceed to mfa verification", res.Message)
	adoptMFASession(t, ts, req, u.ID)

	code, err := totp.GenerateCode(u.totp.Secret, time.Now())
	require.NoError(t, err)
	res, err = ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{PhoneNumber: &u.phone, Otp: code, IsTotp: refs.NewBoolRef(true)})
	require.NoError(t, err)
	require.NotNil(t, res.AccessToken)
	assert.Equal(t, []string{"user"}, tokenRoles(t, *res.AccessToken))
	claims, err := ts.TokenProvider.ParseJWTToken(*res.AccessToken)
	require.NoError(t, err)
	assert.ElementsMatch(t, []any{"openid", "custom:read"}, claims["scope"])
}

// TestWithheldLoginKeepsServerGrantedRoles: roles the server granted to the
// interrupted login (an org SSO login's) survive the hand-over to the owed
// factor, and a recovery code there still leads to a confirmed new app.
func TestWithheldLoginKeepsServerGrantedRoles(t *testing.T) {
	ts := initTestSetup(t, unverifiedLoginTestConfig())
	req, ctx := createContext(ts)
	u := newOTPPolicyUser(t, ts, ctx, emailVerified).enrol(t, ts, ctx, "totp")
	session := armMFASessionFor(t, ts, req, u.ID, constants.MFASessionPurposeVerified)
	require.NoError(t, ts.MemoryStoreProvider.SetCache("mfa_roles:"+session+":granted", `["org-admin"]`, 300))

	u.seedCode(t, ts, ctx, emailOTPMethod)
	res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Otp: otpPolicyCode})
	require.NoError(t, err)
	require.Nil(t, res.AccessToken)
	adoptMFASession(t, ts, req, u.ID)

	res, err = ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Otp: u.totp.RecoveryCodes[0], IsTotp: refs.NewBoolRef(true)})
	require.NoError(t, err)
	require.Nil(t, res.AccessToken)
	code, err := totp.GenerateCode(refs.StringValue(res.AuthenticatorSecret), time.Now())
	require.NoError(t, err)
	res, err = ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Otp: code, IsTotp: refs.NewBoolRef(true)})
	require.NoError(t, err)
	require.NotNil(t, res.AccessToken)
	assert.ElementsMatch(t, []string{"user", "editor", "org-admin"}, tokenRoles(t, *res.AccessToken))
}

// TestResendOTPContinuesTheSessionInHand: a resend that names the account
// keeps what the caller's own session for it proved.
func TestResendOTPContinuesTheSessionInHand(t *testing.T) {
	ts := initTestSetup(t, unverifiedLoginTestConfig())
	req, ctx := createContext(ts)

	resend := func(t *testing.T, u *otpPolicyUser, by *model.ResendOTPRequest) string {
		t.Helper()
		u.seedCode(t, ts, ctx, emailOTPMethod) // resend needs an earlier code
		_, err := ts.GraphQLProvider.ResendOTP(ctx, by)
		require.NoError(t, err)
		return adoptMFASession(t, ts, req, u.ID)
	}
	sentBy := func(t *testing.T, u *otpPolicyUser) string {
		t.Helper()
		row, err := ts.StorageProvider.GetOTPByEmail(ctx, u.email)
		require.NoError(t, err)
		return crypto.OTPMethod(row.Otp)
	}

	t.Run("purpose", func(t *testing.T) {
		u := newOTPPolicyUser(t, ts, ctx, emailVerified).enrol(t, ts, ctx, "totp")
		for _, tc := range []struct{ owner, held, want string }{
			{u.ID, constants.MFASessionPurposeVerified, constants.MFASessionPurposeVerified},
			{u.ID, setupPurpose(emailOTPMethod), setupPurpose(emailOTPMethod)},
			{u.ID, constants.MFASessionPurposeChallenge, constants.MFASessionPurposeChallenge},
		} {
			armMFASessionFor(t, ts, req, tc.owner, tc.held)
			assert.Equal(t, tc.want, resend(t, u, &model.ResendOTPRequest{Email: &u.email}), "held %s, own=%v", tc.held, tc.owner == u.ID)
		}
	})

	t.Run("login, resend, totp keeps the requested roles", func(t *testing.T) {
		req.Header.Set("Cookie", "")
		u := newOTPPolicyUser(t, ts, ctx, emailVerified).enrol(t, ts, ctx, "totp")
		_, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &u.email, Password: otpPolicyPassword, Roles: []string{"user"}})
		require.NoError(t, err)
		adoptMFASession(t, ts, req, u.ID)
		resend(t, u, &model.ResendOTPRequest{Email: &u.email})
		code, err := totp.GenerateCode(u.totp.Secret, time.Now())
		require.NoError(t, err)
		res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Email: &u.email, Otp: code, IsTotp: refs.NewBoolRef(true)})
		require.NoError(t, err)
		require.NotNil(t, res.AccessToken)
		assert.Equal(t, []string{"user"}, tokenRoles(t, *res.AccessToken))
	})

	// The login page repeats the identifier typed at login, which is not
	// where an SMS factor's code goes.
	t.Run("email login challenged by SMS", func(t *testing.T) {
		for name, by := range map[string]func(*otpPolicyUser) *string{
			"with identifier":    func(u *otpPolicyUser) *string { return &u.email },
			"without identifier": func(*otpPolicyUser) *string { return nil },
		} {
			t.Run(name, func(t *testing.T) {
				req.Header.Set("Cookie", "")
				u := newOTPPolicyUser(t, ts, ctx, emailVerified).enrol(t, ts, ctx, smsOTPMethod)
				login, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &u.email, Password: otpPolicyPassword})
				require.NoError(t, err)
				require.True(t, refs.BoolValue(login.ShouldShowMobileOtpScreen))
				require.Equal(t, smsOTPMethod, sentBy(t, u))
				adoptMFASession(t, ts, req, u.ID)
				resend(t, u, &model.ResendOTPRequest{Email: by(u)})
				require.Equal(t, smsOTPMethod, sentBy(t, u), "the resend must go to the challenged factor")

				u.seedCode(t, ts, ctx, smsOTPMethod)
				res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Email: by(u), Otp: otpPolicyCode})
				require.NoError(t, err)
				assert.NotNil(t, res.AccessToken)
			})
		}
	})
}

// TestSettingsFactorSetupBesideAnotherFactor: a signed-in user with TOTP adds
// mailed and SMS codes from the settings page, which sends no identifier. The
// setup session confirms that factor and is worth nothing anywhere else.
func TestSettingsFactorSetupBesideAnotherFactor(t *testing.T) {
	ts := initTestSetup(t, unverifiedLoginTestConfig())
	req, ctx := createContext(ts)

	signIn := func(t *testing.T) (*otpPolicyUser, string) {
		t.Helper()
		req.Header.Set("Cookie", "")
		req.Header.Set("Authorization", "")
		u := newOTPPolicyUser(t, ts, ctx, emailVerified).enrol(t, ts, ctx, "totp")
		armMFASessionFor(t, ts, req, u.ID, constants.MFASessionPurposeVerified)
		code, err := totp.GenerateCode(u.totp.Secret, time.Now().Add(-30*time.Second))
		require.NoError(t, err)
		res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Email: &u.email, Otp: code, IsTotp: refs.NewBoolRef(true)})
		require.NoError(t, err)
		require.NotNil(t, res.AccessToken)
		return u, *res.AccessToken
	}
	start := func(t *testing.T, u *otpPolicyUser, token, method string) {
		t.Helper()
		req.Header.Set("Cookie", "")
		req.Header.Set("Authorization", "Bearer "+token)
		var err error
		if method == emailOTPMethod {
			_, err = ts.GraphQLProvider.EmailOTPMFASetup(ctx, nil)
		} else {
			_, err = ts.GraphQLProvider.SMSOTPMFASetup(ctx, nil)
		}
		require.NoError(t, err)
		req.Header.Set("Authorization", "")
		require.Equal(t, setupPurpose(method), adoptMFASession(t, ts, req, u.ID))
	}

	for _, method := range []string{emailOTPMethod, smsOTPMethod} {
		for _, resend := range []string{"no resend", "resend", "resend by email"} {
			t.Run(method+"/"+resend, func(t *testing.T) {
				u, token := signIn(t)
				start(t, u, token, method)
				if resend != "no resend" {
					by := &model.ResendOTPRequest{}
					if resend == "resend by email" {
						by.Email = &u.email
					}
					_, err := ts.GraphQLProvider.ResendOTP(ctx, by)
					require.NoError(t, err)
					require.Equal(t, setupPurpose(method), adoptMFASession(t, ts, req, u.ID))
				}
				row, err := ts.StorageProvider.GetOTPByEmail(ctx, u.email)
				require.NoError(t, err)
				require.Equal(t, method, crypto.OTPMethod(row.Otp))

				u.seedCode(t, ts, ctx, method)
				res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Otp: otpPolicyCode})
				require.NoError(t, err)
				assert.NotNil(t, res.AccessToken)
				a, err := ts.StorageProvider.GetAuthenticatorDetailsByUserId(ctx, u.ID, method)
				require.NoError(t, err)
				assert.NotNil(t, a.VerifiedAt, "the new factor must be enrolled")
			})
		}
	}

	t.Run("the setup session confirms only its own factor", func(t *testing.T) {
		u, _ := signIn(t)
		armMFASessionFor(t, ts, req, u.ID, setupPurpose(smsOTPMethod))
		u.seedCode(t, ts, ctx, emailOTPMethod)
		res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Email: &u.email, Otp: otpPolicyCode})
		require.NoError(t, err)
		assert.Nil(t, res.AccessToken)
	})

	t.Run("the setup session is refused everywhere else", func(t *testing.T) {
		req.Header.Set("Authorization", "")
		// No factor yet, so a Verified session could skip, enrol and lock.
		u := newOTPPolicyUser(t, ts, ctx, emailVerified)
		for _, method := range []string{emailOTPMethod, smsOTPMethod, totpMethod} {
			armMFASessionFor(t, ts, req, u.ID, setupPurpose(method))
			assertNoFactorBypass(t, ts, ctx, u)
			for _, email := range []*string{&u.email, nil} {
				_, err := ts.GraphQLProvider.LockMFA(ctx, &model.LockMfaRequest{Email: email})
				assert.Error(t, err, "lock_mfa")
			}
			_, err := ts.GraphQLProvider.WebauthnLoginOptions(ctx, &u.email)
			assert.Error(t, err, "webauthn_login_options")
			u.seedCode(t, ts, ctx, smsOTPMethod)
			_, err = ts.GraphQLProvider.ResetPassword(ctx, &model.ResetPasswordRequest{
				PhoneNumber: &u.phone, Otp: refs.NewStringRef(otpPolicyCode), Password: "NewPassword@123", ConfirmPassword: "NewPassword@123",
			})
			assert.Error(t, err, "reset_password")
		}
	})

	t.Run("an agent's delegated token cannot start a setup", func(t *testing.T) {
		u, _ := signIn(t)
		req.Header.Set("Cookie", "")
		req.Header.Set("Authorization", "Bearer "+mintDelegated(t, ts, u.ID, "agent-1", testAuthorizerHost(ts)))
		defer req.Header.Set("Authorization", "")
		_, err := ts.GraphQLProvider.TOTPMFASetup(ctx, nil)
		requireServiceErrorKind(t, err, service.KindPermissionDenied, "delegated token")
		_, err = ts.GraphQLProvider.EmailOTPMFASetup(ctx, nil)
		requireServiceErrorKind(t, err, service.KindPermissionDenied, "delegated token")
	})
}

// failingFactorLookup makes the reads that decide which second factors a user
// has fail.
type failingFactorLookup struct {
	storage.Provider
	webauthnOnly bool
}

func (s failingFactorLookup) GetAuthenticatorDetailsByUserId(ctx context.Context, userID, method string) (*schemas.Authenticator, error) {
	if s.webauthnOnly {
		return s.Provider.GetAuthenticatorDetailsByUserId(ctx, userID, method)
	}
	return nil, errors.New("simulated: database unreachable")
}

func (s failingFactorLookup) ListWebauthnCredentialsByUserID(ctx context.Context, userID string) ([]*schemas.WebauthnCredential, error) {
	if !s.webauthnOnly {
		return s.Provider.ListWebauthnCredentialsByUserID(ctx, userID)
	}
	return nil, errors.New("simulated: database unreachable")
}

// TestFactorLookupFailureFailsClosed: when it cannot be read which factors a
// user has, no token is issued on the assumption that there are none, and the
// code stays usable for a retry.
func TestFactorLookupFailureFailsClosed(t *testing.T) {
	ts := initTestSetup(t, unverifiedLoginTestConfig())
	req, ctx := createContext(ts)
	for _, webauthnOnly := range []bool{false, true} {
		svc, err := service.New(ts.Config, &service.Dependencies{
			Log:                   ts.Logger,
			AuditProvider:         ts.AuditProvider,
			AuthenticatorProvider: ts.AuthenticatorProvider,
			EmailProvider:         ts.SentEmails,
			MemoryStoreProvider:   ts.MemoryStoreProvider,
			StorageProvider:       failingFactorLookup{Provider: ts.StorageProvider, webauthnOnly: webauthnOnly},
			TokenProvider:         ts.TokenProvider,
			WebAuthnProvider:      ts.WebAuthnProvider,
		})
		require.NoError(t, err)
		u := newOTPPolicyUser(t, ts, ctx, emailVerified).enrol(t, ts, ctx, "totp", "passkey")
		meta := service.RequestMetadata{HostURL: testAuthorizerHost(ts), Request: req}

		u.seedCode(t, ts, ctx, emailOTPMethod)
		armMFASessionFor(t, ts, req, u.ID, constants.MFASessionPurposeVerified)
		res, _, err := svc.VerifyOTP(ctx, meta, &model.VerifyOTPRequest{Email: &u.email, Otp: otpPolicyCode})
		assert.ErrorContains(t, err, "database unreachable")
		assert.Nil(t, res)
		_, err = ts.StorageProvider.GetOTPByEmail(ctx, u.email)
		assert.NoError(t, err, "the code must not be spent")

		res, _, err = svc.SkipMFASetup(ctx, meta, &model.SkipMfaSetupRequest{Email: &u.email})
		assert.Error(t, err)
		assert.Nil(t, res)
		_, _, err = svc.TOTPMFASetup(ctx, meta, &model.OtpMfaSetupRequest{Email: &u.email})
		assert.Error(t, err)
	}
}

// TestVerifyOTPWithholdsOverREST runs the attack and its legitimate twin over
// the REST gateway.
func TestVerifyOTPWithholdsOverREST(t *testing.T) {
	cfg := unverifiedLoginTestConfig()
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)
	grpcSrv, err := grpcsrv.New(":0", &grpcsrv.Dependencies{Log: ts.Logger, Config: cfg, ServiceProvider: ts.ServiceProvider, TokenProvider: ts.TokenProvider})
	require.NoError(t, err)
	gwCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	gw, cleanup, err := gateway.Handler(gwCtx, grpcSrv.GRPCServer())
	require.NoError(t, err)
	t.Cleanup(cleanup)
	r := gin.New()
	r.Any("/v1/*path", gin.WrapH(gw))
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	session := ""
	post := func(path string, body map[string]any) (int, map[string]any) {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		httpReq, err := http.NewRequest(http.MethodPost, srv.URL+path, bytes.NewReader(raw))
		require.NoError(t, err)
		httpReq.Header.Set("Content-Type", "application/json")
		if session != "" {
			httpReq.Header.Set("Cookie", mfaSessionCookieHeader(session))
		}
		resp, err := http.DefaultClient.Do(httpReq)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		for _, c := range resp.Cookies() {
			if c.Name == constants.MfaCookieName+"_session" {
				session = c.Value
			}
		}
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		out := map[string]any{}
		require.NoError(t, json.Unmarshal(b, &out), "body: %s", b)
		return resp.StatusCode, out
	}

	u := newOTPPolicyUser(t, ts, ctx, emailVerified).enrol(t, ts, ctx, "totp")
	u.seedCode(t, ts, ctx, smsOTPMethod)
	n := sentMailCount(ts)
	status, _ := post("/v1/resend_otp", map[string]any{"email": u.email})
	require.Equal(t, http.StatusUnauthorized, status, "naming the account is not enough")
	session = uuid.NewString()
	require.NoError(t, ts.MemoryStoreProvider.SetMfaSession(u.ID, session, constants.MFASessionPurposeChallenge, time.Now().Add(5*time.Minute).Unix()))
	status, _ = post("/v1/resend_otp", map[string]any{"email": u.email})
	require.Equal(t, http.StatusOK, status)

	code, err := totp.GenerateCode(u.totp.Secret, time.Now())
	require.NoError(t, err)
	status, _ = post("/v1/verify_otp", map[string]any{"email": u.email, "otp": code, "is_totp": true})
	assert.Equal(t, http.StatusUnauthorized, status, "a challenge session takes no second factor")

	status, res := post("/v1/verify_otp", map[string]any{"email": u.email, "otp": mailedOTP(t, ts, u.email, n)})
	require.Equal(t, http.StatusOK, status)
	assert.Empty(t, res["access_token"])
	assert.Equal(t, true, res["should_show_totp_screen"])

	// The mailbox and the authenticator app together do complete it.
	status, res = post("/v1/verify_otp", map[string]any{"email": u.email, "otp": code, "is_totp": true})
	require.Equal(t, http.StatusOK, status)
	assert.NotEmpty(t, res["access_token"])
}
