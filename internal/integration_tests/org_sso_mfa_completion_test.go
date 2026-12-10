package integration_tests

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
)

// authEventRecorder is a webhook sink recording (event, auth_recipe) pairs.
type authEventRecorder struct {
	mu     sync.Mutex
	events []string // "event_name/auth_recipe"
	srv    *httptest.Server
}

func newAuthEventRecorder(t *testing.T) *authEventRecorder {
	t.Helper()
	r := &authEventRecorder{}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		var p struct {
			EventName  string `json:"event_name"`
			AuthRecipe string `json:"auth_recipe"`
		}
		if json.Unmarshal(body, &p) == nil && p.EventName != "" {
			r.mu.Lock()
			r.events = append(r.events, p.EventName+"/"+p.AuthRecipe)
			r.mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

// count waits for asynchronous delivery to settle, then counts entry.
func (r *authEventRecorder) count(entry string) int {
	time.Sleep(300 * time.Millisecond)
	deadline := time.Now().Add(3 * time.Second)
	for {
		r.mu.Lock()
		n := 0
		for _, e := range r.events {
			if e == entry {
				n++
			}
		}
		r.mu.Unlock()
		if n > 0 || time.Now().After(deadline) {
			return n
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (r *authEventRecorder) reset() {
	time.Sleep(300 * time.Millisecond)
	r.mu.Lock()
	r.events = nil
	r.mu.Unlock()
}

func registerAuthHooks(t *testing.T, ts *testSetup, ctx context.Context, endpoint string) {
	t.Helper()
	setAdminCookie(t, ts)
	for _, ev := range []string{constants.UserSignUpWebhookEvent, constants.UserLoginWebhookEvent} {
		desc := "hook " + ev
		_, err := ts.GraphQLProvider.AddWebhook(ctx, &model.AddWebhookRequest{EventName: ev, Endpoint: endpoint, Enabled: true, EventDescription: &desc})
		require.NoError(t, err)
	}
	clearCookies(ts)
}

func accessTokenClaims(t *testing.T, tok string) map[string]interface{} {
	t.Helper()
	return rvClaimsOf(t, tok)
}

// ssoAuditCount counts audit entries of action for userID.
func ssoAuditCount(t *testing.T, ts *testSetup, ctx context.Context, action, userID string) int {
	t.Helper()
	time.Sleep(200 * time.Millisecond)
	logs, _, err := ts.StorageProvider.ListAuditLogs(ctx, &model.Pagination{Limit: 100, Page: 1}, map[string]interface{}{"action": action})
	require.NoError(t, err)
	n := 0
	for _, l := range logs {
		if l.ActorID == userID {
			n++
		}
	}
	return n
}

func ssoSuccessAction(proto string) string {
	if proto == "saml" {
		return constants.AuditSAMLACSSuccessEvent
	}
	return constants.AuditSSOCallbackSuccessEvent
}

// An org SSO login held for MFA lands on the hosted login UI with the app's
// redirect_uri and state, and once MFA completes it is recorded exactly like
// the SSO login it was: an sso session, a user.login event for sso, the SSO
// success audit event, and the address left as unverified as SSO left it.
func TestOrgSSOMFACompletesAsSSOLogin(t *testing.T) {
	for _, proto := range []string{"saml", "oidc"} {
		t.Run(proto, func(t *testing.T) {
			rec := newAuthEventRecorder(t)
			ts := initTestSetup(t, ssoMFAConfig(func(c *config.Config) {
				c.EnableMFA = true
				c.EnableTOTPLogin = true
			}))
			login := newSSOLoginDriver(t, ts, proto)
			req, ctx := createContext(ts)
			registerAuthHooks(t, ts, ctx, rec.srv.URL)
			sub := "done-" + uuid.NewString()
			email := "done_" + uuid.NewString()[:8] + "@tenant-a.example"

			// Direct SSO login (nothing required): unchanged.
			w := login(t, sub, email)
			q := redirectQuery(t, w)
			require.Empty(t, q.Get("mfa_required"))
			require.NotEmpty(t, appSessionCookie(w))
			req.Header.Set("Cookie", constants.AppCookieName+"_session="+appSessionCookie(w))
			sess, err := ts.GraphQLProvider.Session(ctx, &model.SessionQueryRequest{})
			require.NoError(t, err)
			assert.Equal(t, constants.AuthRecipeMethodSSO, accessTokenClaims(t, *sess.AccessToken)["login_method"])
			clearCookies(ts)
			u, err := ts.StorageProvider.GetUserByEmail(ctx, email)
			require.NoError(t, err)
			require.Nil(t, u.EmailVerifiedAt, "precondition: the org has not verified this domain")
			assert.Equal(t, 1, rec.count(constants.UserSignUpWebhookEvent+"/sso"))

			enroll, err := ts.AuthenticatorProvider.Generate(ctx, u.ID)
			require.NoError(t, err)
			code, err := totp.GenerateCode(enroll.Secret, time.Now().Add(-30*time.Second))
			require.NoError(t, err)
			ok, err := ts.AuthenticatorProvider.Validate(ctx, code, u.ID)
			require.NoError(t, err)
			require.True(t, ok)
			rec.reset()
			auditBefore := ssoAuditCount(t, ts, ctx, ssoSuccessAction(proto), u.ID)

			// Held for MFA: hosted UI, carrying the app's redirect_uri + state.
			w = login(t, sub, email)
			loc, err := url.Parse(w.Header().Get("Location"))
			require.NoError(t, err)
			assert.Equal(t, "http://"+orgSSOTestHost+"/app", loc.Scheme+"://"+loc.Host+loc.Path)
			q = loc.Query()
			assert.Equal(t, "verify", q.Get("mfa_gate"))
			assert.Equal(t, orgSSOAppRedirect, q.Get("redirect_uri"))
			assert.Equal(t, "app-state", q.Get("state"))
			assert.Empty(t, appSessionCookie(w))
			mfa := setCookieValue(w, constants.MfaCookieName+"_session")
			require.NotEmpty(t, mfa)

			req.Header.Set("Cookie", mfaSessionCookieHeader(mfa))
			code, err = totp.GenerateCode(enroll.Secret, time.Now())
			require.NoError(t, err)
			res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Otp: code, IsTotp: refs.NewBoolRef(true)})
			require.NoError(t, err)
			require.NotNil(t, res.AccessToken)
			assert.Equal(t, constants.AuthRecipeMethodSSO, accessTokenClaims(t, *res.AccessToken)["login_method"])

			// The session cookie verify_otp set is an sso session.
			sessCookie := latestAppSessionCookie(ts)
			require.NotEmpty(t, sessCookie)
			req.Header.Set("Cookie", constants.AppCookieName+"_session="+sessCookie)
			sess, err = ts.GraphQLProvider.Session(ctx, &model.SessionQueryRequest{})
			require.NoError(t, err)
			assert.Equal(t, constants.AuthRecipeMethodSSO, accessTokenClaims(t, *sess.AccessToken)["login_method"])
			clearCookies(ts)

			u, err = ts.StorageProvider.GetUserByID(ctx, u.ID)
			require.NoError(t, err)
			assert.Nil(t, u.EmailVerifiedAt, "a TOTP code does not verify the SSO-asserted address")
			assert.Equal(t, 1, rec.count(constants.UserLoginWebhookEvent+"/sso"))
			assert.Zero(t, rec.count(constants.UserSignUpWebhookEvent+"/sso"), "a returning user's MFA completion is not a signup")
			assert.Zero(t, rec.count(constants.UserLoginWebhookEvent+"/"+constants.AuthRecipeMethodBasicAuth))
			assert.Equal(t, auditBefore+1, ssoAuditCount(t, ts, ctx, ssoSuccessAction(proto), u.ID))
		})
	}
}

// Under --enforce-mfa, a first SSO login is held for enrolment; completing it
// is still that account's signup, reported once, for sso.
func TestOrgSSOEnforcedMFAFirstLoginSignsUpOnce(t *testing.T) {
	for _, proto := range []string{"saml", "oidc"} {
		t.Run(proto, func(t *testing.T) {
			rec := newAuthEventRecorder(t)
			ts := initTestSetup(t, ssoMFAConfig(func(c *config.Config) {
				c.EnableMFA = true
				c.EnableTOTPLogin = true
				c.EnforceMFA = true
			}))
			login := newSSOLoginDriver(t, ts, proto)
			req, ctx := createContext(ts)
			registerAuthHooks(t, ts, ctx, rec.srv.URL)
			email := "first_" + uuid.NewString()[:8] + "@tenant-a.example"

			w := login(t, "first-"+uuid.NewString(), email)
			q := redirectQuery(t, w)
			require.Equal(t, "offer", q.Get("mfa_gate"))
			assert.Zero(t, rec.count(constants.UserSignUpWebhookEvent+"/sso"), "no signup event before the login completes")

			req.Header.Set("Cookie", mfaSessionCookieHeader(setCookieValue(w, constants.MfaCookieName+"_session")))
			setup, err := ts.GraphQLProvider.TOTPMFASetup(ctx, &model.OtpMfaSetupRequest{})
			require.NoError(t, err)
			req.Header.Set("Cookie", mfaSessionCookieHeader(latestMfaSessionCookie(ts)))
			code, err := totp.GenerateCode(refs.StringValue(setup.AuthenticatorSecret), time.Now())
			require.NoError(t, err)
			res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Otp: code, IsTotp: refs.NewBoolRef(true)})
			require.NoError(t, err)
			require.NotNil(t, res.AccessToken)
			clearCookies(ts)
			assert.Equal(t, constants.AuthRecipeMethodSSO, accessTokenClaims(t, *res.AccessToken)["login_method"])
			assert.Equal(t, 1, rec.count(constants.UserSignUpWebhookEvent+"/sso"))
			assert.Equal(t, 1, rec.count(constants.UserLoginWebhookEvent+"/sso"))
			assert.Zero(t, rec.count(constants.UserSignUpWebhookEvent+"/"+constants.AuthRecipeMethodBasicAuth))
			assert.Equal(t, 1, ssoAuditCount(t, ts, ctx, ssoSuccessAction(proto), res.User.ID))
		})
	}
}

// rvClaimsOf decodes a JWT's claims without verifying it.
func rvClaimsOf(t *testing.T, tok string) map[string]interface{} {
	t.Helper()
	parts := strings.Split(tok, ".")
	require.Len(t, parts, 3, "not a JWT")
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	m := map[string]interface{}{}
	require.NoError(t, json.Unmarshal(raw, &m))
	return m
}
