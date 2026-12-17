package integration_tests

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// The MFA-session (cookie) path of totp_mfa_setup / email_otp_mfa_setup /
// sms_otp_mfa_setup exists for one purpose: a login whose token is withheld
// pending a first-time enrollment (mfaGateOfferAll, or mfaGateBlockEnroll under
// --enforce-mfa). The tests below pin that it is closed in every other gate
// state — above all mfaGateBlockVerify, where the caller has proved only a
// password and owes the factor they already enrolled — while the bearer-token
// (settings page) path keeps allowing a signed-in user to add or re-enroll.

const mfaSetupGatePassword = "Password@123"

func mfaSessionCookieHeader(session string) string {
	return fmt.Sprintf("%s=%s", constants.MfaCookieName+"_session", session)
}

// enrollTOTPViaLogin signs up a user, accepts the login-time TOTP enrollment
// offer and confirms it, returning the enrolled secret and the access token
// verify_otp issued.
func enrollTOTPViaLogin(t *testing.T, ts *testSetup, req *http.Request, ctx context.Context, email string) (string, string) {
	t.Helper()
	_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: mfaSetupGatePassword, ConfirmPassword: mfaSetupGatePassword})
	require.NoError(t, err)

	req.Header.Set("Cookie", "")
	req.Header.Set("Authorization", "")
	loginRes, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &email, Password: mfaSetupGatePassword})
	require.NoError(t, err)
	require.Nil(t, loginRes.AccessToken, "first login must be withheld pending the enrollment offer")
	secret := refs.StringValue(loginRes.AuthenticatorSecret)
	require.NotEmpty(t, secret)

	req.Header.Set("Cookie", mfaSessionCookieHeader(latestMfaSessionCookie(ts)))
	code, err := totp.GenerateCode(secret, time.Now())
	require.NoError(t, err)
	res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Email: &email, Otp: code, IsTotp: refs.NewBoolRef(true)})
	require.NoError(t, err)
	require.NotNil(t, res.AccessToken)
	return secret, *res.AccessToken
}

// TestTOTPMFASetupRefusedWhileChallengingVerifiedFactor is the regression test
// for the re-enrollment bypass: a caller who knows only the password reaches
// the TOTP challenge (mfaGateBlockVerify) and holds a Verified MFA session. That
// session must not mint a fresh TOTP secret, and so cannot complete the login.
func TestTOTPMFASetupRefusedWhileChallengingVerifiedFactor(t *testing.T) {
	cfg := getTestConfig()
	cfg.EnableMFA = true
	cfg.EnableTOTPLogin = true
	ts := initTestSetup(t, cfg)
	req, ctx := createContext(ts)

	email := "totp_reenroll_gate_" + uuid.NewString() + "@authorizer.dev"
	ownerSecret, _ := enrollTOTPViaLogin(t, ts, req, ctx, email)
	user, err := ts.StorageProvider.GetUserByEmail(ctx, email)
	require.NoError(t, err)
	before, err := ts.StorageProvider.GetAuthenticatorDetailsByUserId(ctx, user.ID, constants.EnvKeyTOTPAuthenticator)
	require.NoError(t, err)
	require.NotNil(t, before.VerifiedAt)

	// Password only: the login is withheld pending the existing TOTP factor.
	req.Header.Set("Cookie", "")
	req.Header.Set("Authorization", "")
	loginRes, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &email, Password: mfaSetupGatePassword})
	require.NoError(t, err)
	require.Nil(t, loginRes.AccessToken)
	require.True(t, refs.BoolValue(loginRes.ShouldShowTotpScreen))
	session := latestMfaSessionCookie(ts)
	require.NotEmpty(t, session)

	for _, tc := range []struct {
		name   string
		params *model.OtpMfaSetupRequest
	}{
		{"cookie+email", &model.OtpMfaSetupRequest{Email: &email}},
		{"cookie only", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req.Header.Set("Cookie", mfaSessionCookieHeader(session))
			res, err := ts.GraphQLProvider.TOTPMFASetup(ctx, tc.params)
			require.Error(t, err, "a password-only MFA session must not enroll a new TOTP secret")
			assert.Nil(t, res)
		})
	}

	// Nothing was staged: the owner's authenticator is untouched and still the
	// only secret that validates.
	after, err := ts.StorageProvider.GetAuthenticatorDetailsByUserId(ctx, user.ID, constants.EnvKeyTOTPAuthenticator)
	require.NoError(t, err)
	assert.Equal(t, before.Secret, after.Secret)
	ownerCode, err := totp.GenerateCode(ownerSecret, time.Now().Add(30*time.Second))
	require.NoError(t, err)
	ok, err := ts.AuthenticatorProvider.Validate(ctx, ownerCode, user.ID)
	require.NoError(t, err)
	assert.True(t, ok, "the owner's enrolled TOTP app must keep working")
}

// TestOTPMFASetupRefusedWhileChallengingVerifiedFactor: the same rule for
// email-OTP and SMS-OTP enrollment. A user with a verified factor who holds a
// password-only MFA session cannot stage a new OTP authenticator.
func TestOTPMFASetupRefusedWhileChallengingVerifiedFactor(t *testing.T) {
	cfg := getTestConfig()
	cfg.EnableMFA = true
	cfg.EnableTOTPLogin = true
	cfg.EnableEmailOTP = true
	cfg.IsEmailServiceEnabled = true
	cfg.EnableSMSOTP = true
	cfg.IsSMSServiceEnabled = true
	ts := initTestSetup(t, cfg)
	req, ctx := createContext(ts)

	now := time.Now().Unix()
	email := "otp_reenroll_gate_" + uuid.NewString() + "@authorizer.dev"
	phone := fmt.Sprintf("+1%010d", time.Now().UnixNano()%10000000000)
	user, err := ts.StorageProvider.AddUser(ctx, &schemas.User{
		Email:                 refs.NewStringRef(email),
		EmailVerifiedAt:       &now,
		PhoneNumber:           refs.NewStringRef(phone),
		PhoneNumberVerifiedAt: &now,
		SignupMethods:         constants.AuthRecipeMethodBasicAuth,
	})
	require.NoError(t, err)
	_, err = ts.StorageProvider.AddAuthenticator(ctx, &schemas.Authenticator{
		UserID: user.ID, Method: constants.EnvKeyTOTPAuthenticator, Secret: "JBSWY3DPEHPK3PXP", VerifiedAt: &now,
	})
	require.NoError(t, err)

	calls := []struct {
		name  string
		setup func(*model.OtpMfaSetupRequest) error
	}{
		{"email_otp", func(p *model.OtpMfaSetupRequest) error {
			_, err := ts.GraphQLProvider.EmailOTPMFASetup(ctx, p)
			return err
		}},
		{"sms_otp", func(p *model.OtpMfaSetupRequest) error {
			_, err := ts.GraphQLProvider.SMSOTPMFASetup(ctx, p)
			return err
		}},
	}
	params := []struct {
		name string
		p    *model.OtpMfaSetupRequest
	}{
		{"cookie+email", &model.OtpMfaSetupRequest{Email: &email}},
		{"cookie+phone", &model.OtpMfaSetupRequest{PhoneNumber: &phone}},
		{"cookie only", nil},
	}
	for _, c := range calls {
		for _, pc := range params {
			t.Run(c.name+"/"+pc.name, func(t *testing.T) {
				session := uuid.NewString()
				require.NoError(t, ts.MemoryStoreProvider.SetMfaSession(user.ID, session, constants.MFASessionPurposeVerified, time.Now().Add(5*time.Minute).Unix()))
				req.Header.Set("Cookie", mfaSessionCookieHeader(session))
				req.Header.Set("Authorization", "")
				require.Error(t, c.setup(pc.p), "a password-only MFA session must not enroll a new factor")
			})
		}
	}
	for _, method := range []string{constants.EnvKeyEmailOTPAuthenticator, constants.EnvKeySMSOTPAuthenticator} {
		a, _ := ts.StorageProvider.GetAuthenticatorDetailsByUserId(ctx, user.ID, method)
		assert.Nil(t, a, "no pending %s authenticator may have been created", method)
	}
}

// TestMFASessionSetupAllowedOnlyForEnrollmentOffers walks the remaining gate
// states for a cookie-mode caller: the two enrollment offers still work, a
// user who skipped setup (no offer pending) is refused, and a password_reset
// session is refused even when an offer would apply.
func TestMFASessionSetupAllowedOnlyForEnrollmentOffers(t *testing.T) {
	newUser := func(t *testing.T, ts *testSetup, ctx context.Context, mutate func(*schemas.User)) *schemas.User {
		t.Helper()
		now := time.Now().Unix()
		u := &schemas.User{
			Email:           refs.NewStringRef("mfa_offer_gate_" + uuid.NewString() + "@authorizer.dev"),
			EmailVerifiedAt: &now,
			SignupMethods:   constants.AuthRecipeMethodBasicAuth,
		}
		if mutate != nil {
			mutate(u)
		}
		u, err := ts.StorageProvider.AddUser(ctx, u)
		require.NoError(t, err)
		return u
	}
	setupWithSession := func(t *testing.T, ts *testSetup, req *http.Request, ctx context.Context, u *schemas.User, purpose string, params *model.OtpMfaSetupRequest) (*model.AuthResponse, error) {
		t.Helper()
		session := uuid.NewString()
		require.NoError(t, ts.MemoryStoreProvider.SetMfaSession(u.ID, session, purpose, time.Now().Add(5*time.Minute).Unix()))
		req.Header.Set("Cookie", mfaSessionCookieHeader(session))
		req.Header.Set("Authorization", "")
		return ts.GraphQLProvider.TOTPMFASetup(ctx, params)
	}
	baseCfg := func() *config.Config {
		cfg := getTestConfig()
		cfg.EnableMFA = true
		cfg.EnableTOTPLogin = true
		return cfg
	}

	t.Run("first-time offer (OfferAll) may enroll", func(t *testing.T) {
		ts := initTestSetup(t, baseCfg())
		req, ctx := createContext(ts)
		u := newUser(t, ts, ctx, nil)
		for _, p := range []*model.OtpMfaSetupRequest{nil, {Email: u.Email}} {
			res, err := setupWithSession(t, ts, req, ctx, u, constants.MFASessionPurposeVerified, p)
			require.NoError(t, err)
			assert.NotEmpty(t, refs.StringValue(res.AuthenticatorSecret))
		}
	})

	t.Run("enforced enrollment (BlockEnroll) may enroll", func(t *testing.T) {
		cfg := baseCfg()
		cfg.EnforceMFA = true
		ts := initTestSetup(t, cfg)
		req, ctx := createContext(ts)
		// Even a user who opted out of MFA and once skipped setup is in
		// BlockEnroll under --enforce-mfa.
		u := newUser(t, ts, ctx, func(u *schemas.User) {
			now := time.Now().Unix()
			u.IsMultiFactorAuthEnabled = refs.NewBoolRef(false)
			u.HasSkippedMFASetupAt = &now
		})
		for _, p := range []*model.OtpMfaSetupRequest{nil, {Email: u.Email}} {
			res, err := setupWithSession(t, ts, req, ctx, u, constants.MFASessionPurposeVerified, p)
			require.NoError(t, err)
			assert.NotEmpty(t, refs.StringValue(res.AuthenticatorSecret))
		}
	})

	t.Run("user who skipped setup has no pending offer", func(t *testing.T) {
		ts := initTestSetup(t, baseCfg())
		req, ctx := createContext(ts)
		u := newUser(t, ts, ctx, func(u *schemas.User) {
			now := time.Now().Unix()
			u.HasSkippedMFASetupAt = &now
		})
		for _, p := range []*model.OtpMfaSetupRequest{nil, {Email: u.Email}} {
			_, err := setupWithSession(t, ts, req, ctx, u, constants.MFASessionPurposeVerified, p)
			require.Error(t, err)
		}
	})

	t.Run("password_reset session is refused even when an offer applies", func(t *testing.T) {
		ts := initTestSetup(t, baseCfg())
		req, ctx := createContext(ts)
		u := newUser(t, ts, ctx, nil)
		for _, p := range []*model.OtpMfaSetupRequest{nil, {Email: u.Email}} {
			_, err := setupWithSession(t, ts, req, ctx, u, constants.MFASessionPurposePasswordReset, p)
			require.Error(t, err)
		}
	})
}

// TestTOTPMFASetupBearerReenrollmentStillWorks: re-enrolling TOTP from the
// settings page (bearer token, i.e. a fully signed-in user) is unaffected — it
// stages a new secret, confirming it promotes it, and the old app stops
// working only after that confirmation.
func TestTOTPMFASetupBearerReenrollmentStillWorks(t *testing.T) {
	cfg := getTestConfig()
	cfg.EnableMFA = true
	cfg.EnableTOTPLogin = true
	ts := initTestSetup(t, cfg)
	req, ctx := createContext(ts)

	email := "totp_bearer_reenroll_" + uuid.NewString() + "@authorizer.dev"
	oldSecret, accessToken := enrollTOTPViaLogin(t, ts, req, ctx, email)
	user, err := ts.StorageProvider.GetUserByEmail(ctx, email)
	require.NoError(t, err)

	req.Header.Set("Cookie", "")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	setup, err := ts.GraphQLProvider.TOTPMFASetup(ctx, nil)
	require.NoError(t, err, "a signed-in user must be able to re-enroll TOTP from settings")
	newSecret := refs.StringValue(setup.AuthenticatorSecret)
	require.NotEmpty(t, newSecret)
	require.NotEqual(t, oldSecret, newSecret)

	req.Header.Set("Authorization", "")
	req.Header.Set("Cookie", mfaSessionCookieHeader(latestMfaSessionCookie(ts)))
	code, err := totp.GenerateCode(newSecret, time.Now())
	require.NoError(t, err)
	res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Email: &email, Otp: code, IsTotp: refs.NewBoolRef(true)})
	require.NoError(t, err)
	require.NotNil(t, res.AccessToken)

	a, err := ts.StorageProvider.GetAuthenticatorDetailsByUserId(ctx, user.ID, constants.EnvKeyTOTPAuthenticator)
	require.NoError(t, err)
	require.NotNil(t, a.VerifiedAt)
	newCode, err := totp.GenerateCode(newSecret, time.Now().Add(30*time.Second))
	require.NoError(t, err)
	ok, err := ts.AuthenticatorProvider.Validate(ctx, newCode, user.ID)
	require.NoError(t, err)
	assert.True(t, ok, "the re-enrolled secret must be live after confirmation")
}
