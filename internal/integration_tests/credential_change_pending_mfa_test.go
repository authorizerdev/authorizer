package integration_tests

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/service"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

const (
	pendingMFAOldPassword = "Password@123"
	pendingMFANewPassword = "NewPassword@123"
)

func pendingMFAConfig() *config.Config {
	cfg := getTestConfig()
	cfg.EnableMFA = true
	cfg.EnableTOTPLogin = true
	cfg.IsEmailServiceEnabled = true
	cfg.IsSMSServiceEnabled = true
	return cfg
}

func uniqueTestPhone() string {
	return fmt.Sprintf("+1%010d", time.Now().UnixNano()%10000000000)
}

func setMfaCookie(req *http.Request, session string) {
	req.Header.Set("Cookie", constants.MfaCookieName+"_session="+session)
}

// resetPasswordByPhoneOTP runs the forgot-password-by-SMS flow to its end.
func resetPasswordByPhoneOTP(t *testing.T, ts *testSetup, ctx context.Context, req *http.Request, phone, newPassword string) error {
	t.Helper()
	_, err := ts.GraphQLProvider.ForgotPassword(ctx, &model.ForgotPasswordRequest{PhoneNumber: &phone})
	require.NoError(t, err)
	otp, err := ts.StorageProvider.GetOTPByPhoneNumber(ctx, phone)
	if err != nil {
		return err
	}
	// Only the digest is stored, so replace it with that of a known code.
	const code = "222222"
	otp.Otp = crypto.HashOTP(code, ts.Config.EncryptionKey)
	otp.ExpiresAt = time.Now().Add(5 * time.Minute).Unix()
	_, err = ts.StorageProvider.UpsertOTP(ctx, otp)
	require.NoError(t, err)
	setMfaCookie(req, latestMfaSessionCookie(ts))
	_, err = ts.GraphQLProvider.ResetPassword(ctx, &model.ResetPasswordRequest{
		Otp: refs.NewStringRef(code), PhoneNumber: &phone,
		Password: newPassword, ConfirmPassword: newPassword,
	})
	return err
}

// TestCredentialChangeEndsPendingMFASignIns: whoever passed the password step
// with the old password holds an MFA session and no token yet. A credential
// change must end that sign-in too: none of the endpoints that complete or
// extend it may accept the pre-change session. Each completion also runs with
// no change at all, so a refusal cannot be an artefact of the setup.
func TestCredentialChangeEndsPendingMFASignIns(t *testing.T) {
	type account struct {
		id           string
		email, phone *string
	}

	changes := map[string]func(*testing.T, *testSetup, context.Context, *http.Request, account){
		"no change (control)": nil,
		"reset by email token": func(t *testing.T, ts *testSetup, ctx context.Context, _ *http.Request, a account) {
			_, err := ts.GraphQLProvider.ForgotPassword(ctx, &model.ForgotPasswordRequest{Email: a.email})
			require.NoError(t, err)
			vr, err := ts.StorageProvider.GetVerificationRequestByEmail(ctx, *a.email, constants.VerificationTypeForgotPassword)
			require.NoError(t, err)
			_, err = ts.GraphQLProvider.ResetPassword(ctx, &model.ResetPasswordRequest{
				Token: &vr.Token, Password: pendingMFANewPassword, ConfirmPassword: pendingMFANewPassword,
			})
			require.NoError(t, err)
		},
		"reset by phone OTP": func(t *testing.T, ts *testSetup, ctx context.Context, req *http.Request, a account) {
			require.NoError(t, resetPasswordByPhoneOTP(t, ts, ctx, req, *a.phone, pendingMFANewPassword))
		},
		"update_profile": func(t *testing.T, ts *testSetup, ctx context.Context, req *http.Request, a account) {
			// The owner signs in on their own browser and declines MFA.
			_, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: a.email, Password: pendingMFAOldPassword})
			require.NoError(t, err)
			setMfaCookie(req, latestMfaSessionCookie(ts))
			res, err := ts.GraphQLProvider.SkipMFASetup(ctx, &model.SkipMfaSetupRequest{Email: a.email})
			require.NoError(t, err)
			// Declining closes the skip endpoint by itself; reopen it so that
			// only the revocation can refuse the attacker below.
			u, err := ts.StorageProvider.GetUserByID(ctx, a.id)
			require.NoError(t, err)
			u.HasSkippedMFASetupAt = nil
			_, err = ts.StorageProvider.UpdateUser(ctx, u)
			require.NoError(t, err)

			req.Header.Del("Cookie")
			req.Header.Set("Authorization", "Bearer "+*res.AccessToken)
			_, err = ts.GraphQLProvider.UpdateProfile(ctx, &model.UpdateProfileRequest{
				OldPassword:        refs.NewStringRef(pendingMFAOldPassword),
				NewPassword:        refs.NewStringRef(pendingMFANewPassword),
				ConfirmNewPassword: refs.NewStringRef(pendingMFANewPassword),
			})
			require.NoError(t, err)
			req.Header.Del("Authorization")
		},
	}

	// Each uses the attacker's pre-change session, already set on the request.
	completions := map[string]func(*testSetup, context.Context, account, string) error{
		"skip_mfa_setup": func(ts *testSetup, ctx context.Context, a account, _ string) error {
			_, err := ts.GraphQLProvider.SkipMFASetup(ctx, &model.SkipMfaSetupRequest{Email: a.email, PhoneNumber: a.phone})
			return err
		},
		"verify_otp": func(ts *testSetup, ctx context.Context, a account, secret string) error {
			code, err := totp.GenerateCode(secret, time.Now())
			if err != nil {
				return err
			}
			_, err = ts.GraphQLProvider.VerifyOTP(ctx, &model.VerifyOTPRequest{
				Email: a.email, PhoneNumber: a.phone, Otp: code, IsTotp: refs.NewBoolRef(true),
			})
			return err
		},
		"totp_mfa_setup": func(ts *testSetup, ctx context.Context, a account, _ string) error {
			_, err := ts.GraphQLProvider.TOTPMFASetup(ctx, &model.OtpMfaSetupRequest{Email: a.email, PhoneNumber: a.phone})
			return err
		},
		"totp_mfa_setup, session only": func(ts *testSetup, ctx context.Context, _ account, _ string) error {
			_, err := ts.GraphQLProvider.TOTPMFASetup(ctx, &model.OtpMfaSetupRequest{})
			return err
		},
	}

	stores := map[string]func(*testing.T) *testSetup{
		"in-memory store": func(t *testing.T) *testSetup { return initTestSetup(t, pendingMFAConfig()) },
		"db store": func(t *testing.T) *testSetup {
			return withDBMemoryStore(t, func() *testSetup { return initTestSetup(t, pendingMFAConfig()) })
		},
	}

	for storeName, newSetup := range stores {
		t.Run(storeName, func(t *testing.T) {
			ts := newSetup(t)
			for changeName, change := range changes {
				for completionName, complete := range completions {
					t.Run(changeName+"/"+completionName, func(t *testing.T) {
						req, ctx := createContext(ts)
						var a account
						if changeName == "reset by phone OTP" {
							a.phone = refs.NewStringRef(uniqueTestPhone())
						} else {
							a.email = refs.NewStringRef("pending_mfa_" + uuid.NewString() + "@authorizer.dev")
						}
						_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{
							Email: a.email, PhoneNumber: a.phone,
							Password: pendingMFAOldPassword, ConfirmPassword: pendingMFAOldPassword,
						})
						require.NoError(t, err)

						login, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{
							Email: a.email, PhoneNumber: a.phone, Password: pendingMFAOldPassword,
						})
						require.NoError(t, err)
						require.Nil(t, login.AccessToken, "the token must be withheld behind the MFA offer")
						attacker := latestMfaSessionCookie(ts)
						require.NotEmpty(t, attacker)
						a.id, _, err = ts.MemoryStoreProvider.GetMfaSessionOwner(attacker)
						require.NoError(t, err)

						if change != nil {
							change(t, ts, ctx, req, a)
						}

						secret := refs.StringValue(login.AuthenticatorSecret)
						if changeName == "update_profile" {
							// The owner's own login re-generated the pending secret.
							secret = currentTOTPSecret(t, ts, ctx, a.id)
						}
						setMfaCookie(req, attacker)
						err = complete(ts, ctx, a, secret)
						if change == nil {
							require.NoError(t, err, "control: the pending sign-in must be completable")
							return
						}
						require.Error(t, err, "a sign-in begun with the old password was usable after the change")
						require.NotContains(t, err.Error(), "invalid otp", "must be refused for the session, not for the code")
					})
				}
			}
		})
	}
}

// currentTOTPSecret returns the plaintext of the user's stored TOTP secret.
func currentTOTPSecret(t *testing.T, ts *testSetup, ctx context.Context, userID string) string {
	t.Helper()
	a, err := ts.StorageProvider.GetAuthenticatorDetailsByUserId(ctx, userID, constants.EnvKeyTOTPAuthenticator)
	require.NoError(t, err)
	secret, err := crypto.DecryptTOTPSecret(a.Secret, ts.Config.EncryptionKey)
	require.NoError(t, err)
	return secret
}

// signInDuringUserUpdate runs hook right before the next user write lands, i.e.
// while the old credential is still the stored one.
type signInDuringUserUpdate struct {
	storage.Provider
	hook func()
}

func (s *signInDuringUserUpdate) UpdateUser(ctx context.Context, u *schemas.User) (*schemas.User, error) {
	if hook := s.hook; hook != nil {
		s.hook = nil
		hook()
	}
	return s.Provider.UpdateUser(ctx, u)
}

// TestUpdateProfileRevokesAfterTheNewPasswordIsStored: update_profile used to
// revoke before writing the new password, so a sign-in with the old one that
// landed in between survived the change.
func TestUpdateProfileRevokesAfterTheNewPasswordIsStored(t *testing.T) {
	st := &signInDuringUserUpdate{}
	ts := withServiceDeps(t, func(d *service.Dependencies) {
		st.Provider = d.StorageProvider
		d.StorageProvider = st
	}, func() *testSetup { return initTestSetup(t, getTestConfig()) })
	req, ctx := createContext(ts)
	email := "update_profile_race_" + uuid.NewString() + "@authorizer.dev"

	signup, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{
		Email: &email, Password: pendingMFAOldPassword, ConfirmPassword: pendingMFAOldPassword,
	})
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+*signup.AccessToken)

	var stolen string
	st.hook = func() {
		res, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &email, Password: pendingMFAOldPassword})
		require.NoError(t, err)
		stolen = *res.AccessToken
	}
	_, err = ts.GraphQLProvider.UpdateProfile(ctx, &model.UpdateProfileRequest{
		OldPassword:        refs.NewStringRef(pendingMFAOldPassword),
		NewPassword:        refs.NewStringRef(pendingMFANewPassword),
		ConfirmNewPassword: refs.NewStringRef(pendingMFANewPassword),
	})
	require.NoError(t, err)
	require.NotEmpty(t, stolen, "control: the old password must still sign in before the write")

	req.Header.Set("Authorization", "Bearer "+stolen)
	_, err = ts.GraphQLProvider.Profile(ctx)
	require.Error(t, err, "a session opened with the old password during the change must not survive it")
}
