package memory_store

import (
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
