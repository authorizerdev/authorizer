package integration_tests

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/authorization/engine"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/service/scim"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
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
	// failWritesAfter, when positive, fails every write after that many.
	failWritesAfter int32
	writes          atomic.Int32
}

func (e *removalRacingEngine) WriteTuples(ctx context.Context, tuples []engine.TupleKey) error {
	if n := e.writes.Add(1); e.failWritesAfter > 0 && n > e.failWritesAfter {
		return errors.New("fga datastore unavailable")
	}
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

// TestRemoveOrgMemberWhenARacingSyncAlreadyUndidAGrant: when a SCIM sync's
// undo deletes a grant between the removal's read and its delete, the removal
// still succeeds and revokes the rest. Both sides delete that grant, and
// OpenFGA refused the second delete of a missing tuple, failing the removal.
func TestRemoveOrgMemberWhenARacingSyncAlreadyUndidAGrant(t *testing.T) {
	h := newRemoveMemberHarness(t)
	docs := h.grant(3)
	h.flaky.beforeRevoke = func() {
		// The racing sync's undo, landing first.
		require.NoError(t, h.eng.DeleteTuples(h.ctx, []engine.TupleKey{{User: "user:" + h.memberID, Relation: "viewer", Object: docs[0]}}))
	}

	require.NoError(t, h.remove())
	for _, d := range docs {
		assert.False(t, h.canView(d), "grant on %s must be revoked", d)
	}
}

// TestSCIMGroupSyncUndoesGrantsAfterAPartialWriteFailure: a sync whose later
// write batch fails still re-checks the batches that landed and undoes the
// grant of a member removed meanwhile. It used to return on the write error
// without re-checking, and the IdP's retry could not find the grant again.
func TestSCIMGroupSyncUndoesGrantsAfterAPartialWriteFailure(t *testing.T) {
	h := newRemoveMemberHarness(t)
	h.asSuperAdmin()
	tok, err := h.ts.GraphQLProvider.CreateScimEndpoint(h.ctx, &model.CreateScimEndpointRequest{OrgID: h.orgID})
	require.NoError(t, err)

	// The member first, then enough others for a second write batch.
	members := []map[string]any{{"value": h.memberID}}
	for i := 0; i < engine.MaxTuplesPerWrite; i++ {
		u, err := h.ts.StorageProvider.AddUser(h.ctx, &schemas.User{Email: refs.NewStringRef(fmt.Sprintf("pw-%d-%s@authorizer.test", i, uuid.NewString()))})
		require.NoError(t, err)
		_, err = h.ts.StorageProvider.AddOrgMembership(h.ctx, &schemas.OrgMembership{OrgID: h.orgID, UserID: u.ID})
		require.NoError(t, err)
		members = append(members, map[string]any{"value": u.ID})
	}
	resp, decoded := scimDo(t, base0(t, h, nil), http.MethodPost, "/scim/v2/Groups", tok.Token, map[string]any{"displayName": "Partial"})
	require.Equal(t, http.StatusCreated, resp.StatusCode, "%v", decoded)
	groupID, _ := decoded["id"].(string)

	racer := &removalRacingEngine{AuthorizationEngine: h.eng, failWritesAfter: 1, before: func() {
		require.NoError(t, h.remove())
	}}
	resp, _ = scimDo(t, base0(t, h, racer), http.MethodPatch, "/scim/v2/Groups/"+groupID, tok.Token, map[string]any{
		"schemas":    []string{"urn:ietf:params:scim:api:messages:2.0:PatchOp"},
		"Operations": []map[string]any{{"op": "add", "path": "members", "value": members}},
	})
	require.NotEqual(t, http.StatusOK, resp.StatusCode, "the failed write must be reported")
	require.True(t, racer.fired.Load())

	assert.False(t, stored(t, h.eng, engine.TupleKey{
		User: "user:" + h.memberID, Relation: "member", Object: "group:" + h.orgID + "/" + groupID,
	}), "the removed member's grant from the batch that landed must be undone")
}

// base0 boots a SCIM server on eng, or on the harness engine when eng is nil.
func base0(t *testing.T, h *removeMemberHarness, eng engine.AuthorizationEngine) string {
	if eng == nil {
		eng = h.eng
	}
	return bootSCIMServerFGA(t, h.ts, eng)
}

// TestSCIMGroupAddRacingGroupDeletion: a member added to a group that is
// deleted while the add is in flight does not keep the grant. The re-check
// finds the group gone and undoes it; it used to confirm only the org and the
// membership.
func TestSCIMGroupAddRacingGroupDeletion(t *testing.T) {
	h := newRemoveMemberHarness(t)
	h.asSuperAdmin()
	tok, err := h.ts.GraphQLProvider.CreateScimEndpoint(h.ctx, &model.CreateScimEndpointRequest{OrgID: h.orgID})
	require.NoError(t, err)
	resp, decoded := scimDo(t, base0(t, h, nil), http.MethodPost, "/scim/v2/Groups", tok.Token, map[string]any{"displayName": "Doomed"})
	require.Equal(t, http.StatusCreated, resp.StatusCode, "%v", decoded)
	groupID, _ := decoded["id"].(string)

	racer := &removalRacingEngine{AuthorizationEngine: h.eng, before: func() {
		g, err := h.ts.StorageProvider.GetScimGroupByID(h.ctx, groupID)
		require.NoError(t, err)
		require.NoError(t, h.ts.StorageProvider.DeleteScimGroup(h.ctx, g))
	}}
	_, _ = scimDo(t, base0(t, h, racer), http.MethodPatch, "/scim/v2/Groups/"+groupID, tok.Token, map[string]any{
		"schemas":    []string{"urn:ietf:params:scim:api:messages:2.0:PatchOp"},
		"Operations": []map[string]any{{"op": "add", "path": "members", "value": []map[string]any{{"value": h.memberID}}}},
	})
	require.True(t, racer.fired.Load())

	assert.False(t, stored(t, h.eng, engine.TupleKey{
		User: "user:" + h.memberID, Relation: "member", Object: "group:" + h.orgID + "/" + groupID,
	}), "no member may be added to a deleted group")
}

// TestSCIMGroupDeleteRetryAfterFailedRevocation: when revoking a group's
// members fails, the delete fails and keeps the group, so the IdP's retry
// finishes it. The group used to be deleted anyway, its members kept their
// grants, and the retry got 404.
func TestSCIMGroupDeleteRetryAfterFailedRevocation(t *testing.T) {
	h := newRemoveMemberHarness(t)
	h.asSuperAdmin()
	tok, err := h.ts.GraphQLProvider.CreateScimEndpoint(h.ctx, &model.CreateScimEndpointRequest{OrgID: h.orgID})
	require.NoError(t, err)
	base := base0(t, h, h.flaky)
	resp, decoded := scimDo(t, base, http.MethodPost, "/scim/v2/Groups", tok.Token, map[string]any{
		"displayName": "Revoked", "members": []map[string]any{{"value": h.memberID}},
	})
	require.Equal(t, http.StatusCreated, resp.StatusCode, "%v", decoded)
	groupID, _ := decoded["id"].(string)
	grant := engine.TupleKey{User: "user:" + h.memberID, Relation: "member", Object: "group:" + h.orgID + "/" + groupID}
	require.True(t, stored(t, h.eng, grant))

	h.flaky.failDeletes.Store(1)
	resp, _ = scimDo(t, base, http.MethodDelete, "/scim/v2/Groups/"+groupID, tok.Token, nil)
	require.NotEqual(t, http.StatusNoContent, resp.StatusCode, "a failed revocation must be reported")
	_, err = h.ts.StorageProvider.GetScimGroupByID(h.ctx, groupID)
	require.NoError(t, err, "the group is kept, so the delete can be retried")

	resp, _ = scimDo(t, base, http.MethodDelete, "/scim/v2/Groups/"+groupID, tok.Token, nil)
	require.Equal(t, http.StatusNoContent, resp.StatusCode, "the retry must succeed")
	assert.False(t, stored(t, h.eng, grant), "the member's grant must be revoked")
}

// TestDeleteOrganizationSurvivesACancelledRequest: the org's revocation and
// delete finish even when the caller's request is cancelled mid-scan (a
// client timeout on a large tuple store), so a retry is not needed and could
// not restart the scan from zero forever.
func TestDeleteOrganizationSurvivesACancelledRequest(t *testing.T) {
	h := newRemoveMemberHarness(t)
	orgGrants(t, h)
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	h.flaky.onFullScan = cancel

	h.asSuperAdmin()
	_, err := h.ts.GraphQLProvider.DeleteOrganization(ctx, &model.OrganizationRequest{ID: h.orgID})
	require.NoError(t, err)
	_, err = h.ts.StorageProvider.GetOrganizationByID(h.ctx, h.orgID)
	require.Error(t, err, "org deleted")
}
