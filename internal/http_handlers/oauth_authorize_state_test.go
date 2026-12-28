package http_handlers

import (
	"testing"

	goredis "github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/codestate"
	"github.com/authorizerdev/authorizer/internal/config"
	inmemorystore "github.com/authorizerdev/authorizer/internal/memory_store/in_memory"
)

func TestConsumeAuthorizeState_Nonce(t *testing.T) {
	cfg := &config.Config{}
	logger := zerolog.Nop()
	ms, err := inmemorystore.NewInMemoryProvider(cfg, &inmemorystore.Dependencies{Log: &logger})
	require.NoError(t, err)

	h := &httpProvider{
		Config: cfg,
		Dependencies: Dependencies{
			Log:                 &logger,
			MemoryStoreProvider: ms,
		},
	}

	stateValue := "state-1"
	require.NoError(t, ms.SetState(codestate.AuthorizeStateKey(stateValue), "nonce-123"))

	as, err := h.consumeAuthorizeState(stateValue)
	require.NoError(t, err)
	require.Empty(t, as.Code)
	require.Empty(t, as.Challenge)
	require.Equal(t, "nonce-123", as.Nonce)
	require.Empty(t, as.RedirectURI)

	// Consumed
	after, err := ms.GetState(codestate.AuthorizeStateKey(stateValue))
	require.NoError(t, err)
	require.Empty(t, after)
}

func TestConsumeAuthorizeState_CodeAndPKCE(t *testing.T) {
	cfg := &config.Config{}
	logger := zerolog.Nop()
	ms, err := inmemorystore.NewInMemoryProvider(cfg, &inmemorystore.Dependencies{Log: &logger})
	require.NoError(t, err)

	h := &httpProvider{
		Config: cfg,
		Dependencies: Dependencies{
			Log:                 &logger,
			MemoryStoreProvider: ms,
		},
	}

	stateValue := "state-2"
	require.NoError(t, ms.SetState(codestate.AuthorizeStateKey(stateValue), "code-abc@@challenge-xyz"))

	as, err := h.consumeAuthorizeState(stateValue)
	require.NoError(t, err)
	require.Equal(t, "code-abc", as.Code)
	require.Equal(t, "challenge-xyz", as.Challenge)
	require.Empty(t, as.Nonce)
	require.Empty(t, as.RedirectURI)

	// Consumed
	after, err := ms.GetState(codestate.AuthorizeStateKey(stateValue))
	require.NoError(t, err)
	require.Empty(t, after)
}

func TestConsumeAuthorizeState_CodePKCEAndNonce(t *testing.T) {
	cfg := &config.Config{}
	logger := zerolog.Nop()
	ms, err := inmemorystore.NewInMemoryProvider(cfg, &inmemorystore.Dependencies{Log: &logger})
	require.NoError(t, err)

	h := &httpProvider{
		Config: cfg,
		Dependencies: Dependencies{
			Log:                 &logger,
			MemoryStoreProvider: ms,
		},
	}

	stateValue := "state-3"
	require.NoError(t, ms.SetState(codestate.AuthorizeStateKey(stateValue), "code-abc@@challenge-xyz@@oidc-nonce-123"))

	as, err := h.consumeAuthorizeState(stateValue)
	require.NoError(t, err)
	require.Equal(t, "code-abc", as.Code)
	require.Equal(t, "challenge-xyz", as.Challenge)
	require.Equal(t, "oidc-nonce-123", as.Nonce)
	require.Empty(t, as.RedirectURI)

	// Consumed
	after, err := ms.GetState(codestate.AuthorizeStateKey(stateValue))
	require.NoError(t, err)
	require.Empty(t, after)
}

func TestConsumeAuthorizeState_CodePKCENonceAndRedirectURI(t *testing.T) {
	cfg := &config.Config{}
	logger := zerolog.Nop()
	ms, err := inmemorystore.NewInMemoryProvider(cfg, &inmemorystore.Dependencies{Log: &logger})
	require.NoError(t, err)

	h := &httpProvider{
		Config: cfg,
		Dependencies: Dependencies{
			Log:                 &logger,
			MemoryStoreProvider: ms,
		},
	}

	// redirect_uri is URL-encoded in the state (as written by authorize.go)
	stateValue := "state-4"
	require.NoError(t, ms.SetState(codestate.AuthorizeStateKey(stateValue), "code-abc@@challenge-xyz@@oidc-nonce-123@@https%3A%2F%2Fexample.com%2Fcallback"))

	as, err := h.consumeAuthorizeState(stateValue)
	require.NoError(t, err)
	require.Equal(t, "code-abc", as.Code)
	require.Equal(t, "challenge-xyz", as.Challenge)
	require.Equal(t, "oidc-nonce-123", as.Nonce)
	// Returned decoded
	require.Equal(t, "https://example.com/callback", as.RedirectURI)

	// Consumed
	after, err := ms.GetState(codestate.AuthorizeStateKey(stateValue))
	require.NoError(t, err)
	require.Empty(t, after)
}

func TestConsumeAuthorizeState_RedirectURIWithDelimiter(t *testing.T) {
	cfg := &config.Config{}
	logger := zerolog.Nop()
	ms, err := inmemorystore.NewInMemoryProvider(cfg, &inmemorystore.Dependencies{Log: &logger})
	require.NoError(t, err)

	h := &httpProvider{
		Config: cfg,
		Dependencies: Dependencies{
			Log:                 &logger,
			MemoryStoreProvider: ms,
		},
	}

	// A redirect_uri containing @@ must not corrupt field parsing.
	// When properly URL-encoded, the @@ becomes %40%40.
	stateValue := "state-5"
	require.NoError(t, ms.SetState(codestate.AuthorizeStateKey(stateValue), "code-abc@@challenge-xyz@@nonce-123@@https%3A%2F%2Fevil.com%2F%40%40injected"))

	as, err := h.consumeAuthorizeState(stateValue)
	require.NoError(t, err)
	require.Equal(t, "code-abc", as.Code)
	require.Equal(t, "challenge-xyz", as.Challenge)
	require.Equal(t, "nonce-123", as.Nonce)
	require.Equal(t, "https://evil.com/@@injected", as.RedirectURI)
}

func TestConsumeAuthorizeState_MissingKey_ReturnsEmpty(t *testing.T) {
	cfg := &config.Config{}
	logger := zerolog.Nop()
	ms, err := inmemorystore.NewInMemoryProvider(cfg, &inmemorystore.Dependencies{Log: &logger})
	require.NoError(t, err)

	h := &httpProvider{
		Config: cfg,
		Dependencies: Dependencies{
			Log:                 &logger,
			MemoryStoreProvider: ms,
		},
	}

	as, err := h.consumeAuthorizeState("does-not-exist")
	// GetAndRemoveState returns an error for missing keys; consumeAuthorizeState propagates it.
	// The caller (oauth_callback) handles this gracefully.
	require.Error(t, err)
	require.Empty(t, as.Code)
	require.Empty(t, as.Challenge)
	require.Empty(t, as.Nonce)
	require.Empty(t, as.RedirectURI)
}

// This models Redis behaviour where missing keys return redis.Nil.
func TestConsumeAuthorizeState_RedisNil_Propagates(t *testing.T) {
	cfg := &config.Config{}
	logger := zerolog.Nop()

	h := &httpProvider{
		Config: cfg,
		Dependencies: Dependencies{
			Log: &logger,
			MemoryStoreProvider: &fakeMemoryStore{
				getStateErr: goredis.Nil,
			},
		},
	}

	_, err := h.consumeAuthorizeState("missing")
	require.ErrorIs(t, err, goredis.Nil)
}

type fakeMemoryStore struct {
	getStateVal string
	getStateErr error

	removedKeys []string

	deletedSessions [][2]string
}

func (f *fakeMemoryStore) SetUserSession(userId, key, token string, expiration int64) error {
	return nil
}
func (f *fakeMemoryStore) GetUserSession(userId, key string) (string, error) { return "", nil }
func (f *fakeMemoryStore) ClaimRefreshToken(userId, nonce string) (bool, error) {
	return true, nil
}

func (f *fakeMemoryStore) DeleteUserSession(userId, key string) error {
	f.deletedSessions = append(f.deletedSessions, [2]string{userId, key})
	return nil
}
func (f *fakeMemoryStore) DeleteAllUserSessions(userId string) error        { return nil }
func (f *fakeMemoryStore) DeleteSessionForNamespace(namespace string) error { return nil }
func (f *fakeMemoryStore) SetMfaSession(userId, key, purpose string, expiration int64) error {
	return nil
}
func (f *fakeMemoryStore) GetMfaSession(userId, key string) (string, error)  { return "", nil }
func (f *fakeMemoryStore) GetAllMfaSessions(userId string) ([]string, error) { return nil, nil }
func (f *fakeMemoryStore) DeleteMfaSession(userId, key string) error         { return nil }
func (f *fakeMemoryStore) GetMfaSessionOwner(key string) (string, string, error) {
	return "", "", nil
}
func (f *fakeMemoryStore) SetState(key, state string) error    { return nil }
func (f *fakeMemoryStore) GetState(key string) (string, error) { return f.getStateVal, f.getStateErr }
func (f *fakeMemoryStore) RemoveState(key string) error {
	f.removedKeys = append(f.removedKeys, key)
	return nil
}
func (f *fakeMemoryStore) GetAndRemoveState(key string) (string, error) {
	val, err := f.GetState(key)
	if err != nil {
		return "", err
	}
	f.removedKeys = append(f.removedKeys, key)
	return val, nil
}
func (f *fakeMemoryStore) GetAllData() (map[string]string, error) { return map[string]string{}, nil }
func (f *fakeMemoryStore) SetCache(key string, value string, ttlSeconds int64) error {
	return nil
}
func (f *fakeMemoryStore) SetCacheNX(key string, value string, ttlSeconds int64) (bool, error) {
	return true, nil
}
func (f *fakeMemoryStore) GetCache(key string) (string, error)     { return "", nil }
func (f *fakeMemoryStore) DeleteCacheByPrefix(prefix string) error { return nil }
func (f *fakeMemoryStore) IncrementCache(key string, ttlSeconds int64) (int64, error) {
	return 1, nil
}
func (f *fakeMemoryStore) IncrementCacheBy(key string, delta int64, ttlSeconds int64) (int64, error) {
	return delta, nil
}
