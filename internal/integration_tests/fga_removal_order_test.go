package integration_tests

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/authorization/engine"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/service/scim"
)

func (h *removeMemberHarness) asSuperAdmin() {
	clearCookies(h.ts)
	h.ts.GinContext.Request.Header.Del("Authorization")
	setAdminCookie(h.t, h.ts)
}

// TestDeleteUserRetryAfterFailedPurge: when revoking a user's FGA grants
// fails, the delete fails and leaves the account in place, so a retry
// finishes it. The account used to be deleted first and the failure only
// logged: the grants outlived it and a retry found no user.
func TestDeleteUserRetryAfterFailedPurge(t *testing.T) {
	h := newRemoveMemberHarness(t)
	docs := h.grant(3)

	h.flaky.failDeletes.Store(1)
	h.asSuperAdmin()
	_, err := h.ts.GraphQLProvider.DeleteUser(h.ctx, &model.DeleteUserRequest{ID: h.memberID})
	require.Error(t, err, "a failed revocation must be reported")
	_, err = h.ts.StorageProvider.GetUserByID(h.ctx, h.memberID)
	require.NoError(t, err, "the account is kept, so the delete can be retried")

	_, err = h.ts.GraphQLProvider.DeleteUser(h.ctx, &model.DeleteUserRequest{ID: h.memberID})
	require.NoError(t, err, "the retry must succeed")
	_, err = h.ts.StorageProvider.GetUserByID(h.ctx, h.memberID)
	require.Error(t, err, "account deleted")
	for _, d := range docs {
		assert.False(t, h.canView(d), "grant on %s must be revoked", d)
	}
}

// orgGrants writes the grants an organization's deletion must revoke, and one
// it must keep: a grant on an org document, membership of an org group, the
// org group's grant on a global document, and a grant in another org.
func orgGrants(t *testing.T, h *removeMemberHarness) (revoked []engine.TupleKey, global string, kept engine.TupleKey) {
	member := "user:" + h.memberID
	group := "group:" + h.orgID + "/g1"
	global = "document:global-" + uuid.NewString()
	revoked = []engine.TupleKey{
		{User: member, Relation: "viewer", Object: "document:" + h.orgID + "/d1"},
		{User: member, Relation: "member", Object: group},
		{User: group + "#member", Relation: "viewer", Object: global},
	}
	kept = engine.TupleKey{User: member, Relation: "viewer", Object: "document:" + uuid.NewString() + "/d1"}
	require.NoError(t, h.eng.WriteTuples(h.ctx, append(append([]engine.TupleKey{}, revoked...), kept)))
	require.True(t, h.canView(global), "precondition: the org's group grants the global document")
	return revoked, global, kept
}

// TestDeleteOrganizationRevokesItsGrants: deleting an organization revokes
// every grant scoped to it, including what its groups were granted on objects
// outside it, and keeps other organizations' grants. Nothing revoked them
// before: members of a deleted org's groups kept everything those groups held.
func TestDeleteOrganizationRevokesItsGrants(t *testing.T) {
	h := newRemoveMemberHarness(t)
	revoked, global, kept := orgGrants(t, h)

	h.asSuperAdmin()
	_, err := h.ts.GraphQLProvider.DeleteOrganization(h.ctx, &model.OrganizationRequest{ID: h.orgID})
	require.NoError(t, err)

	for _, tk := range revoked {
		assert.False(t, stored(t, h.eng, tk), "%v must be revoked", tk)
	}
	assert.False(t, h.canView(global), "the deleted org's group must no longer grant the global document")
	assert.True(t, stored(t, h.eng, kept), "another org's grant must stay")
}

// TestDeleteOrganizationRetryAfterFailedPurge: when revoking the org's grants
// fails, the org is disabled at once and kept, so a retry finishes the delete.
func TestDeleteOrganizationRetryAfterFailedPurge(t *testing.T) {
	h := newRemoveMemberHarness(t)
	revoked, _, _ := orgGrants(t, h)

	h.flaky.failDeletes.Store(1)
	h.asSuperAdmin()
	_, err := h.ts.GraphQLProvider.DeleteOrganization(h.ctx, &model.OrganizationRequest{ID: h.orgID})
	require.Error(t, err, "a failed revocation must be reported")
	org, err := h.ts.StorageProvider.GetOrganizationByID(h.ctx, h.orgID)
	require.NoError(t, err, "the org is kept, so the delete can be retried")
	assert.False(t, org.Enabled, "but disabled at once")

	_, err = h.ts.GraphQLProvider.DeleteOrganization(h.ctx, &model.OrganizationRequest{ID: h.orgID})
	require.NoError(t, err, "the retry must succeed")
	_, err = h.ts.StorageProvider.GetOrganizationByID(h.ctx, h.orgID)
	require.Error(t, err, "org deleted")
	for _, tk := range revoked {
		assert.False(t, stored(t, h.eng, tk), "%v must be revoked", tk)
	}
}

// removalRacingEngine lets one write land only after `before` ran: the
// interleaving where a removal finishes between a SCIM group sync's
// membership check and its write.
type removalRacingEngine struct {
	engine.AuthorizationEngine
	before func()
	fired  atomic.Bool
}

func (e *removalRacingEngine) WriteTuples(ctx context.Context, tuples []engine.TupleKey) error {
	if e.fired.CompareAndSwap(false, true) {
		e.before()
	}
	return e.AuthorizationEngine.WriteTuples(ctx, tuples)
}

// TestSCIMGroupWriteRacingMemberRemoval: a SCIM group sync that checked the
// member was active, then wrote their grant just after RemoveOrgMember revoked
// everything, does not leave that grant behind. The sync re-checks after
// writing and undoes it.
func TestSCIMGroupWriteRacingMemberRemoval(t *testing.T) {
	h := newRemoveMemberHarness(t)
	h.asSuperAdmin()
	tok, err := h.ts.GraphQLProvider.CreateScimEndpoint(h.ctx, &model.CreateScimEndpointRequest{OrgID: h.orgID})
	require.NoError(t, err)

	racer := &removalRacingEngine{AuthorizationEngine: h.eng, before: func() {
		require.NoError(t, h.remove())
	}}
	base := bootSCIMServerFGA(t, h.ts, racer)

	resp, decoded := scimDo(t, base, http.MethodPost, "/scim/v2/Groups", tok.Token, map[string]any{
		"displayName": "Racers", "members": []map[string]any{{"value": h.memberID}},
	})
	require.Equal(t, http.StatusCreated, resp.StatusCode, "%v", decoded)
	groupID, _ := decoded["id"].(string)
	require.NotEmpty(t, groupID)
	require.True(t, racer.fired.Load(), "the removal must have run inside the sync")

	_, err = h.ts.StorageProvider.GetOrgMembership(h.ctx, h.orgID, h.memberID)
	require.Error(t, err, "precondition: the member was removed")
	assert.False(t, stored(t, h.eng, engine.TupleKey{
		User: "user:" + h.memberID, Relation: "member", Object: "group:" + h.orgID + "/" + groupID,
	}), "a removed member must not keep the group grant written during their removal")
}

// TestSCIMGroupWriteRacingOrgDeletion: the same race against
// DeleteOrganization, stopped after its first two steps (disable the org,
// revoke its grants), while the memberships still exist and are active. The
// sync's re-check finds the org disabled and undoes the grant it wrote after
// the revocation.
func TestSCIMGroupWriteRacingOrgDeletion(t *testing.T) {
	h := newRemoveMemberHarness(t)
	h.asSuperAdmin()
	tok, err := h.ts.GraphQLProvider.CreateScimEndpoint(h.ctx, &model.CreateScimEndpointRequest{OrgID: h.orgID})
	require.NoError(t, err)

	racer := &removalRacingEngine{AuthorizationEngine: h.eng, before: func() {
		org, err := h.ts.StorageProvider.GetOrganizationByID(h.ctx, h.orgID)
		require.NoError(t, err)
		org.Enabled = false
		_, err = h.ts.StorageProvider.UpdateOrganization(h.ctx, org)
		require.NoError(t, err)
		require.NoError(t, scim.PurgeOrgFgaTuples(h.ctx, h.eng, nil, h.orgID))
	}}
	base := bootSCIMServerFGA(t, h.ts, racer)

	resp, decoded := scimDo(t, base, http.MethodPost, "/scim/v2/Groups", tok.Token, map[string]any{
		"displayName": "Racers", "members": []map[string]any{{"value": h.memberID}},
	})
	require.Equal(t, http.StatusCreated, resp.StatusCode, "%v", decoded)
	groupID, _ := decoded["id"].(string)
	require.NotEmpty(t, groupID)
	require.True(t, racer.fired.Load(), "the deletion must have run inside the sync")
	m, err := h.ts.StorageProvider.GetOrgMembership(h.ctx, h.orgID, h.memberID)
	require.NoError(t, err)
	require.True(t, m.Active(), "precondition: only the org check can catch this")

	assert.False(t, stored(t, h.eng, engine.TupleKey{
		User: "user:" + h.memberID, Relation: "member", Object: "group:" + h.orgID + "/" + groupID,
	}), "a disabled organization's group must not keep a grant written during its deletion")
}
