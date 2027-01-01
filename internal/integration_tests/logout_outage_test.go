package integration_tests

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/http_handlers"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/service"
	"github.com/authorizerdev/authorizer/internal/token"
)

// failingSignOut is a session store that can look sessions up but not end them.
type failingSignOut struct{ memory_store.Provider }

func (failingSignOut) DeleteUserSession(string, string) error {
	return errors.New("store is down")
}

// TestSignOutReportsAnOutage: a session that could not be ended is still valid,
// so neither sign-out may answer that it was. This browser must forget it even
// so: the next page would otherwise renew it, past any retry.
func TestSignOutReportsAnOutage(t *testing.T) {
	cfg := getTestConfig()
	ts := withServiceDeps(t, func(d *service.Dependencies) { d.MemoryStoreProvider = failingSignOut{d.MemoryStoreProvider} },
		func() *testSetup { return initTestSetup(t, cfg) })
	req, ctx := createContext(ts)
	email, password := "logout_"+uuid.NewString()+"@authorizer.dev", "Password@123"
	_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: password, ConfirmPassword: password})
	require.NoError(t, err)
	user, err := ts.StorageProvider.GetUserByEmail(ctx, email)
	require.NoError(t, err)
	sd, sessionToken, exp, err := ts.TokenProvider.CreateSessionToken(&token.AuthTokenConfig{
		User: user, Nonce: uuid.NewString(), Roles: cfg.DefaultRoles,
		Scope: []string{"openid"}, LoginMethod: constants.AuthRecipeMethodBasicAuth,
	})
	require.NoError(t, err)
	require.NoError(t, ts.MemoryStoreProvider.SetUserSession(constants.AuthRecipeMethodBasicAuth+":"+user.ID,
		constants.TokenTypeSessionToken+"_"+sd.Nonce, sessionToken, exp))
	cookie := &http.Cookie{Name: constants.AppCookieName + "_session", Value: sessionToken}

	t.Run("graphql", func(t *testing.T) {
		req.Header.Set("Cookie", cookie.String())
		_, err := ts.GraphQLProvider.Logout(ctx)
		require.ErrorContains(t, err, "could not end the session yet")
		require.Empty(t, latestAppSessionCookie(ts))
	})

	t.Run("browser", func(t *testing.T) {
		h, err := http_handlers.New(cfg, &http_handlers.Dependencies{
			Log: ts.Logger, AuditProvider: ts.AuditProvider, StorageProvider: ts.StorageProvider,
			TokenProvider: ts.TokenProvider, MemoryStoreProvider: failingSignOut{ts.MemoryStoreProvider},
		})
		require.NoError(t, err)
		router := gin.New()
		router.POST("/logout", h.LogoutHandler())
		w := httptest.NewRecorder()
		r, _ := http.NewRequest(http.MethodPost, "/logout", nil)
		r.AddCookie(cookie)
		router.ServeHTTP(w, r)
		require.Equal(t, http.StatusServiceUnavailable, w.Code)
		require.Contains(t, w.Header().Get("Set-Cookie"), cookie.Name+"=;")
		// The attempt is on record, as unfinished.
		rows := userRows(t, ts, user.ID)[constants.AuditSessionTerminatedEvent]
		require.Len(t, rows, 1)
		require.Equal(t, "pending", rows[0]["session_ended"])
	})
}
