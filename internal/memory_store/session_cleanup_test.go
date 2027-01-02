package memory_store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/memory_store/in_memory"
	"github.com/authorizerdev/authorizer/internal/memory_store/redis"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// flakyStore is a memory store that can be taken down.
type flakyStore struct {
	Provider
	down      bool
	deletions int
}

var errDown = errors.New("store is down")

func (f *flakyStore) DeleteAllUserSessions(userID string) error {
	if f.down {
		return errDown
	}
	f.deletions++
	return f.Provider.DeleteAllUserSessions(userID)
}

func (f *flakyStore) DeleteUserSession(sessionKey, nonce string) error {
	if f.down {
		return errDown
	}
	return f.Provider.DeleteUserSession(sessionKey, nonce)
}

func (f *flakyStore) SetCacheNX(key, value string, ttl int64) (bool, error) {
	if f.down {
		return false, errDown
	}
	return f.Provider.SetCacheNX(key, value, ttl)
}

func TestSessionCleanupIsRetried(t *testing.T) {
	log := zerolog.Nop()
	ctx := context.Background()
	cfg := &config.Config{
		Env: constants.TestEnv, DatabaseType: constants.DbTypeSqlite,
		DatabaseURL: filepath.Join(t.TempDir(), "cleanup.db"),
	}
	db, err := storage.New(cfg, &storage.Dependencies{Log: &log})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mem, err := in_memory.NewInMemoryProvider(cfg, &in_memory.Dependencies{Log: &log})
	require.NoError(t, err)
	store := &flakyStore{Provider: mem}
	r := &cleanupRetrier{Provider: store, storage: db, log: &log, minAge: pendingCleanupAge}

	const entry = constants.TokenTypeSessionToken + "_n"
	signIn := func() (id, key string) {
		id = uuid.NewString()
		key = constants.AuthRecipeMethodBasicAuth + ":" + id
		require.NoError(t, store.SetUserSession(key, entry, "x", time.Now().Add(time.Hour).Unix()))
		return id, key
	}
	alive := func(key string) bool {
		_, err := store.GetUserSession(key, entry)
		return err == nil
	}
	pending := func() int {
		rows, err := db.GetAllMFASessionsByUserID(ctx, pendingCleanupOwner)
		require.NoError(t, err)
		return len(rows)
	}

	// A cleanup that works leaves nothing behind.
	id, key := signIn()
	require.NoError(t, r.DeleteAllUserSessions(id))
	require.False(t, alive(key))
	require.Zero(t, pending())

	// One that fails still reports it, and waits while the store is down.
	id, key = signIn()
	_, other := signIn()
	store.down = true
	require.ErrorIs(t, r.DeleteAllUserSessions(id), errDown)
	// Callers see it through the error boundary that New puts around the store.
	require.ErrorIs(t, (&errorBoundary{next: r}).DeleteAllUserSessions(id), ErrRetryScheduled)
	r.retry(ctx)
	require.Equal(t, 2, pending())
	require.True(t, alive(key))

	// Another server is already on it.
	store.down = false
	_, err = store.SetCacheNX(pendingCleanupLease+id, "1", 60)
	require.NoError(t, err)
	r.retry(ctx)
	require.True(t, alive(key))
	require.NoError(t, store.DeleteCache(pendingCleanupLease+id))

	store.deletions = 0
	r.retry(ctx)
	require.False(t, alive(key), "the session must end once the store is back")
	require.Equal(t, 1, store.deletions, "one deletion covers both failures")
	require.True(t, alive(other), "another user must not be signed out")
	require.Zero(t, pending())

	// A single sign-out is retried too, and ends only that session.
	_, key = signIn()
	const second = constants.TokenTypeSessionToken + "_second"
	require.NoError(t, store.SetUserSession(key, second, "x", time.Now().Add(time.Hour).Unix()))
	store.down = true
	require.ErrorIs(t, r.DeleteUserSession(key, "n"), errDown)
	require.ErrorIs(t, r.DeleteUserSession(key, "n"), errDown)
	require.ErrorIs(t, r.DeleteUserSession(key, "n"), ErrRetryScheduled)
	require.NotErrorIs(t, r.DeleteUserSession(key, strings.Repeat("n", 300)), ErrRetryScheduled)
	rows, err := db.GetAllMFASessionsByUserID(ctx, pendingSignOutOwner)
	require.NoError(t, err)
	require.Len(t, rows, 1, "a repeated sign-out is recorded once, one that would be cut off never")
	r.retrySignOuts(ctx)
	require.True(t, alive(key))
	store.down = false
	r.retrySignOuts(ctx)
	require.False(t, alive(key))
	_, err = store.GetUserSession(key, second)
	require.NoError(t, err, "the user's other session must survive")
	rows, err = db.GetAllMFASessionsByUserID(ctx, pendingSignOutOwner)
	require.NoError(t, err)
	require.Empty(t, rows)

	// A new record may belong to a request that is still deleting. Repeating that
	// could end a session the user has signed in to since.
	id, key = signIn()
	running := &schemas.MFASession{UserID: pendingCleanupOwner, KeyName: id, ExpiresAt: pendingCleanupExpiresAt}
	require.NoError(t, db.AddMFASession(ctx, running))
	r.retry(ctx)
	require.True(t, alive(key))
	// Left behind by a server that stopped, it is due later.
	r.minAge = 0
	r.retry(ctx)
	require.False(t, alive(key))
	require.Zero(t, pending())
}

// signInRaceDB runs a hook after the first listing, as if another server had
// worked meanwhile.
type signInRaceDB struct {
	storage.Provider
	then func()
}

func (d *signInRaceDB) GetAllMFASessionsByUserID(ctx context.Context, id string) ([]*schemas.MFASession, error) {
	rows, err := d.Provider.GetAllMFASessionsByUserID(ctx, id)
	if then := d.then; then != nil {
		d.then = nil
		then()
	}
	return rows, err
}

// stuckRowsDB cannot remove rows.
type stuckRowsDB struct{ storage.Provider }

func (stuckRowsDB) DeleteMFASession(context.Context, string) error { return errDown }

// halfDownStore ends the sessions it can reach and reports that some are left.
type halfDownStore struct{ Provider }

func (s halfDownStore) DeleteAllUserSessions(userID string) error {
	return errors.Join(errDown, s.Provider.DeleteAllUserSessions(userID))
}

// A retry may end a session the user has started since, but must not go on doing so.
func TestSessionCleanupSparesNewSessions(t *testing.T) {
	log := zerolog.Nop()
	ctx := context.Background()
	cfg := &config.Config{
		Env: constants.TestEnv, DatabaseType: constants.DbTypeSqlite,
		DatabaseURL: filepath.Join(t.TempDir(), "spare.db"),
	}
	db, err := storage.New(cfg, &storage.Dependencies{Log: &log})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mem, err := in_memory.NewInMemoryProvider(cfg, &in_memory.Dependencies{Log: &log})
	require.NoError(t, err)
	server := func(store Provider, db storage.Provider) *cleanupRetrier {
		return &cleanupRetrier{Provider: store, storage: db, log: &log, minAge: pendingCleanupAge}
	}
	const entry = constants.TokenTypeSessionToken + "_new"
	signIn := func(user string) {
		require.NoError(t, mem.SetUserSession("basic_auth:"+user, entry, "x", time.Now().Add(time.Hour).Unix()))
	}
	alive := func(user string) bool {
		_, err := mem.GetUserSession("basic_auth:"+user, entry)
		return err == nil
	}

	// Two servers read the same list. One finishes, and the user signs in again.
	require.ErrorIs(t, server(&flakyStore{Provider: mem, down: true}, db).DeleteAllUserSessions("u1"), ErrRetryScheduled)
	server(mem, &signInRaceDB{Provider: db, then: func() {
		server(mem, db).retry(ctx)
		signIn("u1")
	}}).retry(ctx)
	require.True(t, alive("u1"), "a finished cleanup must not be repeated from an old list")

	// A part of the store stays down, so every attempt fails.
	half := halfDownStore{mem}
	require.ErrorIs(t, server(half, db).DeleteAllUserSessions("u2"), ErrRetryScheduled)
	signIn("u2")
	server(half, db).retry(ctx)
	require.False(t, alive("u2"), "the old session may be anywhere, so all must end")
	signIn("u2")
	for range 3 {
		server(half, db).retry(ctx)
	}
	require.True(t, alive("u2"), "no second attempt on any server while the lease lasts")
	require.NoError(t, mem.DeleteCache(pendingCleanupLease+"u2"))
	server(mem, db).retry(ctx)
	require.False(t, alive("u2"), "it must be finished after that")

	// The sessions are ended, but the record of it cannot be removed.
	require.ErrorIs(t, server(&flakyStore{Provider: mem, down: true}, db).DeleteAllUserSessions("u3"), ErrRetryScheduled)
	signIn("u3")
	server(mem, stuckRowsDB{db}).retry(ctx)
	require.False(t, alive("u3"))
	signIn("u3")
	server(mem, db).retry(ctx)
	require.True(t, alive("u3"), "the lease must be kept while the record is still there")
	require.NoError(t, mem.DeleteCache(pendingCleanupLease+"u3"))
	server(mem, db).retry(ctx)
	rows, err := db.GetAllMFASessionsByUserID(ctx, pendingCleanupOwner)
	require.NoError(t, err)
	require.Empty(t, rows)
}

// Shutdown must not wait for a store that does not answer.
func TestSessionCleanupStopsWhileBlocked(t *testing.T) {
	log := zerolog.Nop()
	release := make(chan struct{})
	defer close(release)
	entered := make(chan struct{})
	r := &cleanupRetrier{storage: blockedStorage{entered: entered, release: release}, log: &log}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		RunSessionCleanup(ctx, &errorBoundary{next: r}, time.Hour)
		close(stopped)
	}()
	<-entered
	cancel()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting for the store")
	}
}

type blockedStorage struct {
	storage.Provider
	entered, release chan struct{}
}

func (b blockedStorage) GetAllMFASessionsByUserID(context.Context, string) ([]*schemas.MFASession, error) {
	close(b.entered)
	<-b.release
	return nil, nil
}

// The record must not hide the Redis client from the distributed rate limiter.
func TestRedisClientSeesThroughWrappers(t *testing.T) {
	inner := &clientStore{}
	p := &errorBoundary{next: &cleanupRetrier{Provider: &revocationGuard{inner}}}
	RedisClient(p)
	require.True(t, inner.asked)
}

type clientStore struct {
	Provider
	asked bool
}

func (c *clientStore) Client() redis.RedisClient {
	c.asked = true
	return nil
}
