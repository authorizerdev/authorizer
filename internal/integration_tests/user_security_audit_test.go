package integration_tests

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/asyncutil"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// userRows returns the metadata of every audit row userID caused, by action.
func userRows(t *testing.T, ts *testSetup, userID string) map[string][]map[string]string {
	t.Helper()
	// Audit writes are detached; wait for the ones already started.
	asyncutil.Wait(zerolog.Nop())
	logs, _, err := ts.StorageProvider.ListAuditLogs(t.Context(),
		&model.Pagination{Limit: 100, Page: 1}, map[string]interface{}{"actor_id": userID})
	require.NoError(t, err)
	rows := map[string][]map[string]string{}
	for _, l := range logs {
		meta := map[string]string{}
		if l.Metadata != "" {
			_ = json.Unmarshal([]byte(l.Metadata), &meta)
			delete(meta, "protocol") // added to every row by the audit provider
		}
		rows[l.Action] = append(rows[l.Action], meta)
	}
	return rows
}

func TestUserSecurityEventsAreAudited(t *testing.T) {
	const password = "Password@123"
	cfg := getTestConfig()
	cfg.EnableMFA = true
	cfg.EnableTOTPLogin = true
	ts := initTestSetup(t, cfg)
	req, ctx := createContext(ts)

	newUser := func(t *testing.T) (*schemas.User, string) {
		t.Helper()
		email := "sec_audit_" + uuid.NewString() + "@authorizer.dev"
		hash, err := crypto.EncryptPassword(password)
		require.NoError(t, err)
		now := time.Now().Unix()
		user, err := ts.StorageProvider.AddUser(ctx, &schemas.User{
			Email: &email, Password: &hash, EmailVerifiedAt: &now,
			SignupMethods: constants.AuthRecipeMethodBasicAuth, Roles: "user",
		})
		require.NoError(t, err)
		return user, email
	}
	arm := func(t *testing.T, userID string) {
		t.Helper()
		session := uuid.NewString()
		require.NoError(t, ts.MemoryStoreProvider.SetMfaSession(userID, session,
			constants.MFASessionPurposeVerified, time.Now().Add(5*time.Minute).Unix()))
		req.Header.Set("Cookie", fmt.Sprintf("%s=%s", constants.MfaCookieName+"_session", session))
	}
	verify := func(email, code string, isTotp bool) error {
		_, err := ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Email: &email, Otp: code, IsTotp: &isTotp})
		return err
	}
	login := func(email, pw string) error {
		_, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &email, Password: pw})
		return err
	}

	t.Run("a TOTP login is a login, not an email verification", func(t *testing.T) {
		user, email := newUser(t)
		enrollment, err := ts.AuthenticatorProvider.Generate(ctx, user.ID)
		require.NoError(t, err)
		arm(t, user.ID)
		require.Error(t, verify(email, "000000", true))
		code, err := totp.GenerateCode(enrollment.Secret, time.Now())
		require.NoError(t, err)
		require.NoError(t, verify(email, code, true))

		rows := userRows(t, ts, user.ID)
		assert.Equal(t, []map[string]string{{"factor": "totp", "reason": "invalid_code"}}, rows[constants.AuditOTPFailedEvent])
		assert.Equal(t, []map[string]string{{"factor": "totp"}}, rows[constants.AuditLoginSuccessEvent])
		assert.Empty(t, rows[constants.AuditEmailVerifiedEvent])
	})

	t.Run("locked code checks leave one lockout row", func(t *testing.T) {
		user, email := newUser(t)
		_, err := ts.AuthenticatorProvider.Generate(ctx, user.ID)
		require.NoError(t, err)
		arm(t, user.ID)
		for range 8 {
			require.Error(t, verify(email, "000000", true))
		}
		rows := userRows(t, ts, user.ID)
		assert.Len(t, rows[constants.AuditOTPFailedEvent], 5)
		assert.Equal(t, []map[string]string{{"factor": "totp"}}, rows[constants.AuditOTPLockedEvent])
	})

	t.Run("an emailed code that first verifies the address is both", func(t *testing.T) {
		user, email := newUser(t)
		user.EmailVerifiedAt = nil
		_, err := ts.StorageProvider.UpdateUser(ctx, user)
		require.NoError(t, err)
		_, err = ts.StorageProvider.UpsertOTP(ctx, &schemas.OTP{
			Email: email, Otp: crypto.HashOTP("ABC234", cfg.EncryptionKey), ExpiresAt: time.Now().Add(time.Minute).Unix(),
		})
		require.NoError(t, err)
		arm(t, user.ID)
		require.Error(t, verify(email, "WRONG2", false))
		require.NoError(t, verify(email, "ABC234", false))

		rows := userRows(t, ts, user.ID)
		assert.Equal(t, []map[string]string{{"factor": "email_otp", "reason": "invalid_code"}}, rows[constants.AuditOTPFailedEvent])
		assert.Len(t, rows[constants.AuditEmailVerifiedEvent], 1)
		assert.Equal(t, []map[string]string{{"factor": "email_otp"}}, rows[constants.AuditLoginSuccessEvent])
	})

	t.Run("password failures say why and lock once", func(t *testing.T) {
		user, email := newUser(t)
		for range 40 {
			require.Error(t, login(email, "Wrong@12345"))
		}
		rows := userRows(t, ts, user.ID)
		require.NotEmpty(t, rows[constants.AuditLoginFailedEvent])
		assert.Equal(t, map[string]string{"login_method": "basic_auth", "reason": "bad_password"}, rows[constants.AuditLoginFailedEvent][0])
		assert.Len(t, rows[constants.AuditLoginLockedEvent], 1)
	})

	t.Run("refused logins of revoked and MFA-locked accounts", func(t *testing.T) {
		now := time.Now().Unix()
		revoked, revokedEmail := newUser(t)
		revoked.RevokedTimestamp = &now
		_, err := ts.StorageProvider.UpdateUser(ctx, revoked)
		require.NoError(t, err)
		require.Error(t, login(revokedEmail, password))
		assert.Equal(t, []map[string]string{{"login_method": "basic_auth", "reason": "account_revoked"}},
			userRows(t, ts, revoked.ID)[constants.AuditLoginFailedEvent])

		locked, lockedEmail := newUser(t)
		locked.MFALockedAt = &now
		_, err = ts.StorageProvider.UpdateUser(ctx, locked)
		require.NoError(t, err)
		require.Error(t, login(lockedEmail, password))
		assert.Equal(t, []map[string]string{{"login_method": "basic_auth", "reason": "mfa_locked"}},
			userRows(t, ts, locked.ID)[constants.AuditLoginFailedEvent])
	})

	t.Run("skipping MFA setup is recorded with the login it completes", func(t *testing.T) {
		user, email := newUser(t)
		user.IsMultiFactorAuthEnabled = refs.NewBoolRef(true)
		_, err := ts.StorageProvider.UpdateUser(ctx, user)
		require.NoError(t, err)
		arm(t, user.ID)
		_, err = ts.GraphQLProvider.SkipMFASetup(ctx, &model.SkipMfaSetupRequest{Email: &email})
		require.NoError(t, err)
		rows := userRows(t, ts, user.ID)
		assert.Len(t, rows[constants.AuditMFASetupSkippedEvent], 1)
		assert.Equal(t, []map[string]string{{"factor": "skipped"}}, rows[constants.AuditLoginSuccessEvent])
	})
}

// A magic link followed by a user whose address is already verified is a login
// only; the first one is a verification too. Both link endpoints must agree.
func TestMagicLinkLoginAudit(t *testing.T) {
	ts := initTestSetup(t, magicLinkTestConfig())
	_, ctx := createContext(ts)
	router := magicLinkRouter(ts)
	redirect := magicLinkCallback

	email := "magic_audit_" + uuid.NewString() + "@authorizer.dev"
	follow := func(t *testing.T, overHTTP bool) {
		t.Helper()
		_, err := ts.GraphQLProvider.MagicLinkLogin(ctx, &model.MagicLinkLoginRequest{Email: email, RedirectURI: &redirect})
		require.NoError(t, err)
		vreq, err := ts.StorageProvider.GetVerificationRequestByEmail(ctx, email, constants.VerificationTypeMagicLinkLogin)
		require.NoError(t, err)
		if !overHTTP {
			_, err = ts.GraphQLProvider.VerifyEmail(ctx, &model.VerifyEmailRequest{Token: vreq.Token})
			require.NoError(t, err)
			return
		}
		w := serveGET(ts, router, "/verify_email?token="+url.QueryEscape(vreq.Token))
		require.Equal(t, http.StatusTemporaryRedirect, w.Code, w.Body.String())
	}
	follow(t, false)
	user, err := ts.StorageProvider.GetUserByEmail(ctx, email)
	require.NoError(t, err)
	rows := userRows(t, ts, user.ID)
	assert.Len(t, rows[constants.AuditEmailVerifiedEvent], 1)
	assert.Len(t, rows[constants.AuditLoginSuccessEvent], 1)

	follow(t, false)
	follow(t, true)
	rows = userRows(t, ts, user.ID)
	assert.Len(t, rows[constants.AuditEmailVerifiedEvent], 1, "a returning login verifies nothing")
	require.Len(t, rows[constants.AuditLoginSuccessEvent], 3)
	for _, m := range rows[constants.AuditLoginSuccessEvent] {
		assert.Equal(t, constants.AuthRecipeMethodMagicLinkLogin, m["login_method"])
	}
}
