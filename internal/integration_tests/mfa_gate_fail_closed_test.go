package integration_tests

import (
	"encoding/base64"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/service"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// magicLinkToken requests a magic link for u and returns the mailed token.
func magicLinkToken(t *testing.T, ts *testSetup, u *otpPolicyUser) string {
	t.Helper()
	_, ctx := createContext(ts)
	_, err := ts.GraphQLProvider.MagicLinkLogin(ctx, &model.MagicLinkLoginRequest{Email: u.email})
	require.NoError(t, err)
	vr, err := ts.StorageProvider.GetVerificationRequestByEmail(ctx, u.email, constants.VerificationTypeMagicLinkLogin)
	require.NoError(t, err)
	return vr.Token
}

func magicLinkMFAConfig(ts *testSetup) {
	ts.Config.EnableMagicLinkLogin = true
	ts.Config.EnableEmailVerification = true
}

// TestLoginFactorLookupFailureFailsClosed: when it cannot be read which second
// factors a user has, no login entry point may conclude that there are none.
func TestLoginFactorLookupFailureFailsClosed(t *testing.T) {
	ts := initTestSetup(t, unverifiedLoginTestConfig())
	magicLinkMFAConfig(ts)
	req, ctx := createContext(ts)
	for name, webauthnOnly := range map[string]bool{"authenticators": false, "passkeys": true} {
		t.Run(name, func(t *testing.T) {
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
			factor := "totp"
			if webauthnOnly {
				factor = "passkey"
			}
			// Declined the offer once, so a gate that sees no factor lets the login through.
			u := newOTPPolicyUser(t, ts, ctx, func(u *schemas.User) {
				emailVerified(u)
				u.HasSkippedMFASetupAt = refs.NewInt64Ref(1)
			}).enrol(t, ts, ctx, factor)
			meta := service.RequestMetadata{HostURL: testAuthorizerHost(ts), Request: req}

			res, _, err := svc.Login(ctx, meta, &model.LoginRequest{Email: &u.email, Password: otpPolicyPassword})
			assert.Error(t, err, "login")
			assert.Nil(t, res, "login")

			res, _, err = svc.VerifyEmail(ctx, meta, &model.VerifyEmailRequest{Token: magicLinkToken(t, ts, u)})
			assert.Error(t, err, "verify_email")
			assert.Nil(t, res, "verify_email")

			withheld, _, err := svc.EvaluateMFAGateForOAuth(ctx, meta, &service.ResponseSideEffects{}, u.User)
			assert.True(t, withheld || err != nil, "social login")
			withheld, _, err = svc.EvaluateMFAGateForSSO(ctx, meta, &service.ResponseSideEffects{}, u.User, service.SSOMFALogin{})
			assert.True(t, withheld || err != nil, "org SSO login")
		})
	}
}

// TestSkipMFASetupRefusesLockedAccount: a sign-in that was waiting when the
// account was locked must not be finished by skipping the offer.
func TestSkipMFASetupRefusesLockedAccount(t *testing.T) {
	ts := initTestSetup(t, unverifiedLoginTestConfig())
	req, ctx := createContext(ts)
	u := newOTPPolicyUser(t, ts, ctx, func(u *schemas.User) {
		emailVerified(u)
		u.MFALockedAt = refs.NewInt64Ref(1)
	})
	for _, email := range []*string{&u.email, nil} {
		armMFASessionFor(t, ts, req, u.ID, constants.MFASessionPurposeVerified)
		res, err := ts.GraphQLProvider.SkipMFASetup(ctx, &model.SkipMfaSetupRequest{Email: email})
		assert.ErrorContains(t, err, "multi-factor authentication is locked")
		assert.Nil(t, res)
	}
}

// TestMagicLinkChallengesEnforcedOTPFactor: under --enforce-mfa a user who
// opted out is still challenged for the OTP factor they have, as at login,
// instead of being offered a new one.
func TestMagicLinkChallengesEnforcedOTPFactor(t *testing.T) {
	cfg := unverifiedLoginTestConfig()
	cfg.EnforceMFA = true
	ts := initTestSetup(t, cfg)
	magicLinkMFAConfig(ts)
	_, ctx := createContext(ts)
	u := newOTPPolicyUser(t, ts, ctx, func(u *schemas.User) {
		emailVerified(u)
		u.IsMultiFactorAuthEnabled = refs.NewBoolRef(false)
	}).enrol(t, ts, ctx, smsOTPMethod)
	res, err := ts.GraphQLProvider.VerifyEmail(ctx, &model.VerifyEmailRequest{Token: magicLinkToken(t, ts, u)})
	require.NoError(t, err)
	assert.Nil(t, res.AccessToken)
	assert.True(t, refs.BoolValue(res.ShouldShowMobileOtpScreen), "the enrolled factor must be challenged")
	assert.Empty(t, refs.StringValue(res.AuthenticatorSecret), "no new factor may be offered")
}

// TestChallengeSessionDoesNotRevealPasskeys: resend_otp hands a Challenge
// session to anybody who names an account, so it must not unlock the list of
// that account's passkeys.
func TestChallengeSessionDoesNotRevealPasskeys(t *testing.T) {
	ts := initTestSetup(t, unverifiedLoginTestConfig())
	req, ctx := createContext(ts)
	u := newOTPPolicyUser(t, ts, ctx, emailVerified)
	b64 := base64.StdEncoding.EncodeToString
	_, err := ts.StorageProvider.AddWebauthnCredential(ctx, &schemas.WebauthnCredential{
		UserID: u.ID, CredentialID: b64([]byte(uuid.NewString())), PublicKey: b64([]byte("key")), AAGUID: b64(make([]byte, 16)),
	})
	require.NoError(t, err)
	armMFASessionFor(t, ts, req, u.ID, constants.MFASessionPurposeVerified)
	_, err = ts.GraphQLProvider.WebauthnLoginOptions(ctx, &u.email)
	require.NoError(t, err, "a login that passed the password step may use a passkey")
	armMFASessionFor(t, ts, req, u.ID, constants.MFASessionPurposeChallenge)
	_, err = ts.GraphQLProvider.WebauthnLoginOptions(ctx, &u.email)
	assert.ErrorContains(t, err, "invalid session")
}

// TestVerifyOTPWithTOTPDisabled: is_totp on a server without TOTP is a refused
// request, not a crash.
func TestVerifyOTPWithTOTPDisabled(t *testing.T) {
	cfg := unverifiedLoginTestConfig()
	cfg.EnableTOTPLogin = false
	ts := initTestSetup(t, cfg)
	req, ctx := createContext(ts)
	u := newOTPPolicyUser(t, ts, ctx, emailVerified)
	armMFASessionFor(t, ts, req, u.ID, constants.MFASessionPurposeVerified)
	assert.NotPanics(t, func() {
		res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Email: &u.email, Otp: "123456", IsTotp: refs.NewBoolRef(true)})
		assert.Error(t, err)
		assert.Nil(t, res)
	})
}
