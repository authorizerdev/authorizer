package token

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	dbstore "github.com/authorizerdev/authorizer/internal/memory_store/db"
	"github.com/authorizerdev/authorizer/internal/storage"
)

// slowStore adds a fixed round trip to every call VerifyAdminSecret makes, so
// concurrent calls overlap the way they do against Redis or a database.
type slowStore struct {
	memory_store.Provider
	d time.Duration
}

func (s *slowStore) GetCache(k string) (string, error) {
	time.Sleep(s.d)
	return s.Provider.GetCache(k)
}

func (s *slowStore) IncrementCacheBy(k string, delta, ttl int64) (int64, error) {
	time.Sleep(s.d)
	return s.Provider.IncrementCacheBy(k, delta, ttl)
}

func (s *slowStore) SetCache(k, v string, ttl int64) error {
	time.Sleep(s.d)
	return s.Provider.SetCache(k, v, ttl)
}

// newDBLockoutProvider is newLockoutProvider over the database-backed memory
// store (SQLite), which is what a deployment without --redis-url runs.
func newDBLockoutProvider(t *testing.T, adminSecret string) *provider {
	t.Helper()
	logger := zerolog.Nop()
	cfg := &config.Config{
		AdminSecret:  adminSecret,
		DatabaseType: constants.DbTypeSqlite,
		DatabaseURL:  filepath.Join(t.TempDir(), "lockout.db"),
	}
	sp, err := storage.New(cfg, &storage.Dependencies{Log: &logger})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sp.Close() })
	ms, err := dbstore.NewDBProvider(cfg, &dbstore.Dependencies{Log: &logger, StorageProvider: sp})
	require.NoError(t, err)
	return &provider{
		config:       cfg,
		dependencies: &Dependencies{Log: &logger, MemoryStoreProvider: ms},
	}
}

// burstCorrect fires n concurrent correct-secret calls from ip and returns how
// many were refused.
func burstCorrect(p *provider, ip string, n int) int64 {
	var refused atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if valid, _ := p.VerifyAdminSecret(ip, lockoutTestSecret); !valid {
				refused.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	return refused.Load()
}

// A correct admin secret is never refused because of other correct requests
// from the same source, whatever the burst size, and leaves nothing behind
// that refuses a later one.
func TestAdminSecretCorrectBurstIsNeverRefused(t *testing.T) {
	for _, rtt := range []time.Duration{0, time.Millisecond} {
		for _, n := range []int{adminSecretMaxFailedAttempts + 1, 50, 200} {
			t.Run(fmt.Sprintf("in-memory rtt=%v n=%d", rtt, n), func(t *testing.T) {
				p := newLockoutProvider(t, lockoutTestSecret)
				p.dependencies.MemoryStoreProvider = &slowStore{Provider: p.dependencies.MemoryStoreProvider, d: rtt}
				ip := fmt.Sprintf("198.51.100.%d", 100+n%100)
				require.NoError(t, p.dependencies.MemoryStoreProvider.SetCache(adminSecretLockoutPrefix+ip, "0", 60))

				assert.Zero(t, burstCorrect(p, ip, n))
				valid, locked := p.VerifyAdminSecret(ip, lockoutTestSecret)
				assert.True(t, valid)
				assert.False(t, locked)
			})
		}
	}
}

// The same on the database-backed memory store, where the counter is a row
// rewritten by delete-then-insert. Here a lost reset used to persist: the
// source stayed locked out for the whole window, across restarts.
func TestAdminSecretCorrectBurstIsNeverRefusedOnDBStore(t *testing.T) {
	for _, n := range []int{15, 50} {
		t.Run(fmt.Sprintf("n=%d", n), func(t *testing.T) {
			p := newDBLockoutProvider(t, lockoutTestSecret)
			const ip = "198.51.100.60"

			for round := 0; round < 3; round++ {
				require.Zero(t, burstCorrect(p, ip, n), "round %d", round)
			}
			spent, err := p.dependencies.MemoryStoreProvider.GetCache(adminSecretLockoutPrefix + ip)
			require.NoError(t, err)
			attempts, _ := strconv.ParseInt(spent, 10, 64)
			assert.Zero(t, attempts, "correct calls must not count as failed attempts")

			valid, locked := p.VerifyAdminSecret(ip, lockoutTestSecret)
			assert.True(t, valid)
			assert.False(t, locked)
		})
	}
}

// The wrong-guess budget still holds on the database-backed store: of many
// concurrent wrong guesses exactly the budget is answered, and the bucket is
// then locked for the correct secret too.
func TestAdminSecretConcurrentGuessesStayWithinBudgetOnDBStore(t *testing.T) {
	p := newDBLockoutProvider(t, lockoutTestSecret)
	const ip = "198.51.100.61"

	var answered atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 60; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			valid, locked := p.VerifyAdminSecret(ip, fmt.Sprintf("guess-%d", i))
			assert.False(t, valid)
			if !locked {
				answered.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	assert.Equal(t, int64(adminSecretMaxFailedAttempts), answered.Load())

	valid, locked := p.VerifyAdminSecret(ip, lockoutTestSecret)
	assert.False(t, valid)
	assert.True(t, locked)
}

// A source mixing a few wrong guesses with a burst of correct calls (an
// operator fixing a typo in a script) is not locked out, and the correct calls
// clear what the typos spent.
func TestAdminSecretTyposThenCorrectBurst(t *testing.T) {
	for name, p := range map[string]*provider{
		"in-memory": newLockoutProvider(t, lockoutTestSecret),
		"db":        newDBLockoutProvider(t, lockoutTestSecret),
	} {
		t.Run(name, func(t *testing.T) {
			const ip = "198.51.100.62"
			for i := 0; i < adminSecretMaxFailedAttempts-1; i++ {
				_, locked := p.VerifyAdminSecret(ip, "typo")
				require.False(t, locked)
			}
			assert.Zero(t, burstCorrect(p, ip, 30))
			// The budget is back to full.
			for i := 1; i <= adminSecretMaxFailedAttempts; i++ {
				_, locked := p.VerifyAdminSecret(ip, "typo")
				require.False(t, locked, "attempt %d after the reset", i)
			}
			_, locked := p.VerifyAdminSecret(ip, "typo")
			assert.True(t, locked)
		})
	}
}

// orderingStore answers every request's first read before releasing any of
// them, so every first read sees an empty bucket, and then holds the correct
// guess's decision (the zero-delta call) until the n-1 wrong guesses have all
// been counted. That is the most favourable schedule a guesser can hope for:
// the correct guess is decided last.
type orderingStore struct {
	memory_store.Provider
	n          int64
	reads      atomic.Int64
	increments atomic.Int64
	arrived    chan struct{}
	counted    chan struct{}
	once       sync.Once
	countOnce  sync.Once
}

func (s *orderingStore) GetCache(k string) (string, error) {
	r := s.reads.Add(1)
	v, err := s.Provider.GetCache(k)
	if r <= s.n {
		if r == s.n {
			s.once.Do(func() { close(s.arrived) })
		}
		select {
		case <-s.arrived:
		case <-time.After(5 * time.Second):
		}
	}
	return v, err
}

func (s *orderingStore) IncrementCacheBy(k string, delta, ttl int64) (int64, error) {
	if delta == 0 {
		select {
		case <-s.counted:
		case <-time.After(5 * time.Second):
		}
		return s.Provider.IncrementCacheBy(k, delta, ttl)
	}
	v, err := s.Provider.IncrementCacheBy(k, delta, ttl)
	if s.increments.Add(1) == s.n-1 {
		s.countOnce.Do(func() { close(s.counted) })
	}
	return v, err
}

// A batch of concurrent guesses holding the right secret gains nothing from
// arriving together: the correct one is decided after the wrong ones are
// counted, so it is refused once they have spent the budget.
func TestAdminSecretCorrectGuessInBatchIsDecidedAfterWrongOnes(t *testing.T) {
	p := newLockoutProvider(t, lockoutTestSecret)
	const n = 40
	store := &orderingStore{
		Provider: p.dependencies.MemoryStoreProvider,
		n:        n,
		arrived:  make(chan struct{}),
		counted:  make(chan struct{}),
	}
	p.dependencies.MemoryStoreProvider = store
	const ip = "198.51.100.63"

	var answeredWrong atomic.Int64
	var correctValid, correctLocked atomic.Bool
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			candidate := fmt.Sprintf("guess-%d", i)
			if i == n/2 {
				candidate = lockoutTestSecret
			}
			valid, locked := p.VerifyAdminSecret(ip, candidate)
			if candidate == lockoutTestSecret {
				correctValid.Store(valid)
				correctLocked.Store(locked)
				return
			}
			if !locked {
				answeredWrong.Add(1)
			}
		}(i)
	}
	wg.Wait()

	assert.False(t, correctValid.Load(), "the correct guess must not be accepted after the budget was spent")
	assert.True(t, correctLocked.Load())
	assert.Equal(t, int64(adminSecretMaxFailedAttempts), answeredWrong.Load())
}

// recordingLockStore records every call VerifyAdminSecret makes, by method and
// key. spendAfterFirstRead fills the bucket right after the first read, as
// concurrent wrong guesses landing between step 1 and step 2 would.
type recordingLockStore struct {
	memory_store.Provider
	calls               []string
	spendAfterFirstRead bool
	reads               int
}

func (s *recordingLockStore) GetCache(k string) (string, error) {
	s.calls = append(s.calls, "GetCache "+k)
	v, err := s.Provider.GetCache(k)
	s.reads++
	if s.spendAfterFirstRead && s.reads == 1 {
		_ = s.Provider.SetCache(k, strconv.Itoa(adminSecretMaxFailedAttempts), adminSecretLockoutWindowSeconds)
	}
	return v, err
}

func (s *recordingLockStore) IncrementCache(k string, ttl int64) (int64, error) {
	s.calls = append(s.calls, "IncrementCache "+k)
	return s.Provider.IncrementCache(k, ttl)
}

func (s *recordingLockStore) IncrementCacheBy(k string, delta, ttl int64) (int64, error) {
	s.calls = append(s.calls, "IncrementCacheBy "+k)
	return s.Provider.IncrementCacheBy(k, delta, ttl)
}

func (s *recordingLockStore) SetCache(k, v string, ttl int64) error {
	s.calls = append(s.calls, "SetCache "+k)
	return s.Provider.SetCache(k, v, ttl)
}

// When the bucket is spent between the first read and the decision, a correct
// and a wrong candidate get the same answer through the same store calls, so
// neither the answer nor the work done to reach it (and so its latency) tells
// them apart.
func TestAdminSecretLockedCorrectAndWrongDoIdenticalStoreWork(t *testing.T) {
	for name, newP := range map[string]func(*testing.T, string) *provider{
		"in-memory": newLockoutProvider,
		"db":        newDBLockoutProvider,
	} {
		t.Run(name, func(t *testing.T) {
			run := func(ip, candidate string) ([]string, bool, bool) {
				p := newP(t, lockoutTestSecret)
				store := &recordingLockStore{Provider: p.dependencies.MemoryStoreProvider, spendAfterFirstRead: true}
				p.dependencies.MemoryStoreProvider = store
				valid, locked := p.VerifyAdminSecret(ip, candidate)
				// Keys differ only by bucket; compare the shape.
				calls := make([]string, len(store.calls))
				for i, c := range store.calls {
					calls[i] = strings.Replace(c, ip, "<ip>", 1)
				}
				return calls, valid, locked
			}
			correctCalls, cValid, cLocked := run("198.51.100.70", lockoutTestSecret)
			wrongCalls, wValid, wLocked := run("198.51.100.71", "wrong-guess")

			assert.False(t, cValid)
			assert.True(t, cLocked)
			assert.False(t, wValid)
			assert.True(t, wLocked)
			assert.Equal(t, wrongCalls, correctCalls)
		})
	}
}
