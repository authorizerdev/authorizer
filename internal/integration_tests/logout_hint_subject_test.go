package integration_tests

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/token"
)

// TestLogoutGETRequiresHintForSignedInUser: a GET /logout with an
// id_token_hint signs the user out only when the hint was issued to the user
// signed in on this browser. Any valid ID token used to be enough, and anyone
// can get one for their own account, so <img src="/logout?id_token_hint=...">
// signed out every visitor.
func TestLogoutGETRequiresHintForSignedInUser(t *testing.T) {
	cfg := getTestConfig()
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)

	signup := func() (*schemas.User, string) {
		email := "logout_" + uuid.NewString() + "@authorizer.dev"
		password := "Password@123"
		_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: password, ConfirmPassword: password})
		require.NoError(t, err)
		user, err := ts.StorageProvider.GetUserByEmail(ctx, email)
		require.NoError(t, err)
		idToken, _, err := ts.TokenProvider.CreateIDToken(&token.AuthTokenConfig{
			User: user, HostName: testAuthorizerHost(ts), LoginMethod: constants.AuthRecipeMethodBasicAuth,
		})
		require.NoError(t, err)
		return user, idToken
	}
	victim, victimIDToken := signup()
	_, attackerIDToken := signup()

	newSession := func() (string, string) {
		sd, sessionToken, exp, err := ts.TokenProvider.CreateSessionToken(&token.AuthTokenConfig{
			User: victim, Nonce: uuid.NewString(), Roles: cfg.DefaultRoles,
			Scope: []string{"openid"}, LoginMethod: constants.AuthRecipeMethodBasicAuth,
		})
		require.NoError(t, err)
		key := constants.AuthRecipeMethodBasicAuth + ":" + victim.ID
		require.NoError(t, ts.MemoryStoreProvider.SetUserSession(key, constants.TokenTypeSessionToken+"_"+sd.Nonce, sessionToken, exp))
		return sessionToken, sd.Nonce
	}
	sessionAlive := func(nonce string) bool {
		v, err := ts.MemoryStoreProvider.GetUserSession(constants.AuthRecipeMethodBasicAuth+":"+victim.ID, constants.TokenTypeSessionToken+"_"+nonce)
		return err == nil && v != ""
	}

	router := gin.New()
	router.LoadHTMLFiles("../../web/templates/logout_confirm.tmpl", "../../web/templates/au_shell.tmpl")
	router.GET("/logout", ts.HttpProvider.LogoutHandler())
	get := func(hint, sessionToken string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodGet, "/logout?id_token_hint="+url.QueryEscape(hint), nil)
		req.AddCookie(&http.Cookie{Name: constants.AppCookieName + "_session", Value: sessionToken})
		router.ServeHTTP(w, req)
		return w
	}

	t.Run("another user's ID token only shows the confirmation page", func(t *testing.T) {
		sessionToken, nonce := newSession()
		w := get(attackerIDToken, sessionToken)
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, w.Body.String(), "<form", "confirmation page, not a logout")
		assert.True(t, sessionAlive(nonce), "the victim must still be signed in")
	})

	t.Run("the signed-in user's own ID token logs out", func(t *testing.T) {
		sessionToken, nonce := newSession()
		get(victimIDToken, sessionToken)
		assert.False(t, sessionAlive(nonce))
	})
}
