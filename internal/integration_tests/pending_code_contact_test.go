package integration_tests

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/events"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/service"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// TestResetPasswordByPhoneNeedsTheTextedCode: the pending code of an account is
// one row, so a login challenged by mail replaces the texted reset code. The
// mailed one must not complete the reset, which marks the phone verified.
func TestResetPasswordByPhoneNeedsTheTextedCode(t *testing.T) {
	ts := initTestSetup(t, unverifiedLoginTestConfig())
	req, ctx := createContext(ts)
	u := newOTPPolicyUser(t, ts, ctx, func(u *schemas.User) {
		emailVerified(u)
		u.SignupMethods = constants.AuthRecipeMethodBasicAuth
	}).enrol(t, ts, ctx, emailOTPMethod)
	// u.phone belongs to somebody else and was never verified.
	require.Nil(t, u.PhoneNumberVerifiedAt)
	_, err := ts.GraphQLProvider.ForgotPassword(ctx, &model.ForgotPasswordRequest{PhoneNumber: &u.phone})
	require.NoError(t, err)
	reset := latestMfaSessionCookie(ts)
	skip := sentMailCount(ts)
	_, err = ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &u.email, Password: otpPolicyPassword})
	require.NoError(t, err)
	code := mailedOTP(t, ts, u.email, skip)
	setMfaCookie(req, reset)
	_, err = ts.GraphQLProvider.ResetPassword(ctx, &model.ResetPasswordRequest{Otp: &code, PhoneNumber: &u.phone, Password: otpOwnerNewPassword, ConfirmPassword: otpOwnerNewPassword})
	requireServiceErrorKind(t, err, service.KindInvalidArgument, "invalid otp")
	after, err := ts.StorageProvider.GetUserByID(ctx, u.ID)
	require.NoError(t, err)
	require.Nil(t, after.PhoneNumberVerifiedAt, "a mailed code proves no phone number")
}

type recordedEvents struct {
	events.Provider
	mu   sync.Mutex
	seen []string
}

func (e *recordedEvents) RegisterEvent(ctx context.Context, name, method string, u *schemas.User) error {
	e.mu.Lock()
	e.seen = append(e.seen, name)
	e.mu.Unlock()
	return e.Provider.RegisterEvent(ctx, name, method, u)
}

// TestSettingsFactorSetupIsNoSignup: confirming an SMS factor in settings proves
// the phone number for the first time, but the account is not new.
func TestSettingsFactorSetupIsNoSignup(t *testing.T) {
	rec := &recordedEvents{}
	ts := withServiceDeps(t, func(d *service.Dependencies) { rec.Provider = d.EventsProvider; d.EventsProvider = rec },
		func() *testSetup { return initTestSetup(t, unverifiedLoginTestConfig()) })
	req, ctx := createContext(ts)
	u := newOTPPolicyUser(t, ts, ctx, emailVerified)
	_, err := ts.StorageProvider.AddAuthenticator(ctx, &schemas.Authenticator{UserID: u.ID, Method: smsOTPMethod})
	require.NoError(t, err)
	armMFASessionFor(t, ts, req, u.ID, setupPurpose(smsOTPMethod))
	u.seedCode(t, ts, ctx, smsOTPMethod)
	_, err = ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Otp: otpPolicyCode})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return slices.Contains(rec.seen, constants.UserLoginWebhookEvent)
	}, 5*time.Second, 25*time.Millisecond)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	require.NotContains(t, rec.seen, constants.UserSignUpWebhookEvent)
}

// TestFailedSMSCodeIsAuditedAsSMS: the factor in the audit log is the one the
// code was sent to, not the identifier typed at login.
func TestFailedSMSCodeIsAuditedAsSMS(t *testing.T) {
	ts := initTestSetup(t, unverifiedLoginTestConfig())
	req, ctx := createContext(ts)
	u := newOTPPolicyUser(t, ts, ctx, emailVerified).enrol(t, ts, ctx, smsOTPMethod)
	_, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &u.email, Password: otpPolicyPassword})
	require.NoError(t, err)
	adoptMFASession(t, ts, req, u.ID)
	_, err = ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{Email: &u.email, Otp: "WRONG1"})
	require.Error(t, err)
	var rows []map[string]string
	require.Eventually(t, func() bool {
		rows = userRows(t, ts, u.ID)[constants.AuditOTPFailedEvent]
		return len(rows) > 0
	}, 5*time.Second, 25*time.Millisecond)
	require.Equal(t, "sms_otp", rows[0]["factor"])
}

// TestResendReachesSMSFactorOfEmailLogin: an email login waiting for its SMS
// code can ask for a new one.
func TestResendReachesSMSFactorOfEmailLogin(t *testing.T) {
	for name, tweak := range map[string]func(*config.Config, *schemas.User){
		"no email service": func(c *config.Config, _ *schemas.User) { c.IsEmailServiceEnabled = false },
		"both contacts verified, MFA flag unset": func(_ *config.Config, u *schemas.User) {
			u.PhoneNumberVerifiedAt = refs.NewInt64Ref(time.Now().Unix())
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := unverifiedLoginTestConfig()
			ts := initTestSetup(t, cfg)
			req, ctx := createContext(ts)
			u := newOTPPolicyUser(t, ts, ctx, func(u *schemas.User) { emailVerified(u); tweak(cfg, u) }).enrol(t, ts, ctx, smsOTPMethod)
			login, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &u.email, Password: otpPolicyPassword})
			require.NoError(t, err)
			require.True(t, refs.BoolValue(login.ShouldShowMobileOtpScreen))
			adoptMFASession(t, ts, req, u.ID)
			_, err = ts.GraphQLProvider.ResendOTP(ctx, &model.ResendOTPRequest{Email: &u.email})
			require.NoError(t, err)
			row, err := ts.StorageProvider.GetOTPByEmail(ctx, u.email)
			require.NoError(t, err)
			require.Equal(t, smsOTPMethod, crypto.OTPMethod(row.Otp))
		})
	}
}

// TestLoginCanResendAfterItsCodeExpired: the code lives one minute. The session,
// and what it carries, must outlive it, or "resend" would be of no use.
func TestLoginCanResendAfterItsCodeExpired(t *testing.T) {
	ts := initTestSetup(t, unverifiedLoginTestConfig())
	_, ctx := createContext(ts)
	u := newOTPPolicyUser(t, ts, ctx, emailVerified).enrol(t, ts, ctx, emailOTPMethod)
	_, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &u.email, Password: otpPolicyPassword})
	require.NoError(t, err)
	row, err := ts.StorageProvider.GetOTPByEmail(ctx, u.email)
	require.NoError(t, err)
	require.LessOrEqual(t, row.ExpiresAt, time.Now().Add(time.Minute).Unix())
	cookies := ts.GinContext.Writer.Header().Values("Set-Cookie")
	require.NotEmpty(t, cookies)
	require.Contains(t, cookies[len(cookies)-1], "Max-Age=")
	var maxAge int
	for _, c := range (&http.Response{Header: http.Header{"Set-Cookie": cookies}}).Cookies() {
		if c.Name == constants.MfaCookieName+"_session" {
			maxAge = c.MaxAge
		}
	}
	require.Greater(t, maxAge, 4*60)
}

// revocationOrder runs onRevoke whenever all sessions of a user are deleted.
type revocationOrder struct {
	memory_store.Provider
	onRevoke func(userID string)
}

func (r *revocationOrder) DeleteAllUserSessions(userID string) error {
	r.onRevoke(userID)
	return r.Provider.DeleteAllUserSessions(userID)
}

// TestAdminUserUpdateEndsSessions: _update_user ends the sessions of a user
// whose email, phone number or roles it changed, after the change is stored (a
// sign-in in between would survive with the old values) and before it answers.
func TestAdminUserUpdateEndsSessions(t *testing.T) {
	order := &revocationOrder{}
	ts := withServiceDeps(t, func(d *service.Dependencies) { order.Provider = d.MemoryStoreProvider; d.MemoryStoreProvider = order },
		func() *testSetup { return initTestSetup(t, unverifiedLoginTestConfig()) })
	_, ctx := createContext(ts)
	setAdminCookie(t, ts)
	email, phone, role := "changed_"+uuid.NewString()+"@authorizer.dev", uniqueTestPhone(), "admin"
	for name, tc := range map[string]struct {
		change *model.UpdateUserRequest
		stored func(*schemas.User) bool
	}{
		"email": {&model.UpdateUserRequest{Email: &email}, func(u *schemas.User) bool { return refs.StringValue(u.Email) == email }},
		"phone": {&model.UpdateUserRequest{PhoneNumber: &phone}, func(u *schemas.User) bool { return refs.StringValue(u.PhoneNumber) == phone }},
		"roles": {&model.UpdateUserRequest{Roles: []*string{&role}}, func(u *schemas.User) bool { return u.Roles == role }},
	} {
		t.Run(name, func(t *testing.T) {
			u := newOTPPolicyUser(t, ts, ctx, emailVerified)
			var mu sync.Mutex
			var storedFirst []bool
			order.onRevoke = func(userID string) {
				row, err := ts.StorageProvider.GetUserByID(ctx, userID)
				mu.Lock()
				defer mu.Unlock()
				storedFirst = append(storedFirst, err == nil && tc.stored(row))
			}
			tc.change.ID = u.ID
			_, err := ts.GraphQLProvider.UpdateUser(ctx, tc.change)
			require.NoError(t, err)
			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, []bool{true}, storedFirst)
		})
	}
}
