package db

import (
	"fmt"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/storage"
)

func newSQLiteCacheProvider(t *testing.T) *provider {
	t.Helper()
	cfg := buildStorageTestConfigForMemoryStore(constants.DbTypeSqlite, filepath.Join(t.TempDir(), "cache.db"))
	log := zerolog.Nop()
	sp, err := storage.New(cfg, &storage.Dependencies{Log: &log})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sp.Close() })
	p, err := NewDBProvider(cfg, &Dependencies{Log: &log, StorageProvider: sp})
	require.NoError(t, err)
	return p
}

// SetCache and IncrementCache on the same key, concurrently, within one
// process: neither fails and a reader never sees the key missing while one of
// them rewrites the row.
func TestCacheWritesAreSerializedPerKey(t *testing.T) {
	p := newSQLiteCacheProvider(t)
	const key = "counter:198.51.100.1"
	require.NoError(t, p.SetCache(key, "0", 60))

	var writeErrs atomic.Int64
	var misses atomic.Int64
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for r := 0; r < 4; r++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if v, _ := p.GetCache(key); v == "" {
					misses.Add(1)
				}
			}
		}()
	}

	var writers sync.WaitGroup
	for i := 0; i < 40; i++ {
		writers.Add(2)
		go func() {
			defer writers.Done()
			if _, err := p.IncrementCache(key, 60); err != nil {
				writeErrs.Add(1)
			}
		}()
		go func() {
			defer writers.Done()
			if err := p.SetCache(key, "0", 60); err != nil {
				writeErrs.Add(1)
			}
		}()
	}
	writers.Wait()
	close(stop)
	readers.Wait()

	assert.Zero(t, writeErrs.Load(), "concurrent writes to one key must not fail")
	assert.Zero(t, misses.Load(), "a live key must never read as missing mid-rewrite")
	v, err := p.GetCache(key)
	require.NoError(t, err)
	_, err = strconv.ParseInt(v, 10, 64)
	assert.NoError(t, err, "the key holds a counter, got %q", v)
}

// Concurrent increments within one process are exact, and a reset that runs
// after them is not undone by them.
func TestCacheIncrementThenResetIsExact(t *testing.T) {
	p := newSQLiteCacheProvider(t)
	for round := 0; round < 3; round++ {
		key := fmt.Sprintf("counter:exact:%d", round)
		var wg sync.WaitGroup
		for i := 0; i < 25; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := p.IncrementCache(key, 60)
				assert.NoError(t, err)
			}()
		}
		wg.Wait()
		v, err := p.GetCache(key)
		require.NoError(t, err)
		assert.Equal(t, "25", v)

		require.NoError(t, p.SetCache(key, "0", 60))
		v, err = p.GetCache(key)
		require.NoError(t, err)
		assert.Equal(t, "0", v)
	}
}
