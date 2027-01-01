package integration_tests

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/token"
)

// outageStore is a session store whose lookups and deletions can be failed.
type outageStore struct {
	memory_store.Provider
	down, failDelete bool
	endedAll, tried  []string
}

var errStoreDown = errors.New("connection refused")

func (s *outageStore) GetUserSession(userID, key string) (string, error) {
	if s.down {
		return "", errStoreDown
	}
	return s.Provider.GetUserSession(userID, key)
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
	return s.Provider.DeleteAllUserSessions(userID)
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
}
