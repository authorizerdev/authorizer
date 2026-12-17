package integration_tests

import (
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/db/sql/sqlitedialect"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/utils"
)

// TestSignupCaseVariantIsRejected: a case variant of a registered address must
// not become a second account.
func TestSignupCaseVariantIsRejected(t *testing.T) {
	cfg := getTestConfig()
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)

	local := "casevariant_" + uuid.NewString()[:8]
	firstEmail := "C" + local[1:] + "@Authorizer.dev" // as the first user typed it
	pw := "Password@123"

	res, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &firstEmail, Password: pw, ConfirmPassword: pw})
	require.NoError(t, err)
	require.NotNil(t, res.User)
	assert.Equal(t, strings.ToLower(firstEmail), refs.StringValue(res.User.Email), "signup stores the address normalised")

	for _, variant := range []string{strings.ToLower(firstEmail), strings.ToUpper(firstEmail)} {
		v := variant
		otherPw := "Other@1234"
		_, err = ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &v, Password: otherPw, ConfirmPassword: otherPw})
		require.Error(t, err, "signup of %q must be rejected while %q exists", v, firstEmail)
	}

	users, _, err := ts.StorageProvider.ListUsers(ctx, &model.Pagination{Limit: 50}, schemas.ListUsersOptions{Query: local})
	require.NoError(t, err)
	assert.Len(t, users, 1, "exactly one account may hold the address")

	// The account answers to every case variant at login.
	for _, variant := range []string{firstEmail, strings.ToLower(firstEmail), strings.ToUpper(firstEmail)} {
		v := variant
		login, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &v, Password: pw})
		require.NoError(t, err, "login as %q", v)
		require.NotNil(t, login)
	}
}

// TestConcurrentSignupCreatesOneAccount: concurrent signups for one address
// create exactly one account, and every loser gets the ordinary conflict
// answer rather than an internal error.
func TestConcurrentSignupCreatesOneAccount(t *testing.T) {
	cfg := getTestConfig()
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)

	email := "race_" + uuid.NewString()[:8] + "@authorizer.dev"
	pw := "Password@123"
	const racers = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	var errs []error
	start := make(chan struct{})
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			e := email
			if i%2 == 1 {
				e = strings.ToUpper(email)
			}
			_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &e, Password: pw, ConfirmPassword: pw})
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				ok++
			} else {
				errs = append(errs, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	users, _, err := ts.StorageProvider.ListUsers(ctx, &model.Pagination{Limit: 50}, schemas.ListUsersOptions{Query: email})
	require.NoError(t, err)
	require.Len(t, users, 1, "exactly one account may hold %s", email)
	assert.Equal(t, 1, ok, "exactly one signup may succeed")
	for _, e := range errs {
		assert.Contains(t, e.Error(), "signup failed", "a losing signup gets the conflict answer, not an internal error")
	}
}

// TestLegacyMixedCaseEmailUserKeepsWorking: a user whose mixed-case address was
// stored by a release that did not normalise emails is claimed (not rewritten)
// when the server starts, and can then log in and reset the password whatever
// case they type, while a case-variant signup for their address is refused.
func TestLegacyMixedCaseEmailUserKeepsWorking(t *testing.T) {
	cfg := getTestConfig()
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)

	local := "legacy_" + uuid.NewString()[:8]
	stored := "L" + local[1:] + "@Authorizer.dev"
	lower := strings.ToLower(stored)
	pw := "Password@123"
	res, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &lower, Password: pw, ConfirmPassword: pw})
	require.NoError(t, err)
	userID := res.User.ID

	// Rewrite the row to what 2.5.2 stored: the address exactly as typed.
	// Same busy timeout as the provider: the server's own background writes
	// (sessions, audit events) may briefly hold the write lock.
	db, err := gorm.Open(sqlitedialect.Open(cfg.DatabaseURL+"?_pragma=busy_timeout(5000)"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec("UPDATE authorizer_users SET email = ? WHERE id = ?", stored, userID).Error)
	// A 2.5.2 database has never run the one-time migration: drop the marker
	// this test server's own first start recorded.
	require.NoError(t, db.Exec("DELETE FROM authorizer_session_tokens WHERE user_id LIKE ?", "__authorizer_migration__%").Error)
	if sqlDB, err := db.DB(); err == nil {
		_ = sqlDB.Close()
	}

	// A server start opens storage, which runs the normalisation. (A second
	// initTestSetup would get a fresh database file, so open storage on the
	// same file directly, as the restarted server would.)
	restarted, err := storage.New(cfg, &storage.Dependencies{Log: ts.Logger})
	require.NoError(t, err)
	// The normalisation runs in the background; wait for its first pass.
	require.NoError(t, storage.WaitForUserIdentifierMigration(ctx, restarted))
	_ = restarted.Close()
	u, err := ts.StorageProvider.GetUserByID(ctx, userID)
	require.NoError(t, err)
	assert.Equal(t, stored, refs.StringValue(u.Email), "startup never rewrites the legacy address (older instances still use it as stored)")

	for _, variant := range []string{stored, lower, strings.ToUpper(stored)} {
		v := variant
		login, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &v, Password: pw})
		require.NoError(t, err, "legacy user must log in as %q", v)
		require.NotNil(t, login)
	}

	otherPw := "Other@1234"
	_, err = ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &lower, Password: otherPw, ConfirmPassword: otherPw})
	require.Error(t, err, "a case-variant signup for the legacy address must be refused")

	// Forgot password typed the way the user always typed it.
	_, err = ts.GraphQLProvider.ForgotPassword(ctx, &model.ForgotPasswordRequest{Email: refs.NewStringRef(stored)})
	require.NoError(t, err)
	vr, err := ts.StorageProvider.GetVerificationRequestByEmail(ctx, stored, constants.VerificationTypeForgotPassword)
	require.NoError(t, err)
	link, err := url.Parse(utils.GetForgotPasswordURL(vr.Token, vr.RedirectURI))
	require.NoError(t, err)
	newPw := "NewPassword@456"
	_, err = ts.GraphQLProvider.ResetPassword(ctx, &model.ResetPasswordRequest{
		Token: refs.NewStringRef(link.Query().Get("token")), Password: newPw, ConfirmPassword: newPw,
	})
	require.NoError(t, err, "the reset link mailed to the legacy user must work")
	login, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: refs.NewStringRef(stored), Password: newPw})
	require.NoError(t, err)
	require.NotNil(t, login)

	// The same, typed in lower case: the row still stores the mixed-case
	// form, so every step must carry on with the stored address.
	_, err = ts.GraphQLProvider.ForgotPassword(ctx, &model.ForgotPasswordRequest{Email: refs.NewStringRef(lower)})
	require.NoError(t, err)
	vr, err = ts.StorageProvider.GetVerificationRequestByEmail(ctx, stored, constants.VerificationTypeForgotPassword)
	require.NoError(t, err, "the reset request is stored under the account's stored address")
	link, err = url.Parse(utils.GetForgotPasswordURL(vr.Token, vr.RedirectURI))
	require.NoError(t, err)
	lowerPw := "LowerCase@789"
	_, err = ts.GraphQLProvider.ResetPassword(ctx, &model.ResetPasswordRequest{
		Token: refs.NewStringRef(link.Query().Get("token")), Password: lowerPw, ConfirmPassword: lowerPw,
	})
	require.NoError(t, err, "the reset link requested in lower case must work")
	for _, variant := range []string{stored, lower, strings.ToUpper(stored)} {
		v := variant
		login, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &v, Password: lowerPw})
		require.NoError(t, err, "login as %q after the reset", v)
		require.NotNil(t, login)
		assert.Equal(t, userID, login.User.ID)
	}
}

// TestOwnEmailInAnotherCaseIsNotAChange: resubmitting one's own address in a
// different letter case through update_profile or the admin _update_user is
// not an email change and must not be refused as "already exists"; changing to
// another account's address in a different case still is.
func TestOwnEmailInAnotherCaseIsNotAChange(t *testing.T) {
	cfg := getTestConfig()
	ts := initTestSetup(t, cfg)
	req, ctx := createContext(ts)
	pw := "Password@123"

	signup := func(prefix string) (string, *model.AuthResponse) {
		email := prefix + "_" + uuid.NewString()[:8] + "@authorizer.dev"
		res, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: pw, ConfirmPassword: pw})
		require.NoError(t, err)
		require.NotNil(t, res.User)
		return email, res
	}
	email, _ := signup("owncase")
	otherEmail, other := signup("owncase_other")

	login, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &email, Password: pw})
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+refs.StringValue(login.AccessToken))

	t.Run("update_profile", func(t *testing.T) {
		_, err := ts.GraphQLProvider.UpdateProfile(ctx, &model.UpdateProfileRequest{
			Email:    refs.NewStringRef(strings.ToUpper(email)),
			Nickname: refs.NewStringRef("same-mailbox"),
		})
		require.NoError(t, err, "own address in another case is not a change")
		u, err := ts.StorageProvider.GetUserByEmail(ctx, email)
		require.NoError(t, err)
		assert.Equal(t, email, refs.StringValue(u.Email))
		assert.Equal(t, "same-mailbox", refs.StringValue(u.Nickname))

		_, err = ts.GraphQLProvider.UpdateProfile(ctx, &model.UpdateProfileRequest{Email: refs.NewStringRef(strings.ToUpper(otherEmail))})
		require.Error(t, err, "another account's address in another case is taken")
	})

	t.Run("admin update_user", func(t *testing.T) {
		h, err := newAdminSessionToken(ts)
		require.NoError(t, err)
		req.Header.Set("Authorization", "")
		req.Header.Set("Cookie", constants.AdminCookieName+"="+h)

		u, err := ts.StorageProvider.GetUserByEmail(ctx, email)
		require.NoError(t, err)
		_, err = ts.GraphQLProvider.UpdateUser(ctx, &model.UpdateUserRequest{ID: u.ID, Email: refs.NewStringRef(strings.ToUpper(email))})
		require.NoError(t, err, "own address in another case is not a change")
		got, err := ts.StorageProvider.GetUserByID(ctx, u.ID)
		require.NoError(t, err)
		assert.Equal(t, email, refs.StringValue(got.Email))
		assert.NotNil(t, got.EmailVerifiedAt, "a non-change must not reset verification")

		_, err = ts.GraphQLProvider.UpdateUser(ctx, &model.UpdateUserRequest{ID: other.User.ID, Email: refs.NewStringRef(strings.ToUpper(email))})
		require.Error(t, err, "another account's address in another case is taken")
	})
}

// TestCaseVariantOnlyLegacyAddressIsRefused: an address an older release
// stored only as case variants (two accounts, neither lower-case, so the
// upgrade cannot normalise either) still cannot be taken by a signup, a
// profile email change or an admin email change, and each is refused with the
// service's usual conflict answer rather than an internal error.
func TestCaseVariantOnlyLegacyAddressIsRefused(t *testing.T) {
	cfg := getTestConfig()
	ts := initTestSetup(t, cfg)
	req, ctx := createContext(ts)
	pw := "Password@123"

	local := "variants_" + uuid.NewString()[:8]
	lower := local + "@authorizer.dev"
	stored := map[string]string{} // user id -> address as an older release stored it
	for i, form := range []string{"V" + local[1:] + "@Authorizer.dev", strings.ToUpper(lower)} {
		e := "placeholder" + uuid.NewString()[:8] + "@authorizer.dev"
		res, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &e, Password: pw, ConfirmPassword: pw})
		require.NoError(t, err, "seed %d", i)
		stored[res.User.ID] = form
	}
	db, err := gorm.Open(sqlitedialect.Open(cfg.DatabaseURL+"?_pragma=busy_timeout(5000)"), &gorm.Config{})
	require.NoError(t, err)
	// An older release's database: no case-insensitive unique index, so it
	// can hold both variants. (The restart below cannot build the index over
	// them and keeps running without it.)
	require.NoError(t, db.Exec("DROP INDEX IF EXISTS uq_authorizer_users_email_ci").Error)
	for id, form := range stored {
		require.NoError(t, db.Exec("UPDATE authorizer_users SET email = ? WHERE id = ?", form, id).Error)
	}
	require.NoError(t, db.Exec("DELETE FROM authorizer_session_tokens WHERE user_id LIKE ?", "__authorizer_migration__%").Error)
	if sqlDB, err := db.DB(); err == nil {
		_ = sqlDB.Close()
	}
	restarted, err := storage.New(cfg, &storage.Dependencies{Log: ts.Logger})
	require.NoError(t, err)
	// The normalisation runs in the background; wait for its first pass.
	require.NoError(t, storage.WaitForUserIdentifierMigration(ctx, restarted))
	_ = restarted.Close()
	for id, form := range stored {
		u, err := ts.StorageProvider.GetUserByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, form, refs.StringValue(u.Email), "colliding rows are left as stored")
	}

	for _, variant := range []string{lower, "vAr" + local[3:] + "@AUTHORIZER.dev"} {
		v := variant
		_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &v, Password: pw, ConfirmPassword: pw})
		require.Error(t, err, "signup of %q", v)
		assert.Contains(t, err.Error(), "signup failed", "refused like any taken address, not as an internal error")
	}

	otherEmail := "variants_other_" + uuid.NewString()[:8] + "@authorizer.dev"
	other, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &otherEmail, Password: pw, ConfirmPassword: pw})
	require.NoError(t, err)
	login, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &otherEmail, Password: pw})
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+refs.StringValue(login.AccessToken))
	_, err = ts.GraphQLProvider.UpdateProfile(ctx, &model.UpdateProfileRequest{Email: refs.NewStringRef(lower)})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists")

	h, err := newAdminSessionToken(ts)
	require.NoError(t, err)
	req.Header.Set("Authorization", "")
	req.Header.Set("Cookie", constants.AdminCookieName+"="+h)
	_, err = ts.GraphQLProvider.UpdateUser(ctx, &model.UpdateUserRequest{ID: other.User.ID, Email: refs.NewStringRef(strings.ToUpper(lower))})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists")
}
