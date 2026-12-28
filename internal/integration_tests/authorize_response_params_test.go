package integration_tests

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The caller's `state` is echoed to the client's redirect_uri. Unescaped, a
// state containing '&' adds parameters of its own there, such as a second
// `code` that the client may read instead of the real one.
func TestAuthorizeResponseEscapesState(t *testing.T) {
	const state = "st&code=injected&access_token=injected+%41#x"
	for _, tc := range []struct{ responseType, mode string }{
		{"code", "query"},
		{"code", "fragment"},
		{"code token", "fragment"},
		{"code id_token", "fragment"},
		{"code id_token token", "fragment"},
		{"id_token token", "fragment"},
		{"token", "fragment"},
		{"id_token", "fragment"},
	} {
		t.Run(tc.responseType+" "+tc.mode, func(t *testing.T) {
			ts := initTestSetup(t, getTestConfig())
			router, session := mcpSession(t, ts, []string{"openid"})
			w := doAuthorizeGET(router, url.Values{
				"client_id":             {ts.Config.ClientID},
				"response_type":         {tc.responseType},
				"response_mode":         {tc.mode},
				"redirect_uri":          {"http://localhost:3000/callback"},
				"scope":                 {"openid"},
				"state":                 {state},
				"nonce":                 {uuid.NewString()},
				"code_challenge":        {s256Challenge(dcrVerifier)},
				"code_challenge_method": {"S256"},
			}, session)
			require.Equal(t, http.StatusFound, w.Code, w.Body.String())
			sep := "?"
			if tc.mode == "fragment" {
				sep = "#"
			}
			_, raw, found := strings.Cut(w.Header().Get("Location"), sep)
			require.True(t, found)
			params, err := url.ParseQuery(raw)
			require.NoError(t, err)
			assert.Equal(t, []string{state}, params["state"], "state must come back exactly as sent")
			assert.NotContains(t, params["code"], "injected")
			assert.NotContains(t, params["access_token"], "injected")
		})
	}
}

// A self-registered client may only use response_type=code. The hybrid types
// put tokens in the URL fragment just as the implicit ones do.
func TestSelfRegisteredClientMayOnlyUseCode(t *testing.T) {
	cfg := getTestConfig()
	cfg.EnableDynamicClientRegistration = true
	ts := initTestSetup(t, cfg)
	router := dcrRouter(ts)
	const redirectURI = "http://localhost:3999/callback"
	status, body := registerClient(t, router,
		`{"client_name":"App","redirect_uris":["`+redirectURI+`"],"token_endpoint_auth_method":"none"}`)
	require.Equal(t, http.StatusCreated, status)
	_, session := mcpSession(t, ts, []string{"openid"})

	for _, rt := range []string{"code token", "code id_token", "code id_token token", "token", "id_token", "id_token token"} {
		t.Run(rt, func(t *testing.T) {
			w := doAuthorizeGET(router, url.Values{
				"client_id":             {body["client_id"].(string)},
				"response_type":         {rt},
				"response_mode":         {"fragment"},
				"redirect_uri":          {redirectURI},
				"scope":                 {"openid"},
				"state":                 {uuid.NewString()},
				"nonce":                 {uuid.NewString()},
				"code_challenge":        {s256Challenge(dcrVerifier)},
				"code_challenge_method": {"S256"},
			}, session)
			assert.Equal(t, http.StatusBadRequest, w.Code)
			assert.Contains(t, w.Body.String(), "unsupported_response_type")
		})
	}
}
