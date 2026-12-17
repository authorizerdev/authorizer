package integration_tests

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/parsers"
	"github.com/authorizerdev/authorizer/internal/token"
)

// TestLogoutConfirmationFormSignsOut: the "Sign out" button on the logout
// confirmation page submits a plain HTML form, which can carry neither
// Content-Type: application/json nor X-Requested-With. The CSRF middleware
// demanded one of them, so the button failed with csrf_validation_failed on
// every click. It now passes when the Origin is this server's own, and only
// then.
func TestLogoutConfirmationFormSignsOut(t *testing.T) {
	cfg := getTestConfig()
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)

	email := "logout_form_" + uuid.NewString() + "@authorizer.dev"
	password := "Password@123"
	_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: password, ConfirmPassword: password})
	require.NoError(t, err)
	user, err := ts.StorageProvider.GetUserByEmail(ctx, email)
	require.NoError(t, err)

	newSession := func() (string, string) {
		sd, sessionToken, exp, err := ts.TokenProvider.CreateSessionToken(&token.AuthTokenConfig{
			User: user, Nonce: uuid.NewString(), Roles: cfg.DefaultRoles,
			Scope: []string{"openid"}, LoginMethod: constants.AuthRecipeMethodBasicAuth,
		})
		require.NoError(t, err)
		key := constants.AuthRecipeMethodBasicAuth + ":" + user.ID
		require.NoError(t, ts.MemoryStoreProvider.SetUserSession(key, constants.TokenTypeSessionToken+"_"+sd.Nonce, sessionToken, exp))
		return sessionToken, sd.Nonce
	}
	sessionAlive := func(nonce string) bool {
		v, err := ts.MemoryStoreProvider.GetUserSession(constants.AuthRecipeMethodBasicAuth+":"+user.ID, constants.TokenTypeSessionToken+"_"+nonce)
		return err == nil && v != ""
	}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(ts.HttpProvider.CSRFMiddleware())
	router.LoadHTMLFiles("../../web/templates/logout_confirm.tmpl", "../../web/templates/au_shell.tmpl")
	router.GET("/logout", ts.HttpProvider.LogoutHandler())
	router.POST("/logout", ts.HttpProvider.LogoutHandler())

	// The confirmation page must still be what the form posts from.
	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/logout", nil)
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `<form method="POST" action="/logout">`)

	// submit posts the confirmation form exactly as a browser does: form
	// encoded, no X-Requested-With, with the given Origin and Referer.
	submit := func(sessionToken, origin, referer string) *httptest.ResponseRecorder {
		form := url.Values{"redirect_uri": {""}, "post_logout_redirect_uri": {""}, "state": {""}}
		req, _ := http.NewRequest(http.MethodPost, "/logout", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin == "self" {
			origin = parsers.GetHostFromRequest(req)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if referer != "" {
			req.Header.Set("Referer", referer)
		}
		req.AddCookie(&http.Cookie{Name: constants.AppCookieName + "_session", Value: sessionToken})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	t.Run("the form submitted from this server signs out", func(t *testing.T) {
		sessionToken, nonce := newSession()
		w := submit(sessionToken, "self", "")
		assert.NotContains(t, w.Body.String(), "csrf_validation_failed")
		assert.False(t, sessionAlive(nonce), "the session must be gone")
	})

	t.Run("the same form from an allow-listed but different origin is refused", func(t *testing.T) {
		sessionToken, nonce := newSession()
		w := submit(sessionToken, cfg.AllowedOrigins[0], "")
		assert.Equal(t, http.StatusForbidden, w.Code)
		assert.Contains(t, w.Body.String(), "csrf_validation_failed")
		assert.True(t, sessionAlive(nonce))
	})

	t.Run("a cross-site form is refused", func(t *testing.T) {
		sessionToken, nonce := newSession()
		w := submit(sessionToken, "https://attacker.example.com", "")
		assert.Equal(t, http.StatusForbidden, w.Code)
		assert.True(t, sessionAlive(nonce))
	})

	t.Run("a same-origin Referer without Origin is refused", func(t *testing.T) {
		sessionToken, nonce := newSession()
		req, _ := http.NewRequest(http.MethodPost, "/logout", nil)
		w := submit(sessionToken, "", parsers.GetHostFromRequest(req)+"/logout")
		assert.Equal(t, http.StatusForbidden, w.Code)
		assert.True(t, sessionAlive(nonce))
	})
}
