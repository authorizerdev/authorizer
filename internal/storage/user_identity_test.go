package storage

import (
	"context"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// identityTestProvider opens the storage provider for dbType exactly as the
// server does (storage.New) and also returns the raw backend underneath the
// identity guard, so a test can write rows the way an older release did.
func identityTestProvider(t *testing.T, dbType string) (Provider, Provider) {
	t.Helper()
	logger := zerolog.New(zerolog.NewTestWriter(t)).Level(zerolog.WarnLevel)
	if dbType == constants.DbTypeDynamoDB {
		_ = os.Unsetenv("AWS_ACCESS_KEY_ID")
		_ = os.Unsetenv("AWS_SECRET_ACCESS_KEY")
	}
	cfg := getTestDBConfig(dbType)
	if dbType == constants.DbTypeCouchbaseDB {
		conn, err := net.DialTimeout("tcp", "127.0.0.1:8091", 2*time.Second)
		if err != nil {
			t.Skipf("couchbase not reachable: %v", err)
		}
		_ = conn.Close()
		cfg.DatabaseUsername = "Administrator"
		cfg.DatabasePassword = "password"
	}
	p, err := New(cfg, &Dependencies{Log: &logger})
	require.NoError(t, err)
	eb, ok := p.(*errorBoundary)
	require.True(t, ok)
	guard, ok := eb.next.(*identityGuard)
	require.True(t, ok, "storage.New must put the identity guard in front of the backend")
	return p, guard.Provider
}

func uniqueLocal(prefix string) string {
	return prefix + "-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
}

// uniquePhone returns "+1" and 12 random digits. Each byte of a random UUID
// gives one digit, so there are always enough (keeping only the UUID's decimal
// characters sometimes left fewer than 12, and the slice panicked).
func uniquePhone() string {
	id := uuid.New()
	digits := make([]byte, 12)
	for i := range digits {
		digits[i] = '0' + id[i]%10
	}
	return "+1" + string(digits)
}

func newTestUser(email, phone *string) *schemas.User {
	return &schemas.User{Email: email, PhoneNumber: phone, SignupMethods: "basic_auth", Password: refs.NewStringRef("hash")}
}

// TestEmailIdentityIsCaseInsensitive: an address is one identity whatever its
// letter case. A case variant of a registered address is refused, a lookup by
// any case variant resolves the account, and the address is stored
// normalised.
func TestEmailIdentityIsCaseInsensitive(t *testing.T) {
	for _, dbType := range getTestDBTypes() {
		t.Run(dbType, func(t *testing.T) {
			p, _ := identityTestProvider(t, dbType)
			ctx := context.Background()
			local := uniqueLocal("victim")
			mixed := " V" + local[1:] + "@Example.COM "
			lower := local + "@example.com"

			victim, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(mixed), nil))
			require.NoError(t, err)
			t.Cleanup(func() { _ = p.DeleteUser(ctx, victim) })
			assert.Equal(t, lower, refs.StringValue(victim.Email), "email must be stored trimmed and lower-cased")

			for _, variant := range []string{lower, strings.ToUpper(lower), strings.TrimSpace(mixed)} {
				got, err := p.GetUserByEmail(ctx, variant)
				require.NoError(t, err, "lookup by %q", variant)
				assert.Equal(t, victim.ID, got.ID)
			}

			for _, variant := range []string{lower, strings.ToUpper(lower)} {
				dup, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(variant), nil))
				if err == nil {
					_ = p.DeleteUser(ctx, dup)
				}
				require.Error(t, err, "AddUser(%q) must be refused while %q exists", variant, lower)
				assert.ErrorIs(t, err, ErrUserEmailTaken)
			}
		})
	}
}

// TestConcurrentAddUserSameIdentifierHasOneWinner: concurrent creates for one
// email (or one phone number) produce exactly one account on every backend.
func TestConcurrentAddUserSameIdentifierHasOneWinner(t *testing.T) {
	const racers = 12
	for _, dbType := range getTestDBTypes() {
		t.Run(dbType, func(t *testing.T) {
			p, _ := identityTestProvider(t, dbType)
			ctx := context.Background()
			race := func(t *testing.T, mk func(i int) *schemas.User, wantErr error) {
				var mu sync.Mutex
				var created []*schemas.User
				var losers []error
				var wg sync.WaitGroup
				start := make(chan struct{})
				for i := 0; i < racers; i++ {
					wg.Add(1)
					go func(i int) {
						defer wg.Done()
						<-start
						u, err := p.AddUser(ctx, mk(i))
						mu.Lock()
						defer mu.Unlock()
						if err == nil {
							created = append(created, u)
						} else {
							losers = append(losers, err)
						}
					}(i)
				}
				close(start)
				wg.Wait()
				for _, u := range created {
					t.Cleanup(func() { _ = p.DeleteUser(ctx, u) })
				}
				require.Len(t, created, 1, "exactly one concurrent AddUser may succeed")
				for _, err := range losers {
					assert.ErrorIs(t, err, wantErr, "a losing racer must get the already-exists error")
				}
			}
			t.Run("email", func(t *testing.T) {
				email := uniqueLocal("race") + "@example.com"
				race(t, func(i int) *schemas.User {
					e := email
					if i%2 == 1 {
						e = strings.ToUpper(email)
					}
					return newTestUser(refs.NewStringRef(e), nil)
				}, ErrUserEmailTaken)
			})
			t.Run("phone", func(t *testing.T) {
				phone := uniquePhone()
				race(t, func(int) *schemas.User { return newTestUser(nil, refs.NewStringRef(phone)) }, ErrUserPhoneTaken)
			})
		})
	}
}

// TestUserIdentifierLifecycle covers the paths around the claim: phone-only
// users, email changes, deletes and bulk updates.
func TestUserIdentifierLifecycle(t *testing.T) {
	for _, dbType := range getTestDBTypes() {
		t.Run(dbType, func(t *testing.T) {
			p, _ := identityTestProvider(t, dbType)
			ctx := context.Background()

			t.Run("phone-only users without an email coexist", func(t *testing.T) {
				for i := 0; i < 3; i++ {
					u, err := p.AddUser(ctx, newTestUser(nil, refs.NewStringRef(uniquePhone())))
					require.NoError(t, err)
					t.Cleanup(func() { _ = p.DeleteUser(ctx, u) })
				}
			})

			t.Run("email change to another user's address is refused, in any case", func(t *testing.T) {
				a, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(uniqueLocal("a")+"@example.com"), nil))
				require.NoError(t, err)
				t.Cleanup(func() { _ = p.DeleteUser(ctx, a) })
				b, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(uniqueLocal("b")+"@example.com"), nil))
				require.NoError(t, err)
				t.Cleanup(func() { _ = p.DeleteUser(ctx, b) })

				bLoaded, err := p.GetUserByID(ctx, b.ID)
				require.NoError(t, err)
				bLoaded.Email = refs.NewStringRef(strings.ToUpper(refs.StringValue(a.Email)))
				_, err = p.UpdateUser(ctx, bLoaded)
				require.ErrorIs(t, err, ErrUserEmailTaken)

				bAfter, err := p.GetUserByID(ctx, b.ID)
				require.NoError(t, err)
				assert.Equal(t, refs.StringValue(b.Email), refs.StringValue(bAfter.Email), "refused change must not be saved")
			})

			t.Run("email change frees the old address and claims the new one", func(t *testing.T) {
				oldEmail := uniqueLocal("old") + "@example.com"
				newEmail := uniqueLocal("new") + "@example.com"
				u, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(oldEmail), nil))
				require.NoError(t, err)
				t.Cleanup(func() { _ = p.DeleteUser(ctx, u) })

				loaded, err := p.GetUserByID(ctx, u.ID)
				require.NoError(t, err)
				loaded.Email = refs.NewStringRef(strings.ToUpper(newEmail))
				saved, err := p.UpdateUser(ctx, loaded)
				require.NoError(t, err)
				assert.Equal(t, newEmail, refs.StringValue(saved.Email), "a changed email is stored normalised")

				other, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(oldEmail), nil))
				require.NoError(t, err, "the old address must be free again")
				t.Cleanup(func() { _ = p.DeleteUser(ctx, other) })

				dup, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(newEmail), nil))
				if err == nil {
					_ = p.DeleteUser(ctx, dup)
				}
				require.ErrorIs(t, err, ErrUserEmailTaken, "the new address belongs to the user now")
			})

			t.Run("unrelated update keeps the identifiers and their claims", func(t *testing.T) {
				email := uniqueLocal("keep") + "@example.com"
				u, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(email), refs.NewStringRef(uniquePhone())))
				require.NoError(t, err)
				t.Cleanup(func() { _ = p.DeleteUser(ctx, u) })
				loaded, err := p.GetUserByID(ctx, u.ID)
				require.NoError(t, err)
				loaded.GivenName = refs.NewStringRef("Changed")
				_, err = p.UpdateUser(ctx, loaded)
				require.NoError(t, err)
				dup, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(email), nil))
				if err == nil {
					_ = p.DeleteUser(ctx, dup)
				}
				require.ErrorIs(t, err, ErrUserEmailTaken)
			})

			t.Run("delete frees the email and the phone number", func(t *testing.T) {
				email := uniqueLocal("gone") + "@example.com"
				phone := uniquePhone()
				u, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(email), refs.NewStringRef(phone)))
				require.NoError(t, err)
				require.NoError(t, p.DeleteUser(ctx, u))

				again, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(email), refs.NewStringRef(phone)))
				require.NoError(t, err, "a deleted user's email and phone must be reusable")
				t.Cleanup(func() { _ = p.DeleteUser(ctx, again) })
			})

			t.Run("bulk update cannot set one identifier on several users", func(t *testing.T) {
				a, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(uniqueLocal("bulk-a")+"@example.com"), nil))
				require.NoError(t, err)
				t.Cleanup(func() { _ = p.DeleteUser(ctx, a) })
				b, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(uniqueLocal("bulk-b")+"@example.com"), nil))
				require.NoError(t, err)
				t.Cleanup(func() { _ = p.DeleteUser(ctx, b) })
				err = p.UpdateUsers(ctx, map[string]interface{}{"phone_number": uniquePhone()}, []string{a.ID, b.ID})
				require.ErrorIs(t, err, ErrUpdateUsersIdentifier)

				// Single-user identifier change through UpdateUsers is claimed.
				err = p.UpdateUsers(ctx, map[string]interface{}{"email": strings.ToUpper(refs.StringValue(a.Email))}, []string{b.ID})
				require.ErrorIs(t, err, ErrUserEmailTaken)
			})

			t.Run("a claim left behind by a failed write is reclaimed once stale", func(t *testing.T) {
				email := uniqueLocal("orphan") + "@example.com"
				// A claim with no user behind it, as a crash between claim and
				// insert would leave.
				key := claimKey(identityKindEmail, email)
				orphan := &schemas.SessionToken{ID: claimRowID(key), UserID: claimUserID(key), KeyName: key,
					Token: uuid.NewString(), ExpiresAt: identityClaimExpiresAt,
					CreatedAt: time.Now().Add(-2 * staleClaimAge).Unix(), UpdatedAt: time.Now().Unix()}
				orphan.Key = orphan.ID
				claimed, err := p.ClaimSessionToken(ctx, orphan)
				require.NoError(t, err)
				require.True(t, claimed)

				u, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(email), nil))
				require.NoError(t, err, "a stale claim must not lock the address forever")
				t.Cleanup(func() { _ = p.DeleteUser(ctx, u) })
			})

			t.Run("a fresh claim whose write never lands is treated as taken", func(t *testing.T) {
				prevWait := holderWait
				holderWait = 200 * time.Millisecond
				t.Cleanup(func() { holderWait = prevWait })
				email := uniqueLocal("inflight") + "@example.com"
				key := claimKey(identityKindEmail, email)
				now := time.Now().Unix()
				inflight := &schemas.SessionToken{ID: claimRowID(key), UserID: claimUserID(key), KeyName: key,
					Token: uuid.NewString(), ExpiresAt: identityClaimExpiresAt, CreatedAt: now, UpdatedAt: now}
				inflight.Key = inflight.ID
				claimed, err := p.ClaimSessionToken(ctx, inflight)
				require.NoError(t, err)
				require.True(t, claimed)
				t.Cleanup(func() { _, _ = p.DeleteSessionTokenByUserIDAndKey(ctx, claimUserID(key), key) })

				dup, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(email), nil))
				if err == nil {
					_ = p.DeleteUser(ctx, dup)
				}
				require.ErrorIs(t, err, ErrUserEmailTaken)
			})
		})
	}
}

// TestEmailKeyedRowsAreCaseInsensitive: OTPs and verification requests are
// stored under the normalised address and found by any case variant.
func TestEmailKeyedRowsAreCaseInsensitive(t *testing.T) {
	for _, dbType := range getTestDBTypes() {
		t.Run(dbType, func(t *testing.T) {
			p, _ := identityTestProvider(t, dbType)
			ctx := context.Background()
			local := uniqueLocal("keyed")
			mixed := "K" + local[1:] + "@Example.com"
			lower := local + "@example.com"

			otp, err := p.UpsertOTP(ctx, &schemas.OTP{Email: mixed, Otp: "123456", ExpiresAt: time.Now().Add(time.Minute).Unix()})
			require.NoError(t, err)
			t.Cleanup(func() { _ = p.DeleteOTP(ctx, otp) })
			got, err := p.GetOTPByEmail(ctx, strings.ToUpper(lower))
			require.NoError(t, err)
			assert.Equal(t, lower, got.Email)

			vr, err := p.AddVerificationRequest(ctx, &schemas.VerificationRequest{
				Token: "tok-" + uuid.NewString(), Identifier: constants.VerificationTypeBasicAuthSignup,
				ExpiresAt: time.Now().Add(time.Minute).Unix(), Email: mixed, Nonce: "n",
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = p.DeleteVerificationRequest(ctx, vr) })
			gotVR, err := p.GetVerificationRequestByEmail(ctx, strings.ToUpper(lower), constants.VerificationTypeBasicAuthSignup)
			require.NoError(t, err)
			assert.Equal(t, lower, gotVR.Email)
		})
	}
}

// TestStoredMixedCaseEmailsAreClaimedAtStartup: rows written by a release that
// did not normalise emails are claimed, never rewritten, when the provider
// opens, so those users are found by any case variant and their address cannot
// be signed up again. Rows that collide with another account keep resolving
// when typed exactly as stored.
func TestStoredMixedCaseEmailsAreClaimedAtStartup(t *testing.T) {
	for _, dbType := range getTestDBTypes() {
		t.Run(dbType, func(t *testing.T) {
			p, raw := identityTestProvider(t, dbType)
			ctx := context.Background()
			logger := zerolog.New(zerolog.NewTestWriter(t))
			// A database an older release wrote: no unique identifier index,
			// so it may hold case-variant duplicates.
			withoutIdentifierIndexes(t, raw)

			// Legacy rows, written straight to the backend as 2.5.2 did.
			legacyLocal := uniqueLocal("legacy")
			legacyMixed := "L" + legacyLocal[1:] + "@Example.com"
			legacy, err := raw.AddUser(ctx, newTestUser(refs.NewStringRef(legacyMixed), nil))
			require.NoError(t, err)
			t.Cleanup(func() { _ = p.DeleteUser(ctx, legacy) })

			// Two accounts for one mailbox, differing only by case.
			dupLocal := uniqueLocal("dup")
			dupLower := dupLocal + "@example.com"
			dupMixed := "D" + dupLocal[1:] + "@Example.com"
			dupA, err := raw.AddUser(ctx, newTestUser(refs.NewStringRef(dupLower), nil))
			require.NoError(t, err)
			t.Cleanup(func() { _ = p.DeleteUser(ctx, dupA) })
			dupB, err := addLegacyDuplicate(ctx, raw, newTestUser(refs.NewStringRef(dupMixed), nil))
			require.NoError(t, err)
			t.Cleanup(func() { _ = p.DeleteUser(ctx, dupB) })

			// Two case variants of one mailbox and no row storing it
			// normalised: the plain lookup of the normalised address finds
			// neither, so only the backfilled claim protects the address.
			triLocal := uniqueLocal("tri")
			triLower := triLocal + "@example.com"
			triA, err := raw.AddUser(ctx, newTestUser(refs.NewStringRef("T"+triLocal[1:]+"@Example.com"), nil))
			require.NoError(t, err)
			t.Cleanup(func() { _ = p.DeleteUser(ctx, triA) })
			triB, err := addLegacyDuplicate(ctx, raw, newTestUser(refs.NewStringRef(strings.ToUpper(triLocal)+"@EXAMPLE.COM"), nil))
			require.NoError(t, err)
			t.Cleanup(func() { _ = p.DeleteUser(ctx, triB) })

			require.True(t, migrateUserIdentifiersOnce(ctx, raw, &logger), "every row must be handled")

			got, err := p.GetUserByID(ctx, legacy.ID)
			require.NoError(t, err)
			assert.Equal(t, legacyMixed, refs.StringValue(got.Email), "a legacy row is never rewritten")
			for _, variant := range []string{legacyMixed, strings.ToLower(legacyMixed), strings.ToUpper(legacyMixed)} {
				u, err := p.GetUserByEmail(ctx, variant)
				require.NoError(t, err, "legacy user must be found by %q", variant)
				assert.Equal(t, legacy.ID, u.ID)
			}
			dup, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(strings.ToLower(legacyMixed)), nil))
			if err == nil {
				_ = p.DeleteUser(ctx, dup)
			}
			require.ErrorIs(t, err, ErrUserEmailTaken, "a legacy user's address cannot be signed up again")

			a, err := p.GetUserByID(ctx, dupA.ID)
			require.NoError(t, err)
			b, err := p.GetUserByID(ctx, dupB.ID)
			require.NoError(t, err)
			assert.Equal(t, dupLower, refs.StringValue(a.Email), "colliding rows are left unchanged")
			assert.Equal(t, dupMixed, refs.StringValue(b.Email), "colliding rows are left unchanged, never merged")

			// Each colliding row still resolves when typed exactly as stored,
			// as it did before the upgrade. (Under the case-insensitive default
			// collations of MySQL, MariaDB and SQL Server the backend itself cannot
			// tell them apart.)
			if dbType != constants.DbTypeMysql && dbType != constants.DbTypeMariaDB && dbType != constants.DbTypeSqlserver {
				byMixed, err := p.GetUserByEmail(ctx, dupMixed)
				require.NoError(t, err)
				assert.Equal(t, dupB.ID, byMixed.ID)
				byLower, err := p.GetUserByEmail(ctx, dupLower)
				require.NoError(t, err)
				assert.Equal(t, dupA.ID, byLower.ID)
			}

			// The colliding legacy user can still save unrelated changes.
			b.GivenName = refs.NewStringRef("StillWorks")
			_, err = p.UpdateUser(ctx, b)
			require.NoError(t, err, "an unrelated update must not trip over the unnormalisable email")

			// No new account, and no email change, can take an address only
			// unnormalisable legacy rows hold — in any letter case.
			for _, variant := range []string{triLower, "tRi" + triLocal[3:] + "@Example.COM"} {
				dup, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(variant), nil))
				if err == nil {
					_ = p.DeleteUser(ctx, dup)
				}
				require.ErrorIs(t, err, ErrUserEmailTaken, "signup of %q", variant)
			}
			other, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(uniqueLocal("other")+"@example.com"), nil))
			require.NoError(t, err)
			t.Cleanup(func() { _ = p.DeleteUser(ctx, other) })
			for _, variant := range []string{triLower, strings.ToUpper(triLower), strings.ToLower(dupMixed), strings.ToLower(legacyMixed)} {
				o, err := p.GetUserByID(ctx, other.ID)
				require.NoError(t, err)
				o.Email = refs.NewStringRef(variant)
				_, err = p.UpdateUser(ctx, o)
				require.ErrorIs(t, err, ErrUserEmailTaken, "email change to %q", variant)
			}
			// Both unnormalisable rows still save unrelated changes.
			for _, id := range []string{triA.ID, triB.ID} {
				u, err := p.GetUserByID(ctx, id)
				require.NoError(t, err)
				u.Nickname = refs.NewStringRef("still")
				_, err = p.UpdateUser(ctx, u)
				require.NoError(t, err)
			}
		})
	}
}

// addLegacyDuplicate writes u even though another row stores a case variant
// of its email: the backend pre-check is exact-match except under MySQL's
// case-insensitive collation, where the row is created with a placeholder
// address and then given the duplicate one.
func addLegacyDuplicate(ctx context.Context, raw Provider, u *schemas.User) (*schemas.User, error) {
	created, err := raw.AddUser(ctx, u)
	if err == nil {
		return created, nil
	}
	want := u.Email
	u.Email = refs.NewStringRef(uniqueLocal("placeholder") + "@example.com")
	created, err = raw.AddUser(ctx, u)
	if err != nil {
		return nil, err
	}
	loaded, err := raw.GetUserByID(ctx, created.ID)
	if err != nil {
		return nil, err
	}
	loaded.Email = want
	return raw.UpdateUser(ctx, loaded)
}
