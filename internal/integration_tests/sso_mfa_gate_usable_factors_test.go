package integration_tests

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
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
