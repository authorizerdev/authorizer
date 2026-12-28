package storage

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// TestUpdateUserClearsCredentials: setting a credential to nil and calling
// UpdateUser must remove the stored value on every backend. The service layer
// relies on it to drop what a stranger set up on an account before its email
// was verified; a backend that skipped nil fields would silently keep the
// password. The freed phone number must be usable again, and accounts without
// one must not collide.
func TestUpdateUserClearsCredentials(t *testing.T) {
	for _, dbType := range getTestDBTypes() {
		t.Run(dbType, func(t *testing.T) {
			p, _ := identityTestProvider(t, dbType)
			ctx := context.Background()
			now := time.Now().Unix()

			add := func(phone *string) *schemas.User {
				u, err := p.AddUser(ctx, &schemas.User{
					Email:                    refs.NewStringRef(uniqueLocal("clear") + "@example.com"),
					Password:                 refs.NewStringRef("hash"),
					PhoneNumber:              phone,
					PhoneNumberVerifiedAt:    &now,
					SignupMethods:            "basic_auth,magic_link_login",
					IsMultiFactorAuthEnabled: refs.NewBoolRef(false),
					HasSkippedMFASetupAt:     &now,
					MFALockedAt:              &now,
					IsActive:                 true,
				})
				require.NoError(t, err)
				t.Cleanup(func() { _ = p.DeleteUser(ctx, u) })
				return u
			}
			clearCredentials := func(id string) {
				u, err := p.GetUserByID(ctx, id)
				require.NoError(t, err)
				require.NotNil(t, u.Password, "control: the password must have been stored")
				require.NotNil(t, u.PhoneNumber)
				u.Password = nil
				u.PhoneNumber = nil
				u.PhoneNumberVerifiedAt = nil
				u.SignupMethods = "magic_link_login"
				u.IsMultiFactorAuthEnabled = nil
				u.HasSkippedMFASetupAt = nil
				u.MFALockedAt = nil
				_, err = p.UpdateUser(ctx, u)
				require.NoError(t, err)
			}

			phone := uniquePhone()
			first := add(&phone)
			clearCredentials(first.ID)

			got, err := p.GetUserByEmail(ctx, *first.Email)
			require.NoError(t, err)
			require.Equal(t, first.ID, got.ID)
			require.Nil(t, got.Password)
			require.Nil(t, got.PhoneNumber)
			require.Nil(t, got.PhoneNumberVerifiedAt)
			require.Nil(t, got.IsMultiFactorAuthEnabled)
			require.Nil(t, got.HasSkippedMFASetupAt)
			require.Nil(t, got.MFALockedAt)
			require.Equal(t, "magic_link_login", got.SignupMethods)
			_, err = p.GetUserByPhoneNumber(ctx, phone)
			require.True(t, IsNotFound(err), "the cleared phone number must select nobody, got %v", err)

			// Somebody else may take the number, and give it up in turn: two
			// accounts without a phone number are not duplicates.
			second := add(&phone)
			byPhone, err := p.GetUserByPhoneNumber(ctx, phone)
			require.NoError(t, err)
			require.Equal(t, second.ID, byPhone.ID)
			clearCredentials(second.ID)
		})
	}
}
