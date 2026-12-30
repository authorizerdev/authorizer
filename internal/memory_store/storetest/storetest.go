// Package storetest runs a test against every memory-store backend, for
// packages whose behaviour depends on how a backend treats their keys.
package storetest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/storage"
)

// Backend names passed to the function given to Each.
const (
	InMemory = "inmemory"
	DB       = "db"
	Redis    = "redis"
)

// redisURL is where `make test-redis` and `make test-docker-up` publish Redis.
const redisURL = "redis://localhost:6380"

// Each runs fn as a subtest against the in-memory store, the DB-backed store
// (on SQLite) and, when TEST_ENABLE_REDIS=1, Redis. With that variable set an
// unreachable Redis fails the test: a skip would let CI pass without testing it.
func Each(t *testing.T, fn func(t *testing.T, backend string, store memory_store.Provider)) {
	t.Helper()
	backends := []string{InMemory, DB}
	if v := strings.TrimSpace(os.Getenv("TEST_ENABLE_REDIS")); v == "1" || strings.EqualFold(v, "true") {
		backends = append(backends, Redis)
	}
	for _, backend := range backends {
		t.Run(backend, func(t *testing.T) {
			fn(t, backend, newStore(t, backend))
		})
	}
}

func newStore(t *testing.T, backend string) memory_store.Provider {
	t.Helper()
	log := zerolog.Nop()
	cfg := &config.Config{Env: constants.TestEnv}
	deps := &memory_store.Dependencies{Log: &log}
	switch backend {
	case Redis:
		cfg.RedisURL = redisURL
	case DB:
		// Not t.TempDir(): SQLite's WAL sidecars can appear during teardown
		// and make its RemoveAll fail an already-passed test.
		dir, err := os.MkdirTemp("", "authorizer-storetest-*")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		cfg.DatabaseType = constants.DbTypeSqlite
		cfg.DatabaseURL = filepath.Join(dir, "storetest.db")
		deps.StorageProvider, err = storage.New(cfg, &storage.Dependencies{Log: &log})
		require.NoError(t, err)
		// Runs before the directory above is removed.
		t.Cleanup(func() { _ = deps.StorageProvider.Close() })
	}
	store, err := memory_store.New(cfg, deps)
	require.NoError(t, err, "cannot open the %s memory store", backend)
	return store
}
