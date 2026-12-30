package integration_tests

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/token"
)

// revokingStore revokes revokeUser's sessions immediately before the next
// session write, so the write lands where the revocation can no longer see it:
// the position a scan of a large Redis leaves open for seconds.
type revokingStore struct {
	memory_store.Provider
	t          *testing.T
	revokeUser string
	written    [][2]string // session entries written after the revocation
	writtenMFA [][2]string
}

func (s *revokingStore) revokeOnce() {
	if s.revokeUser == "" {
		return
	}
	user := s.revokeUser
	s.revokeUser, s.written, s.writtenMFA = "", [][2]string{}, [][2]string{}
	require.NoError(s.t, s.Provider.DeleteAllUserSessions(user))
}

func (s *revokingStore) SetUserSession(userID, key, value string, exp int64) error {
	s.revokeOnce()
	if s.written != nil {
		s.written = append(s.written, [2]string{userID, key})
	}
	return s.Provider.SetUserSession(userID, key, value, exp)
}

func (s *revokingStore) SetMfaSession(userID, key, purpose string, exp int64) error {
	s.revokeOnce()
	if s.writtenMFA != nil {
		s.writtenMFA = append(s.writtenMFA, [2]string{userID, key})
	}
	return s.Provider.SetMfaSession(userID, key, purpose, exp)
}

// requireNothingLive asserts that the revocation ran, that a session was
// written after it, and that no such session can be used.
func (s *revokingStore) requireNothingLive(t *testing.T) {
	t.Helper()
	require.NotEmpty(t, append(s.written, s.writtenMFA...), "nothing was written after the revocation")
	for _, e := range s.written {
		if strings.HasPrefix(e[1], "refresh_family_") {
			continue // bookkeeping, not a credential
		}
		_, err := s.GetUserSession(e[0], e[1])
		require.True(t, memory_store.IsNotFound(err), "%s outlived the revocation (%v)", e[1], err)
	}
	for _, e := range s.writtenMFA {
		_, err := s.GetMfaSession(e[0], e[1])
		require.True(t, memory_store.IsNotFound(err), "a pending MFA session outlived the revocation (%v)", err)
	}
}

// TestSessionsIssuedDuringRevocationDoNotSurvive: exchanging a session, token,
// code or old password for a new session while the user's sessions are being
// revoked must leave nothing live, in every store and on every path that does
// it. Each path also runs without a revocation, so that a refusal cannot be an
// artefact of the setup.
func TestSessionsIssuedDuringRevocationDoNotSurvive(t *testing.T) {
	const password = "Password@123"
	signUp := func(t *testing.T, ts *testSetup) (req *http.Request, ctx context.Context, email, userID string) {
		req, ctx = createContext(ts)
		email = "revoke_" + uuid.NewString() + "@authorizer.dev"
		_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: password, ConfirmPassword: password})
		require.NoError(t, err)
		user, err := ts.StorageProvider.GetUserByEmail(ctx, email)
		require.NoError(t, err)
		return req, ctx, email, user.ID
	}
	login := func(t *testing.T, ts *testSetup, arm func(string)) bool {
		_, ctx, email, userID := signUp(t, ts)
		arm(userID)
		_, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &email, Password: password, Scope: []string{"openid", "offline_access"}})
		return err == nil
	}
	// pendingMFA signs in up to the MFA step, then runs next with its session.
	pendingMFA := func(next func(ctx context.Context, ts *testSetup, email string) error) func(*testing.T, *testSetup, func(string)) bool {
		return func(t *testing.T, ts *testSetup, arm func(string)) bool {
			req, ctx, email, userID := signUp(t, ts)
			res, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &email, Password: password})
			require.NoError(t, err)
			require.Nil(t, res.AccessToken, "the login must be waiting for MFA")
			setMfaCookie(req, latestMfaSessionCookie(ts))
			arm(userID)
			return next(ctx, ts, email) == nil
		}
	}
	// setupWithToken starts factor setup as a signed-in user.
	setupWithToken := func(t *testing.T, ts *testSetup, arm func(string)) bool {
		req, ctx, _, userID := signUp(t, ts)
		user, err := ts.StorageProvider.GetUserByID(ctx, userID)
		require.NoError(t, err)
		nonce := uuid.NewString()
		tok, err := ts.TokenProvider.CreateAuthToken(ts.GinContext, &token.AuthTokenConfig{
			User: user, Nonce: nonce, Roles: ts.Config.DefaultRoles, Scope: []string{"openid"},
			LoginMethod: constants.AuthRecipeMethodBasicAuth, HostName: testAuthorizerHost(ts),
		})
		require.NoError(t, err)
		require.NoError(t, ts.MemoryStoreProvider.SetUserSession(constants.AuthRecipeMethodBasicAuth+":"+userID,
			constants.TokenTypeAccessToken+"_"+nonce, crypto.HashSessionValue(tok.AccessToken.Token), tok.AccessToken.ExpiresAt))
		req.Header.Set("Authorization", "Bearer "+tok.AccessToken.Token)
		arm(userID)
		_, err = ts.GraphQLProvider.TOTPMFASetup(ctx, &model.OtpMfaSetupRequest{})
		return err == nil
	}
	authorize := func(responseType string) func(*testing.T, *refreshSuite, func()) bool {
		return func(t *testing.T, s *refreshSuite, arm func()) bool {
			arm()
			app := &selfRegisteredApp{ts: s.ts, router: s.router, clientID: s.clientID, redirect: s.redirect, session: s.session}
			q := app.query("openid", uuid.NewString())
			q.Set("response_type", responseType)
			if responseType != "code" {
				q.Set("response_mode", "fragment")
			}
			w := doAuthorizeGET(s.router, q, s.session)
			return w.Code == http.StatusFound && strings.HasPrefix(w.Header().Get("Location"), s.redirect) &&
				!strings.Contains(w.Header().Get("Location"), "error=") && sessionCookieValue(t, w) != ""
		}
	}
	paths := map[string]func(t *testing.T, s *refreshSuite, arm func()) bool{
		"refresh grant": func(t *testing.T, s *refreshSuite, arm func()) bool {
			_, refresh := s.signIn(t, "")
			arm()
			w, _, _ := s.refresh(t, refresh)
			return w.Code == http.StatusOK
		},
		"code grant": func(t *testing.T, s *refreshSuite, arm func()) bool {
			app := &selfRegisteredApp{ts: s.ts, router: s.router, clientID: s.clientID, redirect: s.redirect, session: s.session}
			code := app.codeFrom(t, doAuthorizeGET(s.router, app.query("openid offline_access", ""), s.session))
			arm()
			w, _ := s.post(t, "/oauth/token", url.Values{"grant_type": {"authorization_code"}, "redirect_uri": {s.redirect}, "code_verifier": {dcrVerifier}, "code": {code}})
			return w.Code == http.StatusOK
		},
		"session query": func(t *testing.T, s *refreshSuite, arm func()) bool {
			req, ctx := createContext(s.ts)
			req.Header.Set("Cookie", constants.AppCookieName+"_session="+url.QueryEscape(s.session))
			arm()
			_, err := s.ts.GraphQLProvider.Session(ctx, &model.SessionQueryRequest{Scope: []string{"openid", "offline_access"}})
			return err == nil
		},
		"authorize code":                authorize("code"),
		"authorize token":               authorize("token"),
		"authorize id_token":            authorize("id_token"),
		"authorize id_token token":      authorize("id_token token"),
		"authorize code id_token token": authorize("code id_token token"),
	}

	stores := map[string]func(*testing.T, func() *testSetup) *testSetup{
		"in-memory": func(_ *testing.T, setup func() *testSetup) *testSetup { return setup() },
		"db":        withDBMemoryStore,
	}
	for storeName, withStore := range stores {
		for _, revoke := range []bool{false, true} {
			name := storeName + "/undisturbed/"
			if revoke {
				name = storeName + "/revoked/"
			}
			setup := func(t *testing.T, cfg *config.Config, build func() *testSetup) *revokingStore {
				store := &revokingStore{t: t}
				withStore(t, func() *testSetup {
					return withMemoryStore(t, func(p memory_store.Provider) memory_store.Provider {
						store.Provider = p
						return store
					}, build)
				})
				return store
			}
			check := func(t *testing.T, store *revokingStore, issued bool) {
				require.Equal(t, !revoke, issued)
				if revoke {
					store.requireNothingLive(t)
				}
			}
			for path, run := range paths {
				t.Run(name+path, func(t *testing.T) {
					var s *refreshSuite
					cfg := getTestConfig()
					store := setup(t, cfg, func() *testSetup { s = newRefreshSuite(t, cfg); return s.ts })
					claims, err := s.ts.TokenProvider.ValidateBrowserSession(s.ts.GinContext, s.session)
					require.NoError(t, err)
					check(t, store, run(t, s, func() {
						if revoke {
							store.revokeUser = claims.Subject
						}
					}))
				})
			}
			for path, run := range map[string]func(*testing.T, *testSetup, func(string)) bool{
				"login":          login,
				"login into MFA": login,
				"skip MFA setup": pendingMFA(func(ctx context.Context, ts *testSetup, email string) error {
					_, err := ts.GraphQLProvider.SkipMFASetup(ctx, &model.SkipMfaSetupRequest{Email: &email})
					return err
				}),
				"factor setup from MFA": pendingMFA(func(ctx context.Context, ts *testSetup, email string) error {
					_, err := ts.GraphQLProvider.TOTPMFASetup(ctx, &model.OtpMfaSetupRequest{Email: &email})
					return err
				}),
				"factor setup from token": setupWithToken,
			} {
				t.Run(name+path, func(t *testing.T) {
					var ts *testSetup
					cfg := pendingMFAConfig()
					cfg.EnableMFA = path != "login"
					cfg.IsEmailServiceEnabled = false
					store := setup(t, cfg, func() *testSetup { ts = initTestSetup(t, cfg); return ts })
					check(t, store, run(t, ts, func(id string) {
						if revoke {
							store.revokeUser = id
						}
					}))
				})
			}
		}
	}
}
