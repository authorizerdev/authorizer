package db

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/memory_store/memerr"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// sweepCounter counts the expired-row sweeps the DB-backed store asks for.
type sweepCounter struct {
	storage.Provider
	sessionSweeps atomic.Int32
	mfaSweeps     atomic.Int32
}

func (s *sweepCounter) CleanExpiredSessionTokens(ctx context.Context) error {
	s.sessionSweeps.Add(1)
	return s.Provider.CleanExpiredSessionTokens(ctx)
}

func (s *sweepCounter) CleanExpiredMFASessions(ctx context.Context) error {
	s.mfaSweeps.Add(1)
	return s.Provider.CleanExpiredMFASessions(ctx)
}

func newSweepTestStore(t *testing.T) (*provider, *sweepCounter) {
	t.Helper()
	cfg := buildStorageTestConfigForMemoryStore(constants.DbTypeSqlite, filepath.Join(t.TempDir(), "sweep_test.db"))
	log := zerolog.New(zerolog.NewTestWriter(t)).Level(zerolog.WarnLevel)
	sp, err := storage.New(cfg, &storage.Dependencies{Log: &log})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sp.Close() })
	counter := &sweepCounter{Provider: sp}
	p, err := NewDBProvider(cfg, &Dependencies{Log: &log, StorageProvider: counter})
	require.NoError(t, err)
	return p, counter
}

// TestDBStore_SweepRunsAtMostOncePerInterval: session reads and writes do not
// each sweep the whole table for expired rows; one process sweeps each table
// at most once per interval, however many calls arrive, concurrently or not.
func TestDBStore_SweepRunsAtMostOncePerInterval(t *testing.T) {
	p, counter := newSweepTestStore(t)
	exp := time.Now().Add(time.Hour).Unix()

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			user := "auth_provider:" + uuid.NewString()
			assert.NoError(t, p.SetUserSession(user, "session_token_key", "v", exp))
			_, _ = p.GetUserSession(user, "session_token_key")
			assert.NoError(t, p.SetMfaSession(user, uuid.NewString(), constants.MFASessionPurposeVerified, exp))
			_, _ = p.GetAllMfaSessions(user)
		}(i)
	}
	wg.Wait()
	assert.EqualValues(t, 1, counter.sessionSweeps.Load(), "session tokens swept once in the interval")
	assert.EqualValues(t, 1, counter.mfaSweeps.Load(), "MFA sessions swept once in the interval")

	// Once the interval has passed, the next call sweeps again.
	p.sweepInterval = 20 * time.Millisecond
	time.Sleep(30 * time.Millisecond)
	_, _ = p.GetUserSession("auth_provider:x", "session_token_key")
	_, _, _ = p.GetMfaSessionOwner("missing")
	assert.EqualValues(t, 2, counter.sessionSweeps.Load())
	assert.EqualValues(t, 2, counter.mfaSweeps.Load())
}

// TestDBStore_ExpiredEntriesNotServedBetweenSweeps: with the sweep throttled,
// expired rows stay in the tables until the next sweep, and no read path
// serves them meanwhile.
func TestDBStore_ExpiredEntriesNotServedBetweenSweeps(t *testing.T) {
	p, counter := newSweepTestStore(t)
	ctx := context.Background()
	p.sweepInterval = time.Hour
	// Use up this interval's sweeps before the expired rows exist.
	_, _ = p.GetUserSession("auth_provider:warmup", "k")
	_, _ = p.GetAllMfaSessions("auth_provider:warmup")
	require.EqualValues(t, 1, counter.sessionSweeps.Load())
	require.EqualValues(t, 1, counter.mfaSweeps.Load())

	past := time.Now().Add(-time.Minute).Unix()
	future := time.Now().Add(time.Hour).Unix()
	user := "auth_provider:" + uuid.NewString()

	tok := &schemas.SessionToken{ID: uuid.NewString(), UserID: user, KeyName: "session_token_key", Token: "stale", ExpiresAt: past, CreatedAt: past, UpdatedAt: past}
	tok.Key = tok.ID
	require.NoError(t, counter.AddSessionToken(ctx, tok))
	_, err := p.GetUserSession(user, "session_token_key")
	assert.ErrorIs(t, err, memerr.ErrNotFound, "expired session token")

	cacheRow := &schemas.SessionToken{ID: uuid.NewString(), UserID: cacheNamespace, KeyName: "k-" + user, Token: "stale", ExpiresAt: past, CreatedAt: past, UpdatedAt: past}
	cacheRow.Key = cacheRow.ID
	require.NoError(t, counter.AddSessionToken(ctx, cacheRow))
	v, err := p.GetCache("k-" + user)
	assert.NoError(t, err)
	assert.Empty(t, v, "expired cache entry")

	expiredKey, liveKey := uuid.NewString(), uuid.NewString()
	for _, s := range []struct {
		key string
		exp int64
	}{{expiredKey, past}, {liveKey, future}} {
		m := &schemas.MFASession{ID: uuid.NewString(), UserID: user, KeyName: s.key + mfaPurposeSeparator + constants.MFASessionPurposeVerified,
			ExpiresAt: s.exp, CreatedAt: past, UpdatedAt: past}
		m.Key = m.ID
		require.NoError(t, counter.AddMFASession(ctx, m))
	}
	// GetMfaSession deletes the expired row it finds, so it goes last.
	_, _, err = p.GetMfaSessionOwner(expiredKey)
	assert.ErrorIs(t, err, memerr.ErrNotFound, "an expired MFA session resolves no owner")
	keys, err := p.GetAllMfaSessions(user)
	require.NoError(t, err)
	assert.Equal(t, []string{liveKey}, keys, "only live MFA sessions are listed")
	_, err = p.GetMfaSession(user, expiredKey)
	assert.ErrorIs(t, err, memerr.ErrNotFound, "expired MFA session")

	owner, purpose, err := p.GetMfaSessionOwner(liveKey)
	require.NoError(t, err)
	assert.Equal(t, user, owner)
	assert.Equal(t, constants.MFASessionPurposeVerified, purpose)

	onlyExpired := "auth_provider:" + uuid.NewString()
	m := &schemas.MFASession{ID: uuid.NewString(), UserID: onlyExpired, KeyName: uuid.NewString() + mfaPurposeSeparator + constants.MFASessionPurposeVerified,
		ExpiresAt: past, CreatedAt: past, UpdatedAt: past}
	m.Key = m.ID
	require.NoError(t, counter.AddMFASession(ctx, m))
	_, err = p.GetAllMfaSessions(onlyExpired)
	assert.ErrorIs(t, err, memerr.ErrNotFound, "a user with only expired MFA sessions has none")

	assert.EqualValues(t, 1, counter.sessionSweeps.Load(), "no sweep ran in between")
	assert.EqualValues(t, 1, counter.mfaSweeps.Load(), "no sweep ran in between")
}
