package integration_tests

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
)

var consentIDPattern = regexp.MustCompile(`name="consent_id" value="([^"]+)"`)

// selfRegisteredApp is a third-party application that registered itself
// (RFC 7591) with a server a user is signed in to. It drives the flows an
// untrusted app controls.
type selfRegisteredApp struct {
	ts       *testSetup
	router   http.Handler
	clientID string
	redirect string
	session  string // the user's browser session
}

func newSelfRegisteredApp(t *testing.T, scope ...string) *selfRegisteredApp {
	t.Helper()
	cfg := getTestConfig()
	cfg.EnableDynamicClientRegistration = true
	ts := initTestSetup(t, cfg)
	router := dcrRouter(ts)
	redirect := "http://localhost:3999/callback"
	status, body := registerClient(t, router,
		`{"client_name":"Third party","redirect_uris":["`+redirect+`"],"token_endpoint_auth_method":"none"}`)
	require.Equal(t, http.StatusCreated, status, "%v", body)
	_, session := mcpSession(t, ts, scope)
	return &selfRegisteredApp{ts: ts, router: router, clientID: body["client_id"].(string), redirect: redirect, session: session}
}

func (a *selfRegisteredApp) query(scope, nonce string) url.Values {
	q := url.Values{
		"response_type": {"code"}, "response_mode": {"query"}, "client_id": {a.clientID}, "redirect_uri": {a.redirect},
		"scope": {scope}, "state": {uuid.NewString()},
		"code_challenge": {s256Challenge(dcrVerifier)}, "code_challenge_method": {"S256"},
	}
	if nonce != "" {
		q.Set("nonce", nonce)
	}
	return q
}

// approve runs /authorize and the consent page in the user's browser and
// returns the code the app receives.
func (a *selfRegisteredApp) approve(t *testing.T, q url.Values) string {
	t.Helper()
	page := doAuthorizeGET(a.router, q, a.session)
	m := consentIDPattern.FindStringSubmatch(page.Body.String())
	require.Len(t, m, 2, "expected the consent page: %d %s", page.Code, page.Body.String())

	form := url.Values{"consent_id": {m[1]}, "action": {"approve"}}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/authorize/consent", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: constants.AppCookieName + "_session", Value: a.session})
	a.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusFound, w.Code, w.Body.String())

	resumed, err := url.Parse(w.Header().Get("Location"))
	require.NoError(t, err)
	w = doAuthorizeGET(a.router, resumed.Query(), a.session)
	return a.codeFrom(t, w)
}

// codeFrom returns the code /authorize sent the app, and keeps the browser
// session, which every answered /authorize request rolls over.
func (a *selfRegisteredApp) codeFrom(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	require.True(t, strings.HasPrefix(w.Header().Get("Location"), a.redirect+"?"),
		"expected the app's redirect_uri: %d %s", w.Code, w.Header().Get("Location"))
	a.session = sessionCookieValue(t, w)
	require.NotEmpty(t, a.session)
	return codeFromRedirect(t, w)
}

// sessionCookieValue returns the browser session a response sets, "" if none.
func sessionCookieValue(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	for _, c := range w.Result().Cookies() {
		if c.Name == constants.AppCookieName+"_session" {
			v, err := url.QueryUnescape(c.Value)
			require.NoError(t, err)
			return v
		}
	}
	return ""
}

// redeem exchanges a code as clientID, with this app's redirect_uri and verifier.
func (a *selfRegisteredApp) redeem(t *testing.T, code, clientID string) (int, map[string]any) {
	t.Helper()
	return postToken(t, a.router, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {a.redirect},
		"client_id": {clientID}, "code_verifier": {dcrVerifier},
	})
}
