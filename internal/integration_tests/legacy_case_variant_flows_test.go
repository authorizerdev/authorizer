package integration_tests

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/db/sql/sqlitedialect"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// emailFlowConfig enables every email-driven flow these tests exercise. The
// SMTP host is unreachable on purpose: sends run in the background and their
// failure does not affect the response.
func emailFlowConfig() *config.Config {
	cfg := getTestConfig()
	cfg.EnableMagicLinkLogin = true
	cfg.EnableEmailVerification = true
	cfg.IsEmailServiceEnabled = true
	cfg.EnableEmailOTP = true
	cfg.EnableMFA = true
	cfg.SMTPHost = "localhost"
	cfg.SMTPPort = 1025
	cfg.SMTPSenderEmail = "test@authorizer.dev"
	cfg.SMTPSenderName = "Test"
	cfg.SMTPLocalName = "Test"
	cfg.SMTPSkipTLSVerification = true
	return cfg
}

// seedCaseVariantLegacyPair stores two accounts the way an older release could
// have: two case variants of one address and no lower-case row. The startup
// migration cannot normalise either without a collision, so both stay exactly
// as stored. Returns user id -> stored address.
func seedCaseVariantLegacyPair(t *testing.T, ts *testSetup, cfg *config.Config) (lower string, stored map[string]string) {
	t.Helper()
	_, ctx := createContext(ts)
	local := "legacyflow_" + uuid.NewString()[:8]
	lower = local + "@authorizer.dev"
	stored = map[string]string{}
	for i, form := range []string{"L" + local[1:] + "@Authorizer.dev", strings.ToUpper(lower)} {
		u, err := ts.StorageProvider.AddUser(ctx, &schemas.User{
			Email:         refs.NewStringRef("placeholder" + uuid.NewString()[:8] + "@authorizer.dev"),
			SignupMethods: constants.AuthRecipeMethodBasicAuth,
			Roles:         "user",
		})
		require.NoError(t, err, "seed %d", i)
		stored[u.ID] = form
	}
	db, err := gorm.Open(sqlitedialect.Open(cfg.DatabaseURL+"?_pragma=busy_timeout(5000)"), &gorm.Config{})
	require.NoError(t, err)
	// An older release's database: no case-insensitive unique index, so it
	// can hold both variants.
	require.NoError(t, db.Exec("DROP INDEX IF EXISTS uq_authorizer_users_email_ci").Error)
	for id, form := range stored {
		require.NoError(t, db.Exec("UPDATE authorizer_users SET email = ?, email_verified_at = NULL WHERE id = ?", form, id).Error)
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
		require.Equal(t, form, refs.StringValue(u.Email), "colliding legacy rows stay as stored")
	}
	return lower, stored
}

// TestMagicLinkLoginForCaseVariantLegacyAccount: a legacy account whose
// address could not be normalised must get its magic link when the address is
// typed exactly as stored. Lower-casing the input first found no account, fell
// into the signup branch, had the new account refused by storage, and then
// dereferenced the nil user.
func TestMagicLinkLoginForCaseVariantLegacyAccount(t *testing.T) {
	cfg := emailFlowConfig()
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)
	lower, stored := seedCaseVariantLegacyPair(t, ts, cfg)

	for id, form := range stored {
		res, err := ts.GraphQLProvider.MagicLinkLogin(ctx, &model.MagicLinkLoginRequest{Email: form})
		require.NoError(t, err, "magic link for %q", form)
		require.NotNil(t, res)
		vr, err := ts.StorageProvider.GetVerificationRequestByEmail(ctx, form, constants.VerificationTypeMagicLinkLogin)
		require.NoError(t, err, "a magic link must be issued to %q", form)
		assert.Equal(t, form, vr.Email, "the request is keyed by the account's stored address")
		_, err = ts.StorageProvider.GetUserByID(ctx, id)
		require.NoError(t, err)
	}

	// The lower-case form matches neither account exactly. Storage refuses to
	// create a third account for it; the caller gets the same generic answer as
	// any other address, never an error or a crash.
	res, err := ts.GraphQLProvider.MagicLinkLogin(ctx, &model.MagicLinkLoginRequest{Email: lower})
	require.NoError(t, err)
	require.NotNil(t, res)
	_, err = ts.StorageProvider.GetUserByEmail(ctx, lower)
	if err == nil {
		u, _ := ts.StorageProvider.GetUserByEmail(ctx, lower)
		_, known := stored[u.ID]
		assert.True(t, known, "no new account may be created for a case variant of a legacy address")
	}
}

// TestConcurrentMagicLinkSignupCreatesOneAccount: parallel magic-link
// requests for a new address race to create it. Storage lets exactly one win;
// the losers must answer normally instead of crashing on the refused create.
func TestConcurrentMagicLinkSignupCreatesOneAccount(t *testing.T) {
	rec := newEventRecorder(t)
	cfg := emailFlowConfig()
	cfg.Env = constants.E2EEnv // lets webhook delivery reach the loopback recorder
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)
	h, err := newAdminSessionToken(ts)
	require.NoError(t, err)
	ts.GinContext.Request.Header.Set("Cookie", constants.AdminCookieName+"="+h)
	desc := "user.created recorder"
	_, err = ts.GraphQLProvider.AddWebhook(ctx, &model.AddWebhookRequest{
		EventName: constants.UserCreatedWebhookEvent, Endpoint: rec.srv.URL, Enabled: true, EventDescription: &desc,
	})
	require.NoError(t, err)
	ts.GinContext.Request.Header.Del("Cookie")
	email := "magic_race_" + uuid.NewString()[:8] + "@authorizer.dev"

	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					errs[i] = assert.AnError
					t.Errorf("magic link request %d panicked: %v", i, r)
				}
			}()
			_, errs[i] = ts.GraphQLProvider.MagicLinkLogin(ctx, &model.MagicLinkLoginRequest{Email: email})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		assert.NoError(t, err, "request %d", i)
	}
	u, err := ts.StorageProvider.GetUserByEmail(ctx, email)
	require.NoError(t, err)
	db, err := gorm.Open(sqlitedialect.Open(cfg.DatabaseURL+"?_pragma=busy_timeout(5000)"), &gorm.Config{})
	require.NoError(t, err)
	var count int64
	require.NoError(t, db.Raw("SELECT COUNT(*) FROM authorizer_users WHERE lower(email) = ?", email).Scan(&count).Error)
	if sqlDB, err := db.DB(); err == nil {
		_ = sqlDB.Close()
	}
	assert.Equal(t, int64(1), count, "exactly one account for %s (got id %s)", email, u.ID)

	// Only the request that created the account may announce it. A refused
	// create used to carry on with the unsaved user and emit user.created for
	// an account that does not exist.
	require.Positive(t, rec.countOf(constants.UserCreatedWebhookEvent))
	time.Sleep(1500 * time.Millisecond) // let any further deliveries land
	assert.Equal(t, 1, rec.countOf(constants.UserCreatedWebhookEvent), "user.created exactly once")
}

// TestResendVerifyEmailForCaseVariantLegacyAccount: an unverified legacy
// account whose address could not be normalised must be able to ask for a
// new verification link by typing its address exactly as stored.
func TestResendVerifyEmailForCaseVariantLegacyAccount(t *testing.T) {
	cfg := emailFlowConfig()
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)
	_, stored := seedCaseVariantLegacyPair(t, ts, cfg)

	for _, form := range stored {
		_, err := ts.GraphQLProvider.ResendVerifyEmail(ctx, &model.ResendVerifyEmailRequest{
			Email:      form,
			Identifier: constants.VerificationTypeBasicAuthSignup,
		})
		require.NoError(t, err)
		vr, err := ts.StorageProvider.GetVerificationRequestByEmail(ctx, form, constants.VerificationTypeBasicAuthSignup)
		require.NoError(t, err, "a verification link must be issued to %q", form)
		assert.Equal(t, form, vr.Email)
	}
}

// TestResendOTPForCaseVariantLegacyAccount: a legacy account whose address
// could not be normalised has its OTP stored under that exact address; a
// resend requested with that address must find the account and the OTP.
func TestResendOTPForCaseVariantLegacyAccount(t *testing.T) {
	cfg := emailFlowConfig()
	ts := initTestSetup(t, cfg)
	_, stored := seedCaseVariantLegacyPair(t, ts, cfg)
	req, ctx := createContext(ts)

	for id, form := range stored {
		u, err := ts.StorageProvider.GetUserByID(ctx, id)
		require.NoError(t, err)
		u.IsMultiFactorAuthEnabled = refs.NewBoolRef(true)
		_, err = ts.StorageProvider.UpdateUser(ctx, u)
		require.NoError(t, err)
		old := crypto.HashOTP("111111", cfg.JWTSecret)
		_, err = ts.StorageProvider.UpsertOTP(ctx, &schemas.OTP{
			Email:     form,
			Otp:       old,
			ExpiresAt: time.Now().Add(5 * time.Minute).Unix(),
		})
		require.NoError(t, err)

		armMFASessionFor(t, ts, req, id, constants.MFASessionPurposeVerified)
		res, err := ts.GraphQLProvider.ResendOTP(ctx, &model.ResendOTPRequest{Email: refs.NewStringRef(form)})
		require.NoError(t, err, "resend for %q", form)
		require.NotNil(t, res)
		row, err := ts.StorageProvider.GetOTPByEmail(ctx, form)
		require.NoError(t, err)
		assert.Equal(t, form, row.Email)
		assert.NotEqual(t, old, row.Otp, "a fresh code must replace the old one for %q", form)
	}
}

// TestInviteMembersSkipsCaseVariantLegacyAddress: inviting an address held
// only by legacy case-variant accounts must skip it like any existing address,
// not fail the whole invite with an internal error, and must still invite the
// other addresses in the same request.
func TestInviteMembersSkipsCaseVariantLegacyAddress(t *testing.T) {
	cfg := emailFlowConfig()
	ts := initTestSetup(t, cfg)
	lower, stored := seedCaseVariantLegacyPair(t, ts, cfg)
	req, ctx := createContext(ts)
	fresh := "invite_fresh_" + uuid.NewString()[:8] + "@authorizer.dev"

	h, err := newAdminSessionToken(ts)
	require.NoError(t, err)
	req.Header.Set("Cookie", constants.AdminCookieName+"="+h)
	res, err := ts.GraphQLProvider.InviteMembers(ctx, &model.InviteMemberRequest{
		Emails:      []string{lower, fresh},
		RedirectURI: refs.NewStringRef("http://localhost:3000/"),
	})
	require.NoError(t, err, "a held address is skipped, not an internal error")
	require.NotNil(t, res)
	invited := map[string]bool{}
	for _, u := range res.Users {
		invited[strings.ToLower(refs.StringValue(u.Email))] = true
		_, legacy := stored[u.ID]
		assert.False(t, legacy, "a legacy account must not be returned as newly invited")
	}
	assert.True(t, invited[fresh], "the other address in the request is still invited")
	assert.False(t, invited[lower], "the held address is not invited again")
}

// TestLegacyMixedCaseUserVerifiesOTPTypedInAnotherCase: an unverified account
// an older release stored in mixed case logs in and proves the emailed code
// while typing its address in lower case. The startup migration claims the
// address but never rewrites the row, so the login and the code check must
// carry on with the address the account stores: the code is kept under it.
func TestLegacyMixedCaseUserVerifiesOTPTypedInAnotherCase(t *testing.T) {
	cfg := getTestConfig()
	cfg.IsEmailServiceEnabled = true
	ts := initTestSetup(t, cfg)
	req, ctx := createContext(ts)
	const pw, knownOTP = "Password@123", "246810"

	local := "legacyotp_" + uuid.NewString()[:8]
	lower := local + "@authorizer.dev"
	stored := "L" + local[1:] + "@Authorizer.dev"
	hash, err := crypto.EncryptPassword(pw)
	require.NoError(t, err)
	u, err := ts.StorageProvider.AddUser(ctx, &schemas.User{
		Email: refs.NewStringRef(lower), Password: &hash,
		SignupMethods: constants.AuthRecipeMethodBasicAuth, Roles: "user",
	})
	require.NoError(t, err)

	// What 2.5.2 stored, and a database that has never run the migration.
	db, err := gorm.Open(sqlitedialect.Open(cfg.DatabaseURL+"?_pragma=busy_timeout(5000)"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec("UPDATE authorizer_users SET email = ? WHERE id = ?", stored, u.ID).Error)
	require.NoError(t, db.Exec("DELETE FROM authorizer_session_tokens WHERE user_id LIKE ?", "__authorizer_migration__%").Error)
	require.NoError(t, db.Exec("DELETE FROM authorizer_session_tokens WHERE user_id LIKE ?", "__authorizer_identity__%").Error)
	if sqlDB, err := db.DB(); err == nil {
		_ = sqlDB.Close()
	}
	restarted, err := storage.New(cfg, &storage.Dependencies{Log: ts.Logger})
	require.NoError(t, err)
	require.NoError(t, storage.WaitForUserIdentifierMigration(ctx, restarted))
	_ = restarted.Close()

	loginRes, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: refs.NewStringRef(lower), Password: pw})
	require.NoError(t, err)
	require.True(t, refs.BoolValue(loginRes.ShouldShowEmailOtpScreen), "an unverified account is sent a code")

	// Replace the emailed code with a known one, under the address the
	// account stores (where the login put it).
	_, err = ts.StorageProvider.UpsertOTP(ctx, &schemas.OTP{
		Email: stored, Otp: crypto.HashOTP(knownOTP, cfg.JWTSecret), ExpiresAt: time.Now().Add(5 * time.Minute).Unix(),
	})
	require.NoError(t, err)
	req.Header.Set("Cookie", constants.MfaCookieName+"_session="+latestMfaSessionCookie(ts))
	res, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Email: refs.NewStringRef(lower), Otp: knownOTP})
	require.NoError(t, err, "the code must verify when the address is typed in another case")
	require.NotNil(t, res.AccessToken)
}

// TestLegacyMixedCaseUserPendingVerificationTypedInAnotherCase: while an
// unverified legacy account (stored in mixed case) still has a pending signup
// verification, a login typed in lower case is refused exactly as one typed
// as stored, instead of skipping past the pending request.
func TestLegacyMixedCaseUserPendingVerificationTypedInAnotherCase(t *testing.T) {
	cfg := getTestConfig()
	cfg.IsEmailServiceEnabled = true
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)
	const pw = "Password@123"

	local := "legacypending_" + uuid.NewString()[:8]
	lower := local + "@authorizer.dev"
	stored := "L" + local[1:] + "@Authorizer.dev"
	hash, err := crypto.EncryptPassword(pw)
	require.NoError(t, err)
	u, err := ts.StorageProvider.AddUser(ctx, &schemas.User{
		Email: refs.NewStringRef(lower), Password: &hash,
		SignupMethods: constants.AuthRecipeMethodBasicAuth, Roles: "user",
	})
	require.NoError(t, err)
	db, err := gorm.Open(sqlitedialect.Open(cfg.DatabaseURL+"?_pragma=busy_timeout(5000)"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec("UPDATE authorizer_users SET email = ? WHERE id = ?", stored, u.ID).Error)
	require.NoError(t, db.Exec("DELETE FROM authorizer_session_tokens WHERE user_id LIKE ?", "__authorizer_migration__%").Error)
	require.NoError(t, db.Exec("DELETE FROM authorizer_session_tokens WHERE user_id LIKE ?", "__authorizer_identity__%").Error)
	if sqlDB, err := db.DB(); err == nil {
		_ = sqlDB.Close()
	}
	restarted, err := storage.New(cfg, &storage.Dependencies{Log: ts.Logger})
	require.NoError(t, err)
	require.NoError(t, storage.WaitForUserIdentifierMigration(ctx, restarted))
	_ = restarted.Close()

	// The signup verification 2.5.2 stored under the address as typed then.
	_, err = ts.StorageProvider.AddVerificationRequest(ctx, &schemas.VerificationRequest{
		Token: "pending-" + uuid.NewString(), Identifier: constants.VerificationTypeBasicAuthSignup,
		ExpiresAt: time.Now().Add(time.Hour).Unix(), Email: stored, Nonce: "n",
	})
	require.NoError(t, err)

	for _, typed := range []string{stored, lower} {
		res, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: refs.NewStringRef(typed), Password: pw})
		require.Error(t, err, "login typed %q while verification is pending", typed)
		assert.Nil(t, res)
	}
}
