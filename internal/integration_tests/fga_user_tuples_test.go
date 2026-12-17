package integration_tests

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/authorization/engine"
	"github.com/authorizerdev/authorizer/internal/graph/model"
)

// userTuplesModelV1 adds two things to removeMemberFGAModel: a type a later
// model drops (folder), and relations on user itself, so the account can be
// the object of a grant.
const userTuplesModelV1 = `model
  schema 1.1
type user
  relations
    define manager: [user]
type group
  relations
    define member: [user, group#member]
type document
  relations
    define viewer: [user, group#member]
type folder
  relations
    define viewer: [user]
`

// userTuplesModelV2 is the active model at removal time: folder is gone.
const userTuplesModelV2 = `model
  schema 1.1
type user
  relations
    define manager: [user]
type group
  relations
    define member: [user, group#member]
type document
  relations
    define viewer: [user, group#member]
`

// grantAcrossTypes gives the member one grant of each kind the purges must
// find, and returns them: on an org document, on an org folder (a type the
// active model no longer declares), and with the account as the object.
func grantAcrossTypes(t *testing.T, h *removeMemberHarness) (orgScoped []engine.TupleKey, onAccount engine.TupleKey) {
	ctx := context.Background()
	_, err := h.eng.WriteModel(ctx, userTuplesModelV1)
	require.NoError(t, err)
	member := "user:" + h.memberID
	orgScoped = []engine.TupleKey{
		{User: member, Relation: "viewer", Object: "document:" + h.orgID + "/d1"},
		{User: member, Relation: "viewer", Object: "folder:" + h.orgID + "/f1"},
	}
	onAccount = engine.TupleKey{User: "user:someone-else", Relation: "manager", Object: member}
	require.NoError(t, h.eng.WriteTuples(ctx, append(append([]engine.TupleKey{}, orgScoped...), onAccount)))
	_, err = h.eng.WriteModel(ctx, userTuplesModelV2)
	require.NoError(t, err)
	return orgScoped, onAccount
}

// stored reports whether tk is still in the store.
func stored(t *testing.T, eng engine.AuthorizationEngine, tk engine.TupleKey) bool {
	res, err := eng.ReadTuples(context.Background(), engine.ReadTuplesFilter{User: tk.User, Relation: tk.Relation, Object: tk.Object})
	require.NoError(t, err)
	return len(res.Tuples) > 0
}

// TestDeleteUserPurgeReadsOnlyTheUsersTuples: deleting a user removes every
// grant naming them, including one of a type a later model dropped and one
// with the account as the object, without reading the whole tuple store. The
// purge used to page through every tuple of every user for each deletion.
func TestDeleteUserPurgeReadsOnlyTheUsersTuples(t *testing.T) {
	h := newRemoveMemberHarness(t)
	orgScoped, onAccount := grantAcrossTypes(t, h)
	h.flaky.fullScans.Store(0)

	clearCookies(h.ts)
	h.ts.GinContext.Request.Header.Del("Authorization")
	setAdminCookie(t, h.ts)
	_, err := h.ts.GraphQLProvider.DeleteUser(h.ctx, &model.DeleteUserRequest{ID: h.memberID})
	require.NoError(t, err)

	for _, tk := range append(orgScoped, onAccount) {
		assert.False(t, stored(t, h.flaky, tk), "%v must be purged", tk)
	}
	assert.Zero(t, h.flaky.fullScans.Load(), "the purge must not read the whole tuple store")
}

// TestRemoveOrgMemberPurgeReadsOnlyTheUsersTuples: removing a member revokes
// their org grants of every type, including one the active model no longer
// declares, without reading the whole store, and keeps the grant that is not
// the org's (the account as object carries no org scope).
func TestRemoveOrgMemberPurgeReadsOnlyTheUsersTuples(t *testing.T) {
	h := newRemoveMemberHarness(t)
	orgScoped, onAccount := grantAcrossTypes(t, h)
	h.flaky.fullScans.Store(0)

	require.NoError(t, h.remove())

	for _, tk := range orgScoped {
		assert.False(t, stored(t, h.flaky, tk), "%v must be revoked", tk)
	}
	assert.True(t, stored(t, h.flaky, onAccount), "a grant outside the org must stay")
	assert.Zero(t, h.flaky.fullScans.Load(), "the purge must not read the whole tuple store")
}
