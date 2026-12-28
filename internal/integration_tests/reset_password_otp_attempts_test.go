package integration_tests

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// The code sent by forgot_password can be guessed only a few times per reset
// session. The limit is on the session, not the account: forgot_password needs
// no credential, so an account-wide lockout would let anyone who knows a phone
// number block its owner from resetting the password.
func TestResetPasswordOTPAttemptsAreLimited(t *testing.T) {
	cfg := getTestConfig()
	cfg.EnableMobileBasicAuthentication = true
	ts := initTestSetup(t, cfg)
	req, ctx := createContext(ts)
	const code = "ABC234"

	newUser := func(t *testing.T) (*schemas.User, string) {
		t.Helper()
		phone := fmt.Sprintf("+1%010d", time.Now().UnixNano()%1e10)
		now := time.Now().Unix()
		hash, err := crypto.EncryptPassword("Password@123")
		require.NoError(t, err)
		user, err := ts.StorageProvider.AddUser(ctx, &schemas.User{
			PhoneNumber: &phone, PhoneNumberVerifiedAt: &now, Password: &hash,
			SignupMethods: constants.AuthRecipeMethodMobileBasicAuth, Roles: "user",
		})
		require.NoError(t, err)
		_, err = ts.StorageProvider.UpsertOTP(ctx, &schemas.OTP{
			PhoneNumber: phone, Otp: crypto.HashOTP(code, cfg.EncryptionKey), ExpiresAt: time.Now().Add(time.Minute).Unix(),
		})
		require.NoError(t, err)
		return user, phone
	}
	arm := func(t *testing.T, userID string) {
		t.Helper()
		session := uuid.NewString()
		require.NoError(t, ts.MemoryStoreProvider.SetMfaSession(userID, session,
			constants.MFASessionPurposePasswordReset, time.Now().Add(time.Minute).Unix()))
		req.Header.Set("Cookie", mfaSessionCookieHeader(session))
	}
	reset := func(phone, otp, confirm string) error {
		_, err := ts.GraphQLProvider.ResetPassword(ctx, &model.ResetPasswordRequest{
			PhoneNumber: &phone, Otp: refs.NewStringRef(otp), Password: "NewPassword@123", ConfirmPassword: confirm,
		})
		return err
	}

	t.Run("wrong codes lock the session, not the account", func(t *testing.T) {
		user, phone := newUser(t)
		arm(t, user.ID)
		for i := range 5 {
			require.ErrorContains(t, reset(phone, "WRONG2", "NewPassword@123"), "invalid otp", "attempt %d", i+1)
		}
		for range 3 {
			require.ErrorContains(t, reset(phone, code, "NewPassword@123"), "too many failed attempts",
				"the right code must be refused once the session is locked")
		}

		rows := userRows(t, ts, user.ID)
		assert.Len(t, rows[constants.AuditOTPFailedEvent], 5)
		assert.Equal(t, map[string]string{"factor": "sms_otp", "reason": "invalid_code", "purpose": "password_reset"}, rows[constants.AuditOTPFailedEvent][0])
		assert.Len(t, rows[constants.AuditOTPLockedEvent], 1)

		// The owner starts over and is not affected.
		arm(t, user.ID)
		require.NoError(t, reset(phone, code, "NewPassword@123"))
	})

	t.Run("a right code with a rejected password does not use up attempts", func(t *testing.T) {
		user, phone := newUser(t)
		arm(t, user.ID)
		for range 7 {
			require.ErrorContains(t, reset(phone, code, "Different@123"), "passwords don't match")
		}
		require.NoError(t, reset(phone, code, "NewPassword@123"))
	})
}
