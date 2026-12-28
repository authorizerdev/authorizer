package integration_tests

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// An OTP row carries an email and a phone number but no user id. These tests
// cover a row issued to one account that names an identifier another account
// holds now: it must neither authenticate that account nor block its own codes
// (GHSA-jfh2-8pm6-6xm3).

const (
	otpOwnerPassword    = "Password@123"
	otpOwnerNewPassword = "Changed@123"
)

type otpOwnership struct {
	*testSetup
	t   *testing.T
	ctx context.Context
	req *http.Request
}

func newOTPOwnership(t *testing.T, tweak func(*config.Config)) *otpOwnership {
	t.Helper()
	cfg := getTestConfig()
	cfg.EnableMFA, cfg.EnableTOTPLogin, cfg.EnableEmailOTP, cfg.EnableSMSOTP = true, true, true, true
	cfg.IsEmailServiceEnabled, cfg.IsSMSServiceEnabled = true, true
	if tweak != nil {
		tweak(cfg)
	}
	ts := initTestSetup(t, cfg)
	req, ctx := createContext(ts)
	return &otpOwnership{testSetup: ts, t: t, ctx: ctx, req: req}
}

func (o *otpOwnership) email() string { return "otp_owner_" + uuid.NewString() + "@authorizer.dev" }

func (o *otpOwnership) phone() string {
	id := uuid.New()
	digits := make([]byte, 10)
	for i := range digits {
		digits[i] = '0' + id[i]%10
	}
	return "+1" + string(digits)
}

// signUp creates an account with whichever of email and phone is non-empty.
func (o *otpOwnership) signUp(email, phone string) *schemas.User {
	o.t.Helper()
	params := &model.SignUpRequest{Password: otpOwnerPassword, ConfirmPassword: otpOwnerPassword}
	if email != "" {
		params.Email = &email
	}
	if phone != "" {
		params.PhoneNumber = &phone
	}
	_, err := o.GraphQLProvider.SignUp(o.ctx, params)
	require.NoError(o.t, err)
	var user *schemas.User
	if email != "" {
		user, err = o.StorageProvider.GetUserByEmail(o.ctx, email)
	} else {
		user, err = o.StorageProvider.GetUserByPhoneNumber(o.ctx, phone)
	}
	require.NoError(o.t, err)
	return user
}

// store writes an OTP row for (email, phone) holding the known code.
func (o *otpOwnership) store(email, phone, code string) {
	o.t.Helper()
	_, err := o.StorageProvider.UpsertOTP(o.ctx, &schemas.OTP{
		Email: email, PhoneNumber: phone,
		Otp:       crypto.HashOTP(code, o.Config.EncryptionKey),
		ExpiresAt: time.Now().Add(5 * time.Minute).Unix(),
	})
	require.NoError(o.t, err)
}

func (o *otpOwnership) useSession(session string) {
	o.req.Header.Set("Cookie", constants.MfaCookieName+"_session="+session)
}

func (o *otpOwnership) verifiedSession(userID string) {
	o.t.Helper()
	session := uuid.NewString()
	require.NoError(o.t, o.MemoryStoreProvider.SetMfaSession(userID, session, constants.MFASessionPurposeVerified, time.Now().Add(5*time.Minute).Unix()))
	o.useSession(session)
}

// resetSession arms the session forgot_password hands out.
func (o *otpOwnership) resetSession(userID string) {
	o.t.Helper()
	session := uuid.NewString()
	require.NoError(o.t, o.MemoryStoreProvider.SetMfaSession(userID, session, constants.MFASessionPurposePasswordReset, time.Now().Add(5*time.Minute).Unix()))
	o.useSession(session)
}

func (o *otpOwnership) forgotPassword(phone string) {
	o.t.Helper()
	_, err := o.GraphQLProvider.ForgotPassword(o.ctx, &model.ForgotPasswordRequest{PhoneNumber: &phone})
	require.NoError(o.t, err)
	o.useSession(latestMfaSessionCookie(o.testSetup))
}

func (o *otpOwnership) reset(phone, code string) error {
	_, err := o.GraphQLProvider.ResetPassword(o.ctx, &model.ResetPasswordRequest{
		PhoneNumber: &phone, Otp: &code, Password: otpOwnerNewPassword, ConfirmPassword: otpOwnerNewPassword,
	})
	return err
}

func (o *otpOwnership) requirePassword(user *schemas.User, want string) {
	o.t.Helper()
	got, err := o.StorageProvider.GetUserByID(o.ctx, user.ID)
	require.NoError(o.t, err)
	require.NoError(o.t, bcrypt.CompareHashAndPassword([]byte(refs.StringValue(got.Password)), []byte(want)))
}

func (o *otpOwnership) requireNoToken(res *model.AuthResponse, err error) {
	o.t.Helper()
	require.Error(o.t, err)
	require.True(o.t, res == nil || refs.StringValue(res.AccessToken) == "")
}

// mailedOTP runs email_otp_mfa_setup for user and returns the mailed code.
func (o *otpOwnership) mailedOTP(user *schemas.User) string {
	o.t.Helper()
	o.verifiedSession(user.ID)
	addr := refs.StringValue(user.Email)
	count := func() (int, string) {
		o.SentEmails.mu.Lock()
		defer o.SentEmails.mu.Unlock()
		n, last := 0, ""
		for _, m := range o.SentEmails.sent {
			if m.Event == constants.VerificationTypeOTP && m.To[0] == addr {
				n++
				last, _ = m.Data["otp"].(string)
			}
		}
		return n, last
	}
	before, _ := count()
	_, err := o.GraphQLProvider.EmailOTPMFASetup(o.ctx, &model.OtpMfaSetupRequest{Email: &addr})
	require.NoError(o.t, err)
	code := ""
	require.Eventually(o.t, func() bool {
		n, last := count()
		code = last
		return n > before
	}, 5*time.Second, 10*time.Millisecond)
	return code
}

// TestPhoneResetRefusesFormerHoldersOTP follows the reported attack end to end:
// A holds the number, requests a code, gives the number up, and V registers it.
func TestPhoneResetRefusesFormerHoldersOTP(t *testing.T) {
	o := newOTPOwnership(t, nil)
	phone := o.phone()
	attacker := o.signUp(o.email(), "")
	setPhone := func(number string) {
		attacker.PhoneNumber = &number
		var err error
		attacker, err = o.StorageProvider.UpdateUser(o.ctx, attacker)
		require.NoError(t, err)
	}
	setPhone(phone)
	o.mailedOTP(attacker)
	setPhone(o.phone())

	victim := o.signUp("", phone)
	o.forgotPassword(phone)
	victimSession := latestMfaSessionCookie(o.testSetup)
	code := o.mailedOTP(attacker)
	o.useSession(victimSession)

	require.ErrorContains(t, o.reset(phone, code), "invalid otp")
	o.requirePassword(victim, otpOwnerPassword)
}

// TestPhoneResetWithParkedOTPRows plants the rows directly, as an older release
// (or an older instance during a rolling upgrade) leaves them.
func TestPhoneResetWithParkedOTPRows(t *testing.T) {
	for _, victimHasEmail := range []bool{false, true} {
		for _, rows := range []int{1, 6} {
			for _, when := range []string{"before", "after"} {
				t.Run(fmt.Sprintf("victim email=%v/%d rows/planted %s the code is sent", victimHasEmail, rows, when), func(t *testing.T) {
					o := newOTPOwnership(t, nil)
					phone, victimEmail := o.phone(), ""
					if victimHasEmail {
						victimEmail = o.email()
					}
					victim := o.signUp(victimEmail, phone)
					plant := func() {
						for i := 0; i < rows; i++ {
							o.store(o.email(), phone, fmt.Sprintf("ATK%03d", i))
						}
					}
					if when == "before" {
						plant()
						o.forgotPassword(phone)
					} else {
						o.forgotPassword(phone)
						plant()
					}
					// A fresh reset session per guess: one session allows only a
					// few wrong codes, and this is about the rows, not that limit.
					for i := 0; i < rows; i++ {
						o.resetSession(victim.ID)
						require.ErrorContains(t, o.reset(phone, fmt.Sprintf("ATK%03d", i)), "invalid otp")
					}
					o.requirePassword(victim, otpOwnerPassword)

					// The rows do not lock the victim out either: the SMS is not
					// captured here, so issue a known code the same way.
					o.resetSession(victim.ID)
					o.store(victimEmail, phone, "VICTIM")
					require.NoError(t, o.reset(phone, "VICTIM"))
					o.requirePassword(victim, otpOwnerNewPassword)
				})
			}
		}
	}
}

// TestForgotPasswordClearsParkedOTPRows: the code forgot_password itself sends
// must be the one a later lookup by the number finds.
func TestForgotPasswordClearsParkedOTPRows(t *testing.T) {
	o := newOTPOwnership(t, nil)
	phone := o.phone()
	o.signUp("", phone)
	parked := []string{o.email(), o.email(), o.email()}
	for _, e := range parked {
		o.store(e, phone, "ATTACK")
	}
	o.forgotPassword(phone)
	row, err := o.StorageProvider.GetOTPByPhoneNumber(o.ctx, phone)
	require.NoError(t, err)
	require.Empty(t, row.Email, "the row on the number must be the victim's own")
	for _, e := range parked {
		_, err := o.StorageProvider.GetOTPByEmail(o.ctx, e)
		require.True(t, storage.IsNotFound(err), "parked row must be gone, got %v", err)
	}
}

// TestVerifyOTPRefusesFormerHoldersOTP is the resend_otp/verify_otp variant,
// against a phone-only victim with TOTP enrolled.
func TestVerifyOTPRefusesFormerHoldersOTP(t *testing.T) {
	o := newOTPOwnership(t, nil)
	phone := o.phone()
	victim := o.signUp("", phone)
	_, err := o.AuthenticatorProvider.Generate(o.ctx, victim.ID)
	require.NoError(t, err)
	totpRow, err := o.StorageProvider.GetAuthenticatorDetailsByUserId(o.ctx, victim.ID, constants.EnvKeyTOTPAuthenticator)
	require.NoError(t, err)
	now := time.Now().Unix()
	totpRow.VerifiedAt = &now
	_, err = o.StorageProvider.UpdateAuthenticator(o.ctx, totpRow)
	require.NoError(t, err)

	// A parked row is not a pending OTP of the victim, so there is nothing to
	// resend, and its code does not sign in as the victim.
	o.store(o.email(), phone, "ATTACK")
	victim.IsMultiFactorAuthEnabled = refs.NewBoolRef(true)
	victim, err = o.StorageProvider.UpdateUser(o.ctx, victim)
	require.NoError(t, err)
	o.verifiedSession(victim.ID)
	_, err = o.GraphQLProvider.ResendOTP(o.ctx, &model.ResendOTPRequest{PhoneNumber: &phone})
	require.ErrorContains(t, err, "failed to get otp")

	res, err := o.GraphQLProvider.VerifyOTP(o.ctx, &model.VerifyOTPRequest{PhoneNumber: &phone, Otp: "ATTACK"})
	o.requireNoToken(res, err)
	// The same when the account is resolved from the session alone.
	res, err = o.GraphQLProvider.VerifyOTP(o.ctx, &model.VerifyOTPRequest{Otp: "ATTACK"})
	o.requireNoToken(res, err)
}

// TestOTPOwnershipEmailMirror is the same mix-up on the address: a row stored
// under an email its first holder gave up, still naming that holder's phone.
func TestOTPOwnershipEmailMirror(t *testing.T) {
	o := newOTPOwnership(t, nil)
	email, formerPhone := o.email(), o.phone()
	former := o.signUp("", formerPhone)
	victim := o.signUp(email, "")

	// The former holder's code (texted to their phone) does not verify as the
	// address's new holder.
	o.store(email, formerPhone, "ATTACK")
	o.verifiedSession(victim.ID)
	res, err := o.GraphQLProvider.VerifyOTP(o.ctx, &model.VerifyOTPRequest{Email: &email, Otp: "ATTACK"})
	o.requireNoToken(res, err)

	// A code issued to the new holder reuses that row, and must not remain
	// reachable through the former holder's phone number.
	code := o.mailedOTP(victim)
	victimSession := latestMfaSessionCookie(o.testSetup)
	_, err = o.StorageProvider.GetOTPByPhoneNumber(o.ctx, formerPhone)
	require.True(t, storage.IsNotFound(err), "reused row still names the former phone: %v", err)
	o.forgotPassword(formerPhone)
	require.ErrorContains(t, o.reset(formerPhone, code), "invalid otp")
	o.requirePassword(former, otpOwnerPassword)

	// The new holder's own code works.
	o.useSession(victimSession)
	res, err = o.GraphQLProvider.VerifyOTP(o.ctx, &model.VerifyOTPRequest{Email: &email, Otp: code})
	require.NoError(t, err)
	require.NotEmpty(t, refs.StringValue(res.AccessToken))
}

// TestUpdateProfileDropsPendingOTP: changing the number leaves no code behind
// under the old one.
func TestUpdateProfileDropsPendingOTP(t *testing.T) {
	o := newOTPOwnership(t, func(c *config.Config) { c.EnableMFA = false })
	email, phone, newPhone := o.email(), o.phone(), o.phone()
	o.signUp(email, phone)
	login, err := o.GraphQLProvider.Login(o.ctx, &model.LoginRequest{Email: &email, Password: otpOwnerPassword})
	require.NoError(t, err)
	o.req.Header.Set("Authorization", "Bearer "+refs.StringValue(login.AccessToken))
	o.store(email, phone, "PENDNG")

	_, err = o.GraphQLProvider.UpdateProfile(o.ctx, &model.UpdateProfileRequest{GivenName: refs.NewStringRef("Unrelated")})
	require.NoError(t, err)
	_, err = o.StorageProvider.GetOTPByEmail(o.ctx, email)
	require.NoError(t, err, "an unrelated edit must keep the pending code")

	_, err = o.GraphQLProvider.UpdateProfile(o.ctx, &model.UpdateProfileRequest{PhoneNumber: &newPhone})
	require.NoError(t, err)
	_, err = o.StorageProvider.GetOTPByPhoneNumber(o.ctx, phone)
	require.True(t, storage.IsNotFound(err), "old number: %v", err)
	_, err = o.StorageProvider.GetOTPByEmail(o.ctx, email)
	require.True(t, storage.IsNotFound(err), "same row by email: %v", err)
}

// TestSignupPhoneOTPVerifiesWithEmailAndPhone: an account created with both
// identifiers can redeem the phone code signup sends.
func TestSignupPhoneOTPVerifiesWithEmailAndPhone(t *testing.T) {
	o := newOTPOwnership(t, func(c *config.Config) { c.EnablePhoneVerification = true })
	email, phone := o.email(), o.phone()
	o.signUp(email, phone)
	o.useSession(latestMfaSessionCookie(o.testSetup))
	row, err := o.StorageProvider.GetOTPByPhoneNumber(o.ctx, phone)
	require.NoError(t, err)
	row.Otp = crypto.HashOTP("SIGNUP", o.Config.EncryptionKey)
	_, err = o.StorageProvider.UpsertOTP(o.ctx, row)
	require.NoError(t, err)
	res, err := o.GraphQLProvider.VerifyOTP(o.ctx, &model.VerifyOTPRequest{PhoneNumber: &phone, Otp: "SIGNUP"})
	require.NoError(t, err)
	require.NotEmpty(t, refs.StringValue(res.AccessToken))
}

// TestSignupPhoneOTPDoesNotVerifyEmail: the signup row holds both identifiers,
// so it can also be found by email, but its code arrived by SMS and proves
// nothing about the mailbox.
func TestSignupPhoneOTPDoesNotVerifyEmail(t *testing.T) {
	o := newOTPOwnership(t, func(c *config.Config) { c.EnablePhoneVerification = true })
	email, phone := o.email(), o.phone()
	user := o.signUp(email, phone)
	user.EmailVerifiedAt = nil
	_, err := o.StorageProvider.UpdateUser(o.ctx, user)
	require.NoError(t, err)
	o.useSession(latestMfaSessionCookie(o.testSetup))

	// Swap in a known code but keep the channel signup recorded.
	row, err := o.StorageProvider.GetOTPByEmail(o.ctx, email)
	require.NoError(t, err)
	sent := row.Otp
	row.Otp = crypto.HashOTP("SIGNUP", o.Config.EncryptionKey)
	if method := crypto.OTPMethod(sent); method != "" {
		row.Otp = crypto.HashOTPFor(method, "SIGNUP", o.Config.EncryptionKey)
	}
	_, err = o.StorageProvider.UpsertOTP(o.ctx, row)
	require.NoError(t, err)

	_, err = o.GraphQLProvider.VerifyOTP(o.ctx, &model.VerifyOTPRequest{Email: &email, Otp: "SIGNUP"})
	require.NoError(t, err)
	after, err := o.StorageProvider.GetUserByID(o.ctx, user.ID)
	require.NoError(t, err)
	require.Nil(t, after.EmailVerifiedAt, "an SMS code must not verify the email address")
	require.NotNil(t, after.PhoneNumberVerifiedAt)
}
