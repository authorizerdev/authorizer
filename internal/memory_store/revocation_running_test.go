package memory_store

import (
	"errors"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
)

// duringRevocation runs during while a revocation is under way, before it has
// deleted anything.
type duringRevocation struct {
	Provider
	during func()
}

func (d *duringRevocation) DeleteAllUserSessions(userID string) error {
	d.during()
	return d.Provider.DeleteAllUserSessions(userID)
}

// TestWatchSessionRefusesWhileRevocationRuns: the old session is still there
// until the revocation reaches it, and must not be exchanged by then. A
// password is not a session: a login with the new one goes ahead.
func TestWatchSessionRefusesWhileRevocationRuns(t *testing.T) {
	log := zerolog.Nop()
	backend, err := newBackend(&config.Config{Env: constants.TestEnv}, &Dependencies{Log: &log})
	require.NoError(t, err)
	hook := &duringRevocation{Provider: backend}
	store := &revocationGuard{hook}
	require.NoError(t, store.SetUserSession("m:running-user", "refresh_token_old", "x", time.Now().Add(time.Minute).Unix()))

	ran := false
	hook.during = func() {
		ran = true
		_, err := store.GetUserSession("m:running-user", "refresh_token_old")
		require.NoError(t, err, "the revocation has not reached it yet")
		_, err = WatchSession(store, "running-user", "m:running-user", "refresh_token_old")
		require.ErrorIs(t, err, ErrRevoked)

		login, err := WatchRevocations(store, "running-user")
		require.NoError(t, err)
		revoked, err := login.Revoked()
		require.NoError(t, err)
		require.False(t, revoked)
	}
	require.NoError(t, store.DeleteAllUserSessions("running-user"))
	require.True(t, ran)
}

// TestCounterExpiringMidRevocationLeavesNoneRunning: a revocation can outlast
// its counter on a very large store. Finishing it must not then read as one
// still running, which would refuse the user's exchanges for minutes.
func TestCounterExpiringMidRevocationLeavesNoneRunning(t *testing.T) {
	log := zerolog.Nop()
	backend, err := newBackend(&config.Config{Env: constants.TestEnv}, &Dependencies{Log: &log})
	require.NoError(t, err)
	hook := &duringRevocation{Provider: backend}
	store := &revocationGuard{hook}
	hook.during = func() { require.NoError(t, store.DeleteCache(revocationKeyPrefix+"slow-user")) }
	require.NoError(t, store.DeleteAllUserSessions("slow-user"))

	require.NoError(t, store.SetUserSession("m:slow-user", "refresh_token_new", "x", time.Now().Add(time.Minute).Unix()))
	_, err = WatchSession(store, "slow-user", "m:slow-user", "refresh_token_new")
	require.NoError(t, err)
}

// TestFailedRevocationDoesNotBlockTheUser: the counter must be finished even
// when the delete fails.
func TestFailedRevocationDoesNotBlockTheUser(t *testing.T) {
	log := zerolog.Nop()
	backend, err := newBackend(&config.Config{Env: constants.TestEnv}, &Dependencies{Log: &log})
	require.NoError(t, err)
	store := &revocationGuard{&failingRevocation{backend}}
	require.ErrorIs(t, store.DeleteAllUserSessions("failed-user"), errRevocationFailed)
	require.NoError(t, store.SetUserSession("m:failed-user", "refresh_token_new", "x", time.Now().Add(time.Minute).Unix()))
	_, err = WatchSession(store, "failed-user", "m:failed-user", "refresh_token_new")
	require.NoError(t, err)
}

var errRevocationFailed = errors.New("simulated: delete failed")

type failingRevocation struct{ Provider }

func (failingRevocation) DeleteAllUserSessions(string) error { return errRevocationFailed }

// TestCounterExpiryIsNotARevocation: the counter of a finished revocation may
// expire during a later exchange. That alone ends nothing, but a revocation
// starting right after it must still be seen.
func TestCounterExpiryIsNotARevocation(t *testing.T) {
	log := zerolog.Nop()
	backend, err := newBackend(&config.Config{Env: constants.TestEnv}, &Dependencies{Log: &log})
	require.NoError(t, err)
	hook := &duringRevocation{Provider: backend, during: func() {}}
	store := &revocationGuard{hook}
	const user = "expiry-user"
	require.NoError(t, store.DeleteAllUserSessions(user))
	w, err := WatchRevocations(store, user)
	require.NoError(t, err)
	require.True(t, w.Recent())

	require.NoError(t, store.DeleteCache(revocationKeyPrefix+user))
	revoked, err := w.Revoked()
	require.NoError(t, err)
	require.False(t, revoked)

	hook.during = func() {
		revoked, err := w.Revoked()
		require.NoError(t, err)
		require.True(t, revoked, "a revocation after the expiry was missed")
	}
	require.NoError(t, store.DeleteAllUserSessions(user))
}
