package integration_tests

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/http_handlers"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/service"
	"github.com/authorizerdev/authorizer/internal/token"
)

// failingSignOut is a session store that can look sessions up but not end them.
type failingSignOut struct {
	memory_store.Provider
	err error
}

func (s *failingSignOut) DeleteUserSession(string, string) error { return s.err }

// TestSignOutReportsAnOutage: a session that could not be ended is still valid,
// so neither sign-out may answer that it was. If it will be ended later, this
// browser must forget it: the next page would renew it, past the retry. If not,
// the cookie is what a second try needs.
func TestSignOutReportsAnOutage(t *testing.T) {
	for name, tc := range map[string]struct {
		err       error
		outcome   string
		forgotten bool
	}{
		"retried":     {errors.Join(memory_store.ErrRetryScheduled, errStoreDown), "pending", true},
		"not retried": {errStoreDown, "failed", false},
	} {
		t.Run(name, func(t *testing.T) {
			ts := withServiceDeps(t, func(d *service.Dependencies) {
				d.MemoryStoreProvider = &failingSignOut{d.MemoryStoreProvider, tc.err}
			}, func() *testSetup { return initTestSetup(t, getTestConfig()) })
			email := signupUser(t, ts)
			req, ctx := createContext(ts)
			user, err := ts.StorageProvider.GetUserByEmail(ctx, email)
			require.NoError(t, err)
			sd, sessionToken, exp, err := ts.TokenProvider.CreateSessionToken(&token.AuthTokenConfig{
				User: user, Nonce: uuid.NewString(), Roles: ts.Config.DefaultRoles,
				Scope: []string{"openid"}, LoginMethod: constants.AuthRecipeMethodBasicAuth,
			})
			require.NoError(t, err)
			require.NoError(t, ts.MemoryStoreProvider.SetUserSession(constants.AuthRecipeMethodBasicAuth+":"+user.ID,
				constants.TokenTypeSessionToken+"_"+sd.Nonce, sessionToken, exp))
			cookie := &http.Cookie{Name: constants.AppCookieName + "_session", Value: sessionToken}
			cleared := func(h http.Header) bool {
				return strings.Contains(strings.Join(h.Values("Set-Cookie"), ";"), cookie.Name+"=;")
			}

			req.Header.Set("Cookie", cookie.String())
			before := ts.GinContext.Writer.Header().Values("Set-Cookie")
			_, err = ts.GraphQLProvider.Logout(ctx)
			require.ErrorContains(t, err, "could not end the session yet")
			after := ts.GinContext.Writer.Header().Values("Set-Cookie")
			require.Equal(t, tc.forgotten, cleared(http.Header{"Set-Cookie": after[len(before):]}))
			rows := userRows(t, ts, user.ID)[constants.AuditLogoutEvent]
			require.Len(t, rows, 1)
			require.Equal(t, tc.outcome, rows[0]["session_ended"])

			h, err := http_handlers.New(ts.Config, &http_handlers.Dependencies{
				Log: ts.Logger, AuditProvider: ts.AuditProvider, StorageProvider: ts.StorageProvider,
				TokenProvider: ts.TokenProvider, MemoryStoreProvider: &failingSignOut{ts.MemoryStoreProvider, tc.err},
			})
			require.NoError(t, err)
			router := gin.New()
			router.POST("/logout", h.LogoutHandler())
			w := httptest.NewRecorder()
			r, _ := http.NewRequest(http.MethodPost, "/logout", nil)
			r.AddCookie(cookie)
			router.ServeHTTP(w, r)
			require.Equal(t, http.StatusServiceUnavailable, w.Code)
			require.Equal(t, tc.forgotten, cleared(w.Header()))
			rows = userRows(t, ts, user.ID)[constants.AuditSessionTerminatedEvent]
			require.Len(t, rows, 1)
			require.Equal(t, tc.outcome, rows[0]["session_ended"])
		})
	}
}
