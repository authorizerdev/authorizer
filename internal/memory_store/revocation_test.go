package memory_store_test

import (
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/memory_store/storetest"
)

// TestRevocationWatch covers each way a revocation can fall around a watch.
func TestRevocationWatch(t *testing.T) {
	storetest.Each(t, func(t *testing.T, _ string, store memory_store.Provider) {
		exp := time.Now().Add(time.Minute).Unix()
		const refresh = constants.TokenTypeRefreshToken + "_"
		newUser := func() (id, key string) {
			id = uuid.NewString()
			key = constants.AuthRecipeMethodBasicAuth + ":" + id
			require.NoError(t, store.SetUserSession(key, refresh+"old", "x", exp))
			return id, key
		}

		id, key := newUser()
		w, err := memory_store.WatchSession(store, id, key, refresh+"old")
		require.NoError(t, err)
		require.False(t, w.Recent())
		require.NoError(t, store.SetUserSession(key, refresh+"new", "x", exp))
		require.NoError(t, w.EndIfRevoked(key, "new"), "nothing was revoked")

		// Revoked while the new session was being issued.
		require.NoError(t, store.DeleteAllUserSessions(id))
		require.NoError(t, store.SetUserSession(key, refresh+"new", "x", exp))
		require.ErrorIs(t, w.EndIfRevoked(key, "new"), memory_store.ErrRevoked)
		_, err = store.GetUserSession(key, refresh+"new")
		require.True(t, memory_store.IsNotFound(err))

		// Revoked before the watch started.
		_, err = memory_store.WatchSession(store, id, key, refresh+"old")
		require.ErrorIs(t, err, memory_store.ErrRevoked)

		// Another user is not affected, and nor is this one once signed in again.
		other, otherKey := newUser()
		_, err = memory_store.WatchSession(store, other, otherKey, refresh+"old")
		require.NoError(t, err)
		w, err = memory_store.WatchRevocations(store, id)
		require.NoError(t, err)
		require.True(t, w.Recent())
		require.NoError(t, store.SetUserSession(key, refresh+"again", "x", exp))
		require.NoError(t, w.EndIfRevoked(key, "again"))
		_, err = memory_store.WatchSession(store, id, key, refresh+"again")
		require.NoError(t, err)
	})
}

// TestRotationNeverSurvivesRevocation rotates a refresh token as fast as it can
// while the user is revoked.
func TestRotationNeverSurvivesRevocation(t *testing.T) {
	storetest.Each(t, func(t *testing.T, _ string, store memory_store.Provider) {
		exp := time.Now().Add(time.Minute).Unix()
		const refresh = constants.TokenTypeRefreshToken + "_"
		for range 20 {
			id := uuid.NewString()
			key := constants.AuthRecipeMethodBasicAuth + ":" + id
			nonce := uuid.NewString()
			require.NoError(t, store.SetUserSession(key, refresh+nonce, "x", exp))

			var wg sync.WaitGroup
			rotating := make(chan struct{})
			wg.Go(func() {
				for i := 0; ; i++ {
					w, err := memory_store.WatchSession(store, id, key, refresh+nonce)
					if err != nil {
						return
					}
					if ok, err := store.ClaimRefreshToken(key, nonce); err != nil || !ok {
						return
					}
					nonce = uuid.NewString()
					if store.SetUserSession(key, refresh+nonce, "x", exp) != nil || w.EndIfRevoked(key, nonce) != nil {
						return
					}
					if i == 0 {
						close(rotating)
					}
				}
			})
			<-rotating
			require.NoError(t, store.DeleteAllUserSessions(id))
			wg.Wait() // ends only because the revocation did
			_, err := store.GetUserSession(key, refresh+nonce)
			require.True(t, memory_store.IsNotFound(err), "the rotated token is still live: %v", err)
		}
	})
}

// TestCounterReuseIsNoticed: once the counter has expired, a whole revocation
// brings a new one to where the old one was. A watch from before must still
// tell them apart. On every store, since the values are large.
func TestCounterReuseIsNoticed(t *testing.T) {
	storetest.Each(t, func(t *testing.T, _ string, store memory_store.Provider) {
		user := uuid.NewString()
		require.NoError(t, store.DeleteAllUserSessions(user))
		w, err := memory_store.WatchRevocations(store, user)
		require.NoError(t, err)
		require.NoError(t, store.DeleteAllUserSessions(user))
		revoked, err := w.Revoked()
		require.NoError(t, err)
		require.True(t, revoked, "a second revocation on the same counter")

		require.NoError(t, store.DeleteCache("session_revocations:"+user))
		require.NoError(t, store.DeleteAllUserSessions(user))
		w, err = memory_store.WatchRevocations(store, user)
		require.NoError(t, err)
		require.NoError(t, store.DeleteCache("session_revocations:"+user))
		require.NoError(t, store.DeleteAllUserSessions(user))
		revoked, err = w.Revoked()
		require.NoError(t, err)
		require.True(t, revoked, "a revocation on a new counter")

		require.NoError(t, store.SetUserSession("m:"+user, "refresh_token_new", "x", time.Now().Add(time.Minute).Unix()))
		_, err = memory_store.WatchSession(store, user, "m:"+user, "refresh_token_new")
		require.NoError(t, err, "no revocation is running")
	})
}
