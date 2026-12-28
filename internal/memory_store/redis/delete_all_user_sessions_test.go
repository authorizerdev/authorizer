package redis

import (
	"context"
	"errors"
	"strings"
	"testing"

	goredis "github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

// scriptedRedis answers Scan with one key per pattern and records deletes.
// scanFails / delFails pick the pattern or key whose command fails.
type scriptedRedis struct {
	RedisClient
	scanFails, delFails func(string) bool
	deleted             []string
}

var errRedisDown = errors.New("simulated: redis unreachable")

func (r *scriptedRedis) Scan(ctx context.Context, _ uint64, match string, _ int64) *goredis.ScanCmd {
	cmd := goredis.NewScanCmd(ctx, nil)
	if r.scanFails != nil && r.scanFails(match) {
		cmd.SetErr(errRedisDown)
		return cmd
	}
	cmd.SetVal([]string{strings.ReplaceAll(match, "*", "x")}, 0)
	return cmd
}

func (r *scriptedRedis) Del(ctx context.Context, keys ...string) *goredis.IntCmd {
	cmd := goredis.NewIntCmd(ctx)
	if r.delFails != nil && r.delFails(keys[0]) {
		cmd.SetErr(errRedisDown)
		return cmd
	}
	r.deleted = append(r.deleted, keys...)
	return cmd
}

// TestDeleteAllUserSessionsReportsFailures: a revocation that did not happen
// must be reported, and a failure in one half must not skip the other.
func TestDeleteAllUserSessionsReportsFailures(t *testing.T) {
	isMFA := func(s string) bool { return strings.HasPrefix(s, mfaSessionPrefix) }
	notMFA := func(s string) bool { return !isMFA(s) }
	for name, tc := range map[string]struct {
		client  *scriptedRedis
		deleted []string
	}{
		"session scan fails": {&scriptedRedis{scanFails: notMFA}, []string{"mfa_session_u1:x"}},
		"session del fails":  {&scriptedRedis{delFails: notMFA}, []string{"mfa_session_u1:x"}},
		"mfa scan fails":     {&scriptedRedis{scanFails: isMFA}, []string{"x:u1:x", "u1:x"}},
		"mfa del fails":      {&scriptedRedis{delFails: isMFA}, []string{"x:u1:x", "u1:x"}},
	} {
		t.Run(name, func(t *testing.T) {
			log := zerolog.Nop()
			p := &provider{dependencies: &Dependencies{Log: &log}, ctx: context.Background(), store: tc.client}
			require.ErrorIs(t, p.DeleteAllUserSessions("u1"), errRedisDown)
			require.Equal(t, tc.deleted, tc.client.deleted)
		})
	}
}
