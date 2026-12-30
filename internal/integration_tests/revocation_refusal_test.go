package integration_tests

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/asyncutil"
	"github.com/authorizerdev/authorizer/internal/authctx"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/events"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/service"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/token"
)

// These cover how a request refused because its user's sessions were revoked
// is answered; TestSessionsIssuedDuringRevocationDoNotSurvive covers that it is.

// TestSilentAuthorizeRefusedByRevocation: prompt=none must never show the login
// page, so the client gets login_required (OIDC Core 3.1.2.1).
func TestSilentAuthorizeRefusedByRevocation(t *testing.T) {
	for _, responseType := range []string{"code", "token", "id_token", "id_token token", "code id_token token"} {
		for _, when := range []string{"before", "during"} {
			t.Run(responseType+"/"+when, func(t *testing.T) {
				store := &revokingStore{t: t}
				var s *refreshSuite
				withMemoryStore(t, func(p memory_store.Provider) memory_store.Provider {
					store.Provider = p
					return store
				}, func() *testSetup { s = newRefreshSuite(t, getTestConfig()); return s.ts })
				claims, err := s.ts.TokenProvider.ValidateBrowserSession(s.ts.GinContext, s.session)
				require.NoError(t, err)
				if when == "during" {
					store.revokeUser = claims.Subject
				} else {
					// A revocation that is running but has not reached the session.
					_, err := store.IncrementCacheBy("session_revocations:"+claims.Subject, 1, 60)
					require.NoError(t, err)
				}
				app := &selfRegisteredApp{ts: s.ts, router: s.router, clientID: s.clientID, redirect: s.redirect, session: s.session}
				q := app.query("openid", uuid.NewString())
				q.Set("prompt", "none")
				q.Set("response_type", responseType)
				if responseType != "code" {
					q.Set("response_mode", "fragment")
				}
				loc := doAuthorizeGET(s.router, q, s.session).Header().Get("Location")
				require.True(t, strings.HasPrefix(loc, s.redirect), loc)
				require.Contains(t, loc, "error=login_required")
			})
		}
	}
}

// TestRefusedRefreshKeepsUnrelatedBrowserSession: only a refresh that
// would set the browser session cookie may expire it.
func TestRefusedRefreshKeepsUnrelatedBrowserSession(t *testing.T) {
	for _, firstParty := range []bool{true, false} {
		store := &revokingStore{t: t}
		var s *refreshSuite
		withMemoryStore(t, func(p memory_store.Provider) memory_store.Provider {
			store.Provider = p
			return store
		}, func() *testSetup {
			cfg := getTestConfig()
			cfg.EnableDynamicClientRegistration = true
			s = newRefreshSuite(t, cfg)
			return s.ts
		})
		if !firstParty {
			s.redirect = "http://localhost:3999/callback"
			status, body := registerClient(t, s.router,
				`{"client_name":"X","redirect_uris":["`+s.redirect+`"],"token_endpoint_auth_method":"none"}`)
			require.Equal(t, http.StatusCreated, status)
			s.clientID = body["client_id"].(string)
		}
		_, refresh := s.signIn(t, "")
		claims, err := s.ts.TokenProvider.ValidateBrowserSession(s.ts.GinContext, s.session)
		require.NoError(t, err)
		store.revokeUser = claims.Subject
		w, _, _ := s.refresh(t, refresh)
		require.Equal(t, http.StatusBadRequest, w.Code)
		cookies := w.Result().Cookies()
		if !firstParty {
			require.Empty(t, cookies)
			continue
		}
		require.NotEmpty(t, cookies)
		for _, c := range cookies {
			require.Empty(t, c.Value, "a refused refresh must not send the new session")
			require.Negative(t, c.MaxAge)
		}
	}
}

type announcedEvents struct {
	events.Provider
	mu    sync.Mutex
	names []string
}

func (r *announcedEvents) RegisterEvent(_ context.Context, name, _ string, _ *schemas.User) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.names = append(r.names, name)
	return nil
}

// TestRefusedMFALoginIsNotAnnounced: no login webhook for a login the user did
// not get.
func TestRefusedMFALoginIsNotAnnounced(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		store, rec := &revokingStore{t: t}, &announcedEvents{}
		var ts *testSetup
		testServiceDeps = func(d *service.Dependencies) { rec.Provider, d.EventsProvider = d.EventsProvider, rec }
		withMemoryStore(t, func(p memory_store.Provider) memory_store.Provider {
			store.Provider = p
			return store
		}, func() *testSetup {
			defer func() { testServiceDeps = nil }()
			cfg := pendingMFAConfig()
			cfg.IsEmailServiceEnabled = false
			ts = initTestSetup(t, cfg)
			return ts
		})
		req, ctx := createContext(ts)
		email, password := "announce_"+uuid.NewString()+"@authorizer.dev", "Password@123"
		_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: password, ConfirmPassword: password})
		require.NoError(t, err)
		user, err := ts.StorageProvider.GetUserByEmail(ctx, email)
		require.NoError(t, err)
		_, err = ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &email, Password: password})
		require.NoError(t, err)
		setMfaCookie(req, latestMfaSessionCookie(ts))
		asyncutil.Wait(zerolog.Nop())
		rec.names = nil
		if revoke {
			store.revokeUser = user.ID
		}
		_, err = ts.GraphQLProvider.SkipMFASetup(ctx, &model.SkipMfaSetupRequest{Email: &email})
		require.Equal(t, revoke, err != nil)
		asyncutil.Wait(zerolog.Nop())
		if revoke {
			require.NotContains(t, rec.names, constants.UserLoginWebhookEvent)
		} else {
			require.Contains(t, rec.names, constants.UserLoginWebhookEvent)
		}
	}
}

// TestFactorSetupRechecksACachedCaller: gRPC and REST resolve the caller before
// the handler runs. A revocation that ends in between must still be noticed.
func TestFactorSetupRechecksACachedCaller(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		ts := initTestSetup(t, pendingMFAConfig())
		req, ctx := createContext(ts)
		email, password := "cached_"+uuid.NewString()+"@authorizer.dev", "Password@123"
		_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: password, ConfirmPassword: password})
		require.NoError(t, err)
		user, err := ts.StorageProvider.GetUserByEmail(ctx, email)
		require.NoError(t, err)
		nonce := uuid.NewString()
		tok, err := ts.TokenProvider.CreateAuthToken(ts.GinContext, &token.AuthTokenConfig{
			User: user, Nonce: nonce, Roles: ts.Config.DefaultRoles, Scope: []string{"openid"},
			LoginMethod: constants.AuthRecipeMethodBasicAuth, HostName: testAuthorizerHost(ts),
		})
		require.NoError(t, err)
		require.NoError(t, ts.MemoryStoreProvider.SetUserSession(constants.AuthRecipeMethodBasicAuth+":"+user.ID,
			constants.TokenTypeAccessToken+"_"+nonce, crypto.HashSessionValue(tok.AccessToken.Token), tok.AccessToken.ExpiresAt))
		req.Header.Set("Authorization", "Bearer "+tok.AccessToken.Token)
		ctx = authctx.WithPrincipal(ctx, &authctx.Principal{UserID: user.ID, LoginMethod: constants.AuthRecipeMethodBasicAuth, Nonce: nonce})
		if revoke {
			require.NoError(t, ts.MemoryStoreProvider.DeleteAllUserSessions(user.ID))
		}
		_, err = ts.GraphQLProvider.TOTPMFASetup(ctx, &model.OtpMfaSetupRequest{})
		require.Equal(t, revoke, err != nil, "%v", err)
	}
}
