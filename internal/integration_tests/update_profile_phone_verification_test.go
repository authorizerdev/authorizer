package integration_tests

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
)

// TestUpdateProfilePhoneChangeVerification pins what a self-service phone
// number change does to the "verified" mark. With phone verification on, a new
// number must be verified again, as it is after an admin change (_update_user)
// and at signup; keeping the old mark let a user present any number as
// verified. With phone verification off the mark is left as it was, so phone
// logins keep working on deployments without SMS.
func TestUpdateProfilePhoneChangeVerification(t *testing.T) {
	for _, tc := range []struct {
		name         string
		verification bool
		wantVerified bool
	}{
		{name: "phone verification on clears the mark", verification: true, wantVerified: false},
		{name: "phone verification off keeps the mark", verification: false, wantVerified: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := getTestConfig()
			cfg.EnablePhoneVerification = tc.verification
			cfg.IsSMSServiceEnabled = true
			ts := initTestSetup(t, cfg)
			_, ctx := createContext(ts)

			email := "update_profile_phone_" + uuid.NewString() + "@authorizer.dev"
			password := "Password@123"
			_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{
				Email: &email, Password: password, ConfirmPassword: password,
			})
			require.NoError(t, err)

			// Give the account a verified phone number.
			user, err := ts.StorageProvider.GetUserByEmail(ctx, email)
			require.NoError(t, err)
			verifiedAt := time.Now().Unix()
			user.PhoneNumber = refs.NewStringRef(fmt.Sprintf("+1%010d", time.Now().UnixNano()%1e10))
			user.PhoneNumberVerifiedAt = &verifiedAt
			_, err = ts.StorageProvider.UpdateUser(ctx, user)
			require.NoError(t, err)

			loginRes, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &email, Password: password})
			require.NoError(t, err)
			ts.GinContext.Request.Header.Set("Authorization", "Bearer "+*loginRes.AccessToken)

			newPhone := fmt.Sprintf("+1%010d", (time.Now().UnixNano()+7)%1e10)
			_, err = ts.GraphQLProvider.UpdateProfile(ctx, &model.UpdateProfileRequest{PhoneNumber: &newPhone})
			require.NoError(t, err)

			updated, err := ts.StorageProvider.GetUserByID(ctx, user.ID)
			require.NoError(t, err)
			require.Equal(t, newPhone, refs.StringValue(updated.PhoneNumber))
			require.Equal(t, tc.wantVerified, updated.PhoneNumberVerifiedAt != nil,
				"phone_number_verified_at after changing the number (phone verification=%v)", tc.verification)
		})
	}
}
