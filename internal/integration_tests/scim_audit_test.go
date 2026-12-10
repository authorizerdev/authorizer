package integration_tests

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	scimhttp "github.com/authorizerdev/authorizer/internal/http_handlers/scim"
	"github.com/authorizerdev/authorizer/internal/service/scim"
)

// TestSCIMUserWritesAreAudited: with the audit provider wired as cmd/root.go
// wires it, every SCIM user write (provision, email change, deactivation,
// delete) records exactly one audit row naming the org's SCIM connection as
// the actor, and a refused write records a failure row.
func TestSCIMUserWritesAreAudited(t *testing.T) {
	cfg := getTestConfig()
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)

	ap := audit.New(&audit.Dependencies{Log: ts.Logger, StorageProvider: ts.StorageProvider})
	svc := scim.New(&scim.Dependencies{
		Log: ts.Logger, StorageProvider: ts.StorageProvider, MemoryStoreProvider: ts.MemoryStoreProvider,
		AuditProvider: ap,
	})
	gin.SetMode(gin.TestMode)
	r := gin.New()
	scimhttp.New(&scimhttp.Dependencies{Log: ts.Logger, Service: svc}).Register(r.Group("/scim/v2"))
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	setAdminCookie(t, ts)
	org, err := ts.GraphQLProvider.CreateOrganization(ctx, &model.CreateOrganizationRequest{Name: "scimaud-" + uuid.NewString()})
	require.NoError(t, err)
	ep, err := ts.GraphQLProvider.CreateScimEndpoint(ctx, &model.CreateScimEndpointRequest{OrgID: org.ID})
	require.NoError(t, err)

	rowsFor := func(resourceID string) []string {
		logs, _, err := ts.StorageProvider.ListAuditLogs(ctx, &model.Pagination{Limit: 500, Page: 1}, map[string]interface{}{"resource_id": resourceID})
		require.NoError(t, err)
		var actions []string
		for _, l := range logs {
			if !strings.HasPrefix(l.Action, "scim.") {
				continue // e.g. the user's own signup row
			}
			assert.Equal(t, constants.AuditActorTypeScim, l.ActorType)
			assert.Equal(t, org.ID, l.ActorID)
			assert.Contains(t, l.Metadata, org.ID)
			actions = append(actions, l.Action)
		}
		return actions
	}

	resp, body := scimDo(t, srv.URL, http.MethodPost, "/scim/v2/Users", ep.Token, map[string]any{"userName": "a-" + uuid.NewString() + "@authorizer.test", "active": true})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	id := body["id"].(string)
	assert.ElementsMatch(t, []string{constants.AuditScimUserProvisionedEvent}, rowsFor(id))

	resp, _ = scimDo(t, srv.URL, http.MethodPatch, "/scim/v2/Users/"+id, ep.Token, map[string]any{"Operations": []map[string]any{
		{"op": "replace", "path": "userName", "value": "b-" + uuid.NewString() + "@elsewhere.test"},
	}})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp, _ = scimDo(t, srv.URL, http.MethodPatch, "/scim/v2/Users/"+id, ep.Token, map[string]any{"Operations": []map[string]any{
		{"op": "replace", "path": "active", "value": false},
	}})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp, _ = scimDo(t, srv.URL, http.MethodPatch, "/scim/v2/Users/"+id, ep.Token, map[string]any{"Operations": []map[string]any{
		{"op": "replace", "path": "active", "value": true},
	}})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp, _ = scimDo(t, srv.URL, http.MethodDelete, "/scim/v2/Users/"+id, ep.Token, nil)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)

	assert.ElementsMatch(t, []string{
		constants.AuditScimUserProvisionedEvent,
		constants.AuditScimUserUpdatedEvent,
		constants.AuditScimUserDeprovisionedEvent,
		constants.AuditScimUserReprovisionedEvent,
		constants.AuditScimUserDeprovisionedEvent,
	}, rowsFor(id), "one row per write")

	// A refused write (an account the org does not manage) is recorded as a failure.
	clearCookies(ts)
	email := "victim_" + uuid.NewString() + "@authorizer.test"
	su, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: "Password@123", ConfirmPassword: "Password@123"})
	require.NoError(t, err)
	setAdminCookie(t, ts)
	_, err = ts.GraphQLProvider.AddOrgMember(ctx, &model.AddOrgMemberRequest{OrgID: org.ID, UserID: su.User.ID})
	require.NoError(t, err)
	resp, _ = scimDo(t, srv.URL, http.MethodPatch, "/scim/v2/Users/"+su.User.ID, ep.Token, map[string]any{"Operations": []map[string]any{
		{"op": "replace", "path": "userName", "value": "x-" + uuid.NewString() + "@evil.test"},
	}})
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.ElementsMatch(t, []string{constants.AuditScimUserUpdateFailedEvent}, rowsFor(su.User.ID))
}
