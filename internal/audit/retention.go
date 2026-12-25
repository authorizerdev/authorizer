package audit

import (
	"context"
	"time"

	"github.com/rs/zerolog"

	"github.com/authorizerdev/authorizer/internal/storage"
)

// RunRetention deletes audit log entries older than retention, once at
// startup and then every interval, until ctx is cancelled (issue #539).
//
// The first run is at startup, not after the first interval: a server that
// restarts more often than the interval (a deploy, a laptop) would otherwise
// never clean up.
//
// A zero or negative retention keeps audit logs forever and returns at once,
// as does a non-positive interval. A failed run is logged and retried on the
// next tick; it never stops the server. Running it on every replica is safe:
// the delete is idempotent.
func RunRetention(ctx context.Context, log *zerolog.Logger, storageProvider storage.Provider, retention, interval time.Duration) {
	if retention <= 0 || interval <= 0 {
		return
	}
	cleanup := func() {
		before := time.Now().Add(-retention).Unix()
		if err := storageProvider.DeleteAuditLogsBefore(ctx, before); err != nil {
			if ctx.Err() == nil {
				log.Error().Err(err).Msg("failed to delete audit logs older than the retention period")
			}
			return
		}
		log.Info().Int64("before", before).Str("retention", retention.String()).Msg("deleted audit logs older than the retention period")
	}

	cleanup()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cleanup()
		}
	}
}
