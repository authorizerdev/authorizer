package memory_store

import (
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// IncrementCacheBy's contract, identical on every provider: a positive delta
// adds like IncrementCache; a zero delta reads a positive counter through the
// same update (refreshing its TTL) and is a plain read, creating nothing, on an
// absent or zero counter.
func TestIncrementCacheByContract(t *testing.T) {
	for _, storeType := range memoryStoreTypesForTest() {
		t.Run(storeType, func(t *testing.T) {
			p, err := newTestMemoryStore(t, storeType)
			if storeType == memoryStoreTypeRedis && err != nil {
				t.Skipf("skipping redis: %v", err)
			}
			require.NoError(t, err)
			key := "incr-by-" + uuid.NewString()

			v, err := p.IncrementCacheBy(key, 0, 60)
			require.NoError(t, err)
			assert.Equal(t, int64(0), v)
			got, err := p.GetCache(key)
			require.NoError(t, err)
			assert.Equal(t, "", got, "a zero delta must not create the key")

			for _, step := range []struct {
				delta int64
				want  int64
			}{{3, 3}, {0, 3}, {1, 4}, {0, 4}} {
				v, err = p.IncrementCacheBy(key, step.delta, 60)
				require.NoError(t, err)
				assert.Equal(t, step.want, v, "delta %d", step.delta)
			}
			v, err = p.IncrementCache(key, 60)
			require.NoError(t, err)
			assert.Equal(t, int64(5), v)

			require.NoError(t, p.SetCache(key, "0", 60))
			v, err = p.IncrementCacheBy(key, 0, 60)
			require.NoError(t, err)
			assert.Equal(t, int64(0), v)

			// A zero delta refreshes a positive counter's TTL exactly as a
			// positive one does.
			ttlKey := "incr-by-ttl-" + uuid.NewString()
			_, err = p.IncrementCache(ttlKey, 1)
			require.NoError(t, err)
			_, err = p.IncrementCacheBy(ttlKey, 0, 60)
			require.NoError(t, err)
			time.Sleep(2100 * time.Millisecond)
			got, err = p.GetCache(ttlKey)
			require.NoError(t, err)
			assert.Equal(t, strconv.Itoa(1), got)
		})
	}
}
