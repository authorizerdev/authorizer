package integration_tests

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/asyncutil"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// actionRows returns every audit row with the given action.
func actionRows(t *testing.T, ts *testSetup, action string) []*schemas.AuditLog {
	t.Helper()
	asyncutil.Wait(zerolog.Nop())
	logs, _, err := ts.StorageProvider.ListAuditLogs(t.Context(),
		&model.Pagination{Limit: 100, Page: 1}, map[string]interface{}{"action": action})
	require.NoError(t, err)
	return logs
}

func auditMeta(t *testing.T, l *schemas.AuditLog) map[string]any {
	t.Helper()
	out := map[string]any{}
	require.NoError(t, json.Unmarshal([]byte(l.Metadata), &out), l.Metadata)
	return out
}

func TestAPIRevokeIsAudited(t *testing.T) {
	ts := initTestSetup(t, getTestConfig())
	_, ctx := createContext(ts)
	email := "revoke_audit_" + uuid.NewString() + "@authorizer.dev"
	signup, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{
		Email: &email, Password: "Password@123", ConfirmPassword: "Password@123",
	})
	require.NoError(t, err)
	login, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{
		Email: &email, Password: "Password@123", Scope: []string{"offline_access"},
	})
	require.NoError(t, err)

	_, err = ts.GraphQLProvider.Revoke(ctx, &model.OAuthRevokeRequest{RefreshToken: "not-a-token"})
	require.Error(t, err)
	assert.Empty(t, actionRows(t, ts, constants.AuditTokenRevokedEvent), "a refused revoke is not a revoke")

	_, err = ts.GraphQLProvider.Revoke(ctx, &model.OAuthRevokeRequest{RefreshToken: *login.RefreshToken})
	require.NoError(t, err)
	rows := actionRows(t, ts, constants.AuditTokenRevokedEvent)
	require.Len(t, rows, 1)
	assert.Equal(t, signup.User.ID, rows[0].ActorID)
	assert.Equal(t, ts.Config.ClientID, auditMeta(t, rows[0])["client_id"])
}

func TestClientRegistrationIsAudited(t *testing.T) {
	cfg := getTestConfig()
	cfg.EnableDynamicClientRegistration = true
	ts := initTestSetup(t, cfg)
	router := dcrRouter(ts)

	code, _ := registerClient(t, router, `{"client_name":"Bad","redirect_uris":["http://evil.example.com/cb"]}`)
	require.Equal(t, http.StatusBadRequest, code)
	code, body := registerClient(t, router, `{"client_name":"Audited","redirect_uris":["https://app.example.com/cb"]}`)
	require.Equal(t, http.StatusCreated, code)

	rows := actionRows(t, ts, constants.AuditClientSelfRegisteredEvent)
	require.Len(t, rows, 1, "only the accepted registration is recorded")
	assert.Equal(t, constants.AuditActorTypeAnonymous, rows[0].ActorType)
	assert.Equal(t, body["client_id"], rows[0].ResourceID)
	meta := auditMeta(t, rows[0])
	assert.Equal(t, "Audited", meta["client_name"])
	assert.Equal(t, []any{"https://app.example.com/cb"}, meta["redirect_uris"])
}

func TestConsentDecisionsAreAudited(t *testing.T) {
	ts := initTestSetup(t, getTestConfig())
	router := gin.New()
	router.LoadHTMLFiles("../../web/templates/consent_error.tmpl", "../../web/templates/au_shell.tmpl")
	router.POST("/authorize/consent", ts.HttpProvider.ConsentHandler())
	_, session := mcpSession(t, ts, []string{"openid"})
	claims, err := ts.TokenProvider.ValidateBrowserSession(&gin.Context{Request: ts.GinContext.Request}, session)
	require.NoError(t, err)
	userID := claims.Subject
	const clientID = "https://app.example.com/c.json"

	submit := func(pendingUser, action string) int {
		id := uuid.NewString()
		payload, err := json.Marshal(map[string]any{
			"client_id": clientID, "client_name": "App", "redirect_uri": "http://localhost:3000/cb",
			"scopes": []string{"openid", "email"}, "query": "state=x", "user_id": pendingUser,
		})
		require.NoError(t, err)
		require.NoError(t, ts.MemoryStoreProvider.SetState("cimd_consent:"+id, string(payload)))
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/authorize/consent",
			strings.NewReader(url.Values{"consent_id": {id}, "action": {action}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(&http.Cookie{Name: constants.AppCookieName + "_session", Value: session})
		router.ServeHTTP(w, req)
		return w.Code
	}

	require.Equal(t, http.StatusUnauthorized, submit("someone-else", "approve"))
	assert.Empty(t, actionRows(t, ts, constants.AuditOAuthConsentGrantedEvent), "another user's consent was not granted")

	for action, event := range map[string]string{
		"approve": constants.AuditOAuthConsentGrantedEvent,
		"deny":    constants.AuditOAuthConsentDeniedEvent,
	} {
		require.Equal(t, http.StatusFound, submit(userID, action))
		rows := actionRows(t, ts, event)
		require.Len(t, rows, 1, event)
		assert.Equal(t, userID, rows[0].ActorID)
		assert.Equal(t, clientID, rows[0].ResourceID)
		assert.Equal(t, "openid email", auditMeta(t, rows[0])["scope"])
	}
}

func TestFailedOIDCSSOIsAudited(t *testing.T) {
	cfg := getTestConfig()
	cfg.Env = constants.E2EEnv
	ts := initTestSetup(t, cfg)
	idp := newMockOIDCIdP(t)
	_, slug := orgWithOIDC(t, ts, idp)
	r := orgSSORouter(ts)
	idp.setPrincipal("sso-audit-"+uuid.NewString(), "sso_audit_"+uuid.NewString()[:8]+"@tenant-o.example")

	state, lw := oidcLoginStart(t, r, idp, slug)
	require.Equal(t, http.StatusBadRequest, oidcCallback(r, slug, state, "").Code)
	rows := actionRows(t, ts, constants.AuditSSOCallbackFailedEvent)
	require.Len(t, rows, 1)
	assert.Equal(t, slug+":invalid_state", rows[0].Metadata)

	require.Equal(t, http.StatusFound, oidcCallback(r, slug, state, browserCookies(lw)).Code)
	assert.Len(t, actionRows(t, ts, constants.AuditSSOCallbackFailedEvent), 1, "a completed login is not a failure")

	// The slug is caller-chosen until an organization matches it.
	require.Equal(t, http.StatusBadRequest, oidcCallback(r, "%00%ff"+strings.Repeat("a", 5000), "x", "").Code)
	rows = actionRows(t, ts, constants.AuditSSOCallbackFailedEvent)
	require.Len(t, rows, 2)
	for _, l := range rows {
		assert.True(t, utf8.ValidString(l.Metadata) && !strings.Contains(l.Metadata, "\x00") && len(l.Metadata) < 200)
	}
}

func TestRejectedDelegatedTokenIsAuditedOnce(t *testing.T) {
	ts := initTestSetup(t, getTestConfig())
	createContext(ts)
	gc := &gin.Context{Request: ts.GinContext.Request}
	email := "rejected_" + uuid.NewString() + "@authorizer.dev"
	user, err := ts.StorageProvider.AddUser(t.Context(), &schemas.User{
		Email: &email, SignupMethods: constants.AuthRecipeMethodBasicAuth, Roles: "user",
	})
	require.NoError(t, err)

	live := mintDelegated(t, ts, user.ID, "agent-ok", testAuthorizerHost(ts))
	_, err = ts.TokenProvider.ValidateDelegatedAccessToken(gc, live)
	require.NoError(t, err)
	assert.Empty(t, actionRows(t, ts, constants.AuditAgentTokenRejectedEvent))

	reject := func(tok string) {
		for range 3 { // an agent retrying
			_, vErr := ts.TokenProvider.ValidateDelegatedAccessToken(gc, tok)
			require.Error(t, vErr)
		}
	}
	reject(mintDelegatedWithSession(t, ts, user.ID, "agent-x", testAuthorizerHost(ts), false))
	reject(mintDelegated(t, ts, user.ID, "agent-x", "https://other.example.com"))
	// A forged token names an agent and user nobody vouched for: no row.
	reject(live[:strings.LastIndex(live, ".")+1] + "Zm9yZ2Vk")

	reasons := []any{}
	for _, l := range actionRows(t, ts, constants.AuditAgentTokenRejectedEvent) {
		meta := auditMeta(t, l)
		reasons = append(reasons, meta["reason"])
		assert.Equal(t, "agent-x", l.ActorID)
		assert.Equal(t, constants.AuditActorTypeAgent, l.ActorType)
		assert.Equal(t, user.ID, meta["on_behalf_of"])
		assert.NotEmpty(t, meta["token_id"])
	}
	assert.ElementsMatch(t, []any{"session_revoked", "audience_mismatch"}, reasons, "one row per token, however often it is retried")
}
