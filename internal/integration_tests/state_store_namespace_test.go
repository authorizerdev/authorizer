package integration_tests

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/codestate"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// serverOwnedStateKeys names one entry of every kind only this server writes to
// the state store that /authorize shares with them.
var serverOwnedStateKeys = []string{
	"cimd_consent:victim",
	"cimd_consent_granted:user:client:hash",
	"sso_flow:victim",
	"sso_link_form:victim",
	"saml_flow:victim",
	"saml_idp_flow:victim",
	"ciba_form:victim",
	"webauthn_challenge:victim",
	"pkce_verifier:victim",
	"oauth_state:victim",
	"authorize_state:victim",
	"0b0f7c1e-6f0e-4a55-9f3e-0b8d2f0b7a11", // an authorization code
}

// TestCallerStateCannotNameServerEntries pins that the caller's `state` is never
// a state-store key by itself: an anonymous /authorize must not create or
// replace, and a login must not read or delete, an entry of another kind.
func TestCallerStateCannotNameServerEntries(t *testing.T) {
	run := func(t *testing.T, ts *testSetup) {
		router, _ := mcpSession(t, ts, []string{"openid"})
		authorize := func(responseType, state string) int {
			q := url.Values{
				"client_id": {ts.Config.ClientID}, "response_type": {responseType}, "redirect_uri": {"http://localhost:3000/cb"},
				"state": {state}, "nonce": {`{"provider":"github","org_slug":"forged"}`}, "scope": {"openid"}, "response_mode": {"fragment"},
			}
			return doAuthorizeGET(router, q, "").Code
		}
		for _, key := range serverOwnedStateKeys {
			// The two response types store different values: a whole authorize
			// state, or the caller's nonce verbatim.
			for _, responseType := range []string{"code", "id_token"} {
				require.Equal(t, http.StatusFound, authorize(responseType, key))
				got, _ := ts.MemoryStoreProvider.GetState(key)
				assert.Empty(t, got, "response_type=%s created %s", responseType, key)
			}

			require.NoError(t, ts.MemoryStoreProvider.SetState(key, "server-value"))
			for _, responseType := range []string{"code", "id_token"} {
				require.Equal(t, http.StatusFound, authorize(responseType, key))
				got, _ := ts.MemoryStoreProvider.GetState(key)
				assert.Equal(t, "server-value", got, "response_type=%s replaced %s", responseType, key)
			}
		}

		// Readers and removers: every login that resumes an /authorize request.
		email, password := "ns_"+uuid.NewString()+"@authorizer.dev", "Password@123"
		_, ctx := createContext(ts)
		_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: password, ConfirmPassword: password})
		require.NoError(t, err)
		for _, key := range serverOwnedStateKeys {
			res, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &email, Password: password, State: refs.NewStringRef(key)})
			require.NoError(t, err)
			assert.NotEqual(t, "server-value", idTokenNonce(t, ts, *res.IDToken), "login read %s", key)
			got, _ := ts.MemoryStoreProvider.GetState(key)
			assert.Equal(t, "server-value", got, "login deleted %s", key)
		}
	}
	t.Run("in-memory store", func(t *testing.T) { run(t, initTestSetup(t, getTestConfig())) })
	t.Run("db store", func(t *testing.T) {
		run(t, withDBMemoryStore(t, func() *testSetup { return initTestSetup(t, getTestConfig()) }))
	})
}

// TestConsentCannotBeForgedThroughState pins that nobody can approve an
// application on the user's behalf by naming the consent grant as the `state`
// of an unrelated, anonymous /authorize request.
func TestConsentCannotBeForgedThroughState(t *testing.T) {
	app := newSelfRegisteredApp(t, "openid")
	users, _, err := app.ts.StorageProvider.ListUsers(t.Context(), &model.Pagination{Limit: 10, Page: 1}, schemas.ListUsersOptions{})
	require.NoError(t, err)
	require.Len(t, users, 1)

	q := app.query("openid profile email", "")
	sum := sha256.Sum256([]byte(q.Encode()))
	grant := "cimd_consent_granted:" + users[0].ID + ":" + app.clientID + ":" + hex.EncodeToString(sum[:])

	for name, extra := range map[string]url.Values{
		"code":     {"response_type": {"code"}},
		"id_token": {"response_type": {"id_token"}, "nonce": {"1"}}, // the value a real grant has
	} {
		t.Run(name, func(t *testing.T) {
			forge := url.Values{
				"client_id": {app.ts.Config.ClientID}, "redirect_uri": {"http://localhost:3000/cb"}, "state": {grant}, "scope": {"openid"}, "response_mode": {"fragment"},
			}
			for k, v := range extra {
				forge[k] = v
			}
			require.Equal(t, http.StatusFound, doAuthorizeGET(app.router, forge, "").Code)

			w := doAuthorizeGET(app.router, q, app.session)
			require.Equal(t, http.StatusOK, w.Code, "consent was skipped: %s", w.Header().Get("Location"))
			assert.Contains(t, w.Body.String(), "consent_id")
		})
	}

	t.Run("a stored value the consent page did not write is not a grant", func(t *testing.T) {
		require.NoError(t, app.ts.MemoryStoreProvider.SetState(grant, "x@@@@y"))
		assert.Equal(t, http.StatusOK, doAuthorizeGET(app.router, q, app.session).Code)
	})
	t.Run("a real approval still works", func(t *testing.T) {
		assert.NotEmpty(t, app.approve(t, q))
	})
}

// TestTokenEndpointCodeCannotNameServerEntries pins that a caller-supplied code
// neither consumes nor probes another kind of entry.
func TestTokenEndpointCodeCannotNameServerEntries(t *testing.T) {
	ts := initTestSetup(t, getTestConfig())
	router, _ := mcpSession(t, ts, []string{"openid"})
	redeem := func(code string) (int, map[string]any) {
		return postToken(t, router, url.Values{
			"grant_type": {"authorization_code"}, "code": {code}, "client_id": {ts.Config.ClientID}, "code_verifier": {"v"},
		})
	}
	unknownStatus, unknownBody := redeem(uuid.NewString())
	require.Equal(t, "invalid_grant", unknownBody["error"])

	for _, key := range append(serverOwnedStateKeys[:len(serverOwnedStateKeys)-1:len(serverOwnedStateKeys)-1], codestate.AuthorizeStateKey("pending")) {
		require.NoError(t, ts.MemoryStoreProvider.SetState(key, "server-value"))
		status, body := redeem(key)
		assert.Equal(t, unknownStatus, status, key)
		assert.Equal(t, unknownBody, body, "%s must be indistinguishable from an unknown code", key)
		got, _ := ts.MemoryStoreProvider.GetState(key)
		assert.Equal(t, "server-value", got, "%s was consumed", key)
	}
}

// TestSocialLoginStateCannotBeForgedThroughAuthorize pins that the callback
// accepts only flows /oauth_login recorded. The state cookie does not help: an
// attacker forging a flow owns both the cookie and the state, and the flow
// carries the roles the callback grants.
func TestSocialLoginStateCannotBeForgedThroughAuthorize(t *testing.T) {
	cfg := getTestConfig()
	cfg.GithubClientID, cfg.GithubClientSecret = "mock-github-client", "mock-github-secret"
	ts := initTestSetup(t, cfg)
	r := gin.New()
	r.GET("/authorize", ts.HttpProvider.AuthorizeHandler())
	r.GET("/oauth_callback/:oauth_provider", ts.HttpProvider.OAuthCallbackHandler())

	forged := `{"provider":"github","state":"s","redirect_uri":"http://localhost:3000/cb","roles":"admin","scope":"openid"}`
	state := "forged-" + uuid.NewString()
	require.Equal(t, http.StatusFound, serveGET(ts, r, "/authorize?"+url.Values{
		"client_id": {cfg.ClientID}, "response_type": {"id_token"}, "redirect_uri": {"http://localhost:3000/cb"},
		"state": {state}, "nonce": {forged}, "scope": {"openid"},
	}.Encode()).Code)

	// No provider code: a recorded flow gets past the state checks to
	// "invalid oauth code", an unknown one stops at "invalid oauth state".
	w := serveGET(ts, r, "/oauth_callback/github?state="+state, &http.Cookie{Name: constants.OAuthStateCookieName, Value: state})
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.JSONEq(t, `{"error":"invalid oauth state"}`, w.Body.String())
}
