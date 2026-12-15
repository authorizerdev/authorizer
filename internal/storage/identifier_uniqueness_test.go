package storage

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/db/sql"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// identifierIndexer is implemented by the backends whose database enforces
// identifier uniqueness itself (SQL and MongoDB).
type identifierIndexer interface {
	EnsureIdentifierIndexes(ctx context.Context) error
	DropIdentifierIndexes(ctx context.Context) error
}

// withoutIdentifierIndexes drops the database's unique identifier indexes for
// the rest of the test, as on a database an older release wrote, and recreates
// them when the test ends. Call it before creating rows: its cleanup is then
// registered first and runs last, after the rows that would block the indexes
// are gone.
func withoutIdentifierIndexes(t *testing.T, raw Provider) {
	t.Helper()
	ix, ok := raw.(identifierIndexer)
	if !ok {
		return
	}
	ctx := context.Background()
	require.NoError(t, ix.DropIdentifierIndexes(ctx))
	t.Cleanup(func() {
		err := ix.EnsureIdentifierIndexes(ctx)
		if errors.Is(err, sql.ErrIdentifierIndexesUnsupported) {
			return
		}
		require.NoError(t, err, "the indexes must be recreated once the test's rows are gone")
	})
}

// TestDatabaseRefusesDuplicateIdentifiers: where the database can enforce it,
// a second account for one email address (in any letter case) or one phone
// number is refused by the database itself, even when the write bypasses the
// identity guard, as an instance still on an older release does. Absent and
// empty identifiers are never duplicates.
func TestDatabaseRefusesDuplicateIdentifiers(t *testing.T) {
	for _, dbType := range getTestDBTypes() {
		t.Run(dbType, func(t *testing.T) {
			p, raw := identityTestProvider(t, dbType)
			ix, ok := raw.(identifierIndexer)
			if !ok {
				t.Skip("this database has no unique secondary index; the identity guard enforces uniqueness")
			}
			ctx := context.Background()
			if err := ix.EnsureIdentifierIndexes(ctx); errors.Is(err, sql.ErrIdentifierIndexesUnsupported) {
				t.Skip("not built on this database; the identity guard enforces uniqueness")
			} else {
				require.NoError(t, err)
			}
			track := func(u *schemas.User, err error) *schemas.User {
				t.Helper()
				require.NoError(t, err)
				t.Cleanup(func() { _ = p.DeleteUser(ctx, u) })
				return u
			}

			local := uniqueLocal("dbuniq")
			phone := uniquePhone()
			track(raw.AddUser(ctx, newTestUser(refs.NewStringRef(local+"@example.com"), refs.NewStringRef(phone))))

			variant, err := raw.AddUser(ctx, newTestUser(refs.NewStringRef("D"+strings.ToUpper(local[1:])+"@Example.COM"), nil))
			if err == nil {
				_ = p.DeleteUser(ctx, variant)
			}
			require.Error(t, err, "the database must refuse a case variant of a stored address")

			other := track(raw.AddUser(ctx, newTestUser(refs.NewStringRef(uniqueLocal("dbuniq")+"@example.com"), nil)))
			other.PhoneNumber = refs.NewStringRef(phone)
			_, err = raw.UpdateUser(ctx, other)
			require.Error(t, err, "the database must refuse a second account with the phone number")

			empty := ""
			for i := 0; i < 2; i++ {
				track(raw.AddUser(ctx, newTestUser(nil, refs.NewStringRef(uniquePhone()))))
				track(raw.AddUser(ctx, newTestUser(&empty, refs.NewStringRef(uniquePhone()))))
				track(raw.AddUser(ctx, newTestUser(refs.NewStringRef(uniqueLocal("e")+"@example.com"), nil)))
				track(raw.AddUser(ctx, newTestUser(refs.NewStringRef(uniqueLocal("e")+"@example.com"), &empty)))
			}
		})
	}
}

// TestEmptyIdentifiersNeverCollide: an account may have only an email address
// or only a phone number. Absent and empty values are stored as absent and
// never count as taken, while a real duplicate of either is refused.
func TestEmptyIdentifiersNeverCollide(t *testing.T) {
	for _, dbType := range getTestDBTypes() {
		t.Run(dbType, func(t *testing.T) {
			p, _ := identityTestProvider(t, dbType)
			ctx := context.Background()
			add := func(email, phone *string) *schemas.User {
				t.Helper()
				u, err := p.AddUser(ctx, newTestUser(email, phone))
				require.NoError(t, err)
				t.Cleanup(func() { _ = p.DeleteUser(ctx, u) })
				return u
			}
			for i := 0; i < 2; i++ {
				empty, blank := "", "   "
				phoneOnly := add(&empty, refs.NewStringRef(uniquePhone()))
				got, err := p.GetUserByID(ctx, phoneOnly.ID)
				require.NoError(t, err)
				assert.Empty(t, refs.StringValue(got.Email))
				add(nil, refs.NewStringRef(uniquePhone()))
				add(&blank, refs.NewStringRef(uniquePhone()))
				add(refs.NewStringRef(uniqueLocal("only")+"@example.com"), &empty)
				add(refs.NewStringRef(uniqueLocal("only")+"@example.com"), nil)
			}

			phone := uniquePhone()
			add(nil, refs.NewStringRef(phone))
			_, err := p.AddUser(ctx, newTestUser(nil, refs.NewStringRef(phone)))
			require.ErrorIs(t, err, ErrUserPhoneTaken)
			_, err = p.AddUser(ctx, newTestUser(nil, refs.NewStringRef(" "+phone+" ")))
			require.ErrorIs(t, err, ErrUserPhoneTaken, "surrounding spaces do not make another number")
		})
	}
}

// TestLateDuplicateCannotTakeAnAddress: an instance still on an older release
// during a rolling upgrade writes without the identity guard. Where the
// database enforces uniqueness it refuses a case variant of a claimed address;
// elsewhere the row is created, but every lookup of the address, in any
// case, still resolves to the account that holds it — the duplicate cannot
// capture the original user's logins, resets or magic links.
func TestLateDuplicateCannotTakeAnAddress(t *testing.T) {
	shortenMigrationTimings(t, 20*time.Millisecond, 15*time.Minute)
	for _, dbType := range getTestDBTypes() {
		for _, mode := range []string{"as deployed", "without database index"} {
			t.Run(dbType+"/"+mode, func(t *testing.T) {
				p, raw := identityTestProvider(t, dbType)
				ctx := context.Background()
				logger := zerolog.New(zerolog.NewTestWriter(t)).Level(zerolog.WarnLevel)
				if mode != "as deployed" {
					// A database that cannot enforce uniqueness (or holds legacy
					// duplicates, so it could not build the index).
					withoutIdentifierIndexes(t, raw)
				}
				resetMigrationState(ctx, raw)
				t.Cleanup(func() { resetMigrationState(ctx, raw) })

				local := uniqueLocal("holder")
				stored := "H" + local[1:] + "@Example.com"
				holder, err := raw.AddUser(ctx, newTestUser(refs.NewStringRef(stored), nil))
				require.NoError(t, err)
				t.Cleanup(func() { _ = p.DeleteUser(ctx, holder) })

				migrateUserIdentifiers(ctx, raw, &logger)
				require.True(t, migrationDone(ctx, t, raw))
				got, err := raw.GetUserByID(ctx, holder.ID)
				require.NoError(t, err)
				require.Equal(t, stored, refs.StringValue(got.Email), "the migration never rewrites a row")

				// Written after the migration started, by a release without the
				// guard: a variant the old release does not see as taken.
				time.Sleep(1100 * time.Millisecond)
				for _, variant := range []string{strings.ToLower(stored), strings.ToUpper(stored)} {
					dup, err := raw.AddUser(ctx, newTestUser(refs.NewStringRef(variant), nil))
					if err != nil {
						continue // refused by the database (or its collation)
					}
					t.Cleanup(func() { _ = p.DeleteUser(ctx, dup) })
				}
				for _, typed := range []string{stored, strings.ToLower(stored), strings.ToUpper(stored), "hOlDeR" + local[6:] + "@EXAMPLE.com"} {
					u, err := p.GetUserByEmail(ctx, typed)
					require.NoError(t, err, "lookup of %q", typed)
					assert.Equal(t, holder.ID, u.ID, "%q must resolve to the account that holds the address", typed)
				}
			})
		}
	}
}
