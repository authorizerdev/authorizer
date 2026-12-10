package storage

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// scanCounter counts the full user listing the identifier migration does, and
// can make it fail.
type scanCounter struct {
	Provider
	scans atomic.Int32
	fail  atomic.Bool
}

func (c *scanCounter) ListUsersWithUnnormalizedEmail(ctx context.Context) ([]*schemas.User, error) {
	c.scans.Add(1)
	if c.fail.Load() {
		return nil, errors.New("listing failed")
	}
	return c.Provider.ListUsersWithUnnormalizedEmail(ctx)
}

func resetMigrationState(ctx context.Context, p Provider) {
	for _, suffix := range []string{":done", ":lock"} {
		r := migrationRow(userIdentifiersMigration + suffix)
		_, _ = p.DeleteSessionTokenByUserIDAndKey(ctx, r.UserID, r.KeyName)
	}
}

func migrationDone(ctx context.Context, t *testing.T, p Provider) bool {
	t.Helper()
	r := migrationRow(userIdentifiersMigration + ":done")
	_, err := p.GetSessionTokenByUserIDAndKey(ctx, r.UserID, r.KeyName)
	if IsNotFound(err) {
		return false
	}
	require.NoError(t, err)
	return true
}

// TestUserIdentifierMigrationRunsOnce: the startup migration scans the users
// table once per database, not on every start; with several instances starting
// together exactly one runs it; an instance that died holding the lock is
// taken over; and a migration that did not finish runs again.
func TestUserIdentifierMigrationRunsOnce(t *testing.T) {
	for _, dbType := range getTestDBTypes() {
		t.Run(dbType, func(t *testing.T) {
			_, raw := identityTestProvider(t, dbType)
			ctx := context.Background()
			logger := zerolog.New(zerolog.NewTestWriter(t)).Level(zerolog.WarnLevel)
			c := &scanCounter{Provider: raw}
			t.Cleanup(func() { resetMigrationState(ctx, raw) })

			t.Run("later starts do not scan", func(t *testing.T) {
				resetMigrationState(ctx, raw)
				c.scans.Store(0)
				migrateUserIdentifiers(ctx, c, &logger)
				assert.EqualValues(t, 1, c.scans.Load())
				assert.True(t, migrationDone(ctx, t, raw))
				for i := 0; i < 3; i++ {
					migrateUserIdentifiers(ctx, c, &logger)
				}
				assert.EqualValues(t, 1, c.scans.Load(), "a completed migration must not scan again")
			})

			t.Run("concurrent starts run it once", func(t *testing.T) {
				resetMigrationState(ctx, raw)
				c.scans.Store(0)
				var wg sync.WaitGroup
				for i := 0; i < 8; i++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						migrateUserIdentifiers(ctx, c, &logger)
					}()
				}
				wg.Wait()
				assert.EqualValues(t, 1, c.scans.Load())
				assert.True(t, migrationDone(ctx, t, raw))
			})

			t.Run("a live lock is left alone", func(t *testing.T) {
				resetMigrationState(ctx, raw)
				c.scans.Store(0)
				lock := migrationRow(userIdentifiersMigration + ":lock")
				lock.Token = "other-instance"
				ok, err := raw.ClaimSessionToken(ctx, lock)
				require.NoError(t, err)
				require.True(t, ok)
				migrateUserIdentifiers(ctx, c, &logger)
				assert.EqualValues(t, 0, c.scans.Load(), "another instance is running it")
				assert.False(t, migrationDone(ctx, t, raw))
			})

			t.Run("a dead instance's lock is taken over", func(t *testing.T) {
				resetMigrationState(ctx, raw)
				c.scans.Store(0)
				lock := migrationRow(userIdentifiersMigration + ":lock")
				lock.Token = "dead-instance"
				lock.CreatedAt = time.Now().Add(-2 * migrationLease).Unix()
				ok, err := raw.ClaimSessionToken(ctx, lock)
				require.NoError(t, err)
				require.True(t, ok)
				migrateUserIdentifiers(ctx, c, &logger)
				assert.EqualValues(t, 1, c.scans.Load())
				assert.True(t, migrationDone(ctx, t, raw))
			})

			t.Run("an incomplete migration runs again", func(t *testing.T) {
				resetMigrationState(ctx, raw)
				c.scans.Store(0)
				c.fail.Store(true)
				migrateUserIdentifiers(ctx, c, &logger)
				assert.False(t, migrationDone(ctx, t, raw))
				c.fail.Store(false)
				migrateUserIdentifiers(ctx, c, &logger)
				assert.EqualValues(t, 2, c.scans.Load())
				assert.True(t, migrationDone(ctx, t, raw))
			})
		})
	}
}

// TestUnmigratedRowBlocksItsOwnForm: a row an older release wrote after the
// one-time migration ran (a replica still on the old release during a rolling
// upgrade) is neither normalised nor claimed. Submitting its address exactly
// as stored must still be refused, as it was before the upgrade.
func TestUnmigratedRowBlocksItsOwnForm(t *testing.T) {
	for _, dbType := range getTestDBTypes() {
		t.Run(dbType, func(t *testing.T) {
			p, raw := identityTestProvider(t, dbType)
			ctx := context.Background()
			local := uniqueLocal("late")
			mixed := "L" + local[1:] + "@Example.com"
			late, err := raw.AddUser(ctx, newTestUser(refs.NewStringRef(mixed), nil))
			require.NoError(t, err)
			t.Cleanup(func() { _ = p.DeleteUser(ctx, late) })

			dup, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(mixed), nil))
			if err == nil {
				_ = p.DeleteUser(ctx, dup)
			}
			require.ErrorIs(t, err, ErrUserEmailTaken)

			other, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(uniqueLocal("other")+"@example.com"), nil))
			require.NoError(t, err)
			t.Cleanup(func() { _ = p.DeleteUser(ctx, other) })
			other.Email = refs.NewStringRef(mixed)
			_, err = p.UpdateUser(ctx, other)
			require.ErrorIs(t, err, ErrUserEmailTaken)
		})
	}
}
