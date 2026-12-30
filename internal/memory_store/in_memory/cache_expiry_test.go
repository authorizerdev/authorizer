package in_memory

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestReadingAnExpiredEntryKeepsItsReplacement: GetCache evicts an expired
// entry, but must not evict one written since it looked. The session revocation
// counter relies on it.
func TestReadingAnExpiredEntryKeepsItsReplacement(t *testing.T) {
	c := &provider{}
	const key = "expiring-counter"
	t.Cleanup(func() { cacheStore.Delete(key) })
	for i := 0; i < 50_000; i++ {
		cacheStore.Store(key, &cacheEntry{Value: "7", ExpiresAt: time.Now().Unix() - 10})
		start := make(chan struct{})
		var wg sync.WaitGroup
		for r := 0; r < 4; r++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, _ = c.GetCache(key)
			}()
		}
		close(start)
		_, err := c.IncrementCacheBy(key, 1, 60)
		require.NoError(t, err)
		wg.Wait()
		got, err := c.GetCache(key)
		require.NoError(t, err)
		require.Equal(t, "1", got, "the new entry was evicted (round %d)", i)
	}
}
