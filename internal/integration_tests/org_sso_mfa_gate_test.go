package integration_tests

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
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

// Org SSO (OIDC broker and SAML SP) must run the same MFA gate as every other
// interactive login: an upstream IdP login is one factor and does not satisfy
// the user's own enrolled factor, --enforce-mfa, or an MFA lock.

// ssoLoginDriver performs one complete org SSO login in a single browser (login
// start, IdP round trip, callback/ACS carrying that browser's cookies) for the
// given upstream subject/email, and returns the final response.
type ssoLoginDriver func(t *testing.T, sub, email string) *httptest.ResponseRecorder

func newSSOLoginDriver(t *testing.T, ts *testSetup, proto string) ssoLoginDriver {
	t.Helper()
	r := orgSSORouter(ts)
	switch proto {
	case "saml":
		_, slug, issuer, idp := orgWithSAML(t, ts, false)
		return func(t *testing.T, sub, email string) *httptest.ResponseRecorder {
			relayState, requestID, lw := samlLoginStart(t, r, slug)
			form := url.Values{}
			form.Set("SAMLResponse", idp.signedResponse(t, issuer, slug, sub, email, requestID))
			form.Set("RelayState", relayState)
			return postSAMLACS(r, slug, form, browserCookies(lw))
		}
	case "oidc":
		idp := newMockOIDCIdP(t)
		_, slug := orgWithOIDC(t, ts, idp)
		return func(t *testing.T, sub, email string) *httptest.ResponseRecorder {
			idp.setPrincipal(sub, email)
			state, lw := oidcLoginStart(t, r, idp, slug)
			return oidcCallback(r, slug, state, browserCookies(lw))
		}
	}
	t.Fatalf("unknown protocol %s", proto)
	return nil
}

func ssoMFAConfig(mutate func(*config.Config)) *config.Config {
	cfg := getTestConfig()
	cfg.Env = constants.E2EEnv // loopback mock OIDC IdP
	if mutate != nil {
		mutate(cfg)
	}
	return cfg
}

func redirectQuery(t *testing.T, w *httptest.ResponseRecorder) url.Values {
	t.Helper()
	require.Equal(t, http.StatusFound, w.Code, w.Body.String())
	loc, err := url.Parse(w.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, orgSSOAppRedirect, loc.Scheme+"://"+loc.Host+loc.Path)
	return loc.Query()
}

func TestOrgSSOAppliesMFAGate(t *testing.T) {
	for _, proto := range []string{"saml", "oidc"} {
		t.Run(proto, func(t *testing.T) {
			t.Run("no MFA and not enforced: signed straight in", func(t *testing.T) {
				ts := initTestSetup(t, ssoMFAConfig(nil))
				login := newSSOLoginDriver(t, ts, proto)
				w := login(t, "plain-"+uuid.NewString(), "plain_"+uuid.NewString()[:8]+"@tenant-a.example")
				q := redirectQuery(t, w)
				assert.Equal(t, "app-state", q.Get("state"))
				assert.Empty(t, q.Get("mfa_required"))
				assert.NotEmpty(t, appSessionCookie(w))
			})

			t.Run("enforce-mfa: first (JIT) login is sent to enrollment", func(t *testing.T) {
				ts := initTestSetup(t, ssoMFAConfig(func(c *config.Config) {
					c.EnableMFA = true
					c.EnableTOTPLogin = true
					c.EnforceMFA = true
				}))
				login := newSSOLoginDriver(t, ts, proto)
				_, ctx := createContext(ts)
				email := "enforced_" + uuid.NewString()[:8] + "@tenant-a.example"
				w := login(t, "enforced-"+uuid.NewString(), email)
				q := redirectQuery(t, w)
				assert.Equal(t, "1", q.Get("mfa_required"))
				assert.Equal(t, "offer", q.Get("mfa_gate"))
				assert.Contains(t, q.Get("mfa_methods"), constants.EnvKeyTOTPAuthenticator)
				assert.Empty(t, appSessionCookie(w), "no session before MFA enrollment")
				assert.NotEmpty(t, setCookieValue(w, constants.MfaCookieName+"_session"))
				_, err := ts.StorageProvider.GetUserByEmail(ctx, email)
				require.NoError(t, err, "the JIT account is still provisioned")
			})

			t.Run("enrolled, skipped and locked users", func(t *testing.T) {
				ts := initTestSetup(t, ssoMFAConfig(func(c *config.Config) {
					c.EnableMFA = true
					c.EnableTOTPLogin = true
				}))
				login := newSSOLoginDriver(t, ts, proto)
				// After the driver: its org setup replaces the request context.
				req, ctx := createContext(ts)
				sub := "mfa-" + uuid.NewString()
				email := "mfa_" + uuid.NewString()[:8] + "@tenant-a.example"

				// First login: MFA available, nothing enrolled, never skipped ->
				// the first-time offer, exactly as for password/social login.
				q := redirectQuery(t, login(t, sub, email))
				assert.Equal(t, "offer", q.Get("mfa_gate"))
				u, err := ts.StorageProvider.GetUserByEmail(ctx, email)
				require.NoError(t, err)

				// A user who skipped the offer is signed straight in.
				now := time.Now().Unix()
				u.HasSkippedMFASetupAt = &now
				u, err = ts.StorageProvider.UpdateUser(ctx, u)
				require.NoError(t, err)
				w := login(t, sub, email)
				q = redirectQuery(t, w)
				assert.Empty(t, q.Get("mfa_required"))
				assert.NotEmpty(t, appSessionCookie(w))

				// Verified TOTP: challenged, and the challenge is completable.
				enroll, err := ts.AuthenticatorProvider.Generate(ctx, u.ID)
				require.NoError(t, err)
				code, err := totp.GenerateCode(enroll.Secret, time.Now().Add(-30*time.Second))
				require.NoError(t, err)
				ok, err := ts.AuthenticatorProvider.Validate(ctx, code, u.ID)
				require.NoError(t, err)
				require.True(t, ok)

				w = login(t, sub, email)
				q = redirectQuery(t, w)
				assert.Equal(t, "1", q.Get("mfa_required"))
				assert.Equal(t, "verify", q.Get("mfa_gate"))
				assert.Equal(t, constants.EnvKeyTOTPAuthenticator, q.Get("mfa_methods"))
				assert.Empty(t, appSessionCookie(w), "a verified second factor must be challenged before any session")
				mfaSession := setCookieValue(w, constants.MfaCookieName+"_session")
				require.NotEmpty(t, mfaSession)

				req.Header.Set("Cookie", fmt.Sprintf("%s=%s", constants.MfaCookieName+"_session", mfaSession))
				code, err = totp.GenerateCode(enroll.Secret, time.Now())
				require.NoError(t, err)
				res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Otp: code, IsTotp: refs.NewBoolRef(true)})
				require.NoError(t, err)
				require.NotNil(t, res.AccessToken, "completing the TOTP challenge issues the withheld token")
				assert.Equal(t, u.ID, res.User.ID)
				req.Header.Del("Cookie")

				// MFA locked: refused outright.
				u, err = ts.StorageProvider.GetUserByID(ctx, u.ID)
				require.NoError(t, err)
				u.MFALockedAt = &now
				_, err = ts.StorageProvider.UpdateUser(ctx, u)
				require.NoError(t, err)
				w = login(t, sub, email)
				assert.Equal(t, http.StatusBadRequest, w.Code)
				assert.Contains(t, w.Body.String(), "locked")
				assert.Empty(t, appSessionCookie(w))
			})
		})
	}
}
