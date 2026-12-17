package integration_tests

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// TestOrgAdminActionsAttributedInAudit: an org-admin's actions on the admin
// surface are recorded with that user's id and email; a super-admin's are
// recorded exactly as before (admin, no actor id).
func TestOrgAdminActionsAttributedInAudit(t *testing.T) {
	cfg := getTestConfig()
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)

	asSuperAdmin := func() {
		clearCookies(ts)
		ts.GinContext.Request.Header.Del("Authorization")
		setAdminCookie(t, ts)
	}
	asUser := func(tok string) {
		clearCookies(ts)
		ts.GinContext.Request.Header.Set("Authorization", "Bearer "+tok)
	}
	findRow := func(action, resourceID string) *schemas.AuditLog {
		var row *schemas.AuditLog
		require.Eventually(t, func() bool {
			logs, _, err := ts.StorageProvider.ListAuditLogs(ctx, &model.Pagination{Limit: 10, Page: 1}, map[string]interface{}{
				"action": action, "resource_id": resourceID,
			})
			if err != nil || len(logs) == 0 {
				return false
			}
			row = logs[0]
			return true
		}, 5*time.Second, 50*time.Millisecond)
		return row
	}

	domain := "aud-" + uuid.NewString() + ".test"
	asSuperAdmin()
	org, err := ts.GraphQLProvider.CreateOrganization(ctx, &model.CreateOrganizationRequest{Name: "aud-" + uuid.NewString()})
	require.NoError(t, err)
	_, err = ts.GraphQLProvider.AddVerifiedOrgDomain(ctx, &model.AddVerifiedOrgDomainRequest{OrgID: org.ID, Domain: domain})
	require.NoError(t, err)

	signup := func(emailDomain string) (string, string, string) {
		clearCookies(ts)
		ts.GinContext.Request.Header.Del("Authorization")
		email := "aud_" + uuid.NewString() + "@" + emailDomain
		pw := "Password@123"
		res, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: pw, ConfirmPassword: pw})
		require.NoError(t, err)
		return res.User.ID, *res.AccessToken, email
	}
	adminID, adminTok, adminEmail := signup("authorizer.test")
	otherID, _, _ := signup(domain)

	asSuperAdmin()
	saMember, err := ts.GraphQLProvider.AddOrgMember(ctx, &model.AddOrgMemberRequest{OrgID: org.ID, UserID: adminID, Roles: []string{constants.OrgRoleAdmin}})
	require.NoError(t, err)

	asUser(adminTok)
	m, err := ts.GraphQLProvider.AddOrgMember(ctx, &model.AddOrgMemberRequest{OrgID: org.ID, UserID: otherID})
	require.NoError(t, err)
	ep, err := ts.GraphQLProvider.CreateScimEndpoint(ctx, &model.CreateScimEndpointRequest{OrgID: org.ID})
	require.NoError(t, err)
	_, err = ts.GraphQLProvider.RemoveOrgMember(ctx, &model.RemoveOrgMemberRequest{OrgID: org.ID, UserID: otherID})
	require.NoError(t, err)
	// A failed org-admin action is attributed as well.
	_, err = ts.GraphQLProvider.AddOrgMember(ctx, &model.AddOrgMemberRequest{OrgID: org.ID, UserID: adminID})
	require.Error(t, err)

	for _, row := range []*schemas.AuditLog{
		findRow(constants.AuditOrgMemberAddedEvent, m.ID),
		findRow(constants.AuditScimEndpointCreatedEvent, ep.ScimEndpoint.ID),
		findRow(constants.AuditOrgMemberRemovedEvent, m.ID),
		findRow(constants.AuditOrgMemberAddFailedEvent, org.ID),
	} {
		assert.Equal(t, constants.AuditActorTypeAdmin, row.ActorType, row.Action)
		assert.Equal(t, adminID, row.ActorID, "org-admin actions must be attributed to the org-admin user (%s)", row.Action)
		assert.Equal(t, adminEmail, row.ActorEmail, row.Action)
	}

	// Super-admin attribution is unchanged.
	sa := findRow(constants.AuditOrgMemberAddedEvent, saMember.ID)
	assert.Equal(t, constants.AuditActorTypeAdmin, sa.ActorType)
	assert.Empty(t, sa.ActorID)
	assert.Empty(t, sa.ActorEmail)
	created := findRow(constants.AuditOrganizationCreatedEvent, org.ID)
	assert.Empty(t, created.ActorID)
}
