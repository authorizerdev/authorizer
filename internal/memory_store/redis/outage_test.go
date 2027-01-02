package redis

import (
	"context"
	"testing"

	goredis "github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

// TestDeleteUserSessionReportsAnOutage: a session Redis could not delete is
// still valid. Answering nil told the user that they were signed out.
func TestDeleteUserSessionReportsAnOutage(t *testing.T) {
	log := zerolog.Nop()
	client := goredis.NewClient(&goredis.Options{Addr: "127.0.0.1:1", MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	p := &provider{dependencies: &Dependencies{Log: &log}, ctx: context.Background(), store: client}
	require.Error(t, p.DeleteUserSession("u", "n"))
}
