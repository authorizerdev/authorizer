package integration_tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"

	authorizerv1 "github.com/authorizerdev/authorizer/gen/go/authorizer/v1"
	"github.com/authorizerdev/authorizer/internal/asyncutil"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/metrics"
)

type agentRow struct {
	action, resourceID string
	meta               map[string]any
}

// agentRows returns the audit rows whose actor is the agent acting for a user,
// oldest last. It goes through the admin API's actor_type filter.
func agentRows(t *testing.T, ts *testSetup, restURL, agentID string) []agentRow {
	t.Helper()
	// Audit writes are detached; wait for the ones already started.
	asyncutil.Wait(zerolog.Nop())

	var res struct {
		AuditLogs []struct {
			ActorType  string `json:"actor_type"`
			Action     string `json:"action"`
			ResourceID string `json:"resource_id"`
			Metadata   string `json:"metadata"`
		} `json:"audit_logs"`
	}
	code := adminRESTJSON(t, restURL, http.MethodPost, "/v1/admin/audit_logs", ts.Config.AdminSecret,
		fmt.Sprintf(`{"actor_id":%q,"actor_type":%q}`, agentID, constants.AuditActorTypeAgent), &res)
	require.Equal(t, http.StatusOK, code)
	rows := make([]agentRow, 0, len(res.AuditLogs))
	for _, l := range res.AuditLogs {
		require.Equal(t, constants.AuditActorTypeAgent, l.ActorType)
		row := agentRow{action: l.Action, resourceID: l.ResourceID}
		require.NoError(t, json.Unmarshal([]byte(l.Metadata), &row.meta))
		rows = append(rows, row)
	}
	return rows
}

// TestAgentCallsAreAudited drives a real delegated token through each transport
// and checks that both an allowed and a refused call leave one row naming the
// agent, the user and the token.
func TestAgentCallsAreAudited(t *testing.T) {
	cfg := getTestConfig()
	cfg.AuditAgentReads = true
	ts, _ := initFGATestSetup(t, cfg)
	_, ctx := createContext(ts)
	setAdminCookie(t, ts)
	_, err := ts.GraphQLProvider.FgaWriteModel(ctx, &model.FgaWriteModelInput{Dsl: fgaAgentModel})
	require.NoError(t, err)

	resource, tokenRouter, mcpHandler := mcpTestSetup(t, ts, cfg)
	gql := gin.New()
	gql.POST("/graphql", ts.HttpProvider.GraphqlHandler())
	grpcClient := publicClientForSetup(t, ts)
	restURL := newAdminRESTServer(t, ts)

	post := func(h http.Handler, bearer, body string) string {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+bearer)
		h.ServeHTTP(w, r)
		return w.Body.String()
	}
	rest := func(t *testing.T, bearer, path, body string) int {
		r, err := http.NewRequest(http.MethodPost, restURL+path, strings.NewReader(body))
		require.NoError(t, err)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := http.DefaultClient.Do(r)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	bearerCtx := func(bearer string) context.Context {
		return metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+bearer)
	}

	// Each transport asks for one permission the agent does not hold, then, where
	// it can, calls an operation no agent may call.
	tests := []struct {
		protocol, resource string
		check              func(t *testing.T, bearer string)
		refused            func(t *testing.T, bearer string)
		refusedOp          string
	}{
		{
			protocol: constants.ProtocolGraphQL, resource: testAuthorizerHost(ts), refusedOp: "logout",
			check: func(t *testing.T, b string) {
				out := post(gql, b, `{"query":"{check_permissions(params:{checks:[{relation:\"can_view\",object:\"document:x\"}]}){results{allowed}}}"}`)
				require.Contains(t, out, `"allowed":false`)
			},
			refused: func(t *testing.T, b string) {
				require.Contains(t, post(gql, b, `{"query":"mutation{logout{message}}"}`), "insufficient_scope")
			},
		},
		{
			protocol: constants.ProtocolGRPC, resource: testAuthorizerHost(ts), refusedOp: "Logout",
			check: func(t *testing.T, b string) {
				res, err := grpcClient.CheckPermissions(bearerCtx(b), &authorizerv1.CheckPermissionsRequest{
					Checks: []*authorizerv1.PermissionCheckInput{{Relation: "can_view", Object: "document:x"}},
				})
				require.NoError(t, err)
				require.False(t, res.Results[0].Allowed)
			},
			refused: func(t *testing.T, b string) {
				_, err := grpcClient.Logout(bearerCtx(b), &authorizerv1.LogoutRequest{})
				require.ErrorContains(t, err, "insufficient_scope")
			},
		},
		{
			protocol: constants.ProtocolREST, resource: testAuthorizerHost(ts), refusedOp: "Logout",
			check: func(t *testing.T, b string) {
				require.Equal(t, http.StatusOK, rest(t, b, "/v1/check_permissions", `{"checks":[{"relation":"can_view","object":"document:x"}]}`))
			},
			refused: func(t *testing.T, b string) {
				require.Equal(t, http.StatusForbidden, rest(t, b, "/v1/logout", `{}`))
			},
		},
		{
			// Every MCP tool is delegatable, so there is no refused call.
			protocol: constants.ProtocolMCP, resource: resource,
			check: func(t *testing.T, b string) {
				_, isErr := mcpToolCall(t, mcpHandler, b, "check_permissions", map[string]interface{}{
					"checks": []map[string]string{{"relation": "can_view", "object": "document:x"}},
				})
				require.False(t, isErr)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.protocol, func(t *testing.T) {
			delegated, agentID, userID := mintDelegatedViaEndpoint(t, ts, tokenRouter, tc.resource)
			claims, err := ts.TokenProvider.ParseJWTToken(delegated)
			require.NoError(t, err)
			ok := metrics.AgentActionsTotal.WithLabelValues("check_permissions", tc.protocol, metrics.AgentOutcomeSuccess)
			before := testutil.ToFloat64(ok)

			tc.check(t, delegated)
			rows := agentRows(t, ts, restURL, agentID)
			require.Len(t, rows, 1, "one call, one row")
			assert.Equal(t, constants.AuditAgentActionEvent, rows[0].action)
			assert.Equal(t, userID, rows[0].resourceID)
			assert.Equal(t, userID, rows[0].meta["on_behalf_of"])
			assert.Equal(t, claims["jti"], rows[0].meta["token_id"])
			assert.Equal(t, "check_permissions", rows[0].meta["operation"])
			assert.Equal(t, tc.protocol, rows[0].meta["protocol"])
			assert.Equal(t, metrics.AgentOutcomeSuccess, rows[0].meta["outcome"])
			assert.Equal(t, map[string]any{
				"checks": float64(1),
				"denied": float64(1),
				"decisions": []any{map[string]any{
					"relation": "can_view", "object": "document:x", "allowed": false, "denied_by": "agent",
				}},
			}, rows[0].meta["details"])
			assert.Equal(t, before+1, testutil.ToFloat64(ok))

			if tc.refused == nil {
				return
			}
			tc.refused(t, delegated)
			var denied []agentRow
			for _, r := range agentRows(t, ts, restURL, agentID) {
				if r.action == constants.AuditAgentActionDeniedEvent {
					denied = append(denied, r)
				}
			}
			require.Len(t, denied, 1)
			assert.Equal(t, tc.refusedOp, denied[0].meta["operation"])
			assert.Equal(t, metrics.AgentOutcomeNotDelegatable, denied[0].meta["outcome"])
			assert.Equal(t, claims["jti"], denied[0].meta["token_id"])
		})
	}

	t.Run("the exchange that issued the token carries the same token_id", func(t *testing.T) {
		delegated, agentID, _ := mintDelegatedViaEndpoint(t, ts, tokenRouter, testAuthorizerHost(ts))
		claims, err := ts.TokenProvider.ParseJWTToken(delegated)
		require.NoError(t, err)
		asyncutil.Wait(zerolog.Nop())
		logs, _, err := ts.StorageProvider.ListAuditLogs(ctx, &model.Pagination{Limit: 10},
			map[string]interface{}{"actor_id": agentID, "action": constants.AuditTokenIssuedEvent})
		require.NoError(t, err)
		require.Len(t, logs, 1)
		assert.Contains(t, logs[0].Metadata, fmt.Sprintf(`"token_id":%q`, claims["jti"]))
		assert.Contains(t, logs[0].Metadata, `"scope":"`)
	})

	t.Run("a first-party call writes no agent row", func(t *testing.T) {
		counter := metrics.AgentActionsTotal.WithLabelValues("check_permissions", constants.ProtocolGraphQL, metrics.AgentOutcomeSuccess)
		before := testutil.ToFloat64(counter)
		out := post(gql, testAccessToken(t, ts), `{"query":"{check_permissions(params:{checks:[{relation:\"can_view\",object:\"document:x\"}]}){results{allowed}}}"}`)
		require.Contains(t, out, `"allowed":false`)
		assert.Equal(t, before, testutil.ToFloat64(counter))
	})

	t.Run("audit-agent-reads=false drops allowed reads and keeps denials", func(t *testing.T) {
		cfg.AuditAgentReads = false
		t.Cleanup(func() { cfg.AuditAgentReads = true })
		delegated, agentID, _ := mintDelegatedViaEndpoint(t, ts, tokenRouter, testAuthorizerHost(ts))

		require.Contains(t, post(gql, delegated, `{"query":"{meta{version}}"}`), `"version"`)
		assert.Empty(t, agentRows(t, ts, restURL, agentID))

		tests[0].check(t, delegated)
		tests[0].refused(t, delegated)
		assert.Len(t, agentRows(t, ts, restURL, agentID), 2, "the denied check and the refused call")
	})
}
