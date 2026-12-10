package integration_tests

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/authorization/engine"
	fgaengine "github.com/authorizerdev/authorizer/internal/authorization/engine/openfga"
	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/events"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/http_handlers"
	"github.com/authorizerdev/authorizer/internal/refs"
)

// Org SSO (OIDC broker and SAML SP) must apply the MFA a user is required to
// pass: an upstream IdP login is one factor and does not satisfy the user's own
// enrolled factor, --enforce-mfa, or an MFA lock. The skippable first-time
// enrolment offer is not shown on org SSO: a user with nothing required signs
// straight in, as before.

// ssoLoginDriver performs one complete org SSO login in a single browser (login
// start, IdP round trip, callback/ACS carrying that browser's cookies) for the
// given upstream subject/email, and returns the final response.
type ssoLoginDriver func(t *testing.T, sub, email string) *httptest.ResponseRecorder

func newSSOLoginDriver(t *testing.T, ts *testSetup, proto string) ssoLoginDriver {
	t.Helper()
	login, _ := newSSOLoginDriverOn(t, ts, orgSSORouter(ts), proto)
	return login
}

// newSSOLoginDriverOn is newSSOLoginDriver against a given router, also
// returning the org the connection belongs to.
func newSSOLoginDriverOn(t *testing.T, ts *testSetup, r *gin.Engine, proto string) (ssoLoginDriver, string) {
	t.Helper()
	switch proto {
	case "saml":
		orgID, slug, issuer, idp := orgWithSAML(t, ts, false)
		return func(t *testing.T, sub, email string) *httptest.ResponseRecorder {
			relayState, requestID, lw := samlLoginStart(t, r, slug)
			form := url.Values{}
			form.Set("SAMLResponse", idp.signedResponse(t, issuer, slug, sub, email, requestID))
			form.Set("RelayState", relayState)
			return postSAMLACS(r, slug, form, browserCookies(lw))
		}, orgID
	case "oidc":
		idp := newMockOIDCIdP(t)
		orgID, slug := orgWithOIDC(t, ts, idp)
		return func(t *testing.T, sub, email string) *httptest.ResponseRecorder {
			idp.setPrincipal(sub, email)
			state, lw := oidcLoginStart(t, r, idp, slug)
			return oidcCallback(r, slug, state, browserCookies(lw))
		}, orgID
	}
	t.Fatalf("unknown protocol %s", proto)
	return nil, ""
}

func ssoMFAConfig(mutate func(*config.Config)) *config.Config {
	cfg := getTestConfig()
	cfg.Env = constants.E2EEnv // loopback mock OIDC IdP
	if mutate != nil {
		mutate(cfg)
	}
	return cfg
}

// redirectQuery returns the query of an SSO login's final redirect. A login
// signed straight in lands on the app's redirect_uri; one held for MFA lands
// on the hosted login UI carrying the app's redirect_uri and state, so the UI
// can return there once MFA completes.
func redirectQuery(t *testing.T, w *httptest.ResponseRecorder) url.Values {
	t.Helper()
	require.Equal(t, http.StatusFound, w.Code, w.Body.String())
	loc, err := url.Parse(w.Header().Get("Location"))
	require.NoError(t, err)
	q := loc.Query()
	if q.Get("mfa_required") != "" {
		assert.Equal(t, "http://"+orgSSOTestHost+"/app", loc.Scheme+"://"+loc.Host+loc.Path)
		assert.Equal(t, orgSSOAppRedirect, q.Get("redirect_uri"))
		assert.Equal(t, "app-state", q.Get("state"))
		return q
	}
	assert.Equal(t, orgSSOAppRedirect, loc.Scheme+"://"+loc.Host+loc.Path)
	return q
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

				// First login: MFA available, nothing enrolled, never skipped.
				// Nothing is required, so no skippable offer: straight in.
				w := login(t, sub, email)
				q := redirectQuery(t, w)
				assert.Equal(t, "app-state", q.Get("state"))
				assert.Empty(t, q.Get("mfa_required"), "org SSO must not show the optional first-time offer")
				assert.NotEmpty(t, appSessionCookie(w))
				assert.Empty(t, setCookieValue(w, constants.MfaCookieName+"_session"))
				u, err := ts.StorageProvider.GetUserByEmail(ctx, email)
				require.NoError(t, err)

				// A user who skipped the offer elsewhere is signed straight in.
				now := time.Now().Unix()
				u.HasSkippedMFASetupAt = &now
				u, err = ts.StorageProvider.UpdateUser(ctx, u)
				require.NoError(t, err)
				w = login(t, sub, email)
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

// orgSSORouterWithAuthz mounts the org SSO handlers on an HTTP provider that
// shares ts's providers but resolves org roles through eng, as a deployment
// with FGA enabled does (the default test setup wires no engine).
func orgSSORouterWithAuthz(t *testing.T, ts *testSetup, eng engine.AuthorizationEngine) *gin.Engine {
	t.Helper()
	eventsProvider, err := events.New(ts.Config, &events.Dependencies{Log: ts.Logger, StorageProvider: ts.StorageProvider})
	require.NoError(t, err)
	h, err := http_handlers.New(ts.Config, &http_handlers.Dependencies{
		Log:                   ts.Logger,
		AuditProvider:         audit.New(&audit.Dependencies{Log: ts.Logger, StorageProvider: ts.StorageProvider}),
		AuthenticatorProvider: ts.AuthenticatorProvider,
		EventsProvider:        eventsProvider,
		MemoryStoreProvider:   ts.MemoryStoreProvider,
		StorageProvider:       ts.StorageProvider,
		TokenProvider:         ts.TokenProvider,
		ServiceProvider:       ts.ServiceProvider,
		AuthzEngine:           eng,
	})
	require.NoError(t, err)
	return orgSSORouterFor(h)
}

// TestOrgSSOMFAChallengeKeepsOrgRoles: an org SSO login held for MFA must, once
// the challenge is completed, issue the same roles the direct SSO session
// would have, including this org's SCIM-group-derived roles.
func TestOrgSSOMFAChallengeKeepsOrgRoles(t *testing.T) {
	for _, proto := range []string{"saml", "oidc"} {
		t.Run(proto, func(t *testing.T) {
			cfg := ssoMFAConfig(func(c *config.Config) {
				c.EnableMFA = true
				c.EnableTOTPLogin = true
			})
			ts := initTestSetup(t, cfg)
			eng, err := fgaengine.New(
				&fgaengine.Config{Store: fgaengine.StoreMemory, StoreName: "authorizer-sso-mfa-roles-" + proto},
				&fgaengine.Dependencies{Log: ts.Logger},
			)
			require.NoError(t, err)
			_, err = eng.WriteModel(context.Background(), scimGroupsModel)
			require.NoError(t, err)
			login, orgID := newSSOLoginDriverOn(t, ts, orgSSORouterWithAuthz(t, ts, eng), proto)
			req, ctx := createContext(ts)

			grantOrgRole := func(t *testing.T, userID, role string) {
				t.Helper()
				group := "group:" + orgID + "/" + uuid.NewString()
				require.NoError(t, eng.WriteTuples(context.Background(), []engine.TupleKey{
					{User: "user:" + userID, Relation: "member", Object: group},
					{User: group + "#member", Relation: "assignee", Object: "role:" + orgID + "/" + role},
				}))
			}
			jitUser := func(t *testing.T, sub, email string) string {
				t.Helper()
				w := login(t, sub, email)
				require.Empty(t, redirectQuery(t, w).Get("mfa_required"))
				u, err := ts.StorageProvider.GetUserByEmail(ctx, email)
				require.NoError(t, err)
				return u.ID
			}

			t.Run("verified TOTP challenge", func(t *testing.T) {
				sub := "roles-" + uuid.NewString()
				email := "roles_" + uuid.NewString()[:8] + "@tenant-a.example"
				userID := jitUser(t, sub, email)
				grantOrgRole(t, userID, "auditor")

				enroll, err := ts.AuthenticatorProvider.Generate(ctx, userID)
				require.NoError(t, err)
				code, err := totp.GenerateCode(enroll.Secret, time.Now().Add(-30*time.Second))
				require.NoError(t, err)
				ok, err := ts.AuthenticatorProvider.Validate(ctx, code, userID)
				require.NoError(t, err)
				require.True(t, ok)

				w := login(t, sub, email)
				q := redirectQuery(t, w)
				require.Equal(t, "verify", q.Get("mfa_gate"))
				req.Header.Set("Cookie", mfaSessionCookieHeader(setCookieValue(w, constants.MfaCookieName+"_session")))
				defer req.Header.Del("Cookie")
				code, err = totp.GenerateCode(enroll.Secret, time.Now())
				require.NoError(t, err)
				res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Otp: code, IsTotp: refs.NewBoolRef(true)})
				require.NoError(t, err)
				require.NotNil(t, res.AccessToken)
				roles := tokenRoles(t, *res.AccessToken)
				assert.Contains(t, roles, "auditor", "the org role must survive the MFA challenge")
				assert.Contains(t, roles, "user", "the user's own roles are kept")
			})

			t.Run("enforced enrolment through TOTP setup", func(t *testing.T) {
				sub := "roles-enroll-" + uuid.NewString()
				email := "roles_enroll_" + uuid.NewString()[:8] + "@tenant-a.example"
				userID := jitUser(t, sub, email)
				grantOrgRole(t, userID, "reviewer")

				cfg.EnforceMFA = true
				defer func() { cfg.EnforceMFA = false }()
				w := login(t, sub, email)
				q := redirectQuery(t, w)
				require.Equal(t, "offer", q.Get("mfa_gate"))

				// Enrol from the MFA session: TOTP setup re-arms the session,
				// and the roles must follow it to verify_otp.
				req.Header.Set("Cookie", mfaSessionCookieHeader(setCookieValue(w, constants.MfaCookieName+"_session")))
				defer req.Header.Del("Cookie")
				setup, err := ts.GraphQLProvider.TOTPMFASetup(ctx, &model.OtpMfaSetupRequest{})
				require.NoError(t, err)
				secret := refs.StringValue(setup.AuthenticatorSecret)
				require.NotEmpty(t, secret)
				req.Header.Set("Cookie", mfaSessionCookieHeader(latestMfaSessionCookie(ts)))
				code, err := totp.GenerateCode(secret, time.Now())
				require.NoError(t, err)
				res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Otp: code, IsTotp: refs.NewBoolRef(true)})
				require.NoError(t, err)
				require.NotNil(t, res.AccessToken)
				assert.Contains(t, tokenRoles(t, *res.AccessToken), "reviewer")
			})
		})
	}
}
