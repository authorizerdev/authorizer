package service

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/authorizerdev/authorizer/internal/authctx"
	"github.com/authorizerdev/authorizer/internal/authenticators/webauthn"
	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/token"
)

// refusalStorage holds one user without any second factor.
type refusalStorage struct {
	inviteStorage
	user *schemas.User
}

func (s *refusalStorage) GetUserByEmail(context.Context, string) (*schemas.User, error) {
	return s.user, nil
}
func (s *refusalStorage) GetUserByID(context.Context, string) (*schemas.User, error) {
	return s.user, nil
}
func (s *refusalStorage) GetAuthenticatorDetailsByUserId(context.Context, string, string) (*schemas.Authenticator, error) {
	return nil, gorm.ErrRecordNotFound
}
func (s *refusalStorage) ListWebauthnCredentialsByUserID(context.Context, string) ([]*schemas.WebauthnCredential, error) {
	return nil, nil
}

// refusalToken resolves no caller, or fails to because a dependency is down.
type refusalToken struct {
	inviteToken
	err error
}

func (r refusalToken) GetUserIDFromSessionOrAccessToken(*gin.Context) (*token.SessionOrAccessTokenData, error) {
	return nil, r.err
}

type recordingWebauthn struct {
	webauthn.Provider
	registered bool
}

func (r *recordingWebauthn) FinishRegistration(context.Context, string, *schemas.User, string, string) (*schemas.WebauthnCredential, error) {
	r.registered = true
	return &schemas.WebauthnCredential{ID: "c"}, nil
}

// refusalProvider serves one user, whose ID must be unique: memory stores in one
// process may share their data.
func refusalProvider(t *testing.T, userID string, tokenErr error) *provider {
	t.Helper()
	log := zerolog.Nop()
	store, err := memory_store.New(&config.Config{}, &memory_store.Dependencies{Log: &log})
	require.NoError(t, err)
	cfg := inviteConfig()
	cfg.EnableMFA, cfg.EnableTOTPLogin, cfg.EnableWebauthnMFA = true, true, true
	p := newInviteProvider(cfg, &refusalStorage{user: &schemas.User{ID: userID, Email: refs.NewStringRef("refused@authorizer.dev")}}, refusalToken{err: tokenErr})
	p.MemoryStoreProvider = store
	return p
}

// TestPasskeyIsNotEnrolledByARefusedLogin: while a revocation is running, the
// login that would enrol the passkey is refused, and must be before the passkey
// is stored.
func TestPasskeyIsNotEnrolledByARefusedLogin(t *testing.T) {
	p := refusalProvider(t, "passkey-refused", errors.New("no caller"))
	wa := &recordingWebauthn{}
	p.WebAuthnProvider = wa
	require.NoError(t, p.MemoryStoreProvider.SetMfaSession("passkey-refused", "s", constants.MFASessionPurposeVerified, time.Now().Add(time.Minute).Unix()))
	_, err := p.MemoryStoreProvider.IncrementCacheBy("session_revocations:passkey-refused", 1, 60)
	require.NoError(t, err)

	meta := inviteMeta()
	meta.Request.AddCookie(&http.Cookie{Name: constants.MfaCookieName + "_session", Value: "s"})
	_, _, err = p.WebauthnRegistrationVerify(context.Background(), meta, &model.WebauthnRegistrationVerifyRequest{Email: refs.NewStringRef("refused@authorizer.dev")})
	require.ErrorContains(t, err, "invalid session")
	require.False(t, wa.registered)
}

// TestFactorSetupOutageIsRetryable: a credential that cannot be rechecked is
// not a rejected one.
func TestFactorSetupOutageIsRetryable(t *testing.T) {
	p := refusalProvider(t, "setup-outage", token.ErrTemporarilyUnavailable)
	ctx := authctx.WithPrincipal(context.Background(), &authctx.Principal{UserID: "setup-outage"})
	_, err := p.resolveOTPSetupCaller(ctx, inviteMeta(), &ResponseSideEffects{}, &model.OtpMfaSetupRequest{}, constants.EnvKeyTOTPAuthenticator)
	requireKind(t, err, KindUnavailable)
}
