package memory_store

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
)

// TestDeleteAllUserSessionsReachesEveryClusterNode: a user's sessions hash to
// different nodes of a Redis Cluster, and revoking the user must end them all.
// Needs the cluster scripts/redis-cluster.sh starts; CI runs it.
func TestDeleteAllUserSessionsReachesEveryClusterNode(t *testing.T) {
	if os.Getenv("TEST_ENABLE_REDIS_CLUSTER") != "1" {
		t.Skip("set TEST_ENABLE_REDIS_CLUSTER=1 and start scripts/redis-cluster.sh")
	}
	log := zerolog.Nop()
	p, err := New(&config.Config{
		Env:      constants.TestEnv,
		RedisURL: "redis://localhost:7101,localhost:7102,localhost:7103",
	}, &Dependencies{Log: &log})
	require.NoError(t, err)

	target, other := uuid.NewString(), uuid.NewString()
	ns := constants.AuthRecipeMethodBasicAuth + ":"
	exp := time.Now().Add(time.Minute).Unix()
	const sessions = 30 // enough that every node holds some
	for i := range sessions {
		id := fmt.Sprint(i)
		for _, u := range []string{target, other} {
			require.NoError(t, p.SetUserSession(ns+u, id, "hash", exp))
			require.NoError(t, p.SetMfaSession(u, u+id, constants.MFASessionPurposeVerified, exp))
		}
	}

	require.NoError(t, p.DeleteAllUserSessions(target))

	survived := 0
	for i := range sessions {
		id := fmt.Sprint(i)
		if _, err := p.GetUserSession(ns+target, id); err == nil {
			survived++
		}
		if _, err := p.GetMfaSession(target, target+id); err == nil {
			survived++
		}
		_, err := p.GetUserSession(ns+other, id)
		require.NoError(t, err, "another user's session must survive")
		_, _, err = p.GetMfaSessionOwner(target + id)
		require.True(t, IsNotFound(err), "a revoked MFA session must not resolve, got %v", err)
		owner, _, err := p.GetMfaSessionOwner(other + id)
		require.NoError(t, err, "another user's pending MFA session must survive")
		require.Equal(t, other, owner)
	}
	require.Zero(t, survived, "revoked sessions still live, of %d", 2*sessions)
}
