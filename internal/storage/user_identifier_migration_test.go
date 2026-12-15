package storage

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

func TestMain(m *testing.M) {
	// Tests drive the migration directly; New must not race them with a
	// background run. TestStartupDoesNotWaitForMigration turns it back on.
	autoMigrateUserIdentifiers = false
	// Several pages even on a small test table.
	migrationPageSize = 50
	os.Exit(m.Run())
}

// scansPerRun is the number of full user scans one completed migration makes:
// two passes of one step (claim).
const scansPerRun = 2

// scanCounter counts the full user scans the identifier migration starts, can
// make them fail, and can run a hook when a scan has read its last page.
type scanCounter struct {
	Provider
	scans atomic.Int32
	fail  atomic.Bool
	// afterScan runs once, when the first complete scan has returned its
	// last page.
	afterScan func()
	once      sync.Once
}

func (c *scanCounter) ListUsersWithUnnormalizedEmail(ctx context.Context, cursor string, limit int) ([]*schemas.User, string, error) {
	if cursor == "" {
		c.scans.Add(1)
	}
	if c.fail.Load() {
		return nil, "", errors.New("listing failed")
	}
	users, next, err := c.Provider.ListUsersWithUnnormalizedEmail(ctx, cursor, limit)
	if err == nil && next == "" && c.afterScan != nil {
		c.once.Do(c.afterScan)
	}
	return users, next, err
}

func resetMigrationState(ctx context.Context, p Provider) {
	for _, suffix := range []string{":done", ":lock", ":started"} {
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

func migrationLocked(ctx context.Context, t *testing.T, p Provider) bool {
	t.Helper()
	r := migrationRow(userIdentifiersMigration + ":lock")
	_, err := p.GetSessionTokenByUserIDAndKey(ctx, r.UserID, r.KeyName)
	if IsNotFound(err) {
		return false
	}
	require.NoError(t, err)
	return true
}

// shortenMigrationTimings makes a migration run take milliseconds.
func shortenMigrationTimings(t *testing.T, recheck, lease time.Duration) {
	prevRecheck, prevLease := migrationRecheckDelay, migrationLease
	migrationRecheckDelay, migrationLease = recheck, lease
	t.Cleanup(func() { migrationRecheckDelay, migrationLease = prevRecheck, prevLease })
}

// TestUserIdentifierMigrationRunsOnce: the migration scans the users table
// once per database, not on every start; with several instances starting
// together exactly one runs it; an instance that died holding the lock is
// taken over; and a migration that did not finish runs again.
func TestUserIdentifierMigrationRunsOnce(t *testing.T) {
	shortenMigrationTimings(t, 20*time.Millisecond, 15*time.Minute)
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
				assert.EqualValues(t, scansPerRun, c.scans.Load())
				assert.True(t, migrationDone(ctx, t, raw))
				assert.False(t, migrationLocked(ctx, t, raw), "the lock is released")
				for i := 0; i < 3; i++ {
					migrateUserIdentifiers(ctx, c, &logger)
				}
				assert.EqualValues(t, scansPerRun, c.scans.Load(), "a completed migration must not scan again")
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
				assert.EqualValues(t, scansPerRun, c.scans.Load())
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
				assert.EqualValues(t, scansPerRun, c.scans.Load())
				assert.True(t, migrationDone(ctx, t, raw))
			})

			t.Run("an incomplete migration runs again", func(t *testing.T) {
				resetMigrationState(ctx, raw)
				c.scans.Store(0)
				c.fail.Store(true)
				migrateUserIdentifiers(ctx, c, &logger)
				assert.False(t, migrationDone(ctx, t, raw))
				assert.False(t, migrationLocked(ctx, t, raw), "the lock is released")
				c.fail.Store(false)
				migrateUserIdentifiers(ctx, c, &logger)
				assert.EqualValues(t, 1+scansPerRun, c.scans.Load())
				assert.True(t, migrationDone(ctx, t, raw))
			})

			t.Run("a cancelled run stops and releases its lock", func(t *testing.T) {
				shortenMigrationTimings(t, time.Hour, 15*time.Minute)
				resetMigrationState(ctx, raw)
				c.scans.Store(0)
				runCtx, cancel := context.WithCancel(ctx)
				finished := make(chan struct{})
				go func() {
					defer close(finished)
					migrateUserIdentifiers(runCtx, c, &logger)
				}()
				require.Eventually(t, func() bool { return c.scans.Load() == scansPerRun/2 }, 10*time.Second, 10*time.Millisecond,
					"the first pass runs")
				cancel()
				select {
				case <-finished:
				case <-time.After(5 * time.Second):
					t.Fatal("the run did not stop when its context was cancelled")
				}
				assert.False(t, migrationDone(ctx, t, raw))
				assert.False(t, migrationLocked(ctx, t, raw), "the lock is released")
			})
		})
	}
}

// TestUserIdentifierMigrationRenewsItsLock: a run that lasts longer than the
// lease keeps its lock, so another instance starting meanwhile does not take
// it over and run the migration a second time.
func TestUserIdentifierMigrationRenewsItsLock(t *testing.T) {
	// The lock's timestamp has one-second resolution, so the lease must span
	// a few seconds.
	shortenMigrationTimings(t, 6*time.Second, 3*time.Second)
	for _, dbType := range getTestDBTypes() {
		t.Run(dbType, func(t *testing.T) {
			_, raw := identityTestProvider(t, dbType)
			ctx := context.Background()
			logger := zerolog.New(zerolog.NewTestWriter(t)).Level(zerolog.WarnLevel)
			resetMigrationState(ctx, raw)
			t.Cleanup(func() { resetMigrationState(ctx, raw) })

			first := &scanCounter{Provider: raw}
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				migrateUserIdentifiers(ctx, first, &logger)
			}()
			// Well past the lease, while the first run waits for its second
			// pass.
			time.Sleep(3 * migrationLease / 2)
			second := &scanCounter{Provider: raw}
			migrateUserIdentifiers(ctx, second, &logger)
			assert.EqualValues(t, 0, second.scans.Load(), "a renewed lock must not be taken over")

			select {
			case <-finished:
			case <-time.After(30 * time.Second):
				t.Fatal("the first run did not finish")
			}
			assert.EqualValues(t, scansPerRun, first.scans.Load())
			assert.True(t, migrationDone(ctx, t, raw))
		})
	}
}

// TestUserIdentifierMigrationSecondPass: a mixed-case row an older release
// writes after the first pass (a replica not yet upgraded, during a rolling
// upgrade) is claimed by the second pass before completion is recorded, and
// left exactly as stored.
func TestUserIdentifierMigrationSecondPass(t *testing.T) {
	shortenMigrationTimings(t, 50*time.Millisecond, 15*time.Minute)
	for _, dbType := range getTestDBTypes() {
		t.Run(dbType, func(t *testing.T) {
			p, raw := identityTestProvider(t, dbType)
			ctx := context.Background()
			logger := zerolog.New(zerolog.NewTestWriter(t)).Level(zerolog.WarnLevel)
			resetMigrationState(ctx, raw)
			t.Cleanup(func() { resetMigrationState(ctx, raw) })

			local := uniqueLocal("late")
			mixed := "L" + local[1:] + "@Example.com"
			var late *schemas.User
			c := &scanCounter{Provider: raw}
			c.afterScan = func() {
				var err error
				late, err = raw.AddUser(ctx, newTestUser(refs.NewStringRef(mixed), nil))
				require.NoError(t, err)
			}
			migrateUserIdentifiers(ctx, c, &logger)
			require.NotNil(t, late)
			t.Cleanup(func() { _ = p.DeleteUser(ctx, late) })
			require.True(t, migrationDone(ctx, t, raw))

			got, err := p.GetUserByID(ctx, late.ID)
			require.NoError(t, err)
			assert.Equal(t, mixed, refs.StringValue(got.Email), "the late row is never rewritten")
			byLower, err := p.GetUserByEmail(ctx, strings.ToLower(mixed))
			require.NoError(t, err)
			assert.Equal(t, late.ID, byLower.ID)
			dup, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(strings.ToUpper(mixed)), nil))
			if err == nil {
				_ = p.DeleteUser(ctx, dup)
			}
			require.ErrorIs(t, err, ErrUserEmailTaken)
		})
	}
}

// TestStartupDoesNotWaitForMigration: New returns without running the
// migration, which proceeds in the background, and Close stops it promptly,
// releasing its lock.
func TestStartupDoesNotWaitForMigration(t *testing.T) {
	shortenMigrationTimings(t, time.Hour, 15*time.Minute)
	for _, dbType := range getTestDBTypes() {
		t.Run(dbType, func(t *testing.T) {
			p, raw := identityTestProvider(t, dbType)
			ctx := context.Background()
			resetMigrationState(ctx, raw)
			t.Cleanup(func() { resetMigrationState(ctx, raw) })
			local := uniqueLocal("bg")
			mixed := "B" + local[1:] + "@Example.com"
			legacy, err := raw.AddUser(ctx, newTestUser(refs.NewStringRef(mixed), nil))
			require.NoError(t, err)
			t.Cleanup(func() { _ = p.DeleteUser(ctx, legacy) })

			autoMigrateUserIdentifiers = true
			t.Cleanup(func() { autoMigrateUserIdentifiers = false })
			bg, _ := identityTestProvider(t, dbType)
			autoMigrateUserIdentifiers = false
			assert.False(t, migrationDone(ctx, t, raw), "New must not run the migration before returning")

			wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			require.NoError(t, WaitForUserIdentifierMigration(wctx, bg))
			u, err := raw.GetUserByID(ctx, legacy.ID)
			require.NoError(t, err)
			assert.Equal(t, mixed, refs.StringValue(u.Email), "the row is never rewritten")
			byLower, err := p.GetUserByEmail(ctx, strings.ToLower(mixed))
			require.NoError(t, err, "the first pass ran in the background and claimed the address")
			assert.Equal(t, legacy.ID, byLower.ID)
			assert.True(t, migrationLocked(ctx, t, raw), "the run holds its lock until the second pass")

			start := time.Now()
			require.NoError(t, bg.Close())
			assert.Less(t, time.Since(start), 5*time.Second, "Close stops the migration promptly")
			assert.False(t, migrationLocked(ctx, t, raw), "Close releases the lock")
			assert.False(t, migrationDone(ctx, t, raw), "an interrupted run records nothing")
		})
	}
}

// TestListUsersWithUnnormalizedEmailPages: paging through the users table
// returns every un-normalised row exactly once and terminates.
func TestListUsersWithUnnormalizedEmailPages(t *testing.T) {
	for _, dbType := range getTestDBTypes() {
		t.Run(dbType, func(t *testing.T) {
			p, raw := identityTestProvider(t, dbType)
			ctx := context.Background()
			want := map[string]bool{}
			for i := 0; i < 7; i++ {
				local := uniqueLocal("page")
				u, err := raw.AddUser(ctx, newTestUser(refs.NewStringRef("P"+local[1:]+"@Example.com"), nil))
				require.NoError(t, err)
				t.Cleanup(func() { _ = p.DeleteUser(ctx, u) })
				want[refs.StringValue(u.Email)] = true
				// A normalised row is never listed.
				n, err := raw.AddUser(ctx, newTestUser(refs.NewStringRef(local+"-n@example.com"), nil))
				require.NoError(t, err)
				t.Cleanup(func() { _ = p.DeleteUser(ctx, n) })
			}
			seen := map[string]int{}
			cursor := ""
			for pages := 0; ; pages++ {
				require.Less(t, pages, 100000, "paging must terminate")
				users, next, err := raw.ListUsersWithUnnormalizedEmail(ctx, cursor, 3)
				require.NoError(t, err)
				require.LessOrEqual(t, len(users), 3)
				for _, u := range users {
					require.True(t, schemas.EmailNeedsNormalization(u.Email))
					seen[refs.StringValue(u.Email)]++
				}
				if next == "" {
					break
				}
				require.NotEqual(t, cursor, next)
				cursor = next
			}
			for e := range want {
				assert.Equal(t, 1, seen[e], "%s listed exactly once", e)
			}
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

// TestMigrationFindsCaseVariantsThroughTheIndex: on databases whose collation
// ignores case, every mixed-case email makes the migration list the rows that
// compare equal to its lowercase form. Through ListUsers' substring search
// that is a table scan per account (a two-pass run took hours on 200,000
// users); the SQL backend answers it from the email index instead.
func TestMigrationFindsCaseVariantsThroughTheIndex(t *testing.T) {
	for _, dbType := range getTestDBTypes() {
		t.Run(dbType, func(t *testing.T) {
			_, raw := identityTestProvider(t, dbType)
			l, ok := raw.(emailVariantLister)
			switch dbType {
			case constants.DbTypePostgres, constants.DbTypeSqlite, constants.DbTypeLibSQL, constants.DbTypeMysql,
				constants.DbTypeMariaDB, constants.DbTypeSqlserver, constants.DbTypeCockroachDB, constants.DbTypeYugabyte,
				constants.DbTypePlanetScaleDB:
				require.True(t, ok, "the SQL backend must offer the indexed lookup")
			default:
				if !ok {
					t.Skip("compares emails byte-for-byte: the migration never needs it")
				}
			}
			ctx := context.Background()
			local := uniqueLocal("variants")
			lower := local + "@example.com"
			mixed := strings.ToUpper(local[:1]) + local[1:] + "@Example.com"
			u, err := raw.AddUser(ctx, newTestUser(refs.NewStringRef(mixed), nil))
			require.NoError(t, err)
			t.Cleanup(func() { _ = raw.DeleteUser(ctx, u) })

			users, err := l.ListUsersByEmail(ctx, lower)
			require.NoError(t, err)
			if caseInsensitiveEmailCollation(dbType) {
				require.Len(t, users, 1, "the database compares emails ignoring case, so the stored variant is listed")
				require.Equal(t, u.ID, users[0].ID)
			} else {
				require.Empty(t, users, "the database compares emails exactly")
			}
			users, err = l.ListUsersByEmail(ctx, mixed)
			require.NoError(t, err)
			require.Len(t, users, 1, "the address as stored is listed")
		})
	}
}

func caseInsensitiveEmailCollation(dbType string) bool {
	switch dbType {
	case constants.DbTypeMysql, constants.DbTypeMariaDB, constants.DbTypeSqlserver, constants.DbTypePlanetScaleDB:
		return true
	}
	return false
}
