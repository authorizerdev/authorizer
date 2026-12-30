package service

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/memory_store/storetest"
)

// TestDropMFARolesClearsTheWholeSession: spending an MFA session must clear
// everything carried with it — the roles request, the roles the server granted
// and the interrupted SSO login — and nothing carried with another session.
func TestDropMFARolesClearsTheWholeSession(t *testing.T) {
	storetest.Each(t, func(t *testing.T, _ string, store memory_store.Provider) {
		log := zerolog.Nop()
		p := &provider{Dependencies: Dependencies{Log: &log, MemoryStoreProvider: store}}
		spent, other := uuid.NewString(), uuid.NewString()
		exp := time.Now().Add(time.Minute).Unix()
		for _, s := range []string{spent, other} {
			require.NoError(t, store.SetCache(mfaRolesKey(s), `["editor"]`, 60))
			require.NoError(t, p.carryMFAGrantedRoles(s, []string{"org-admin"}, exp))
			require.NoError(t, p.carryMFASSOLogin(s, &mfaSSOLogin{OrgSlug: "acme"}, exp))
		}

		p.dropMFARoles(spent)

		cleared := []string{mfaRolesKey(spent), mfaGrantedRolesKey(spent), mfaSSOLoginKey(spent)}
		for _, key := range cleared {
			got, err := store.GetCache(key)
			require.NoError(t, err)
			require.Empty(t, got, "%s outlived its MFA session", key)
		}
		for _, key := range []string{mfaRolesKey(other), mfaGrantedRolesKey(other), mfaSSOLoginKey(other)} {
			got, err := store.GetCache(key)
			require.NoError(t, err)
			require.NotEmpty(t, got, "%s belongs to another MFA session", key)
		}
	})
}

// TestConsumeMFAScopeIsSingleUse: the carried scope is returned once, and
// consuming it leaves another session's scope alone.
func TestConsumeMFAScopeIsSingleUse(t *testing.T) {
	storetest.Each(t, func(t *testing.T, _ string, store memory_store.Provider) {
		log := zerolog.Nop()
		p := &provider{Dependencies: Dependencies{Log: &log, MemoryStoreProvider: store}}
		spent, other := uuid.NewString(), uuid.NewString()
		for _, s := range []string{spent, other} {
			require.NoError(t, store.SetCache(mfaScopeKey(s), `["openid","orders:read"]`, 60))
		}

		require.Equal(t, []string{"openid", "orders:read"}, p.consumeMFAScope(spent))
		require.Nil(t, p.consumeMFAScope(spent))
		require.Equal(t, []string{"openid", "orders:read"}, p.consumeMFAScope(other))
	})
}

// TestLockoutCounterReset: clearing one user's failed-attempt counter restarts
// it at 1 and leaves other users' counters, and the same user's counters for
// other factors, untouched.
func TestLockoutCounterReset(t *testing.T) {
	storetest.Each(t, func(t *testing.T, _ string, store memory_store.Provider) {
		user, other := uuid.NewString(), uuid.NewString()
		reset := loginLockoutCachePrefix + user
		kept := []string{loginLockoutCachePrefix + other, totpLockoutCachePrefix + user, otpLockoutCachePrefix + user}
		for _, key := range append([]string{reset}, kept...) {
			for want := int64(1); want <= 3; want++ {
				got, err := store.IncrementCache(key, loginLockoutWindowSeconds)
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
		}

		require.NoError(t, store.DeleteCache(reset))

		got, err := store.IncrementCache(reset, loginLockoutWindowSeconds)
		require.NoError(t, err)
		require.Equal(t, int64(1), got, "a cleared counter starts again")
		for _, key := range kept {
			got, err := store.IncrementCache(key, loginLockoutWindowSeconds)
			require.NoError(t, err)
			require.Equal(t, int64(4), got, "%s must keep its count", key)
		}
	})
}

// TestMFASessionOwnerFollowsTheSession: the owner of a pending MFA session is
// resolvable from its id alone, and no longer once that session is spent.
func TestMFASessionOwnerFollowsTheSession(t *testing.T) {
	storetest.Each(t, func(t *testing.T, _ string, store memory_store.Provider) {
		user, spent, other := uuid.NewString(), uuid.NewString(), uuid.NewString()
		exp := time.Now().Add(time.Minute).Unix()
		require.NoError(t, store.SetMfaSession(user, spent, constants.MFASessionPurposeVerified, exp))
		require.NoError(t, store.SetMfaSession(user, other, constants.MFASessionPurposeChallenge, exp))

		owner, purpose, err := store.GetMfaSessionOwner(spent)
		require.NoError(t, err)
		require.Equal(t, user, owner)
		require.Equal(t, constants.MFASessionPurposeVerified, purpose)

		// The key comes from a cookie: wildcards in it must match nothing.
		for _, glob := range []string{"*", spent[:8] + "*", spent[:35] + "?"} {
			_, _, err = store.GetMfaSessionOwner(glob)
			require.True(t, memory_store.IsNotFound(err), "%q resolved a session: %v", glob, err)
		}

		require.NoError(t, store.DeleteMfaSession(user, spent))
		_, _, err = store.GetMfaSessionOwner(spent)
		require.True(t, memory_store.IsNotFound(err), "want a miss, got %v", err)

		owner, purpose, err = store.GetMfaSessionOwner(other)
		require.NoError(t, err)
		require.Equal(t, user, owner)
		require.Equal(t, constants.MFASessionPurposeChallenge, purpose)
	})
}
