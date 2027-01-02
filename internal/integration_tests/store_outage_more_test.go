package integration_tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	fgaengine "github.com/authorizerdev/authorizer/internal/authorization/engine/openfga"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/parsers"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/service"
)

// TestSkipMFASetupNeedsTheSessionGone: the MFA session is what makes skipping
// single-use, so no token may be issued while it is still there.
func TestSkipMFASetupNeedsTheSessionGone(t *testing.T) {
	store := withOutageStore(t)
	cfg := getTestConfig()
	cfg.EnableMFA, cfg.EnableTOTPLogin = true, true
	ts := initTestSetup(t, cfg)
	req, ctx := createContext(ts)
	email, password := "skip_outage_"+uuid.NewString()+"@authorizer.dev", "Password@123"
	_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: password, ConfirmPassword: password})
	require.NoError(t, err)
	user, err := ts.StorageProvider.GetUserByEmail(ctx, email)
	require.NoError(t, err)
	user.IsMultiFactorAuthEnabled = refs.NewBoolRef(true)
	_, err = ts.StorageProvider.UpdateUser(ctx, user)
	require.NoError(t, err)
	_, err = ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &email, Password: password})
	require.NoError(t, err)
	req.Header.Set("Cookie", constants.MfaCookieName+"_session="+latestMfaSessionCookie(ts))

	store.failDelete = true
	res, err := ts.GraphQLProvider.SkipMFASetup(ctx, &model.SkipMfaSetupRequest{Email: &email})
	require.ErrorContains(t, err, "temporarily unavailable")
	require.Nil(t, res)
}

// TestAdminLogoutReportsAnOutage: the admin session may still be valid, so the
// answer must not be that it ended, and the cookie must stay for another try.
func TestAdminLogoutReportsAnOutage(t *testing.T) {
	store := withOutageStore(t)
	ts := initTestSetup(t, getTestConfig())
	req, ctx := createContext(ts)
	session, err := newAdminSessionToken(ts)
	require.NoError(t, err)
	req.Header.Set("Cookie", constants.AdminCookieName+"="+session)
	store.failDelete = true
	_, err = ts.GraphQLProvider.AdminLogout(ctx)
	require.ErrorContains(t, err, "could not sign out")
	store.failDelete = false
	_, err = ts.GraphQLProvider.AdminLogout(ctx)
	require.NoError(t, err, "the same cookie must work for another try")
}

// TestTokenExchangeDuringStoreOutage: whether the subject is still signed in is
// unknown, which is neither a yes nor an invalid_grant.
func TestTokenExchangeDuringStoreOutage(t *testing.T) {
	store := withOutageStore(t)
	ts := initTestSetup(t, getTestConfig())
	router := gin.New()
	router.POST("/oauth/token", ts.HttpProvider.TokenHandler())
	clientID, secret := newDelegationAgent(t, ts, "openid,profile,email")
	form := url.Values{
		"grant_type": {tokenExchangeGrant}, "resource": {"https://api.example.com/v1"},
		"subject_token": {testAccessToken(t, ts)}, "subject_token_type": {accessTokenType},
		"actor_token": {agentAccessToken(t, ts, router, clientID, secret)}, "actor_token_type": {accessTokenType},
	}
	store.down = true
	w := postTokenExchange(ts, router, form, clientID, secret)
	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Equal(t, "temporarily_unavailable", body["error"])
	store.down = false
	require.Equal(t, http.StatusOK, postTokenExchange(ts, router, form, clientID, secret).Code)
}

// TestPermissionChecksDuringStoreOutage: the caller is unknown for now, not
// refused, also where a validated token needs a permission.
func TestPermissionChecksDuringStoreOutage(t *testing.T) {
	store := withOutageStore(t)
	log := zerolog.Nop()
	engine, err := fgaengine.New(&fgaengine.Config{Store: fgaengine.StoreMemory, StoreName: "outage"}, &fgaengine.Dependencies{Log: &log})
	require.NoError(t, err)
	ts := withServiceDeps(t, func(d *service.Dependencies) { d.AuthzEngine = engine },
		func() *testSetup { return initTestSetup(t, getTestConfig()) })
	req, ctx := createContext(ts)
	access := mintClientAccessToken(t, ts, signUpUser(t, ts, ctx), testAuthorizerHost(ts), "", "")
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("X-Authorizer-URL", testAuthorizerHost(ts))
	check := &model.CheckPermissionsInput{Checks: []*model.PermissionCheckInput{{Relation: "can_view", Object: "document:1"}}}
	_, err = ts.GraphQLProvider.CheckPermissions(ctx, check)
	require.Error(t, err, "there is no permission model")
	require.NotContains(t, err.Error(), "unauthorized", "the caller must be known while the store works")
	store.down = true
	_, err = ts.GraphQLProvider.CheckPermissions(ctx, check)
	require.ErrorContains(t, err, "temporarily unavailable")
	store.down = false
	// The token itself is checked, then the lookup of the caller fails.
	store.failLookupsAfter = 1
	_, err = ts.GraphQLProvider.ValidateJWTToken(ctx, &model.ValidateJWTTokenRequest{
		TokenType: constants.TokenTypeAccessToken, Token: access,
		RequiredRelations: []*model.FgaRelationInput{{Relation: "can_view", Object: "document:1"}},
	})
	require.ErrorContains(t, err, "temporarily unavailable")
}

// TestMCPDuringStoreOutage: a 401 would make the client discard its token.
func TestMCPDuringStoreOutage(t *testing.T) {
	store := withOutageStore(t)
	cfg := getTestConfig()
	cfg.AuthorizerURL, cfg.MCPEnabled = "https://auth.example.com", true
	ts := initTestSetup(t, cfg)
	parsers.SetTrustedURL(cfg.AuthorizerURL)
	t.Cleanup(func() { parsers.SetTrustedURL("") })
	user, err := ts.StorageProvider.GetUserByEmail(context.Background(), signupUser(t, ts))
	require.NoError(t, err)
	router := mcpRouter(t, ts, cfg)
	bearer := mintStatefulAccessToken(t, ts, user, cfg.MCPResource())
	store.down = true
	w := mcpPost(t, router, bearer, initializeRPC)
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.Empty(t, w.Header().Get("WWW-Authenticate"))
	store.down = false
	require.Equal(t, http.StatusOK, mcpPost(t, router, bearer, initializeRPC).Code)
}
