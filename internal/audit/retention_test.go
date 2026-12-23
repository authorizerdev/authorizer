package audit

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/storage"
)

// fakeRetentionStore records the cutoffs DeleteAuditLogsBefore received. It
// embeds storage.Provider (nil) so it satisfies the interface; only
// DeleteAuditLogsBefore is ever called here.
type fakeRetentionStore struct {
	storage.Provider
	mu      sync.Mutex
	cutoffs []int64
	err     error
	calls   chan struct{}
}

func newFakeRetentionStore(err error) *fakeRetentionStore {
	return &fakeRetentionStore{err: err, calls: make(chan struct{}, 16)}
}

func (f *fakeRetentionStore) DeleteAuditLogsBefore(_ context.Context, before int64) error {
	f.mu.Lock()
	f.cutoffs = append(f.cutoffs, before)
	f.mu.Unlock()
	f.calls <- struct{}{}
	return f.err
}

func (f *fakeRetentionStore) cutoffsSnapshot() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.cutoffs...)
}

func waitForCall(t *testing.T, st *fakeRetentionStore) {
	t.Helper()
	select {
	case <-st.calls:
	case <-time.After(5 * time.Second):
		t.Fatal("DeleteAuditLogsBefore was not called")
	}
}

// startRetention runs RunRetention in the background and returns a stop
// function that cancels it and fails the test if it does not return.
func startRetention(t *testing.T, st storage.Provider, retention, interval time.Duration) func() {
	t.Helper()
	log := zerolog.Nop()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		RunRetention(ctx, &log, st, retention, interval)
		close(done)
	}()
	return func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("RunRetention did not stop after its context was cancelled")
		}
	}
}

func TestRunRetentionCleansAtStartupThenEveryInterval(t *testing.T) {
	st := newFakeRetentionStore(nil)
	retention := 90 * 24 * time.Hour
	start := time.Now()
	stop := startRetention(t, st, retention, 20*time.Millisecond)

	// The first run is at startup; the next ones come from the ticker.
	waitForCall(t, st)
	waitForCall(t, st)
	waitForCall(t, st)
	stop()

	cutoffs := st.cutoffsSnapshot()
	require.GreaterOrEqual(t, len(cutoffs), 3)
	// Each cutoff is now minus the retention period.
	want := start.Add(-retention).Unix()
	assert.InDelta(t, want, cutoffs[0], 2, "cutoff must be now - retention")
}

func TestRunRetentionKeepsRunningAfterAFailure(t *testing.T) {
	st := newFakeRetentionStore(errors.New("storage unavailable"))
	stop := startRetention(t, st, time.Hour, 20*time.Millisecond)
	waitForCall(t, st)
	waitForCall(t, st) // a failed run must not stop the next one
	stop()
}

func TestRunRetentionDisabled(t *testing.T) {
	for _, tc := range []struct {
		name                string
		retention, interval time.Duration
	}{
		{"zero retention keeps logs forever", 0, time.Hour},
		{"negative retention", -time.Hour, time.Hour},
		{"zero interval", time.Hour, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newFakeRetentionStore(nil)
			log := zerolog.Nop()
			done := make(chan struct{})
			go func() {
				// A disabled cleanup returns at once, without a cancel.
				RunRetention(context.Background(), &log, st, tc.retention, tc.interval)
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("a disabled RunRetention must return at once")
			}
			assert.Empty(t, st.cutoffsSnapshot(), "no audit log may be deleted when the cleanup is disabled")
		})
	}
}
