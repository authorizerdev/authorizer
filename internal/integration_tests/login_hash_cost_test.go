package integration_tests

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/authorizerdev/authorizer/internal/graph/model"
)

// userWithHashCost signs a user up, then rewrites the stored hash at the given
// bcrypt cost, modelling an account created by an older release (cost 10
// before 2.4.0, PasswordHashCost since).
func userWithHashCost(t *testing.T, ts *testSetup, ctx context.Context, cost int) (string, string) {
	t.Helper()
	email := "hashcost_" + uuid.NewString()[:8] + "@authorizer.dev"
	password := "Password@123"
	_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: password, ConfirmPassword: password})
	require.NoError(t, err)
	user, err := ts.StorageProvider.GetUserByEmail(ctx, email)
	require.NoError(t, err)
	h, err := bcrypt.GenerateFromPassword([]byte(password), cost)
	require.NoError(t, err)
	hs := string(h)
	user.Password = &hs
	_, err = ts.StorageProvider.UpdateUser(ctx, user)
	require.NoError(t, err)
	return email, password
}

// Accounts created by any past release keep logging in, failures stay
// generic, and login never rewrites a stored hash.
func TestLoginWorksForEveryStoredHashCost(t *testing.T) {
	ts := initTestSetup(t, getTestConfig())
	_, ctx := createContext(ts)

	for _, cost := range []int{10, 12} {
		email, password := userWithHashCost(t, ts, ctx, cost)
		before, err := ts.StorageProvider.GetUserByEmail(ctx, email)
		require.NoError(t, err)

		res, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &email, Password: password})
		require.NoError(t, err, "a cost-%d account must still log in", cost)
		require.NotNil(t, res.AccessToken)

		_, err = ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &email, Password: "Wrong@12345"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid credentials")

		after, err := ts.StorageProvider.GetUserByEmail(ctx, email)
		require.NoError(t, err)
		assert.Equal(t, *before.Password, *after.Password, "login must not rewrite a stored hash")
	}

	unknown := "nobody_" + uuid.NewString()[:8] + "@authorizer.dev"
	_, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &unknown, Password: "Password@123"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid credentials")
}
