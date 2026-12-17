package integration_tests

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/service"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// TestSSOMFAGateCountsOnlyUsableFactors: the MFA gate after org SSO (and social
// login) counts a verified email-OTP or SMS-OTP factor only while its channel
// can deliver a code, as password login does (usableMFAFactors). A factor whose
// channel was switched off would otherwise hold the login for a code that
// never arrives, with no way to finish it.
func TestSSOMFAGateCountsOnlyUsableFactors(t *testing.T) {
	run := func(t *testing.T, smsServiceOn bool) (bool, string) {
		cfg := getTestConfig()
		cfg.EnableMFA = true
		cfg.EnableSMSOTP = true
		cfg.IsSMSServiceEnabled = smsServiceOn
		ts := initTestSetup(t, cfg)
		_, ctx := createContext(ts)

		now := time.Now().Unix()
		user, err := ts.StorageProvider.AddUser(ctx, &schemas.User{
			Email:                    refs.NewStringRef("sso_mfa_usable_" + uuid.NewString() + "@authorizer.dev"),
			EmailVerifiedAt:          &now,
			SignupMethods:            constants.AuthRecipeMethodBasicAuth,
			IsMultiFactorAuthEnabled: refs.NewBoolRef(true),
		})
		require.NoError(t, err)
		_, err = ts.StorageProvider.AddAuthenticator(ctx, &schemas.Authenticator{
			UserID:     user.ID,
			Method:     constants.EnvKeySMSOTPAuthenticator,
			VerifiedAt: &now,
		})
		require.NoError(t, err)

		withheld, suffix, err := ts.ServiceProvider.EvaluateMFAGateForSSO(ctx,
			service.RequestMetadata{HostURL: testAuthorizerHost(ts)}, &service.ResponseSideEffects{}, user,
			service.SSOMFALogin{Roles: []string{"user"}})
		require.NoError(t, err)
		return withheld, suffix
	}

	t.Run("SMS channel off: the SMS factor does not hold the login", func(t *testing.T) {
		withheld, suffix := run(t, false)
		assert.False(t, withheld, "a code that can never be sent must not be demanded")
		assert.NotContains(t, suffix, constants.EnvKeySMSOTPAuthenticator)
	})

	t.Run("SMS channel on: the SMS factor is challenged", func(t *testing.T) {
		withheld, suffix := run(t, true)
		assert.True(t, withheld)
		assert.Contains(t, suffix, "mfa_methods="+constants.EnvKeySMSOTPAuthenticator)
	})
}

// TestEnforcedMFAChallengesAnOptedOutUsersOwnOTPFactor: under --enforce-mfa, a
// user who once turned MFA off still has their verified OTP factor challenged
// after SSO or social login. Ignoring it (the opt-out made it "not apply")
// offered enrolment instead, so whoever held only the IdP session could enrol
// their own factor and sign in without the user's code.
func TestEnforcedMFAChallengesAnOptedOutUsersOwnOTPFactor(t *testing.T) {
	cfg := getTestConfig()
	cfg.EnableMFA = true
	cfg.EnforceMFA = true
	cfg.EnableSMSOTP = true
	cfg.IsSMSServiceEnabled = true
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)

	now := time.Now().Unix()
	user, err := ts.StorageProvider.AddUser(ctx, &schemas.User{
		Email:                    refs.NewStringRef("sso_mfa_optout_" + uuid.NewString() + "@authorizer.dev"),
		EmailVerifiedAt:          &now,
		SignupMethods:            constants.AuthRecipeMethodBasicAuth,
		IsMultiFactorAuthEnabled: refs.NewBoolRef(false),
	})
	require.NoError(t, err)
	_, err = ts.StorageProvider.AddAuthenticator(ctx, &schemas.Authenticator{
		UserID: user.ID, Method: constants.EnvKeySMSOTPAuthenticator, VerifiedAt: &now,
	})
	require.NoError(t, err)

	withheld, suffix, err := ts.ServiceProvider.EvaluateMFAGateForSSO(ctx,
		service.RequestMetadata{HostURL: testAuthorizerHost(ts)}, &service.ResponseSideEffects{}, user,
		service.SSOMFALogin{Roles: []string{"user"}})
	require.NoError(t, err)
	assert.True(t, withheld)
	assert.Contains(t, suffix, "mfa_methods="+constants.EnvKeySMSOTPAuthenticator,
		"the user's own factor must be challenged")
	assert.Contains(t, suffix, "mfa_gate=verify", "this is a verification, not an enrolment offer")
}

// TestSkipMFASetupAgreesWithTheGateOnUnusableFactors: when the only verified
// factor is an OTP whose channel is off, the gate offers optional setup, and
// skipping that offer works. SkipMFASetup used to count the unusable factor,
// refuse the skip, and leave the user no way in but enrolling a new factor.
func TestSkipMFASetupAgreesWithTheGateOnUnusableFactors(t *testing.T) {
	const password = "Password@123"
	cfg := getTestConfig()
	cfg.EnableMFA = true
	cfg.EnableTOTPLogin = true
	cfg.EnableSMSOTP = true
	cfg.IsSMSServiceEnabled = false
	ts := initTestSetup(t, cfg)

	_, ctx := createContext(ts)
	email := "skip_unusable_" + uuid.NewString() + "@authorizer.dev"
	res, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: password, ConfirmPassword: password})
	require.NoError(t, err)
	require.Nil(t, res.AccessToken, "precondition: MFA setup is offered")
	user, err := ts.StorageProvider.GetUserByEmail(ctx, email)
	require.NoError(t, err)

	now := time.Now().Unix()
	_, err = ts.StorageProvider.AddAuthenticator(ctx, &schemas.Authenticator{
		UserID: user.ID, Method: constants.EnvKeySMSOTPAuthenticator, VerifiedAt: &now,
	})
	require.NoError(t, err)

	_, ctx = createContext(ts)
	ts.GinContext.Request.Header.Set("Cookie", fmt.Sprintf("%s=%s", constants.MfaCookieName+"_session", latestMfaSessionCookie(ts)))
	skip, err := ts.GraphQLProvider.SkipMFASetup(ctx, &model.SkipMfaSetupRequest{Email: &email})
	require.NoError(t, err, "an SMS factor that cannot receive a code must not block skipping the offer")
	assert.NotNil(t, skip.AccessToken)
}
