package integration_tests

import (
	"fmt"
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

// A verified email/SMS-OTP factor whose channel has since been switched off
// cannot be challenged, so login offers MFA setup instead. The setup
// endpoints must agree with login about that: such a user may enrol a new
// factor with the MFA session cookie, while a user with a factor login does
// challenge still may not.
func TestMFASetupAfterStaleOTPFactor(t *testing.T) {
	const pw = "Password@123"
	cfgWith := func(mut func(*config.Config)) *config.Config {
		cfg := getTestConfig()
		cfg.EnableMFA = true
		cfg.EnableTOTPLogin = true
		cfg.IsEmailServiceEnabled = true
		cfg.EnableEmailOTP = true
		cfg.EnableSMSOTP = true
		cfg.IsSMSServiceEnabled = true
		mut(cfg)
		return cfg
	}
	// signUpWithFactor creates a user with a verified authenticator of method.
	signUpWithFactor := func(t *testing.T, ts *testSetup, method string) string {
		t.Helper()
		_, ctx := createContext(ts)
		email := "stale_" + uuid.NewString()[:8] + "@authorizer.dev"
		_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: pw, ConfirmPassword: pw})
		require.NoError(t, err)
		u, err := ts.StorageProvider.GetUserByEmail(ctx, email)
		require.NoError(t, err)
		if u.EmailVerifiedAt == nil {
			now := time.Now().Unix()
			u.EmailVerifiedAt = &now
			_, err = ts.StorageProvider.UpdateUser(ctx, u)
			require.NoError(t, err)
		}
		if method == constants.EnvKeyTOTPAuthenticator {
			// Enrol for real: signup may already have staged a TOTP row.
			enroll, err := ts.AuthenticatorProvider.Generate(ctx, u.ID)
			require.NoError(t, err)
			code, err := totp.GenerateCode(enroll.Secret, time.Now())
			require.NoError(t, err)
			ok, err := ts.AuthenticatorProvider.Validate(ctx, code, u.ID)
			require.NoError(t, err)
			require.True(t, ok)
		} else {
			now := time.Now().Unix()
			_, err = ts.StorageProvider.AddAuthenticator(ctx, &schemas.Authenticator{UserID: u.ID, Method: method, VerifiedAt: &now})
			require.NoError(t, err)
		}
		clearCookies(ts)
		return email
	}
	login := func(t *testing.T, ts *testSetup, email string) *model.AuthResponse {
		t.Helper()
		req, ctx := createContext(ts)
		res, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &email, Password: pw})
		require.NoError(t, err)
		require.Nil(t, res.AccessToken, "MFA must withhold the token")
		req.Header.Set("Cookie", fmt.Sprintf("%s=%s", constants.MfaCookieName+"_session", latestMfaSessionCookie(ts)))
		return res
	}

	for name, tc := range map[string]struct {
		method string
		mut    func(*config.Config)
	}{
		"sms otp with sms service off": {constants.EnvKeySMSOTPAuthenticator, func(c *config.Config) { c.IsSMSServiceEnabled = false }},
		"sms otp disabled":             {constants.EnvKeySMSOTPAuthenticator, func(c *config.Config) { c.EnableSMSOTP = false }},
		"email otp disabled":           {constants.EnvKeyEmailOTPAuthenticator, func(c *config.Config) { c.EnableEmailOTP = false }},
	} {
		t.Run("stale "+name+" may enrol", func(t *testing.T) {
			ts := initTestSetup(t, cfgWith(tc.mut))
			email := signUpWithFactor(t, ts, tc.method)
			res := login(t, ts, email)
			require.Equal(t, "Proceed to mfa setup", res.Message)
			_, ctx := createContext(ts)
			ts.GinContext.Request.Header.Set("Cookie", fmt.Sprintf("%s=%s", constants.MfaCookieName+"_session", latestMfaSessionCookie(ts)))

			setup, err := ts.GraphQLProvider.TOTPMFASetup(ctx, &model.OtpMfaSetupRequest{Email: &email})
			require.NoError(t, err)
			require.NotNil(t, setup.AuthenticatorSecret)
			// The enrolment completes the login.
			ts.GinContext.Request.Header.Set("Cookie", fmt.Sprintf("%s=%s", constants.MfaCookieName+"_session", latestMfaSessionCookie(ts)))
			code, err := totp.GenerateCode(*setup.AuthenticatorSecret, time.Now())
			require.NoError(t, err)
			done, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Email: &email, Otp: code, IsTotp: refs.NewBoolRef(true)})
			require.NoError(t, err)
			assert.NotNil(t, done.AccessToken)
			clearCookies(ts)
		})
	}

	t.Run("stale sms otp may enrol email otp", func(t *testing.T) {
		ts := initTestSetup(t, cfgWith(func(c *config.Config) { c.IsSMSServiceEnabled = false }))
		email := signUpWithFactor(t, ts, constants.EnvKeySMSOTPAuthenticator)
		login(t, ts, email)
		_, ctx := createContext(ts)
		ts.GinContext.Request.Header.Set("Cookie", fmt.Sprintf("%s=%s", constants.MfaCookieName+"_session", latestMfaSessionCookie(ts)))
		_, err := ts.GraphQLProvider.EmailOTPMFASetup(ctx, &model.OtpMfaSetupRequest{Email: &email})
		require.NoError(t, err)
		clearCookies(ts)
	})

	// A factor login does challenge must not be bypassed by enrolling a new
	// one with the password-only MFA session.
	for name, method := range map[string]string{
		"totp":      constants.EnvKeyTOTPAuthenticator,
		"email otp": constants.EnvKeyEmailOTPAuthenticator,
		"sms otp":   constants.EnvKeySMSOTPAuthenticator,
	} {
		t.Run("usable "+name+" may not enrol", func(t *testing.T) {
			ts := initTestSetup(t, cfgWith(func(*config.Config) {}))
			email := signUpWithFactor(t, ts, method)
			if method == constants.EnvKeySMSOTPAuthenticator {
				// The SMS factor needs a phone to be sent to.
				_, ctx := createContext(ts)
				u, err := ts.StorageProvider.GetUserByEmail(ctx, email)
				require.NoError(t, err)
				phone := fmt.Sprintf("+1415%07d", time.Now().UnixNano()%10000000)
				u.PhoneNumber = &phone
				_, err = ts.StorageProvider.UpdateUser(ctx, u)
				require.NoError(t, err)
			}
			res := login(t, ts, email)
			require.NotEqual(t, "Proceed to mfa setup", res.Message)
			_, ctx := createContext(ts)
			ts.GinContext.Request.Header.Set("Cookie", fmt.Sprintf("%s=%s", constants.MfaCookieName+"_session", latestMfaSessionCookie(ts)))
			_, err := ts.GraphQLProvider.TOTPMFASetup(ctx, &model.OtpMfaSetupRequest{Email: &email})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "cannot set up a second factor")
			_, err = ts.GraphQLProvider.EmailOTPMFASetup(ctx, &model.OtpMfaSetupRequest{Email: &email})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "cannot set up a second factor")
			_, err = ts.GraphQLProvider.TOTPMFASetup(ctx, &model.OtpMfaSetupRequest{})
			require.Error(t, err, "session-only resolution is gated the same way")
			clearCookies(ts)
		})
	}
}
