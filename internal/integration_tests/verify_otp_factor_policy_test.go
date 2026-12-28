package integration_tests

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	authcfg "github.com/authorizerdev/authorizer/internal/authenticators/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

const (
	otpPolicyPassword = "Password@123"
	otpPolicyCode     = "482913"

	emailOTPMethod = constants.EnvKeyEmailOTPAuthenticator
	smsOTPMethod   = constants.EnvKeySMSOTPAuthenticator
	totpMethod     = constants.EnvKeyTOTPAuthenticator
)

// otpPolicyUser is an account with an email address and a phone number and a
// chosen set of second factors.
type otpPolicyUser struct {
	*schemas.User
	email, phone string
	totp         *authcfg.AuthenticatorConfig
}

func newOTPPolicyUser(t *testing.T, ts *testSetup, ctx context.Context, mutate func(*schemas.User)) *otpPolicyUser {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(otpPolicyPassword), bcrypt.MinCost)
	require.NoError(t, err)
	id := uuid.New()
	u := &schemas.User{
		Email:         refs.NewStringRef("otp_policy_" + id.String() + "@authorizer.dev"),
		PhoneNumber:   refs.NewStringRef(fmt.Sprintf("+1%010d", id.ID())),
		Password:      refs.NewStringRef(string(hash)),
		SignupMethods: constants.AuthRecipeMethodBasicAuth + "," + constants.AuthRecipeMethodMobileBasicAuth,
		Roles:         "user,editor",
	}
	if mutate != nil {
		mutate(u)
	}
	u, err = ts.StorageProvider.AddUser(ctx, u)
	require.NoError(t, err)
	return &otpPolicyUser{User: u, email: *u.Email, phone: *u.PhoneNumber}
}

// enrol gives u the named factors: "totp", "totp-unconfirmed", "passkey",
// "email_otp" or "sms_otp".
func (u *otpPolicyUser) enrol(t *testing.T, ts *testSetup, ctx context.Context, factors ...string) *otpPolicyUser {
	t.Helper()
	now := time.Now().Unix()
	for _, f := range factors {
		switch f {
		case "totp", "totp-unconfirmed":
			cfg, err := ts.AuthenticatorProvider.Generate(ctx, u.ID)
			require.NoError(t, err)
			u.totp = cfg
			if f == "totp" {
				a, err := ts.StorageProvider.GetAuthenticatorDetailsByUserId(ctx, u.ID, totpMethod)
				require.NoError(t, err)
				a.VerifiedAt = &now
				_, err = ts.StorageProvider.UpdateAuthenticator(ctx, a)
				require.NoError(t, err)
			}
		case "passkey":
			_, err := ts.StorageProvider.AddWebauthnCredential(ctx, &schemas.WebauthnCredential{UserID: u.ID, CredentialID: uuid.NewString(), PublicKey: "x"})
			require.NoError(t, err)
		default:
			_, err := ts.StorageProvider.AddAuthenticator(ctx, &schemas.Authenticator{UserID: u.ID, Method: f, VerifiedAt: &now})
			require.NoError(t, err)
		}
	}
	return u
}

// seedCode replaces the outstanding code with otpPolicyCode, as if it had been
// sent by method.
func (u *otpPolicyUser) seedCode(t *testing.T, ts *testSetup, ctx context.Context, method string) {
	t.Helper()
	_, err := ts.StorageProvider.UpsertOTP(ctx, &schemas.OTP{
		Email: u.email, PhoneNumber: u.phone,
		Otp:       crypto.HashOTPFor(method, otpPolicyCode, ts.Config.EncryptionKey),
		ExpiresAt: time.Now().Add(5 * time.Minute).Unix(),
	})
	require.NoError(t, err)
}

func armMFASessionFor(t *testing.T, ts *testSetup, req *http.Request, userID, purpose string) string {
	t.Helper()
	s := uuid.NewString()
	require.NoError(t, ts.MemoryStoreProvider.SetMfaSession(userID, s, purpose, time.Now().Add(5*time.Minute).Unix()))
	req.Header.Set("Cookie", mfaSessionCookieHeader(s))
	return s
}

// adoptMFASession does what a browser does with the response: it puts the
// newest MFA cookie on the next request and returns its session's purpose.
func adoptMFASession(t *testing.T, ts *testSetup, req *http.Request, userID string) string {
	t.Helper()
	s := latestMfaSessionCookie(ts)
	require.NotEmpty(t, s)
	req.Header.Set("Cookie", mfaSessionCookieHeader(s))
	purpose, err := ts.MemoryStoreProvider.GetMfaSession(userID, s)
	require.NoError(t, err)
	return purpose
}

func setupPurpose(method string) string {
	return constants.MFASessionPurposeFactorSetup + ":" + method
}

// TestVerifyOTPFactorPolicy pins what every kind of code completes for every
// second factor and session. A cell is one letter per code, in the order
// mailed code, SMS code, TOTP code, recovery code:
//
//	I issues the token
//	W proves the contact but withholds the token for the owed factor
//	E starts a TOTP re-enrolment (recovery code of a confirmed app)
//	. refused
func TestVerifyOTPFactorPolicy(t *testing.T) {
	cfg := unverifiedLoginTestConfig()
	ts := initTestSetup(t, cfg)
	req, ctx := createContext(ts)

	optOut := func(u *schemas.User) { u.IsMultiFactorAuthEnabled = refs.NewBoolRef(false) }
	lock := func(u *schemas.User) { u.MFALockedAt = refs.NewInt64Ref(time.Now().Unix()) }

	rows := []struct {
		name                       string
		factors                    []string
		mutate                     func(*schemas.User)
		enforce, emailOff          bool
		challenge, verified, setup string
	}{
		{name: "no factor", challenge: "II..", verified: "II..", setup: "II.."},
		{name: "totp", factors: []string{"totp"}, challenge: "WW..", verified: "WWIE", setup: "IIIE"},
		{name: "passkey", factors: []string{"passkey"}, challenge: "WW..", verified: "WW..", setup: "II.."},
		{name: "email otp", factors: []string{emailOTPMethod}, challenge: "IW..", verified: "IW..", setup: "II.."},
		{name: "sms otp", factors: []string{smsOTPMethod}, challenge: "WI..", verified: "WI..", setup: "II.."},
		{name: "totp and email otp", factors: []string{"totp", emailOTPMethod}, challenge: "IW..", verified: "IWIE", setup: "IIIE"},
		{name: "unconfirmed totp only", factors: []string{"totp-unconfirmed"}, challenge: "II..", verified: "III.", setup: "III."},
		{name: "unconfirmed totp, email otp", factors: []string{"totp-unconfirmed", emailOTPMethod}, challenge: "IW..", verified: "IW..", setup: "III."},
		{name: "unconfirmed totp, sms otp", factors: []string{"totp-unconfirmed", smsOTPMethod}, challenge: "WI..", verified: "WI..", setup: "III."},
		{name: "unconfirmed totp, passkey", factors: []string{"totp-unconfirmed", "passkey"}, challenge: "WW..", verified: "WW..", setup: "III."},
		{name: "locked, no factor", mutate: lock, challenge: "....", verified: "....", setup: "...."},
		{name: "locked, totp", factors: []string{"totp"}, mutate: lock, challenge: "....", verified: "....", setup: "...."},
		{name: "locked, email otp", factors: []string{emailOTPMethod}, mutate: lock, challenge: "....", verified: "....", setup: "...."},
		// Login challenges nobody who opted out of MFA, unless it is enforced.
		{name: "opted out, totp", factors: []string{"totp"}, mutate: optOut, challenge: "II..", verified: "IIIE", setup: "IIIE"},
		{name: "opted out but enforced, totp", factors: []string{"totp"}, mutate: optOut, enforce: true, challenge: "WW..", verified: "WWIE", setup: "IIIE"},
		{name: "enforced, no factor", enforce: true, challenge: "II..", verified: "II..", setup: "II.."},
		{name: "enforced, unconfirmed totp only", factors: []string{"totp-unconfirmed"}, enforce: true, challenge: "II..", verified: "III.", setup: "III."},
		// A factor whose channel is off cannot be challenged, so it is not owed.
		{name: "email otp switched off, unconfirmed totp", factors: []string{"totp-unconfirmed", emailOTPMethod}, emailOff: true, challenge: "II..", verified: "III.", setup: "III."},
	}
	codes := []struct{ name, method string }{
		{"mailed code", emailOTPMethod}, {"sms code", smsOTPMethod}, {"totp code", totpMethod}, {"recovery code", totpMethod},
	}

	for _, r := range rows {
		for _, s := range []struct{ purpose, want string }{
			{constants.MFASessionPurposeChallenge, r.challenge},
			{constants.MFASessionPurposeVerified, r.verified},
			{constants.MFASessionPurposeFactorSetup, r.setup},
			{constants.MFASessionPurposePasswordReset, "...."},
		} {
			for i, c := range codes {
				t.Run(strings.Join([]string{r.name, s.purpose, c.name}, "/"), func(t *testing.T) {
					cfg.EnforceMFA, cfg.EnableEmailOTP = r.enforce, !r.emailOff
					req.Header.Set("Cookie", "")
					u := newOTPPolicyUser(t, ts, ctx, r.mutate).enrol(t, ts, ctx, r.factors...)
					// An OTP setup somebody started and never confirmed.
					pending := map[string]bool{}
					for _, m := range []string{emailOTPMethod, smsOTPMethod} {
						if a, _ := ts.StorageProvider.GetAuthenticatorDetailsByUserId(ctx, u.ID, m); a == nil {
							_, err := ts.StorageProvider.AddAuthenticator(ctx, &schemas.Authenticator{UserID: u.ID, Method: m})
							require.NoError(t, err)
							pending[m] = true
						}
					}

					params := &model.VerifyOTPRequest{Email: &u.email, Otp: otpPolicyCode}
					switch i {
					case 0:
						u.seedCode(t, ts, ctx, emailOTPMethod)
					case 1:
						u.seedCode(t, ts, ctx, smsOTPMethod)
						params.Email, params.PhoneNumber = nil, &u.phone
					case 2:
						params.IsTotp = refs.NewBoolRef(true)
						if u.totp != nil {
							code, err := totp.GenerateCode(u.totp.Secret, time.Now())
							require.NoError(t, err)
							params.Otp = code
						}
					case 3:
						params.IsTotp = refs.NewBoolRef(true)
						params.Otp = uuid.NewString()
						if u.totp != nil {
							params.Otp = u.totp.RecoveryCodes[0]
						}
					}
					purpose := s.purpose
					if purpose == constants.MFASessionPurposeFactorSetup {
						purpose = setupPurpose(c.method)
					}
					session := armMFASessionFor(t, ts, req, u.ID, purpose)

					res, err := ts.GraphQLProvider.VerifyOTP(ctx, params)

					after, gErr := ts.StorageProvider.GetUserByID(ctx, u.ID)
					require.NoError(t, gErr)
					row, _ := ts.StorageProvider.GetOTPByEmail(ctx, u.email)
					switch s.want[i] {
					case 'I':
						require.NoError(t, err)
						require.NotEmpty(t, refs.StringValue(res.AccessToken))
					case 'E':
						require.NoError(t, err)
						assert.Nil(t, res.AccessToken)
						assert.NotEmpty(t, refs.StringValue(res.AuthenticatorSecret))
					case '.':
						require.Error(t, err)
						assert.Nil(t, res)
						if i < 2 {
							assert.NotNil(t, row, "a refused code must not be spent")
						}
						assert.Nil(t, after.EmailVerifiedAt)
						assert.Nil(t, after.PhoneNumberVerifiedAt)
					case 'W':
						require.NoError(t, err)
						assert.Nil(t, res.AccessToken, "the owed factor has not been passed")
						assert.Nil(t, res.RefreshToken)
						assert.Nil(t, res.IDToken)
						assert.Nil(t, res.User)
						assert.Nil(t, res.AuthenticatorSecret)
						has := func(f string) bool { return strings.Contains(","+strings.Join(r.factors, ",")+",", ","+f+",") }
						otpOwed := has(emailOTPMethod) || has(smsOTPMethod)
						assert.Equal(t, has(emailOTPMethod), refs.BoolValue(res.ShouldShowEmailOtpScreen))
						assert.Equal(t, has(smsOTPMethod), refs.BoolValue(res.ShouldShowMobileOtpScreen))
						assert.Equal(t, has("totp") && !otpOwed, refs.BoolValue(res.ShouldShowTotpScreen))
						assert.Equal(t, has("passkey"), refs.BoolValue(res.ShouldOfferWebauthnMfaVerify))
						if otpOwed {
							require.NotNil(t, row, "the owed factor's code must have been sent")
							assert.Contains(t, r.factors, crypto.OTPMethod(row.Otp))
						} else {
							assert.Nil(t, row, "the code is spent")
						}

						// The code still proved its own contact, and nothing else.
						assert.Equal(t, i == 0, after.EmailVerifiedAt != nil)
						assert.Equal(t, i == 1, after.PhoneNumberVerifiedAt != nil)
						a, err := ts.StorageProvider.GetAuthenticatorDetailsByUserId(ctx, u.ID, c.method)
						require.NoError(t, err)
						require.True(t, pending[c.method])
						assert.Nil(t, a.VerifiedAt, "a withheld code must not enrol its channel")

						// The spent session is gone; its replacement passes no
						// gate except the owed factor's.
						_, err = ts.MemoryStoreProvider.GetMfaSession(u.ID, session)
						assert.Error(t, err)
						assert.Equal(t, constants.MFASessionPurposeVerified, adoptMFASession(t, ts, req, u.ID))
						assertNoFactorBypass(t, ts, ctx, u)
					}
					if c.method != totpMethod && s.want[i] != 'W' && pending[c.method] {
						a, err := ts.StorageProvider.GetAuthenticatorDetailsByUserId(ctx, u.ID, c.method)
						require.NoError(t, err)
						assert.Equal(t, s.want[i] == 'I', a.VerifiedAt != nil)
					}
				})
			}
		}
	}
}

// assertNoFactorBypass checks that the MFA session on the current request
// cannot skip MFA or enrol a new factor.
func assertNoFactorBypass(t *testing.T, ts *testSetup, ctx context.Context, u *otpPolicyUser) {
	t.Helper()
	for _, email := range []*string{&u.email, nil} {
		_, err := ts.GraphQLProvider.SkipMFASetup(ctx, &model.SkipMfaSetupRequest{Email: email})
		assert.Error(t, err, "skip_mfa_setup")
		setup := &model.OtpMfaSetupRequest{Email: email}
		_, err = ts.GraphQLProvider.TOTPMFASetup(ctx, setup)
		assert.Error(t, err, "totp_mfa_setup")
		_, err = ts.GraphQLProvider.EmailOTPMFASetup(ctx, setup)
		assert.Error(t, err, "email_otp_mfa_setup")
		_, err = ts.GraphQLProvider.SMSOTPMFASetup(ctx, setup)
		assert.Error(t, err, "sms_otp_mfa_setup")
		_, err = ts.GraphQLProvider.WebauthnRegistrationOptions(ctx, email, nil)
		assert.Error(t, err, "webauthn_registration_options")
	}
}
