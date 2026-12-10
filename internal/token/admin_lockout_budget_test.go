package token

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/utils"
)

const lockoutTestSecret = "correct-horse-battery-staple"

// rttStore is the real in-memory store with a 1ms round trip added to the
// calls VerifyAdminSecret makes, i.e. what a Redis-backed deployment looks like.
// It also records the TTL every increment was made with.
type rttStore struct {
	memory_store.Provider
	increments atomic.Int64
	lastTTL    atomic.Int64
}

func (s *rttStore) GetCache(k string) (string, error) {
	time.Sleep(time.Millisecond)
	return s.Provider.GetCache(k)
}

func (s *rttStore) IncrementCacheBy(k string, delta, ttl int64) (int64, error) {
	time.Sleep(time.Millisecond)
	s.increments.Add(1)
	s.lastTTL.Store(ttl)
	return s.Provider.IncrementCacheBy(k, delta, ttl)
}

// failingStore fails every counter operation, to exercise the store-fault path.
type failingStore struct{ memory_store.Provider }

var errStoreDown = errors.New("store down")

func (failingStore) GetCache(string) (string, error)             { return "", errStoreDown }
func (failingStore) IncrementCache(string, int64) (int64, error) { return 0, errStoreDown }
func (failingStore) IncrementCacheBy(string, int64, int64) (int64, error) {
	return 0, errStoreDown
}
func (failingStore) DeleteCacheByPrefix(string) error     { return errStoreDown }
func (failingStore) SetCache(string, string, int64) error { return errStoreDown }

// Parallel wrong guesses from one address must never be answered more than the
// budget allows, however many are in flight at once.
func TestAdminSecretLockoutConcurrentGuessesStayWithinBudget(t *testing.T) {
	require.NoError(t, utils.SetTrustedProxies(nil))
	p := newLockoutProvider(t, lockoutTestSecret)
	p.dependencies.MemoryStoreProvider = &rttStore{Provider: p.dependencies.MemoryStoreProvider}

	const workers = 500
	var compared atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			valid, locked := p.VerifyAdminSecret("198.51.100.77", fmt.Sprintf("guess-%d", i))
			assert.False(t, valid)
			if !locked {
				compared.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	assert.Equal(t, int64(adminSecretMaxFailedAttempts), compared.Load(),
		"exactly the budget of guesses may be answered per source per window")

	// And the correct secret is refused too once the budget is spent: answering
	// it would confirm the guess.
	valid, locked := p.VerifyAdminSecret("198.51.100.77", lockoutTestSecret)
	assert.False(t, valid)
	assert.True(t, locked)
}

// The Nth failed attempt is still compared; the N+1th is refused before the
// comparison, even when it carries the correct secret.
func TestAdminSecretLockoutExactBoundary(t *testing.T) {
	p := newLockoutProvider(t, lockoutTestSecret)
	const ip = "198.51.100.20"

	for i := 1; i <= adminSecretMaxFailedAttempts; i++ {
		valid, locked := p.VerifyAdminSecret(ip, fmt.Sprintf("wrong-%d", i))
		require.False(t, valid)
		require.False(t, locked, "attempt %d is within the budget and must be compared", i)
	}
	valid, locked := p.VerifyAdminSecret(ip, lockoutTestSecret)
	assert.False(t, valid, "over budget, even the correct secret must not be compared")
	assert.True(t, locked)
}

// A correct secret inside the budget still authenticates and clears the
// bucket, as before: the operator who mistyped a few times starts fresh.
func TestAdminSecretLockoutSuccessResetsBudget(t *testing.T) {
	p := newLockoutProvider(t, lockoutTestSecret)
	const ip = "198.51.100.21"

	for i := 1; i < adminSecretMaxFailedAttempts; i++ {
		_, locked := p.VerifyAdminSecret(ip, "wrong")
		require.False(t, locked)
	}
	valid, locked := p.VerifyAdminSecret(ip, lockoutTestSecret)
	require.True(t, valid)
	require.False(t, locked)

	// A full fresh budget is available again.
	for i := 1; i <= adminSecretMaxFailedAttempts; i++ {
		_, locked := p.VerifyAdminSecret(ip, "wrong")
		require.False(t, locked, "attempt %d after a reset must be within the new budget", i)
	}
	_, locked = p.VerifyAdminSecret(ip, "wrong")
	assert.True(t, locked)

	// Repeated correct-secret use (the header path on every admin request) never
	// accumulates toward the budget. (A different source: the in-memory cache
	// is process-wide, so the bucket above is still spent.)
	for i := 0; i < 5*adminSecretMaxFailedAttempts; i++ {
		valid, locked := p.VerifyAdminSecret("198.51.100.23", lockoutTestSecret)
		require.True(t, valid)
		require.False(t, locked)
	}
}

// Requests against an already-locked bucket must not extend the window, and
// every counted attempt uses the unchanged window as its TTL.
func TestAdminSecretLockoutWindowIsNotExtendedWhileLocked(t *testing.T) {
	p := newLockoutProvider(t, lockoutTestSecret)
	store := &rttStore{Provider: p.dependencies.MemoryStoreProvider}
	p.dependencies.MemoryStoreProvider = store
	const ip = "198.51.100.22"

	for i := 1; i <= adminSecretMaxFailedAttempts; i++ {
		p.VerifyAdminSecret(ip, "wrong")
	}
	require.Equal(t, int64(adminSecretMaxFailedAttempts), store.increments.Load())
	assert.Equal(t, adminSecretLockoutWindowSeconds, store.lastTTL.Load())

	for i := 0; i < 20; i++ {
		_, locked := p.VerifyAdminSecret(ip, "wrong")
		require.True(t, locked)
	}
	assert.Equal(t, int64(adminSecretMaxFailedAttempts), store.increments.Load(),
		"a locked caller must be refused on a read, without touching the counter's expiry")
}

// One IPv6 /64 is one client: rotating the interface identifier must not
// reset the budget.
func TestAdminSecretLockoutIPv6SharesSlash64(t *testing.T) {
	require.NoError(t, utils.SetTrustedProxies(nil))
	p := newLockoutProvider(t, lockoutTestSecret)

	lockedAt := 0
	for i := 1; i <= 3*adminSecretMaxFailedAttempts; i++ {
		req := httptest.NewRequest("POST", "/graphql", nil)
		req.RemoteAddr = fmt.Sprintf("[2001:db8:1234:5678::%x]:40000", i) // same /64
		_, locked := p.VerifyAdminSecret(utils.GetIP(req), fmt.Sprintf("guess-%d", i))
		if locked && lockedAt == 0 {
			lockedAt = i
		}
	}
	assert.Equal(t, adminSecretMaxFailedAttempts+1, lockedAt)
}

func TestAdminSecretLockoutDistinctSlash64sAreIndependent(t *testing.T) {
	p := newLockoutProvider(t, lockoutTestSecret)

	for i := 1; i <= adminSecretMaxFailedAttempts; i++ {
		p.VerifyAdminSecret(fmt.Sprintf("2001:db8:1:1::%x", i), "wrong")
	}
	_, locked := p.VerifyAdminSecret("2001:db8:1:1::ffff", "wrong")
	require.True(t, locked, "the first /64 is spent")

	// The neighbouring /64 is a different client.
	_, locked = p.VerifyAdminSecret("2001:db8:1:2::1", "wrong")
	assert.False(t, locked)
	valid, locked := p.VerifyAdminSecret("2001:db8:1:2::1", lockoutTestSecret)
	assert.True(t, valid)
	assert.False(t, locked)
}

// An IPv4 client reported as IPv4-mapped IPv6 is the same client.
func TestAdminSecretLockoutIPv4MappedSharesIPv4Bucket(t *testing.T) {
	p := newLockoutProvider(t, lockoutTestSecret)

	for i := 1; i <= adminSecretMaxFailedAttempts; i++ {
		ip := "203.0.113.9"
		if i%2 == 0 {
			ip = "::ffff:203.0.113.9"
		}
		p.VerifyAdminSecret(ip, "wrong")
	}
	_, locked := p.VerifyAdminSecret("::ffff:203.0.113.9", "wrong")
	assert.True(t, locked)
	_, locked = p.VerifyAdminSecret("203.0.113.9", "wrong")
	assert.True(t, locked)

	// IPv4 neighbours are NOT grouped.
	_, locked = p.VerifyAdminSecret("203.0.113.10", "wrong")
	assert.False(t, locked)
}

// A source that is not an IP address still gets a bucket of its own and is
// still throttled.
func TestAdminSecretLockoutMalformedSourceStillThrottled(t *testing.T) {
	p := newLockoutProvider(t, lockoutTestSecret)

	for i := 1; i <= adminSecretMaxFailedAttempts; i++ {
		p.VerifyAdminSecret("not-an-ip", "wrong")
	}
	_, locked := p.VerifyAdminSecret("not-an-ip", "wrong")
	assert.True(t, locked)
	_, locked = p.VerifyAdminSecret("also-not-an-ip", "wrong")
	assert.False(t, locked)
}

func TestAdminSecretLockoutBucket(t *testing.T) {
	for in, want := range map[string]string{
		"":                              adminSecretLockoutUnknownIP,
		"   ":                           adminSecretLockoutUnknownIP,
		"198.51.100.7":                  "198.51.100.7",
		"::ffff:198.51.100.7":           "198.51.100.7",
		"2001:db8:1234:5678::1":         "2001:db8:1234:5678::/64",
		"2001:db8:1234:5678:aaaa::ffff": "2001:db8:1234:5678::/64",
		"2001:db8:1234:5679::1":         "2001:db8:1234:5679::/64",
		"fe80::1%eth0":                  "fe80::/64",
		"::1":                           "::/64",
		"not-an-ip":                     "not-an-ip",
	} {
		assert.Equal(t, want, adminSecretLockoutBucket(in), "bucket for %q", in)
	}
}

// A store fault fails OPEN, as before: the comparison still decides, nobody is
// locked out of the admin console by an outage, and nothing panics.
func TestAdminSecretLockoutStoreFaultFailsOpen(t *testing.T) {
	p := newLockoutProvider(t, lockoutTestSecret)
	p.dependencies.MemoryStoreProvider = failingStore{p.dependencies.MemoryStoreProvider}

	for i := 0; i < 2*adminSecretMaxFailedAttempts; i++ {
		valid, locked := p.VerifyAdminSecret("198.51.100.30", "wrong")
		require.False(t, valid)
		require.False(t, locked)
	}
	valid, locked := p.VerifyAdminSecret("198.51.100.30", lockoutTestSecret)
	assert.True(t, valid)
	assert.False(t, locked)
}

// A success resets only its own bucket. "…:198.51.100.4" is a string prefix of
// "…:198.51.100.45", so a prefix-based reset would wipe the neighbour's count.
func TestAdminSecretLockoutSuccessDoesNotResetNeighbourBucket(t *testing.T) {
	p := newLockoutProvider(t, lockoutTestSecret)
	const neighbour = "198.51.100.45"

	for i := 1; i <= adminSecretMaxFailedAttempts; i++ {
		_, locked := p.VerifyAdminSecret(neighbour, "wrong")
		require.False(t, locked)
	}
	valid, _ := p.VerifyAdminSecret("198.51.100.4", lockoutTestSecret)
	require.True(t, valid)

	_, locked := p.VerifyAdminSecret(neighbour, "wrong")
	assert.True(t, locked, "a success from 198.51.100.4 must not reset 198.51.100.45's spent budget")
}

// Bursts of correct-secret calls from one source (an automation client using
// the admin header), each burst within the budget, never trip the lockout,
// including over a store with real round-trip latency.
func TestAdminSecretLockoutCorrectBurstsWithinBudgetNeverLock(t *testing.T) {
	p := newLockoutProvider(t, lockoutTestSecret)
	const ip = "198.51.100.97"

	for burst := 0; burst < 20; burst++ {
		var wg sync.WaitGroup
		var refused atomic.Int64
		for i := 0; i < adminSecretMaxFailedAttempts; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if valid, _ := p.VerifyAdminSecret(ip, lockoutTestSecret); !valid {
					refused.Add(1)
				}
			}()
		}
		wg.Wait()
		require.Zero(t, refused.Load(), "burst %d: correct calls within the budget were refused", burst)
	}
}
