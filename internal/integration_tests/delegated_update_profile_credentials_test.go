package integration_tests

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	authorizerv1 "github.com/authorizerdev/authorizer/gen/go/authorizer/v1"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
)

// TestDelegatedUpdateProfileRefusesCredentialChanges pins GHSA-x74r-v2fv-4cg6:
// a delegated token holding authorizer:profile:write may edit descriptive
// profile fields, but never password, email, phone number or MFA. Each of
// those let an agent convert a 5-minute delegation into a permanent
// first-party login as the user.
func TestDelegatedUpdateProfileRefusesCredentialChanges(t *testing.T) {
	cfg := getTestConfig()
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)

	email := "deleg_cred_" + uuid.NewString() + "@authorizer.dev"
	pw := "Password@123"
	su, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{
		Email: &email, Password: pw, ConfirmPassword: pw,
		Scope: []string{"openid", "email", "profile", delegatedProfileWriteScope},
	})
	require.NoError(t, err)
	delegated := exchangeForProfileWriteToken(t, ts, *su.AccessToken)

	refused := map[string]string{
		"new_password": `new_password: "Agent@Pwned123", confirm_new_password: "Agent@Pwned123"`,
		"old+new":      `old_password: "Password@123", new_password: "Agent@Pwned123", confirm_new_password: "Agent@Pwned123"`,
		"email":        `email: "attacker_` + uuid.NewString() + `@evil.dev"`,
		"phone_number": `phone_number: "+15555550123"`,
		"mfa":          `is_multi_factor_auth_enabled: false`,
	}
	for name, args := range refused {
		t.Run("graphql refuses "+name, func(t *testing.T) {
			out := graphqlAs(t, ts, delegated, `mutation { update_profile(params: {`+args+`}) { message } }`)
			assert.Contains(t, out, "delegated token may not change", out)
		})
	}

	u, err := ts.StorageProvider.GetUserByID(context.Background(), su.User.ID)
	require.NoError(t, err)
	assert.Equal(t, email, refs.StringValue(u.Email), "email must be unchanged")
	assert.Nil(t, u.PhoneNumber, "phone must be unchanged")

	t.Run("graphql still allows descriptive fields", func(t *testing.T) {
		out := graphqlAs(t, ts, delegated, `mutation { update_profile(params: {given_name: "set-by-agent"}) { message } }`)
		assert.Contains(t, out, "Profile details updated successfully", out)
	})

	t.Run("grpc refuses a credential change", func(t *testing.T) {
		c := publicClientForSetup(t, ts)
		dctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs(
			"authorization", "Bearer "+delegated,
			"x-authorizer-url", testAuthorizerHost(ts),
		))
		np := "Agent@Pwned123"
		_, err := c.UpdateProfile(dctx, &authorizerv1.UpdateProfileRequest{NewPassword: np, ConfirmNewPassword: np})
		require.Error(t, err)
		assert.Equal(t, codes.PermissionDenied, status.Code(err), err)

		gn := "set-by-agent-grpc"
		_, err = c.UpdateProfile(dctx, &authorizerv1.UpdateProfileRequest{GivenName: gn})
		assert.NoError(t, err, "descriptive fields stay editable over gRPC")
	})

	t.Run("first-party token is unaffected", func(t *testing.T) {
		out := graphqlAs(t, ts, *su.AccessToken, `mutation { update_profile(params: {old_password: "Password@123", new_password: "Changed@123", confirm_new_password: "Changed@123"}) { message } }`)
		assert.Contains(t, out, "Profile details updated successfully", out)
	})

}
