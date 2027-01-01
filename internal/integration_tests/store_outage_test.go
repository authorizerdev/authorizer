package integration_tests

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	authorizerv1 "github.com/authorizerdev/authorizer/gen/go/authorizer/v1"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/service"
	"github.com/authorizerdev/authorizer/internal/token"
)

// outageStore is a session store whose lookups and deletions can be failed.
type outageStore struct {
	memory_store.Provider
	down, failDelete, failDeleteAll bool
	failLookups                     int // how many of the next lookups fail
	failLookupsAfter                int // if set, lookups fail after this many
	endedAll, tried                 []string
}

var errStoreDown = errors.New("connection refused")

func (s *outageStore) GetUserSession(userID, key string) (string, error) {
	if s.failLookups > 0 {
		s.failLookups--
		return "", errStoreDown
	}
	if s.down {
		return "", errStoreDown
	}
	if s.failLookupsAfter > 0 {
		if s.failLookupsAfter--; s.failLookupsAfter == 0 {
			s.down = true
		}
	}
	return s.Provider.GetUserSession(userID, key)
}

func (s *outageStore) GetAndRemoveState(key string) (string, error) {
	if s.down {
		return "", errStoreDown
	}
	return s.Provider.GetAndRemoveState(key)
}

func (s *outageStore) DeleteUserSession(userID, key string) error {
	s.tried = append(s.tried, userID)
	if s.down || s.failDelete {
		return errStoreDown
	}
	return s.Provider.DeleteUserSession(userID, key)
}

func (s *outageStore) DeleteAllUserSessions(userID string) error {
	s.endedAll = append(s.endedAll, userID)
	if s.failDeleteAll {
		return errStoreDown
	}
	return s.Provider.DeleteAllUserSessions(userID)
}

func (s *outageStore) DeleteMfaSession(userID, key string) error {
	if s.failDelete {
		return errStoreDown
	}
	return s.Provider.DeleteMfaSession(userID, key)
}

func (s *outageStore) DeleteCache(key string) error {
	if s.failDelete {
		return errStoreDown
	}
	return s.Provider.DeleteCache(key)
}

func withOutageStore(t *testing.T) *outageStore {
	store := &outageStore{}
	testMemoryStore = func(p memory_store.Provider) memory_store.Provider { store.Provider = p; return store }
	t.Cleanup(func() { testMemoryStore = nil })
	return store
}

// TestStoreOutageIsNotAVerdict: while sessions cannot be looked up, a token is
// neither valid, invalid nor revoked. Answering "revoked" leaves a live token
// behind, and "invalid" signs the user out.
func TestStoreOutageIsNotAVerdict(t *testing.T) {
	store := withOutageStore(t)
	ts, _, authToken := setupIntrospectTest(t)
	access := authToken.AccessToken.Token
	_, ctx := createContext(ts)
	store.down = true

	require.Equal(t, http.StatusServiceUnavailable, postRevoke(t, ts, access, "").Code, "revoke")

	router := gin.New()
	router.POST("/oauth/introspect", ts.HttpProvider.IntrospectHandler())
	w := httptest.NewRecorder()
	form := url.Values{"token": {access}, "client_id": {ts.Config.ClientID}, "client_secret": {ts.Config.ClientSecret}}
	r, _ := http.NewRequest(http.MethodPost, "/oauth/introspect", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Host = "localhost"
	router.ServeHTTP(w, r)
	require.Equal(t, http.StatusServiceUnavailable, w.Code, "introspect: %s", w.Body.String())

	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	req.Host = "localhost"
	_, err := ts.TokenProvider.ValidateAccessToken(&gin.Context{Request: req}, access)
	require.ErrorIs(t, err, token.ErrTemporarilyUnavailable)
	_, err = ts.TokenProvider.ValidateBrowserSession(&gin.Context{Request: req}, authToken.FingerPrintHash)
	require.ErrorIs(t, err, token.ErrTemporarilyUnavailable)

	ts.GinContext.Request.Header.Set("Cookie", constants.AppCookieName+"_session="+authToken.FingerPrintHash)
	_, err = ts.GraphQLProvider.Session(ctx, nil)
	require.ErrorContains(t, err, "temporarily unavailable")
	_, err = ts.GraphQLProvider.ValidateSession(ctx, &model.ValidateSessionRequest{Cookie: authToken.FingerPrintHash})
	require.ErrorContains(t, err, "temporarily unavailable")
	_, err = ts.GraphQLProvider.ValidateJWTToken(ctx, &model.ValidateJWTTokenRequest{TokenType: constants.TokenTypeAccessToken, Token: access})
	require.ErrorContains(t, err, "temporarily unavailable")
	_, err = ts.GraphQLProvider.Logout(ctx)
	require.ErrorContains(t, err, "could not end the session yet", "sign-out must be attempted even so")
	require.NotEmpty(t, store.tried)

	// An ID token has the session's nonce too, but revoking it ends nothing.
	store.tried = nil
	require.Equal(t, http.StatusServiceUnavailable, postRevoke(t, ts, authToken.IDToken.Token, "").Code)
	require.Empty(t, store.tried)

	router.GET("/userinfo", ts.HttpProvider.UserInfoHandler())
	w = httptest.NewRecorder()
	r, _ = http.NewRequest(http.MethodGet, "/userinfo", nil)
	r.Host = "localhost"
	r.Header.Set("Authorization", "Bearer "+access)
	router.ServeHTTP(w, r)
	require.Equal(t, http.StatusServiceUnavailable, w.Code, "userinfo: %s", w.Body.String())

	// Nothing above ended the session or made it unusable.
	store.down = false
	require.True(t, accessTokenStillValidates(t, ts, access))
}

// TestRefreshDuringStoreOutage: the client must keep a refresh token that could
// not be checked, and a stolen family that could not be ended must not live on.
func TestRefreshDuringStoreOutage(t *testing.T) {
	store := withOutageStore(t)
	ts := initTestSetup(t, getTestConfig())
	registerTestClient(t, ts, "outage-client", "outage-secret")
	basic := []string{"outage-client", "outage-secret"}
	router, code, verifier := offlineAccessSessionForEmail(t, ts, "outage-client", signupUser(t, ts))
	// The code is still there, so the client is told to try again with it.
	store.down = true
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier}, "redirect_uri": {"http://localhost:3000/callback"}}
	require.Equal(t, http.StatusServiceUnavailable, exchangeCode(router, form, basic).Code)
	store.down = false
	stolen := exchangeForRefresh(t, router, code, verifier, basic)

	store.down = true
	w := doRefresh(router, stolen, basic)
	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	store.down = false
	live := refreshOK(t, router, refreshOK(t, router, stolen, basic), basic)

	store.failDelete = true
	require.Equal(t, http.StatusBadRequest, doRefresh(router, stolen, basic).Code)
	store.failDelete = false
	sub := decodeJWTPayloadUnverified(t, live)["sub"].(string)
	require.Equal(t, []string{sub}, store.endedAll)
	require.Equal(t, http.StatusBadRequest, doRefresh(router, live, basic).Code, "the stolen family must be dead")
	rows := userRows(t, ts, sub)[constants.AuditRefreshTokenReuseEvent]
	require.NotEmpty(t, rows)
	require.Equal(t, "all_sessions", rows[0]["revoked"])

	// Nothing could be revoked and nothing will retry: the client must keep the
	// token, so that the theft is noticed again.
	router, code, verifier = offlineAccessSessionForEmail(t, ts, "outage-client", signupUser(t, ts))
	stolen = exchangeForRefresh(t, router, code, verifier, basic)
	live = refreshOK(t, router, refreshOK(t, router, stolen, basic), basic)
	store.failDelete, store.failDeleteAll = true, true
	require.Equal(t, http.StatusServiceUnavailable, doRefresh(router, stolen, basic).Code)
	store.failDelete, store.failDeleteAll = false, false
	sub = decodeJWTPayloadUnverified(t, live)["sub"].(string)
	require.Equal(t, "failed", userRows(t, ts, sub)[constants.AuditRefreshTokenReuseEvent][0]["revoked"])
	require.Equal(t, http.StatusBadRequest, doRefresh(router, stolen, basic).Code)
	require.Equal(t, http.StatusBadRequest, doRefresh(router, live, basic).Code, "the second try must end the family")
}

// TestAgentGateHoldsWhenALookupFails: a public RPC resolves the caller twice,
// for the gate and again in the handler. If only the first fails, an agent's
// token must still be refused, or it could add its own passkey to the user.
func TestAgentGateHoldsWhenALookupFails(t *testing.T) {
	store := withOutageStore(t)
	ts := initTestSetup(t, getTestConfig())
	router := gin.New()
	router.POST("/oauth/token", ts.HttpProvider.TokenHandler())
	delegated, _, _ := mintDelegatedViaEndpoint(t, ts, router, testAuthorizerHost(ts))
	ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs(
		"authorization", "Bearer "+delegated, "x-authorizer-url", testAuthorizerHost(ts)))
	client := publicClientForSetup(t, ts)

	store.failLookups = 2 // as a first-party token, then as an agent's
	_, err := client.WebauthnRegistrationOptions(ctx, &authorizerv1.WebauthnRegistrationOptionsRequest{})
	require.Zero(t, store.failLookups, "both lookups of the gate must have failed")
	require.Equal(t, codes.Unavailable, status.Code(err), "%v", err)

	// The service refuses it too, whatever a transport lets through.
	req, _ := http.NewRequest(http.MethodPost, "/", nil)
	req.Host = strings.TrimPrefix(testAuthorizerHost(ts), "http://")
	req.Header.Set("Authorization", "Bearer "+delegated)
	_, err = ts.ServiceProvider.WebauthnRegistrationOptions(context.Background(), service.RequestMetadata{Request: req, HostURL: testAuthorizerHost(ts)}, nil, nil)
	require.ErrorContains(t, err, "a delegated token may not register a passkey")
}

// TestSilentSignInDuringStoreOutage: login_required makes an application sign its
// user out, so prompt=none must not answer it for a session it could not check.
func TestSilentSignInDuringStoreOutage(t *testing.T) {
	store := withOutageStore(t)
	ts, _, authToken := setupIntrospectTest(t)
	router := gin.New()
	router.GET("/authorize", ts.HttpProvider.AuthorizeHandler())
	ask := func() string {
		w := doAuthorizeGET(router, url.Values{
			"client_id": {ts.Config.ClientID}, "response_type": {"code"}, "redirect_uri": {"http://localhost:3000/callback"},
			"state": {"s"}, "response_mode": {"query"}, "scope": {"openid"}, "prompt": {"none"},
			"code_challenge": {strings.Repeat("a", 43)}, "code_challenge_method": {"S256"},
		}, authToken.FingerPrintHash)
		return w.Header().Get("Location")
	}
	store.down = true
	require.Contains(t, ask(), "error=temporarily_unavailable")
	store.down = false
	require.Contains(t, ask(), "code=", "the session must have survived")
}
