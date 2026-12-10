package integration_tests

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/authorization/engine"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
)

const removeMemberFGAModel = `model
  schema 1.1
type user
type group
  relations
    define member: [user, group#member]
type document
  relations
    define viewer: [user, group#member]
`

// TestRemoveOrgMemberRevokesOrgFGAGrants: removing a member through the admin
// surface drops the org's FGA grants for that user — the same cleanup SCIM
// deprovisioning performs — and nothing else.
func TestRemoveOrgMemberRevokesOrgFGAGrants(t *testing.T) {
	cfg := getTestConfig()
	ts, eng := initFGATestSetup(t, cfg)
	_, err := eng.WriteModel(context.Background(), removeMemberFGAModel)
	require.NoError(t, err)
	_, ctx := createContext(ts)

	signup := func() (string, string) {
		clearCookies(ts)
		ts.GinContext.Request.Header.Del("Authorization")
		email := "rm_" + uuid.NewString() + "@authorizer.test"
		pw := "Password@123"
		res, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: pw, ConfirmPassword: pw})
		require.NoError(t, err)
		return res.User.ID, *res.AccessToken
	}
	asSuperAdmin := func() {
		clearCookies(ts)
		ts.GinContext.Request.Header.Del("Authorization")
		setAdminCookie(t, ts)
	}
	asUser := func(tok string) {
		clearCookies(ts)
		ts.GinContext.Request.Header.Set("Authorization", "Bearer "+tok)
	}
	newOrg := func() string {
		asSuperAdmin()
		org, err := ts.GraphQLProvider.CreateOrganization(ctx, &model.CreateOrganizationRequest{Name: "rm-" + uuid.NewString()})
		require.NoError(t, err)
		return org.ID
	}
	addMember := func(orgID, userID string, roles ...string) {
		asSuperAdmin()
		_, err := ts.GraphQLProvider.AddOrgMember(ctx, &model.AddOrgMemberRequest{OrgID: orgID, UserID: userID, Roles: roles})
		require.NoError(t, err)
	}
	check := func(user, rel, obj string) bool {
		ok, err := eng.Check(ctx, user, rel, obj)
		require.NoError(t, err)
		return ok
	}

	orgID := newOrg()
	otherOrgID := newOrg()
	adminID, adminTok := signup()
	memberID, memberTok := signup()
	bystanderID, _ := signup()
	addMember(orgID, adminID, constants.OrgRoleAdmin)
	addMember(orgID, memberID)
	addMember(orgID, bystanderID)
	addMember(otherOrgID, memberID)

	group := "group:" + orgID + "/eng"
	doc := "document:" + orgID + "/secret-roadmap"
	directDoc := "document:" + orgID + "/direct"
	otherDoc := "document:" + otherOrgID + "/plan"
	globalDoc := "document:global-handbook"
	require.NoError(t, eng.WriteTuples(ctx, []engine.TupleKey{
		{User: "user:" + memberID, Relation: "member", Object: group},
		{User: "user:" + bystanderID, Relation: "member", Object: group},
		{User: group + "#member", Relation: "viewer", Object: doc},
		{User: "user:" + memberID, Relation: "viewer", Object: directDoc},
		{User: "user:" + memberID, Relation: "viewer", Object: otherDoc},
		{User: "user:" + memberID, Relation: "viewer", Object: globalDoc},
	}))
	require.True(t, check("user:"+memberID, "viewer", doc))

	// The org-admin offboards the member.
	asUser(adminTok)
	_, err = ts.GraphQLProvider.RemoveOrgMember(ctx, &model.RemoveOrgMemberRequest{OrgID: orgID, UserID: memberID})
	require.NoError(t, err)
	_, mErr := ts.StorageProvider.GetOrgMembership(ctx, orgID, memberID)
	require.Error(t, mErr, "membership row gone")

	assert.False(t, check("user:"+memberID, "viewer", doc), "a removed member must lose the org's group grants")
	assert.False(t, check("user:"+memberID, "viewer", directDoc), "and its direct grants")
	asUser(memberTok)
	cp, err := ts.GraphQLProvider.CheckPermissions(ctx, &model.CheckPermissionsInput{Checks: []*model.PermissionCheckInput{{Relation: "viewer", Object: doc}}})
	require.NoError(t, err)
	assert.False(t, cp.Results[0].Allowed)

	// Untouched: other orgs' grants, global grants, and other users' grants.
	assert.True(t, check("user:"+memberID, "viewer", otherDoc), "another org's grant is not this org's to revoke")
	assert.True(t, check("user:"+memberID, "viewer", globalDoc), "a global grant is left alone")
	assert.True(t, check("user:"+bystanderID, "viewer", doc), "other members keep their grants")

	t.Run("member with no grants is removed cleanly", func(t *testing.T) {
		plainID, _ := signup()
		addMember(orgID, plainID)
		asUser(adminTok)
		_, err := ts.GraphQLProvider.RemoveOrgMember(ctx, &model.RemoveOrgMemberRequest{OrgID: orgID, UserID: plainID})
		require.NoError(t, err)
	})

	t.Run("last-admin guard still refuses before anything is purged", func(t *testing.T) {
		adminDoc := "document:" + orgID + "/admin-only"
		require.NoError(t, eng.WriteTuples(ctx, []engine.TupleKey{{User: "user:" + adminID, Relation: "viewer", Object: adminDoc}}))
		asUser(adminTok)
		_, err := ts.GraphQLProvider.RemoveOrgMember(ctx, &model.RemoveOrgMemberRequest{OrgID: orgID, UserID: adminID})
		require.Error(t, err)
		assert.True(t, check("user:"+adminID, "viewer", adminDoc))
	})

	t.Run("super-admin removal purges too", func(t *testing.T) {
		u, _ := signup()
		addMember(orgID, u)
		d := "document:" + orgID + "/sa"
		require.NoError(t, eng.WriteTuples(ctx, []engine.TupleKey{{User: "user:" + u, Relation: "viewer", Object: d}}))
		asSuperAdmin()
		_, err := ts.GraphQLProvider.RemoveOrgMember(ctx, &model.RemoveOrgMemberRequest{OrgID: orgID, UserID: u})
		require.NoError(t, err)
		assert.False(t, check("user:"+u, "viewer", d))
	})
}
