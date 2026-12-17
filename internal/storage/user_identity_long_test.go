package storage

import (
	"context"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/refs"
)

// sessionTokenColumnMax is the width of authorizer_session_tokens.user_id and
// key_name on the SQL backends (varchar(255)).
const sessionTokenColumnMax = 255

// skipShortEmailColumn skips a test of 254-character addresses on the
// backends whose users.email column is narrower (GORM gives an indexed string
// varchar(191) on MySQL and MariaDB): they never stored such an address.
func skipShortEmailColumn(t *testing.T, dbType string) {
	t.Helper()
	if dbType == constants.DbTypeMysql || dbType == constants.DbTypeMariaDB {
		t.Skip("users.email is varchar(191) on " + dbType)
	}
}

// maxLengthEmail returns a unique, valid email address of the maximum length
// (254 characters: a 64-character local part and a 189-character domain).
func maxLengthEmail(t *testing.T) string {
	t.Helper()
	local := uniqueLocal("long")
	local += strings.Repeat("l", 64-len(local))
	domain := strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 57) + ".com"
	e := local + "@" + domain
	require.Len(t, e, 254)
	return e
}

// TestIdentifierClaimKeyIsFixedLength: a claim row's key_name and user_id fit
// their 255-character columns for every valid address, and the row does not
// carry the address or phone number in clear.
func TestIdentifierClaimKeyIsFixedLength(t *testing.T) {
	email := maxLengthEmail(t)
	for _, id := range []identifier{
		{kind: identityKindEmail, value: email},
		{kind: identityKindEmail, value: "a@b.co"},
		{kind: identityKindPhone, value: "+14155550123"},
	} {
		key := id.key()
		assert.LessOrEqual(t, len(key), sessionTokenColumnMax)
		assert.LessOrEqual(t, len(claimUserID(key)), sessionTokenColumnMax)
		assert.Len(t, key, len(id.kind)+1+64, "kind, separator and a hex SHA-256")
		assert.True(t, strings.HasPrefix(key, id.kind+":"))
		assert.NotContains(t, key, id.value)
	}
	assert.NotEqual(t, identifier{kind: identityKindEmail, value: "x@y.z"}.key(),
		identifier{kind: identityKindPhone, value: "x@y.z"}.key(), "kinds never share a claim")
}

// TestMaxLengthEmailIdentity: signup and an email change with a valid
// 254-character address succeed on every backend (the claim row must fit its
// columns), and the address is still guarded.
func TestMaxLengthEmailIdentity(t *testing.T) {
	for _, dbType := range getTestDBTypes() {
		t.Run(dbType, func(t *testing.T) {
			skipShortEmailColumn(t, dbType)
			p, _ := identityTestProvider(t, dbType)
			ctx := context.Background()

			first := maxLengthEmail(t)
			u, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(first), nil))
			require.NoError(t, err, "signup with a 254-character address")
			t.Cleanup(func() { _ = p.DeleteUser(ctx, u) })

			dup, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(strings.ToUpper(first)), nil))
			if err == nil {
				_ = p.DeleteUser(ctx, dup)
			}
			require.ErrorIs(t, err, ErrUserEmailTaken)

			second := maxLengthEmail(t)
			u.Email = refs.NewStringRef(second)
			_, err = p.UpdateUser(ctx, u)
			require.NoError(t, err, "email change to a 254-character address")
			got, err := p.GetUserByEmail(ctx, strings.ToUpper(second))
			require.NoError(t, err)
			assert.Equal(t, u.ID, got.ID)

			// The old address was released.
			reuse, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(first), nil))
			require.NoError(t, err)
			t.Cleanup(func() { _ = p.DeleteUser(ctx, reuse) })
		})
	}
}

// TestUserIdentifierMigrationHandlesMaxLengthEmails: legacy case variants of a
// 254-character address are claimed and the migration completes, instead of
// failing on that row and rescanning at every start.
func TestUserIdentifierMigrationHandlesMaxLengthEmails(t *testing.T) {
	for _, dbType := range getTestDBTypes() {
		t.Run(dbType, func(t *testing.T) {
			skipShortEmailColumn(t, dbType)
			p, raw := identityTestProvider(t, dbType)
			ctx := context.Background()
			logger := zerolog.New(zerolog.NewTestWriter(t)).Level(zerolog.WarnLevel)
			withoutIdentifierIndexes(t, raw)

			lower := maxLengthEmail(t)
			mixedA := "L" + lower[1:]
			mixedB := strings.ToUpper(lower[:20]) + lower[20:]
			a, err := raw.AddUser(ctx, newTestUser(refs.NewStringRef(mixedA), nil))
			require.NoError(t, err)
			t.Cleanup(func() { _ = p.DeleteUser(ctx, a) })
			b, err := addLegacyDuplicate(ctx, raw, newTestUser(refs.NewStringRef(mixedB), nil))
			require.NoError(t, err)
			t.Cleanup(func() { _ = p.DeleteUser(ctx, b) })

			single := maxLengthEmail(t)
			c, err := raw.AddUser(ctx, newTestUser(refs.NewStringRef(strings.ToUpper(single[:10])+single[10:]), nil))
			require.NoError(t, err)
			t.Cleanup(func() { _ = p.DeleteUser(ctx, c) })

			require.True(t, migrateUserIdentifiersOnce(ctx, raw, &logger), "every row must be handled")

			got, err := p.GetUserByID(ctx, c.ID)
			require.NoError(t, err)
			assert.Equal(t, strings.ToUpper(single[:10])+single[10:], refs.StringValue(got.Email), "never rewritten")
			byLower, err := p.GetUserByEmail(ctx, single)
			require.NoError(t, err, "claimed: found by its normalised form")
			assert.Equal(t, c.ID, byLower.ID)

			dup, err := p.AddUser(ctx, newTestUser(refs.NewStringRef(lower), nil))
			if err == nil {
				_ = p.DeleteUser(ctx, dup)
			}
			require.ErrorIs(t, err, ErrUserEmailTaken, "the colliding address stays claimed")
		})
	}
}
