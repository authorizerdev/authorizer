package integration_tests

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
)

// TestDisabledOrgSuspendsSCIMAndOrgAdmin: disabling an organization stops its
// SCIM token and its org-admins' authority; the super-admin can still manage
// the org and re-enabling it restores both.
func TestDisabledOrgSuspendsSCIMAndOrgAdmin(t *testing.T) {
	cfg := getTestConfig()
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)
	base := bootSCIMServer(t, ts)

	asSuperAdmin := func() {
		clearCookies(ts)
		ts.GinContext.Request.Header.Del("Authorization")
		setAdminCookie(t, ts)
	}
	asUser := func(tok string) {
		clearCookies(ts)
		ts.GinContext.Request.Header.Set("Authorization", "Bearer "+tok)
	}

	asSuperAdmin()
	org, err := ts.GraphQLProvider.CreateOrganization(ctx, &model.CreateOrganizationRequest{Name: "dis-" + uuid.NewString()})
	require.NoError(t, err)
	ep, err := ts.GraphQLProvider.CreateScimEndpoint(ctx, &model.CreateScimEndpointRequest{OrgID: org.ID})
	require.NoError(t, err)

	clearCookies(ts)
	email := "orgadm_" + uuid.NewString() + "@authorizer.test"
	pw := "Password@123"
	su, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: pw, ConfirmPassword: pw})
	require.NoError(t, err)
	asSuperAdmin()
	_, err = ts.GraphQLProvider.AddOrgMember(ctx, &model.AddOrgMemberRequest{OrgID: org.ID, UserID: su.User.ID, Roles: []string{constants.OrgRoleAdmin}})
	require.NoError(t, err)

	scimCreate := func() int {
		resp, _ := scimDo(t, base, http.MethodPost, "/scim/v2/Users", ep.Token, map[string]any{
			"userName": "u-" + uuid.NewString() + "@authorizer.test", "active": true,
		})
		return resp.StatusCode
	}
	scimRead := func() int {
		resp, _ := scimDo(t, base, http.MethodGet, "/scim/v2/Users?filter="+`userName%20eq%20%22nobody%40authorizer.test%22`, ep.Token, nil)
		return resp.StatusCode
	}

	// Enabled: both work.
	require.Equal(t, http.StatusCreated, scimCreate())
	asUser(*su.AccessToken)
	_, err = ts.GraphQLProvider.ScimEndpoint(ctx, &model.ScimEndpointRequest{OrgID: org.ID})
	require.NoError(t, err)

	// Super-admin suspends the org.
	asSuperAdmin()
	_, err = ts.GraphQLProvider.UpdateOrganization(ctx, &model.UpdateOrganizationRequest{ID: org.ID, Enabled: refs.NewBoolRef(false)})
	require.NoError(t, err)

	assert.Equal(t, http.StatusUnauthorized, scimCreate(), "a disabled org's SCIM token must stop working")
	assert.Equal(t, http.StatusUnauthorized, scimRead(), "reads too")

	asUser(*su.AccessToken)
	_, rotErr := ts.GraphQLProvider.RotateScimToken(ctx, &model.ScimEndpointRequest{OrgID: org.ID})
	assert.Error(t, rotErr, "a disabled org's org-admin must lose admin authority")
	_, err = ts.GraphQLProvider.Organization(ctx, &model.OrganizationRequest{ID: org.ID})
	assert.Error(t, err)
	_, err = ts.GraphQLProvider.OrgMembers(ctx, &model.ListOrgMembersRequest{OrgID: org.ID})
	assert.Error(t, err)

	// The super-admin still manages the disabled org.
	asSuperAdmin()
	_, err = ts.GraphQLProvider.Organization(ctx, &model.OrganizationRequest{ID: org.ID})
	require.NoError(t, err)
	_, err = ts.GraphQLProvider.OrgMembers(ctx, &model.ListOrgMembersRequest{OrgID: org.ID})
	require.NoError(t, err)

	// Re-enabling restores both.
	_, err = ts.GraphQLProvider.UpdateOrganization(ctx, &model.UpdateOrganizationRequest{ID: org.ID, Enabled: refs.NewBoolRef(true)})
	require.NoError(t, err)
	assert.Equal(t, http.StatusCreated, scimCreate())
	asUser(*su.AccessToken)
	_, err = ts.GraphQLProvider.RotateScimToken(ctx, &model.ScimEndpointRequest{OrgID: org.ID})
	assert.NoError(t, err)
}
