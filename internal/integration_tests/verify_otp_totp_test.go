package integration_tests

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// TestVerifyOTPTOTPThroughService exercises the TOTP / recovery-code branch of
// VerifyOTP end-to-end through the migrated service layer (the GraphQL resolver
// now delegates to service.VerifyOTP, which calls p.AuthenticatorProvider).
// This is the regression guard for the AuthenticatorProvider being wired into
// the service Dependencies — without it this path nil-panics. It also confirms
// a valid TOTP passcode completes authentication, and a recovery code does so
// after the authenticator is set up again (issue #442).
func TestVerifyOTPTOTPThroughService(t *testing.T) {
	cfg := getTestConfig()
	cfg.EnableMFA = true
	cfg.EnableTOTPLogin = true
	ts := initTestSetup(t, cfg)
	require.NotNil(t, ts.AuthenticatorProvider, "TOTP must be enabled for this test")
	req, ctx := createContext(ts)

	// A verified user we can attach a TOTP authenticator to.
	email := "verify_totp_" + uuid.NewString() + "@authorizer.dev"
	now := time.Now().Unix()
	user, err := ts.StorageProvider.AddUser(ctx, &schemas.User{
		Email:           refs.NewStringRef(email),
		EmailVerifiedAt: &now,
		SignupMethods:   constants.AuthRecipeMethodBasicAuth,
	})
	require.NoError(t, err)

	authConfig, err := ts.AuthenticatorProvider.Generate(ctx, user.ID)
	require.NoError(t, err)
	require.NotEmpty(t, authConfig.Secret)
	require.NotEmpty(t, authConfig.RecoveryCodes)

	// Establish the MFA session the verify step requires: a cookie value that
	// also exists in the memory store under the user id (verify_otp checks
	// GetMfaSession(user.ID, <cookie value>)).
	armMfaSession := func() {
		mfaSession := uuid.NewString()
		require.NoError(t, ts.MemoryStoreProvider.SetMfaSession(user.ID, mfaSession,
			constants.MFASessionPurposeVerified,
			time.Now().Add(5*time.Minute).Unix()))
		req.Header.Set("Cookie", fmt.Sprintf("%s=%s", constants.MfaCookieName+"_session", mfaSession))
	}

	t.Run("valid TOTP passcode completes auth", func(t *testing.T) {
		armMfaSession()
		code, err := totp.GenerateCode(authConfig.Secret, time.Now())
		require.NoError(t, err)

		res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{
			Email:  &email,
			Otp:    code,
			IsTotp: refs.NewBoolRef(true),
		})
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.NotEmpty(t, res.AccessToken, "a valid TOTP passcode must mint an access token")
	})

	// Issue #442: a recovery code means the authenticator app is likely lost,
	// so it must not mint a token straight away. It returns a fresh secret,
	// QR and recovery codes (the screen at /app then shows the scanner), and
	// the login completes once a code from the new secret is confirmed.
	requireReenrollment := func(t *testing.T, res *model.AuthResponse) {
		t.Helper()
		require.NotNil(t, res)
		assert.Nil(t, res.AccessToken, "a recovery code must not mint a token before the authenticator is set up again")
		assert.True(t, refs.BoolValue(res.ShouldShowTotpScreen))
		assert.NotEmpty(t, refs.StringValue(res.AuthenticatorScannerImage))
		require.NotEmpty(t, refs.StringValue(res.AuthenticatorSecret))
		assert.NotEqual(t, authConfig.Secret, refs.StringValue(res.AuthenticatorSecret))
		require.Len(t, res.AuthenticatorRecoveryCodes, len(authConfig.RecoveryCodes))
	}

	t.Run("valid recovery code starts a TOTP re-enrollment", func(t *testing.T) {
		armMfaSession()
		res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{
			Email:  &email,
			Otp:    authConfig.RecoveryCodes[0],
			IsTotp: refs.NewBoolRef(true),
		})
		require.NoError(t, err)
		requireReenrollment(t, res)
	})

	// The screen at /app posts a recovery code into the same field as a TOTP
	// passcode, so this is the path a real user drives. Proving single-use at
	// the provider is not enough: a fresh MFA session is armed below, so the
	// only thing that can reject the second attempt is the code already having
	// been spent by the subtest above.
	var (
		reenroll       *model.AuthResponse
		reenrollCookie string
	)
	t.Run("a spent recovery code is rejected on replay", func(t *testing.T) {
		armMfaSession()
		res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{
			Email:  &email,
			Otp:    authConfig.RecoveryCodes[0],
			IsTotp: refs.NewBoolRef(true),
		})
		require.Error(t, err, "a recovery code already redeemed must not authenticate again")
		assert.Nil(t, res, "no token may be minted from a spent recovery code")

		// The other nine are untouched — spending one must not burn the rest,
		// and must not leave them unusable either (the re-enrollment above is
		// still pending, so the old codes stay live).
		armMfaSession()
		reenroll, err = ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{
			Email:  &email,
			Otp:    authConfig.RecoveryCodes[1],
			IsTotp: refs.NewBoolRef(true),
		})
		require.NoError(t, err, "an unspent recovery code must still work")
		requireReenrollment(t, reenroll)
		reenrollCookie = req.Header.Get("Cookie")

		// And that one is now spent too.
		armMfaSession()
		res, err = ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{
			Email:  &email,
			Otp:    authConfig.RecoveryCodes[1],
			IsTotp: refs.NewBoolRef(true),
		})
		require.Error(t, err)
		assert.Nil(t, res)
	})

	t.Run("a code from the new secret completes auth and replaces the old codes", func(t *testing.T) {
		require.NotNil(t, reenroll, "depends on the subtest above")
		// Same MFA session as the recovery code: the re-enrollment step must
		// leave it in place for this confirmation.
		req.Header.Set("Cookie", reenrollCookie)
		code, err := totp.GenerateCode(refs.StringValue(reenroll.AuthenticatorSecret), time.Now())
		require.NoError(t, err)
		res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{
			Email:  &email,
			Otp:    code,
			IsTotp: refs.NewBoolRef(true),
		})
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.NotEmpty(t, res.AccessToken, "confirming the new secret must mint an access token")

		// The old recovery codes went away with the old secret...
		armMfaSession()
		res, err = ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{
			Email:  &email,
			Otp:    authConfig.RecoveryCodes[2],
			IsTotp: refs.NewBoolRef(true),
		})
		require.Error(t, err, "an old recovery code must not work once the new secret is confirmed")
		assert.Nil(t, res)

		// ...and the new ones work.
		armMfaSession()
		res, err = ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{
			Email:  &email,
			Otp:    refs.StringValue(reenroll.AuthenticatorRecoveryCodes[0]),
			IsTotp: refs.NewBoolRef(true),
		})
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.True(t, refs.BoolValue(res.ShouldShowTotpScreen))
	})

	t.Run("invalid TOTP passcode is rejected", func(t *testing.T) {
		armMfaSession()
		res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{
			Email:  &email,
			Otp:    "000000",
			IsTotp: refs.NewBoolRef(true),
		})
		require.Error(t, err)
		assert.Nil(t, res)
	})
}

// TestVerifyOTPLastRecoveryCodeCompletesLogin: the user's last unused recovery
// code completes the login as before instead of starting a re-enrollment. The
// pending secret of a re-enrollment expires, and with the old app gone and
// every old code spent, a setup not finished in time would leave a TOTP-only
// user with nothing to log in with. Every spent code is audited, with whether
// it started a re-enrollment.
func TestVerifyOTPLastRecoveryCodeCompletesLogin(t *testing.T) {
	cfg := getTestConfig()
	cfg.EnableMFA = true
	cfg.EnableTOTPLogin = true
	ts := initTestSetup(t, cfg)
	require.NotNil(t, ts.AuthenticatorProvider, "TOTP must be enabled for this test")
	req, ctx := createContext(ts)

	email := "last_recovery_" + uuid.NewString() + "@authorizer.dev"
	now := time.Now().Unix()
	user, err := ts.StorageProvider.AddUser(ctx, &schemas.User{
		Email:           refs.NewStringRef(email),
		EmailVerifiedAt: &now,
		SignupMethods:   constants.AuthRecipeMethodBasicAuth,
	})
	require.NoError(t, err)
	authConfig, err := ts.AuthenticatorProvider.Generate(ctx, user.ID)
	require.NoError(t, err)
	require.Greater(t, len(authConfig.RecoveryCodes), 1)

	verify := func(code string) (*model.AuthResponse, error) {
		mfaSession := uuid.NewString()
		require.NoError(t, ts.MemoryStoreProvider.SetMfaSession(user.ID, mfaSession,
			constants.MFASessionPurposeVerified,
			time.Now().Add(5*time.Minute).Unix()))
		req.Header.Set("Cookie", fmt.Sprintf("%s=%s", constants.MfaCookieName+"_session", mfaSession))
		return ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{
			Email:  &email,
			Otp:    code,
			IsTotp: refs.NewBoolRef(true),
		})
	}
	awaitAudit := func(t *testing.T, reenrollment string) {
		t.Helper()
		require.Eventually(t, func() bool {
			logs, _, lErr := ts.StorageProvider.ListAuditLogs(ctx,
				&model.Pagination{Limit: 50, Page: 1},
				map[string]interface{}{"action": constants.AuditMFARecoveryCodeUsedEvent})
			if lErr != nil {
				return false
			}
			for _, l := range logs {
				if l.ActorID == user.ID && strings.Contains(l.Metadata, `"reenrollment":"`+reenrollment+`"`) {
					return true
				}
			}
			return false
		}, 5*time.Second, 25*time.Millisecond,
			"no %s audit entry with reenrollment=%s", constants.AuditMFARecoveryCodeUsedEvent, reenrollment)
	}

	// An enrolled user: the authenticator is confirmed with a code from its
	// secret, so a later Generate stages a pending re-enrollment instead of
	// replacing it.
	code, err := totp.GenerateCode(authConfig.Secret, time.Now())
	require.NoError(t, err)
	res, err := verify(code)
	require.NoError(t, err)
	require.NotEmpty(t, res.AccessToken)

	// Every code but the last starts a re-enrollment, which is never
	// confirmed here: the old codes stay live while it is pending.
	last := len(authConfig.RecoveryCodes) - 1
	for i := 0; i < last; i++ {
		res, err := verify(authConfig.RecoveryCodes[i])
		require.NoError(t, err, "recovery code %d", i)
		require.NotNil(t, res)
		require.Nil(t, res.AccessToken, "recovery code %d must start a re-enrollment", i)
		require.True(t, refs.BoolValue(res.ShouldShowTotpScreen))
	}

	t.Run("the last unused code completes the login", func(t *testing.T) {
		res, err := verify(authConfig.RecoveryCodes[last])
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.NotEmpty(t, res.AccessToken, "the last recovery code must log the user in, as before #442")
		assert.False(t, refs.BoolValue(res.ShouldShowTotpScreen))
		assert.Empty(t, refs.StringValue(res.AuthenticatorSecret), "no re-enrollment may start on the last code")
		awaitAudit(t, "skipped")
	})
	awaitAudit(t, "started")
}
