package in_memory

import (
	"strconv"
	"sync"
	"time"
)

// IncrementCache atomically increments the integer counter at key (creating it
// at 1 if absent or expired) and refreshes its TTL, returning the new value.
// Implemented as an optimistic CompareAndSwap retry loop over the same
// sync.Map SetCache/GetCache already use, so a concurrent increment can never
// observe a stale pre-increment value the way a GetCache+SetCache pair would.
func (c *provider) IncrementCache(key string, ttlSeconds int64) (int64, error) {
	return c.IncrementCacheBy(key, 1, ttlSeconds)
}

// IncrementCacheBy is IncrementCache adding delta; see memory_store.Provider for
// the zero-delta contract.
func (c *provider) IncrementCacheBy(key string, delta int64, ttlSeconds int64) (int64, error) {
	for {
		now := time.Now().Unix()
		old, loaded := cacheStore.Load(key)
		if !loaded {
			if delta == 0 {
				return 0, nil
			}
			entry := &cacheEntry{Value: strconv.FormatInt(delta, 10), ExpiresAt: now + ttlSeconds}
			if _, alreadyStored := cacheStore.LoadOrStore(key, entry); !alreadyStored {
				return delta, nil
			}
			continue
		}
		entry := old.(*cacheEntry)
		var current int64
		if entry.ExpiresAt >= now {
			current, _ = strconv.ParseInt(entry.Value, 10, 64)
		}
		if delta == 0 && current == 0 {
			return 0, nil
		}
		next := current + delta
		newEntry := &cacheEntry{Value: strconv.FormatInt(next, 10), ExpiresAt: now + ttlSeconds}
		if cacheStore.CompareAndSwap(key, old, newEntry) {
			return next, nil
		}
	}
}

// cacheEntry holds a cached value with its expiration time.
type cacheEntry struct {
	Value     string
	ExpiresAt int64
}

var cacheStore sync.Map

// SetCache stores a key-value pair with a TTL in seconds.
func (c *provider) SetCache(key string, value string, ttlSeconds int64) error {
	cacheStore.Store(key, &cacheEntry{
		Value:     value,
		ExpiresAt: time.Now().Unix() + ttlSeconds,
	})
	return nil
}

// SetCacheNX stores a key-value pair only if the key is not already held by a
// LIVE entry, reporting whether this call took it.
//
// Uses the same sync.Map LoadOrStore/CompareAndSwap primitives as
// IncrementCache so the decision is atomic: concurrent callers contend on a
// single map slot and exactly one observes the transition. An expired entry is
// taken over via CAS rather than deleted first, so a racing claimant cannot
// slip in between the delete and the store.
func (c *provider) SetCacheNX(key string, value string, ttlSeconds int64) (bool, error) {
	for {
		now := time.Now().Unix()
		fresh := &cacheEntry{Value: value, ExpiresAt: now + ttlSeconds}

		old, loaded := cacheStore.Load(key)
		if !loaded {
			if _, alreadyStored := cacheStore.LoadOrStore(key, fresh); !alreadyStored {
				return true, nil
			}
			// Lost the race to another claimant; re-read and re-decide.
			continue
		}

		// A live entry means the key is already claimed.
		if old.(*cacheEntry).ExpiresAt >= now {
			return false, nil
		}
		// Expired: swap it out, but only if nobody changed it meanwhile.
		if cacheStore.CompareAndSwap(key, old, fresh) {
			return true, nil
		}
	}
}

// GetCache retrieves a cached value by key.
// Returns empty string and nil error if the key is not found or expired.
func (c *provider) GetCache(key string) (string, error) {
	val, ok := cacheStore.Load(key)
	if !ok {
		return "", nil
	}
	entry := val.(*cacheEntry)
	if entry.ExpiresAt < time.Now().Unix() {
		// Only this entry: a new one may have been written since the load.
		cacheStore.CompareAndDelete(key, val)
		return "", nil
	}
	return entry.Value, nil
}

// DeleteCache removes the cache entry at key. A missing key is not an error.
func (c *provider) DeleteCache(key string) error {
	cacheStore.Delete(key)
	return nil
}
