package memory_store_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/memory_store/storetest"
)

// TestDeleteCacheIsExact: only the named key goes. A key it is a prefix of
// (an admin lockout bucket for 1.2.3.4 next to 1.2.3.45) stays, glob characters
// are literal, and deleting a missing key succeeds.
func TestDeleteCacheIsExact(t *testing.T) {
	storetest.Each(t, func(t *testing.T, _ string, store memory_store.Provider) {
		base := uuid.NewString() + ":1.2.3.4"
		require.NoError(t, store.SetCache(base, "1", 60))
		require.NoError(t, store.SetCache(base+"5", "1", 60))

		require.NoError(t, store.DeleteCache(base+"*"))
		got, err := store.GetCache(base)
		require.NoError(t, err)
		require.Equal(t, "1", got)

		require.NoError(t, store.DeleteCache(base))
		got, err = store.GetCache(base)
		require.NoError(t, err)
		require.Empty(t, got)
		got, err = store.GetCache(base + "5")
		require.NoError(t, err)
		require.Equal(t, "1", got)

		require.NoError(t, store.DeleteCache(base))
	})
}
