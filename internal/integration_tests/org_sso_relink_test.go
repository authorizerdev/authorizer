package integration_tests

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/token"
)

// An org SSO login whose email belongs to an existing account is refused,
// unless the account's owner, freshly signed in with their own credential in
// the same browser, confirms linking it on a server-rendered page.

// relinkSSO drives one org's SSO login for a principal in a browser holding
// extraCookies (the browser's Authorizer session), and returns the
// callback/ACS response.
type relinkSSO struct {
	r      *gin.Engine
	orgID  string
	issuer string
	login  func(t *testing.T, sub, email, extraCookies string) *httptest.ResponseRecorder
}

func newRelinkSSO(t *testing.T, ts *testSetup, proto string) *relinkSSO {
	t.Helper()
	r := orgSSORouter(ts)
	switch proto {
	case "saml":
		orgID, slug, issuer, idp := orgWithSAML(t, ts, false)
		return &relinkSSO{r: r, orgID: orgID, issuer: issuer, login: func(t *testing.T, sub, email, extra string) *httptest.ResponseRecorder {
			relay, reqID, lw := samlLoginStart(t, r, slug)
			form := url.Values{}
			form.Set("SAMLResponse", idp.signedResponse(t, issuer, slug, sub, email, reqID))
			form.Set("RelayState", relay)
			return postSAMLACS(r, slug, form, joinCookies(browserCookies(lw), extra))
		}}
	default:
		idp := newMockOIDCIdP(t)
		orgID, slug := orgWithOIDC(t, ts, idp)
		return &relinkSSO{r: r, orgID: orgID, issuer: idp.srv.URL, login: func(t *testing.T, sub, email, extra string) *httptest.ResponseRecorder {
			idp.setPrincipal(sub, email)
			state, lw := oidcLoginStart(t, r, idp, slug)
			return oidcCallback(r, slug, state, joinCookies(browserCookies(lw), extra))
		}}
	}
}

var relinkFormTokenRE = regexp.MustCompile(`name="form_token" value="([^"]+)"`)

// confirmPage asserts w is the link confirmation page and returns its token.
func confirmPage(t *testing.T, w *httptest.ResponseRecorder, email string) string {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	body := w.Body.String()
	assert.Contains(t, body, "Link your account "+email+" to ")
	assert.Contains(t, body, `action="/oauth/sso/link"`)
	// The form posts to its own origin. Under no-referrer a browser sends
	// "Origin: null" with a POST (Fetch, "append a request Origin header"),
	// which the CSRF middleware and SSOLinkHandler both refuse.
	assert.Contains(t, body, `<meta name="referrer" content="same-origin" />`)
	assert.NotContains(t, body, "no-referrer")
	csp := w.Header().Get("Content-Security-Policy")
	assert.Contains(t, csp, "frame-ancestors 'none'")
	assert.Contains(t, csp, "'nonce-")
	assert.NotContains(t, csp, "script-src 'self' 'unsafe-inline'")
	assert.Empty(t, appSessionCookie(w), "no session before the link is confirmed")
	m := relinkFormTokenRE.FindStringSubmatch(body)
	require.Len(t, m, 2)
	return m[1]
}

func postRelink(r *gin.Engine, formToken, decision, cookies, origin string) *httptest.ResponseRecorder {
	form := url.Values{}
	if formToken != "" {
		form.Set("form_token", formToken)
	}
	form.Set("decision", decision)
	req := httptest.NewRequest(http.MethodPost, "http://"+orgSSOTestHost+"/oauth/sso/link", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if cookies != "" {
		req.Header.Set("Cookie", cookies)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

const relinkOrigin = "http://" + orgSSOTestHost

// mintSession creates a live browser session for user as if they had signed
// in with method at authTime, and returns its Cookie header.
func mintSession(t *testing.T, ts *testSetup, user *schemas.User, method string, authTime int64) string {
	t.Helper()
	gc := &gin.Context{Request: httptest.NewRequest(http.MethodGet, relinkOrigin+"/", nil)}
	at, err := ts.TokenProvider.CreateAuthToken(gc, &token.AuthTokenConfig{
		User:        user,
		Roles:       []string{"user"},
		Scope:       []string{"openid", "email", "profile"},
		LoginMethod: method,
		AuthTime:    authTime,
		Nonce:       uuid.NewString(),
		HostName:    relinkOrigin,
	})
	require.NoError(t, err)
	require.NoError(t, ts.MemoryStoreProvider.SetUserSession(method+":"+user.ID,
		constants.TokenTypeSessionToken+"_"+at.FingerPrint, crypto.HashSessionValue(at.FingerPrintHash), at.SessionTokenExpiresAt))
	return constants.AppCookieName + "_session=" + url.PathEscape(at.FingerPrintHash)
}

func federatedLinks(t *testing.T, ts *testSetup, userID, orgID string) int {
	t.Helper()
	_, ctx := createContext(ts)
	ids, err := ts.StorageProvider.ListFederatedIdentitiesByUserID(ctx, userID)
	require.NoError(t, err)
	n := 0
	for _, fi := range ids {
		if fi.OrgID == orgID {
			n++
		}
	}
	return n
}

func relinkConfig() *config.Config {
	cfg := getTestConfig()
	cfg.Env = constants.E2EEnv
	cfg.IsEmailServiceEnabled = true
	cfg.EnableEmailVerification = true
	return cfg
}

// The employee path: JIT via SSO, password reset (which removes the unvouched
// SSO link), password login, then SSO again → confirm → linked, and the next
// SSO login goes straight in.
func TestOrgSSORelinkAfterPasswordReset(t *testing.T) {
	for _, proto := range []string{"saml", "oidc"} {
		t.Run(proto, func(t *testing.T) {
			ts := initTestSetup(t, relinkConfig())
			sso := newRelinkSSO(t, ts, proto)
			_, ctx := createContext(ts)
			email := "emp_" + uuid.NewString()[:8] + "@corp-nodomain.example"
			sub := "emp-" + uuid.NewString()

			w := sso.login(t, sub, email, "")
			require.Equal(t, http.StatusFound, w.Code, w.Body.String())
			u, err := ts.StorageProvider.GetUserByEmail(ctx, email)
			require.NoError(t, err)
			require.Equal(t, 1, federatedLinks(t, ts, u.ID, sso.orgID))

			_, err = ts.GraphQLProvider.ForgotPassword(ctx, &model.ForgotPasswordRequest{Email: &email})
			require.NoError(t, err)
			vr, err := ts.StorageProvider.GetVerificationRequestByEmail(ctx, email, constants.VerificationTypeForgotPassword)
			require.NoError(t, err)
			const pw = "Owner@Reset123"
			_, err = ts.GraphQLProvider.ResetPassword(ctx, &model.ResetPasswordRequest{Token: &vr.Token, Password: pw, ConfirmPassword: pw})
			require.NoError(t, err)
			require.Zero(t, federatedLinks(t, ts, u.ID, sso.orgID), "proving the mailbox removes the unvouched link")

			// Without a session: today's refusal.
			w = sso.login(t, sub, email, "")
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())

			_, ctx = createContext(ts)
			_, err = ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &email, Password: pw})
			require.NoError(t, err)
			session := constants.AppCookieName + "_session=" + latestAppSessionCookie(ts)
			clearCookies(ts)

			w = sso.login(t, sub, email, session)
			formToken := confirmPage(t, w, email)
			require.Zero(t, federatedLinks(t, ts, u.ID, sso.orgID), "nothing is linked before confirmation")
			auditBefore := ssoAuditCount(t, ts, ctx, constants.AuditFederatedIdentityLinkedEvent, u.ID)

			w = postRelink(sso.r, formToken, "confirm", session, relinkOrigin)
			require.Equal(t, http.StatusFound, w.Code, w.Body.String())
			assert.Equal(t, orgSSOAppRedirect+"?state=app-state", w.Header().Get("Location"))
			assert.NotEmpty(t, appSessionCookie(w))
			assert.Equal(t, 1, federatedLinks(t, ts, u.ID, sso.orgID))
			assert.Equal(t, auditBefore+1, ssoAuditCount(t, ts, ctx, constants.AuditFederatedIdentityLinkedEvent, u.ID))

			// The token is spent.
			w = postRelink(sso.r, formToken, "confirm", session, relinkOrigin)
			assert.Equal(t, http.StatusBadRequest, w.Code)

			// The next SSO login goes straight in, no session needed.
			w = sso.login(t, sub, email, "")
			require.Equal(t, http.StatusFound, w.Code, w.Body.String())
			assert.Equal(t, orgSSOAppRedirect+"?state=app-state", w.Header().Get("Location"))
			assert.NotEmpty(t, appSessionCookie(w))
		})
	}
}

// The attack: a tenant IdP asserts a signed-in victim's address, and the
// tenant's SSO is started in the victim's browser by a crafted link.
func TestOrgSSORelinkRefusals(t *testing.T) {
	for _, proto := range []string{"saml", "oidc"} {
		t.Run(proto, func(t *testing.T) {
			ts := initTestSetup(t, ssoMFAConfig(nil))
			sso := newRelinkSSO(t, ts, proto)
			_, ctx := createContext(ts)
			const pw = "Password@123"
			signup := func(t *testing.T) *schemas.User {
				t.Helper()
				_, ctx := createContext(ts)
				email := "victim_" + uuid.NewString()[:8] + "@victim.example"
				_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: pw, ConfirmPassword: pw})
				require.NoError(t, err)
				clearCookies(ts)
				u, err := ts.StorageProvider.GetUserByEmail(ctx, email)
				require.NoError(t, err)
				return u
			}
			now := time.Now().Unix()
			refused := func(t *testing.T, w *httptest.ResponseRecorder, victim *schemas.User) {
				t.Helper()
				assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
				assert.NotContains(t, w.Body.String(), "form_token")
				assert.Empty(t, appSessionCookie(w))
				assert.Zero(t, federatedLinks(t, ts, victim.ID, sso.orgID))
			}

			t.Run("no session", func(t *testing.T) {
				v := signup(t)
				refused(t, sso.login(t, "atk-"+uuid.NewString(), *v.Email, ""), v)
			})
			t.Run("session older than five minutes", func(t *testing.T) {
				v := signup(t)
				s := mintSession(t, ts, v, constants.AuthRecipeMethodBasicAuth, now-6*60)
				refused(t, sso.login(t, "atk-"+uuid.NewString(), *v.Email, s), v)
			})
			t.Run("session of a different account", func(t *testing.T) {
				v := signup(t)
				other := signup(t)
				s := mintSession(t, ts, other, constants.AuthRecipeMethodBasicAuth, now)
				refused(t, sso.login(t, "atk-"+uuid.NewString(), *v.Email, s), v)
			})
			t.Run("session established by SSO", func(t *testing.T) {
				v := signup(t)
				s := mintSession(t, ts, v, constants.AuthRecipeMethodSSO, now)
				refused(t, sso.login(t, "atk-"+uuid.NewString(), *v.Email, s), v)
			})
			t.Run("session established by social login", func(t *testing.T) {
				v := signup(t)
				s := mintSession(t, ts, v, constants.AuthRecipeMethodGoogle, now)
				refused(t, sso.login(t, "atk-"+uuid.NewString(), *v.Email, s), v)
			})

			t.Run("confirmation is required and bound", func(t *testing.T) {
				v := signup(t)
				session := mintSession(t, ts, v, constants.AuthRecipeMethodBasicAuth, now)
				w := sso.login(t, "atk-"+uuid.NewString(), *v.Email, session)
				formToken := confirmPage(t, w, *v.Email)
				// Merely showing the page links nothing.
				assert.Zero(t, federatedLinks(t, ts, v.ID, sso.orgID))

				for name, tc := range map[string]struct {
					token, cookies, origin string
					status                 int
				}{
					"forged token":    {uuid.NewString(), session, relinkOrigin, http.StatusBadRequest},
					"missing token":   {"", session, relinkOrigin, http.StatusBadRequest},
					"cross-site post": {formToken, session, "https://evil.example", http.StatusForbidden},
					"missing origin":  {formToken, session, "", http.StatusForbidden},
				} {
					t.Run(name, func(t *testing.T) {
						w := postRelink(sso.r, tc.token, "confirm", tc.cookies, tc.origin)
						assert.Equal(t, tc.status, w.Code, w.Body.String())
						assert.Empty(t, appSessionCookie(w))
						assert.Zero(t, federatedLinks(t, ts, v.ID, sso.orgID))
					})
				}

				// Another account's session cannot redeem the token (and the
				// token is then spent).
				other := signup(t)
				w = postRelink(sso.r, formToken, "confirm", mintSession(t, ts, other, constants.AuthRecipeMethodBasicAuth, now), relinkOrigin)
				assert.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
				assert.Zero(t, federatedLinks(t, ts, v.ID, sso.orgID))
				assert.Zero(t, federatedLinks(t, ts, other.ID, sso.orgID))
				w = postRelink(sso.r, formToken, "confirm", session, relinkOrigin)
				assert.Equal(t, http.StatusBadRequest, w.Code, "a token is single-use")
				assert.Zero(t, federatedLinks(t, ts, v.ID, sso.orgID))
			})

			t.Run("cancel links nothing and the token is spent", func(t *testing.T) {
				v := signup(t)
				session := mintSession(t, ts, v, constants.AuthRecipeMethodBasicAuth, now)
				formToken := confirmPage(t, sso.login(t, "atk-"+uuid.NewString(), *v.Email, session), *v.Email)
				w := postRelink(sso.r, formToken, "cancel", session, relinkOrigin)
				assert.Equal(t, http.StatusOK, w.Code)
				assert.Contains(t, w.Body.String(), "not linked")
				assert.Empty(t, appSessionCookie(w))
				w = postRelink(sso.r, formToken, "confirm", session, relinkOrigin)
				assert.Equal(t, http.StatusBadRequest, w.Code)
				assert.Zero(t, federatedLinks(t, ts, v.ID, sso.orgID))
			})

			t.Run("passkey and magic-link sessions may confirm", func(t *testing.T) {
				for _, method := range []string{constants.AuthRecipeMethodWebauthn, constants.AuthRecipeMethodMagicLinkLogin} {
					v := signup(t)
					session := mintSession(t, ts, v, method, now)
					confirmPage(t, sso.login(t, "own-"+uuid.NewString(), *v.Email, session), *v.Email)
				}
			})
			_ = ctx
		})
	}
}

// A confirmed link finishes the SSO login through the MFA gate like any other.
func TestOrgSSORelinkAppliesMFAGate(t *testing.T) {
	for _, proto := range []string{"saml", "oidc"} {
		t.Run(proto, func(t *testing.T) {
			ts := initTestSetup(t, ssoMFAConfig(func(c *config.Config) {
				c.EnableMFA = true
				c.EnableTOTPLogin = true
			}))
			sso := newRelinkSSO(t, ts, proto)
			_, ctx := createContext(ts)
			email := "mfa_owner_" + uuid.NewString()[:8] + "@victim.example"
			const pw = "Password@123"
			_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: pw, ConfirmPassword: pw})
			require.NoError(t, err)
			clearCookies(ts)
			u, err := ts.StorageProvider.GetUserByEmail(ctx, email)
			require.NoError(t, err)
			enroll, err := ts.AuthenticatorProvider.Generate(ctx, u.ID)
			require.NoError(t, err)
			code, err := totp.GenerateCode(enroll.Secret, time.Now())
			require.NoError(t, err)
			ok, err := ts.AuthenticatorProvider.Validate(ctx, code, u.ID)
			require.NoError(t, err)
			require.True(t, ok)

			session := mintSession(t, ts, u, constants.AuthRecipeMethodBasicAuth, time.Now().Unix())
			formToken := confirmPage(t, sso.login(t, "own-"+uuid.NewString(), email, session), email)
			w := postRelink(sso.r, formToken, "confirm", session, relinkOrigin)
			require.Equal(t, http.StatusFound, w.Code, w.Body.String())
			loc, err := url.Parse(w.Header().Get("Location"))
			require.NoError(t, err)
			assert.Equal(t, "/app", loc.Path)
			assert.Equal(t, "verify", loc.Query().Get("mfa_gate"))
			assert.Equal(t, orgSSOAppRedirect, loc.Query().Get("redirect_uri"))
			assert.Equal(t, "app-state", loc.Query().Get("state"))
			assert.Empty(t, appSessionCookie(w))
			assert.NotEmpty(t, setCookieValue(w, constants.MfaCookieName+"_session"))
			assert.Equal(t, 1, federatedLinks(t, ts, u.ID, sso.orgID))
		})
	}
}
