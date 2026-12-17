package integration_tests

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/authorization/engine"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// TestSCIMGroupsLargerThanOneFGAWrite: a SCIM group with more members than one
// OpenFGA write accepts (engine.MaxTuplesPerWrite) can be created, and deleting
// it removes every member's grant. One write of all members was refused whole:
// creating such a group failed, and deleting one only logged the failure and
// left every former member holding the group's grants.
func TestSCIMGroupsLargerThanOneFGAWrite(t *testing.T) {
	ts, eng := initFGATestSetup(t, getTestConfig())
	_, err := eng.WriteModel(context.Background(), scimGroupsModel)
	require.NoError(t, err)
	_, ctx := createContext(ts)
	base := bootSCIMServerFGA(t, ts, eng)
	setAdminCookie(t, ts)

	org, err := ts.GraphQLProvider.CreateOrganization(ctx, &model.CreateOrganizationRequest{Name: "scim-large-" + uuid.NewString()})
	require.NoError(t, err)
	tok, err := ts.GraphQLProvider.CreateScimEndpoint(ctx, &model.CreateScimEndpointRequest{OrgID: org.ID})
	require.NoError(t, err)

	n := engine.MaxTuplesPerWrite + 50
	members := make([]map[string]any, n)
	for i := range members {
		u, err := ts.StorageProvider.AddUser(ctx, &schemas.User{Email: refs.NewStringRef(fmt.Sprintf("big-%d-%s@authorizer.test", i, uuid.NewString()))})
		require.NoError(t, err)
		_, err = ts.StorageProvider.AddOrgMembership(ctx, &schemas.OrgMembership{OrgID: org.ID, UserID: u.ID})
		require.NoError(t, err)
		members[i] = map[string]any{"value": u.ID}
	}

	resp, decoded := scimDo(t, base, http.MethodPost, "/scim/v2/Groups", tok.Token, map[string]any{
		"displayName": "Everyone", "members": members,
	})
	require.Equal(t, http.StatusCreated, resp.StatusCode, "%v", decoded)
	groupID, _ := decoded["id"].(string)
	require.NotEmpty(t, groupID)

	countMembers := func() int {
		total, token := 0, ""
		for {
			page, err := eng.ReadTuples(ctx, engine.ReadTuplesFilter{
				Relation: "member", Object: "group:" + org.ID + "/" + groupID, PageSize: 100, ContinuationToken: token,
			})
			require.NoError(t, err)
			total += len(page.Tuples)
			if page.ContinuationToken == "" {
				return total
			}
			token = page.ContinuationToken
		}
	}
	require.Equal(t, n, countMembers(), "every member must be granted")

	resp, _ = scimDo(t, base, http.MethodDelete, "/scim/v2/Groups/"+groupID, tok.Token, nil)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	assert.Zero(t, countMembers(), "deleting the group must remove every member's grant")
}
