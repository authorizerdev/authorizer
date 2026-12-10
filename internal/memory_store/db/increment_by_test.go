package db

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// recordingStorage records the session-token calls the cache makes.
type recordingStorage struct {
	storage.Provider
	calls []string
}

func (r *recordingStorage) GetSessionTokenByUserIDAndKey(ctx context.Context, userID, key string) (*schemas.SessionToken, error) {
	r.calls = append(r.calls, "get")
	return r.Provider.GetSessionTokenByUserIDAndKey(ctx, userID, key)
}

func (r *recordingStorage) DeleteSessionTokenByUserIDAndKey(ctx context.Context, userID, key string) (bool, error) {
	r.calls = append(r.calls, "delete")
	return r.Provider.DeleteSessionTokenByUserIDAndKey(ctx, userID, key)
}

func (r *recordingStorage) AddSessionToken(ctx context.Context, token *schemas.SessionToken) error {
	r.calls = append(r.calls, "add")
	return r.Provider.AddSessionToken(ctx, token)
}

// Against a positive counter, a zero and a positive delta make the same
// database calls: a caller cannot be told apart by the work its update did.
func TestIncrementCacheByZeroDeltaDoesTheSameWorkOnAPositiveCounter(t *testing.T) {
	cfg := buildStorageTestConfigForMemoryStore(constants.DbTypeSqlite, filepath.Join(t.TempDir(), "cache.db"))
	log := zerolog.Nop()
	sp, err := storage.New(cfg, &storage.Dependencies{Log: &log})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sp.Close() })
	rec := &recordingStorage{Provider: sp}
	p, err := NewDBProvider(cfg, &Dependencies{Log: &log, StorageProvider: rec})
	require.NoError(t, err)

	work := func(delta int64) []string {
		const key = "counter:spent"
		require.NoError(t, p.SetCache(key, "10", 60))
		rec.calls = nil
		_, err := p.IncrementCacheBy(key, delta, 60)
		require.NoError(t, err)
		return rec.calls
	}
	one := work(1)
	assert.Equal(t, one, work(0))
	assert.Equal(t, []string{"get", "delete", "add"}, one)
}
