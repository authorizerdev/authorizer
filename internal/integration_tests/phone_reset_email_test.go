package integration_tests

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// TestPhoneResetRemovesPlantedEmail: a stranger signs up with the victim's
// phone number and their own email address. Once the victim resets the password
// by SMS, that mailbox must not lead back into the account.
func TestPhoneResetRemovesPlantedEmail(t *testing.T) {
	cfg := unvouchedConfig()
	cfg.EnablePhoneVerification = true
	ts := initTestSetup(t, cfg)
	req, ctx := createContext(ts)
	email, phone := "attacker_"+uuid.NewString()+"@authorizer.dev", uniqueTestPhone()
	_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{
		Email: &email, PhoneNumber: &phone, Password: plantedPassword, ConfirmPassword: plantedPassword,
	})
	require.NoError(t, err)
	planted, err := ts.StorageProvider.GetUserByPhoneNumber(ctx, phone)
	require.NoError(t, err)
	require.Equal(t, email, refs.StringValue(planted.Email))

	require.NoError(t, resetPasswordByPhoneOTP(t, ts, ctx, req, phone, ownerPassword))

	u, err := ts.StorageProvider.GetUserByID(ctx, planted.ID)
	require.NoError(t, err)
	require.Empty(t, refs.StringValue(u.Email))
	require.Equal(t, phone, refs.StringValue(u.PhoneNumber))
	requireRemovalAudited(t, ts, ctx, u.ID, "email")

	req.Header.Set("Cookie", "")
	_, err = ts.GraphQLProvider.ForgotPassword(ctx, &model.ForgotPasswordRequest{Email: &email})
	require.NoError(t, err, "the answer must not tell whether the address is known")
	_, err = ts.StorageProvider.GetVerificationRequestByEmail(ctx, email, constants.VerificationTypeForgotPassword)
	require.True(t, storage.IsNotFound(err), "no reset link for the removed address, got %v", err)
	for _, password := range []string{plantedPassword, ownerPassword} {
		_, err = ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &email, Password: password})
		require.Error(t, err)
	}
	// The victim's phone number and new password are what sign in.
	_, err = ts.GraphQLProvider.Login(ctx, &model.LoginRequest{PhoneNumber: &phone, Password: ownerPassword})
	require.NoError(t, err)
}

// TestPhoneResetKeepsConfirmedEmail: a confirmed address stays, and so does one
// whose email code is the account's second factor.
func TestPhoneResetKeepsConfirmedEmail(t *testing.T) {
	for name, factor := range map[string]bool{"confirmed": false, "email OTP factor": true} {
		t.Run(name, func(t *testing.T) {
			cfg := unvouchedConfig()
			cfg.EnablePhoneVerification = true
			ts := initTestSetup(t, cfg)
			req, ctx := createContext(ts)
			email, phone := "owner_"+uuid.NewString()+"@authorizer.dev", uniqueTestPhone()
			_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{
				Email: &email, PhoneNumber: &phone, Password: plantedPassword, ConfirmPassword: plantedPassword,
			})
			require.NoError(t, err)
			u, err := ts.StorageProvider.GetUserByPhoneNumber(ctx, phone)
			require.NoError(t, err)
			now := time.Now().Unix()
			if factor {
				_, err = ts.StorageProvider.AddAuthenticator(ctx, &schemas.Authenticator{
					UserID: u.ID, Method: constants.EnvKeyEmailOTPAuthenticator, VerifiedAt: &now,
				})
			} else {
				u.EmailVerifiedAt = &now
				_, err = ts.StorageProvider.UpdateUser(ctx, u)
			}
			require.NoError(t, err)

			require.NoError(t, resetPasswordByPhoneOTP(t, ts, ctx, req, phone, ownerPassword))

			u, err = ts.StorageProvider.GetUserByID(ctx, u.ID)
			require.NoError(t, err)
			require.Equal(t, email, refs.StringValue(u.Email))
		})
	}
}
