package integration_tests

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/cookie"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
)

const notIssuedToThisClient = "The authorization code was not issued to this client"

// TestNonceCannotChooseTheCodesClient pins that an application cannot use its
// nonce to rebind its own code to another client: the state of a code is one
// delimited text, and a nonce containing the delimiter used to shift its own
// values into the redirect_uri, resource and client slots.
func TestNonceCannotChooseTheCodesClient(t *testing.T) {
	app := newSelfRegisteredApp(t, "openid")
	server := app.ts.Config.ClientID
	injected := "n@@" + url.QueryEscape(app.redirect) + "@@@@" + server

	for name, nonce := range map[string]string{"ordinary nonce": "ordinary", "nonce with delimiter": injected} {
		t.Run(name, func(t *testing.T) {
			status, body := app.redeem(t, app.approve(t, app.query("openid", nonce)), server)
			require.Equal(t, http.StatusBadRequest, status, "a third-party code was redeemed as the server's client: %v", body)
			assert.Equal(t, notIssuedToThisClient, body["error_description"])

			status, body = app.redeem(t, app.approve(t, app.query("openid", nonce)), app.clientID)
			require.Equal(t, http.StatusOK, status, "the app itself still redeems its code: %v", body)
			assert.Equal(t, nonce, idTokenNonce(t, app.ts, body["id_token"]))
		})
	}

	t.Run("a login completes no code", func(t *testing.T) {
		q := app.query("openid", injected)
		w := doAuthorizeGET(app.router, q, "")
		require.Equal(t, http.StatusFound, w.Code)
		login, err := url.Parse(w.Header().Get("Location"))
		require.NoError(t, err)
		require.Empty(t, login.Query().Get("code"), "the app's code is minted after consent only")
		loginWithState(t, app.ts, q.Get("state"), w.Result().Cookies())
		// Nor may the login have activated what the nonce names.
		for _, code := range []string{"n", injected} {
			status, body := app.redeem(t, code, server)
			require.Equal(t, http.StatusBadRequest, status, "%v", body)
			assert.Equal(t, "invalid_grant", body["error"])
		}
	})
}

// TestBareNonceCannotForgeAnAuthorizeState covers requests without a code flow,
// which store the nonce alone. A nonce with the delimiter used to be read back
// as a complete authorize state, so a login finishing that state issued a code
// whose value, client and PKCE challenge the caller chose.
func TestBareNonceCannotForgeAnAuthorizeState(t *testing.T) {
	ts := initTestSetup(t, getTestConfig())
	router, _ := mcpSession(t, ts, []string{"openid"})
	const (
		redirect = "http://localhost:3000/callback"
		verifier = "bare-nonce-verifier-long-enough-to-be-valid-00000000"
	)
	// The attacker picks the binding too, so the login needs no real cookie.
	const binding = "attacker-binding"
	forgedCode := uuid.NewString()
	nonce := forgedCode + "@@" + s256Challenge(verifier) + "::S256@@n@@" + url.QueryEscape(redirect) + "@@@@" +
		ts.Config.ClientID + "@@" + url.QueryEscape(crypto.HashSessionValue(binding))
	state := uuid.NewString()
	w := doAuthorizeGET(router, url.Values{
		"client_id": {ts.Config.ClientID}, "response_type": {"id_token"}, "redirect_uri": {redirect}, "state": {state},
		"nonce": {nonce}, "response_mode": {"fragment"}, "scope": {"openid"},
	}, "")
	require.Equal(t, http.StatusFound, w.Code)

	res := loginWithState(t, ts, state, []*http.Cookie{cookie.BuildAuthorizeBindingCookie(binding, false)})
	assert.Equal(t, nonce, idTokenNonce(t, ts, *res.IDToken), "the nonce is only ever a nonce")

	status, body := postToken(t, router, url.Values{
		"grant_type": {"authorization_code"}, "code": {forgedCode}, "redirect_uri": {redirect},
		"client_id": {ts.Config.ClientID}, "code_verifier": {verifier},
	})
	require.Equal(t, http.StatusBadRequest, status, "a code the caller invented was redeemed: %v", body)
	assert.Equal(t, "invalid_grant", body["error"])
}

// TestNonceRoundTripsIntoIDToken pins that escaping the stored nonce is
// invisible to clients: the id_token carries exactly what /authorize received.
func TestNonceRoundTripsIntoIDToken(t *testing.T) {
	ts := initTestSetup(t, getTestConfig())
	const (
		redirect = "http://localhost:3000/callback"
		verifier = "nonce-roundtrip-verifier-long-enough-to-be-valid-000"
	)
	for _, nonce := range []string{"plain", "a@b", "a@@b", "100%", "%40", "a+b c", "nönçé-日本語"} {
		t.Run(nonce, func(t *testing.T) {
			q := url.Values{
				"client_id": {ts.Config.ClientID}, "redirect_uri": {redirect}, "nonce": {nonce}, "scope": {"openid"},
				"code_challenge": {s256Challenge(verifier)}, "code_challenge_method": {"S256"},
			}
			redeem := func(router http.Handler, code string) {
				t.Helper()
				status, body := postToken(t, router, url.Values{
					"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect},
					"client_id": {ts.Config.ClientID}, "code_verifier": {verifier},
				})
				require.Equal(t, http.StatusOK, status, "%v", body)
				assert.Equal(t, nonce, idTokenNonce(t, ts, body["id_token"]))
			}
			router, session := mcpSession(t, ts, []string{"openid"})

			// Signed in already: the code comes straight from /authorize.
			q.Set("response_type", "code")
			q.Set("response_mode", "query")
			q.Set("state", uuid.NewString())
			redeem(router, codeFromRedirect(t, doAuthorizeGET(router, q, session)))

			// Signed out: a login completes the pending code.
			q.Set("state", uuid.NewString())
			w := doAuthorizeGET(router, q, "")
			loginURL, err := url.Parse(w.Header().Get("Location"))
			require.NoError(t, err)
			assert.Equal(t, nonce, loginURL.Query().Get("nonce"))
			loginWithState(t, ts, q.Get("state"), w.Result().Cookies())
			redeem(router, loginURL.Query().Get("code"))

			// Signed out, no code flow: the login itself returns the id_token.
			q.Set("response_type", "id_token")
			q.Set("response_mode", "fragment")
			q.Set("state", uuid.NewString())
			w = doAuthorizeGET(router, q, "")
			res := loginWithState(t, ts, q.Get("state"), w.Result().Cookies())
			assert.Equal(t, nonce, idTokenNonce(t, ts, *res.IDToken))
		})
	}
}

// loginWithState signs a new user up, then signs them in with a password on
// behalf of the /authorize request named by state.
func loginWithState(t *testing.T, ts *testSetup, state string, cookies []*http.Cookie) *model.AuthResponse {
	t.Helper()
	email, password := "state_login_"+uuid.NewString()+"@authorizer.dev", "Password@123"
	_, ctx := createContext(ts)
	_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: password, ConfirmPassword: password})
	require.NoError(t, err)
	req, ctx := createContext(ts)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	res, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &email, Password: password, State: refs.NewStringRef(state)})
	require.NoError(t, err)
	require.NotNil(t, res.IDToken)
	return res
}

func idTokenNonce(t *testing.T, ts *testSetup, idToken any) any {
	t.Helper()
	tok, _ := idToken.(string)
	require.NotEmpty(t, tok)
	claims, err := ts.TokenProvider.ParseJWTToken(tok)
	require.NoError(t, err)
	return claims["nonce"]
}
