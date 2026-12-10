package integration_tests

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// TestOrgAdminEnrolmentIsBoundToVerifiedDomains: an org-admin may only add an
// existing account it already controls (verified email in one of the org's
// verified domains), and an org's SCIM connection may only change the email of,
// or globally deactivate, an account the org manages.
func TestOrgAdminEnrolmentIsBoundToVerifiedDomains(t *testing.T) {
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
	asAnon := func() {
		clearCookies(ts)
		ts.GinContext.Request.Header.Del("Authorization")
	}
	signupAt := func(domain string) (string, string, string) {
		asAnon()
		email := "u_" + uuid.NewString() + "@" + domain
		pw := "Password@123"
		res, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: pw, ConfirmPassword: pw})
		require.NoError(t, err)
		require.True(t, res.User.EmailVerified, "test config verifies email at signup")
		return res.User.ID, *res.AccessToken, email
	}

	// Org A with an org-admin and a verified domain.
	domainA := "orga-" + uuid.NewString() + ".test"
	asSuperAdmin()
	orgA, err := ts.GraphQLProvider.CreateOrganization(ctx, &model.CreateOrganizationRequest{Name: "enrol-a-" + uuid.NewString()})
	require.NoError(t, err)
	_, err = ts.GraphQLProvider.AddVerifiedOrgDomain(ctx, &model.AddVerifiedOrgDomainRequest{OrgID: orgA.ID, Domain: domainA})
	require.NoError(t, err)
	adminID, adminTok, _ := signupAt("authorizer.test")
	asSuperAdmin()
	_, err = ts.GraphQLProvider.AddOrgMember(ctx, &model.AddOrgMemberRequest{OrgID: orgA.ID, UserID: adminID, Roles: []string{constants.OrgRoleAdmin}})
	require.NoError(t, err)
	asUser(adminTok)
	ep, err := ts.GraphQLProvider.CreateScimEndpoint(ctx, &model.CreateScimEndpointRequest{OrgID: orgA.ID})
	require.NoError(t, err)

	t.Run("org-admin cannot enrol an unrelated account, so SCIM cannot take it over", func(t *testing.T) {
		victimID, _, victimEmail := signupAt("authorizer.test")
		asUser(adminTok)
		_, err := ts.GraphQLProvider.AddOrgMember(ctx, &model.AddOrgMemberRequest{OrgID: orgA.ID, UserID: victimID})
		require.Error(t, err)

		attackerMail := "attacker-" + uuid.NewString() + "@evil.test"
		resp, _ := scimDo(t, base, http.MethodPatch, "/scim/v2/Users/"+victimID, ep.Token, map[string]any{
			"Operations": []map[string]any{{"op": "replace", "path": "userName", "value": attackerMail}},
		})
		assert.Equal(t, http.StatusNotFound, resp.StatusCode, "the victim is not a member of org A")
		resp, _ = scimDo(t, base, http.MethodPatch, "/scim/v2/Users/"+victimID, ep.Token, map[string]any{
			"Operations": []map[string]any{{"op": "replace", "path": "active", "value": false}},
		})
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)

		u, err := ts.StorageProvider.GetUserByID(ctx, victimID)
		require.NoError(t, err)
		assert.Equal(t, victimEmail, refs.StringValue(u.Email))
		assert.True(t, u.IsActive)
		assert.Nil(t, u.RevokedTimestamp)
	})

	t.Run("refusal is indistinguishable from an unknown user id", func(t *testing.T) {
		victimID, _, _ := signupAt("authorizer.test")
		asUser(adminTok)
		_, refusedErr := ts.GraphQLProvider.AddOrgMember(ctx, &model.AddOrgMemberRequest{OrgID: orgA.ID, UserID: victimID})
		require.Error(t, refusedErr)
		_, unknownErr := ts.GraphQLProvider.AddOrgMember(ctx, &model.AddOrgMemberRequest{OrgID: orgA.ID, UserID: uuid.NewString()})
		require.Error(t, unknownErr)
		assert.Equal(t, unknownErr.Error(), refusedErr.Error())
	})

	t.Run("org-admin can enrol a verified account in the org's verified domain", func(t *testing.T) {
		userID, _, _ := signupAt(domainA)
		asUser(adminTok)
		m, err := ts.GraphQLProvider.AddOrgMember(ctx, &model.AddOrgMemberRequest{OrgID: orgA.ID, UserID: userID})
		require.NoError(t, err)
		assert.Equal(t, userID, m.UserID)

		// Re-adding is still reported as a duplicate.
		_, err = ts.GraphQLProvider.AddOrgMember(ctx, &model.AddOrgMemberRequest{OrgID: orgA.ID, UserID: userID})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already a member")
	})

	t.Run("domain match is exact and case-insensitive", func(t *testing.T) {
		upperID, _, _ := signupAt(domainA)
		u, err := ts.StorageProvider.GetUserByID(ctx, upperID)
		require.NoError(t, err)
		up := "MiXeD_" + uuid.NewString() + "@" + "ORGA" + domainA[len("orga"):]
		u.Email = &up
		_, err = ts.StorageProvider.UpdateUser(ctx, u)
		require.NoError(t, err)
		asUser(adminTok)
		_, err = ts.GraphQLProvider.AddOrgMember(ctx, &model.AddOrgMemberRequest{OrgID: orgA.ID, UserID: upperID})
		require.NoError(t, err)

		subID, _, _ := signupAt("sub." + domainA)
		asUser(adminTok)
		_, err = ts.GraphQLProvider.AddOrgMember(ctx, &model.AddOrgMemberRequest{OrgID: orgA.ID, UserID: subID})
		require.Error(t, err, "a subdomain of a verified domain is not the verified domain")
	})

	t.Run("org-admin cannot enrol an unverified account even in the org's domain", func(t *testing.T) {
		email := "unverified_" + uuid.NewString() + "@" + domainA
		now := time.Now().Unix()
		u, err := ts.StorageProvider.AddUser(ctx, &schemas.User{
			ID: uuid.NewString(), Email: &email, SignupMethods: constants.AuthRecipeMethodBasicAuth,
			IsActive: true, CreatedAt: now, UpdatedAt: now,
		})
		require.NoError(t, err)
		require.Nil(t, u.EmailVerifiedAt)
		asUser(adminTok)
		_, err = ts.GraphQLProvider.AddOrgMember(ctx, &model.AddOrgMemberRequest{OrgID: orgA.ID, UserID: u.ID})
		require.Error(t, err)
	})

	t.Run("another org's verified domain does not qualify", func(t *testing.T) {
		domainB := "orgb-" + uuid.NewString() + ".test"
		asSuperAdmin()
		orgB, err := ts.GraphQLProvider.CreateOrganization(ctx, &model.CreateOrganizationRequest{Name: "enrol-b-" + uuid.NewString()})
		require.NoError(t, err)
		_, err = ts.GraphQLProvider.AddVerifiedOrgDomain(ctx, &model.AddVerifiedOrgDomainRequest{OrgID: orgB.ID, Domain: domainB})
		require.NoError(t, err)
		userID, _, _ := signupAt(domainB)
		asUser(adminTok)
		_, err = ts.GraphQLProvider.AddOrgMember(ctx, &model.AddOrgMemberRequest{OrgID: orgA.ID, UserID: userID})
		require.Error(t, err)
	})

	t.Run("super-admin can still add anyone, but SCIM cannot rewrite or take down that account", func(t *testing.T) {
		userID, _, email := signupAt("authorizer.test")
		asSuperAdmin()
		_, err := ts.GraphQLProvider.AddOrgMember(ctx, &model.AddOrgMemberRequest{OrgID: orgA.ID, UserID: userID})
		require.NoError(t, err)

		resp, body := scimDo(t, base, http.MethodPatch, "/scim/v2/Users/"+userID, ep.Token, map[string]any{
			"Operations": []map[string]any{{"op": "replace", "path": "userName", "value": "x-" + uuid.NewString() + "@evil.test"}},
		})
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		assert.Equal(t, "mutability", body["scimType"])

		resp, _ = scimDo(t, base, http.MethodPatch, "/scim/v2/Users/"+userID, ep.Token, map[string]any{
			"Operations": []map[string]any{{"op": "replace", "path": "active", "value": false}},
		})
		assert.Equal(t, http.StatusOK, resp.StatusCode, "the org may still end its own membership")
		u, err := ts.StorageProvider.GetUserByID(ctx, userID)
		require.NoError(t, err)
		assert.Equal(t, email, refs.StringValue(u.Email))
		assert.True(t, u.IsActive, "but not take the account down globally")
		assert.Nil(t, u.RevokedTimestamp)
		m, err := ts.StorageProvider.GetOrgMembership(ctx, orgA.ID, userID)
		require.NoError(t, err)
		assert.False(t, m.Active())
	})

	t.Run("SCIM-provisioned account: its org can still change the email and deactivate it", func(t *testing.T) {
		resp, body := scimDo(t, base, http.MethodPost, "/scim/v2/Users", ep.Token, map[string]any{
			"userName": "scim-" + uuid.NewString() + "@" + domainA, "active": true,
		})
		require.Equal(t, http.StatusCreated, resp.StatusCode)
		id := body["id"].(string)
		// Mark it verified so the test can show an org-created account keeps its
		// verification state across an email change (unchanged behaviour).
		created, err := ts.StorageProvider.GetUserByID(ctx, id)
		require.NoError(t, err)
		verifiedAt := time.Now().Unix()
		created.EmailVerifiedAt = &verifiedAt
		_, err = ts.StorageProvider.UpdateUser(ctx, created)
		require.NoError(t, err)
		newMail := "moved-" + uuid.NewString() + "@elsewhere.test"
		resp, _ = scimDo(t, base, http.MethodPatch, "/scim/v2/Users/"+id, ep.Token, map[string]any{
			"Operations": []map[string]any{{"op": "replace", "path": "userName", "value": newMail}},
		})
		require.Equal(t, http.StatusOK, resp.StatusCode)
		u, err := ts.StorageProvider.GetUserByID(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, newMail, refs.StringValue(u.Email))
		assert.NotNil(t, u.EmailVerifiedAt, "an account the org created keeps its verification state")

		resp, _ = scimDo(t, base, http.MethodPatch, "/scim/v2/Users/"+id, ep.Token, map[string]any{
			"Operations": []map[string]any{{"op": "replace", "path": "active", "value": false}},
		})
		require.Equal(t, http.StatusOK, resp.StatusCode)
		u, err = ts.StorageProvider.GetUserByID(ctx, id)
		require.NoError(t, err)
		assert.False(t, u.IsActive)
		assert.NotNil(t, u.RevokedTimestamp)
	})

	t.Run("in-domain account enrolled by an org-admin: moving it outside the org's domains clears verification", func(t *testing.T) {
		userID, _, _ := signupAt(domainA)
		asUser(adminTok)
		_, err := ts.GraphQLProvider.AddOrgMember(ctx, &model.AddOrgMemberRequest{OrgID: orgA.ID, UserID: userID})
		require.NoError(t, err)

		newMail := "out-" + uuid.NewString() + "@elsewhere.test"
		resp, _ := scimDo(t, base, http.MethodPatch, "/scim/v2/Users/"+userID, ep.Token, map[string]any{
			"Operations": []map[string]any{{"op": "replace", "path": "userName", "value": newMail}},
		})
		require.Equal(t, http.StatusOK, resp.StatusCode)
		u, err := ts.StorageProvider.GetUserByID(ctx, userID)
		require.NoError(t, err)
		assert.Equal(t, newMail, refs.StringValue(u.Email))
		assert.Nil(t, u.EmailVerifiedAt, "the org vouched for the address only through its verified domain")
	})

	t.Run("in-domain account enrolled by an org-admin: email change keeps verification inside the domain and revokes sessions", func(t *testing.T) {
		userID, userTok, _ := signupAt(domainA)
		asUser(adminTok)
		_, err := ts.GraphQLProvider.AddOrgMember(ctx, &model.AddOrgMemberRequest{OrgID: orgA.ID, UserID: userID})
		require.NoError(t, err)

		asUser(userTok)
		_, err = ts.GraphQLProvider.Profile(ctx)
		require.NoError(t, err, "session valid before the change")

		newMail := "renamed-" + uuid.NewString() + "@" + domainA
		resp, _ := scimDo(t, base, http.MethodPatch, "/scim/v2/Users/"+userID, ep.Token, map[string]any{
			"Operations": []map[string]any{{"op": "replace", "path": "userName", "value": newMail}},
		})
		require.Equal(t, http.StatusOK, resp.StatusCode)
		u, err := ts.StorageProvider.GetUserByID(ctx, userID)
		require.NoError(t, err)
		assert.Equal(t, newMail, refs.StringValue(u.Email))
		assert.NotNil(t, u.EmailVerifiedAt)

		asUser(userTok)
		_, err = ts.GraphQLProvider.Profile(ctx)
		assert.Error(t, err, "sessions issued before the email change must be revoked")
	})
}
