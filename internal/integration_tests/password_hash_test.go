package integration_tests

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/graph/model"
)

// TestSwitchingPasswordHash: users must be able to sign in with either kind of
// hash under either setting, and only a new password gets a new kind.
func TestSwitchingPasswordHash(t *testing.T) {
	cfg := getTestConfig()
	ts := initTestSetup(t, cfg)
	req, ctx := createContext(ts)
	const password = "Password@123"
	signUp := func(algorithm string) string {
		cfg.PasswordHash = algorithm
		email := "pwhash_" + uuid.NewString()[:8] + "@authorizer.dev"
		_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: password, ConfirmPassword: password})
		require.NoError(t, err)
		return email
	}
	isArgon2id := func(email string) bool {
		user, err := ts.StorageProvider.GetUserByEmail(ctx, email)
		require.NoError(t, err)
		return strings.HasPrefix(*user.Password, "$argon2id$")
	}
	old, new := signUp(""), signUp(crypto.PasswordHashArgon2id)
	require.False(t, isArgon2id(old))
	require.True(t, isArgon2id(new))

	for _, setting := range []string{"", crypto.PasswordHashBcrypt, crypto.PasswordHashArgon2id} {
		cfg.PasswordHash = setting
		for _, email := range []string{old, new} {
			res, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &email, Password: password})
			require.NoError(t, err, "%s with %q", email, setting)
			require.NotNil(t, res.AccessToken)
			_, err = ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &email, Password: "Wrong@12345"})
			require.ErrorContains(t, err, "invalid credentials")
		}
	}
	require.False(t, isArgon2id(old), "a login must not rewrite the hash")

	// A password change moves the user to the current kind, in both directions.
	current, next := password, "Changed@1234"
	for _, setting := range []string{crypto.PasswordHashArgon2id, crypto.PasswordHashBcrypt} {
		cfg.PasswordHash = setting
		res, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &old, Password: current})
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+*res.AccessToken)
		wrong := "Wrong@12345"
		_, err = ts.GraphQLProvider.UpdateProfile(ctx, &model.UpdateProfileRequest{OldPassword: &wrong, NewPassword: &next, ConfirmNewPassword: &next})
		require.ErrorContains(t, err, "incorrect old password")
		_, err = ts.GraphQLProvider.UpdateProfile(ctx, &model.UpdateProfileRequest{OldPassword: &current, NewPassword: &next, ConfirmNewPassword: &next})
		require.NoError(t, err)
		req.Header.Del("Authorization")
		require.Equal(t, setting == crypto.PasswordHashArgon2id, isArgon2id(old))
		_, err = ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &old, Password: next})
		require.NoError(t, err)
		current, next = next, current
	}
}
