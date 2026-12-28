package integration_tests

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/service"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// Account pre-hijacking (GHSA-9wr9-x6gx-487x): sign-up accepts any address, so
// an attacker can register a victim's and wait. When the victim later proves
// the mailbox with a magic link or a password reset, nothing the attacker put
// on the account may survive the address being marked verified.

const (
	plantedPassword = "Attacker@123"
	ownerPassword   = "Owner@12345"
)

func unvouchedConfig() *config.Config {
	cfg := getTestConfig()
	cfg.EnableEmailVerification = true
	cfg.EnableMagicLinkLogin = true
	cfg.IsEmailServiceEnabled = true
	cfg.IsSMSServiceEnabled = true
	return cfg
}

type plantedAccount struct {
	id, email, phone string
	mfaSession       string
}

// plantAccount signs up with a password and a phone number, then adds every
// other kind of credential an account can carry. verified marks the address
// verified, which makes the same state legitimate.
func plantAccount(t *testing.T, ts *testSetup, ctx context.Context, verified bool) plantedAccount {
	t.Helper()
	a := plantedAccount{
		email:      "planted_" + uuid.NewString() + "@authorizer.dev",
		phone:      uniqueTestPhone(),
		mfaSession: uuid.NewString(),
	}
	_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{
		Email: &a.email, PhoneNumber: &a.phone, Password: plantedPassword, ConfirmPassword: plantedPassword,
	})
	require.NoError(t, err)
	u, err := ts.StorageProvider.GetUserByEmail(ctx, a.email)
	require.NoError(t, err)
	require.Nil(t, u.EmailVerifiedAt)
	a.id = u.ID

	now := time.Now().Unix()
	exp := now + 600
	// Signing up with both identifiers records only the mobile method; an
	// email-only sign-up records basic_auth. Cover both, plus a social one.
	u.SignupMethods = constants.AuthRecipeMethodMobileBasicAuth + "," + constants.AuthRecipeMethodBasicAuth + "," +
		constants.AuthRecipeMethodMobileOTP + "," + constants.AuthRecipeMethodMicrosoft
	u.PhoneNumberVerifiedAt = &now
	u.IsMultiFactorAuthEnabled = refs.NewBoolRef(false)
	u.HasSkippedMFASetupAt = &now
	if verified {
		u.EmailVerifiedAt = &now
	}
	_, err = ts.StorageProvider.UpdateUser(ctx, u)
	require.NoError(t, err)

	for _, method := range []string{constants.EnvKeyTOTPAuthenticator, constants.EnvKeySMSOTPAuthenticator} {
		_, err = ts.StorageProvider.AddAuthenticator(ctx, &schemas.Authenticator{
			UserID: a.id, Method: method, Secret: "planted", VerifiedAt: &now,
		})
		require.NoError(t, err)
	}
	for range 2 {
		_, err = ts.StorageProvider.AddWebauthnCredential(ctx, &schemas.WebauthnCredential{
			UserID: a.id, CredentialID: uuid.NewString(), PublicKey: "planted", Name: "planted",
		})
		require.NoError(t, err)
	}
	_, err = ts.StorageProvider.AddFederatedIdentity(ctx, &schemas.FederatedIdentity{
		OrgID: uuid.NewString(), Issuer: "https://evil.example", Subject: uuid.NewString(), UserID: a.id,
	})
	require.NoError(t, err)
	_, err = ts.StorageProvider.AddOrgMembership(ctx, &schemas.OrgMembership{OrgID: uuid.NewString(), UserID: a.id})
	require.NoError(t, err)
	for _, otp := range []*schemas.OTP{{Email: a.email}, {PhoneNumber: a.phone}} {
		otp.Otp, otp.ExpiresAt = "digest", exp
		_, err = ts.StorageProvider.UpsertOTP(ctx, otp)
		require.NoError(t, err)
	}
	require.NoError(t, ts.MemoryStoreProvider.SetUserSession(constants.AuthRecipeMethodMobileBasicAuth+":"+a.id,
		constants.TokenTypeRefreshToken+"_planted", "planted", exp))
	require.NoError(t, ts.MemoryStoreProvider.SetMfaSession(a.id, a.mfaSession, constants.MFASessionPurposeVerified, exp))
	return a
}

// requireNothingPlanted asserts that no planted credential is left, in storage
// and through every way in, and that the account itself was kept.
func requireNothingPlanted(t *testing.T, ts *testSetup, ctx context.Context, req *http.Request, a plantedAccount) *schemas.User {
	t.Helper()
	u, err := ts.StorageProvider.GetUserByEmail(ctx, a.email)
	require.NoError(t, err)
	require.Equal(t, a.id, u.ID, "the account must be kept, not replaced")
	memberships, _, err := ts.StorageProvider.ListOrgMembershipsByUser(ctx, a.id, &model.Pagination{Limit: 5, Page: 1})
	require.NoError(t, err)
	require.Len(t, memberships, 1, "account state must be kept")

	require.Nil(t, u.PhoneNumber)
	require.Nil(t, u.PhoneNumberVerifiedAt)
	require.Nil(t, u.IsMultiFactorAuthEnabled, "the planted MFA opt-out must be gone")
	require.Nil(t, u.HasSkippedMFASetupAt)
	for _, method := range []string{constants.EnvKeyTOTPAuthenticator, constants.EnvKeySMSOTPAuthenticator} {
		_, err = ts.StorageProvider.GetAuthenticatorDetailsByUserId(ctx, a.id, method)
		require.True(t, storage.IsNotFound(err), "%s must be gone, got %v", method, err)
	}
	passkeys, err := ts.StorageProvider.ListWebauthnCredentialsByUserID(ctx, a.id)
	require.NoError(t, err)
	require.Empty(t, passkeys)
	identities, err := ts.StorageProvider.ListFederatedIdentitiesByUserID(ctx, a.id)
	require.NoError(t, err)
	require.Empty(t, identities)
	_, err = ts.StorageProvider.GetOTPByEmail(ctx, a.email)
	require.True(t, storage.IsNotFound(err))
	_, err = ts.StorageProvider.GetOTPByPhoneNumber(ctx, a.phone)
	require.True(t, storage.IsNotFound(err))
	_, err = ts.StorageProvider.GetVerificationRequestByEmail(ctx, a.email, constants.VerificationTypeBasicAuthSignup)
	require.True(t, storage.IsNotFound(err), "the attacker's sign-up link must be gone")
	_, err = ts.MemoryStoreProvider.GetUserSession(constants.AuthRecipeMethodMobileBasicAuth+":"+a.id, constants.TokenTypeRefreshToken+"_planted")
	require.Error(t, err)
	_, err = ts.MemoryStoreProvider.GetMfaSession(a.id, a.mfaSession)
	require.Error(t, err)

	_, err = ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &a.email, Password: plantedPassword})
	require.Error(t, err, "the planted password must not sign in")
	_, err = ts.GraphQLProvider.Login(ctx, &model.LoginRequest{PhoneNumber: &a.phone, Password: plantedPassword})
	require.Error(t, err, "the planted phone number must not sign in")
	require.Error(t, resetPasswordByPhoneOTP(t, ts, ctx, req, a.phone, "Attacker@456"), "the planted phone number must not reset the password")
	return u
}

func requireRemovalAudited(t *testing.T, ts *testSetup, ctx context.Context, userID string, want ...string) {
	t.Helper()
	require.Eventually(t, func() bool {
		logs, _, err := ts.StorageProvider.ListAuditLogs(ctx, &model.Pagination{Limit: 50, Page: 1},
			map[string]interface{}{"action": constants.AuditUnvouchedCredentialsRemovedEvent})
		if err != nil {
			return false
		}
		for _, l := range logs {
			var metadata struct {
				Removed []string `json:"removed"`
			}
			if l.ResourceID == userID && json.Unmarshal([]byte(l.Metadata), &metadata) == nil {
				return slices.Equal(metadata.Removed, want)
			}
		}
		return false
	}, 5*time.Second, 25*time.Millisecond)
}

func requestMagicLink(t *testing.T, ts *testSetup, ctx context.Context, email string) string {
	t.Helper()
	_, err := ts.GraphQLProvider.MagicLinkLogin(ctx, &model.MagicLinkLoginRequest{Email: email})
	require.NoError(t, err)
	vr, err := ts.StorageProvider.GetVerificationRequestByEmail(ctx, email, constants.VerificationTypeMagicLinkLogin)
	require.NoError(t, err)
	return vr.Token
}

func resetPasswordByEmail(t *testing.T, ts *testSetup, ctx context.Context, email string) error {
	t.Helper()
	_, err := ts.GraphQLProvider.ForgotPassword(ctx, &model.ForgotPasswordRequest{Email: &email})
	require.NoError(t, err)
	vr, err := ts.StorageProvider.GetVerificationRequestByEmail(ctx, email, constants.VerificationTypeForgotPassword)
	require.NoError(t, err)
	_, err = ts.GraphQLProvider.ResetPassword(ctx, &model.ResetPasswordRequest{
		Token: &vr.Token, Password: ownerPassword, ConfirmPassword: ownerPassword,
	})
	return err
}

// mailboxProofs are the flows in which the owner proves the mailbox without
// using anything already on the account.
var mailboxProofs = map[string]func(*testing.T, *testSetup, context.Context, string) error{
	"magic link, verify_email mutation": func(t *testing.T, ts *testSetup, ctx context.Context, email string) error {
		res, err := ts.GraphQLProvider.VerifyEmail(ctx, &model.VerifyEmailRequest{Token: requestMagicLink(t, ts, ctx, email)})
		if err == nil {
			require.NotEmpty(t, refs.StringValue(res.AccessToken), "the owner must be signed in")
		}
		return err
	},
	"magic link, GET /verify_email": func(t *testing.T, ts *testSetup, ctx context.Context, email string) error {
		res, err := noRedirectClient().Get(testAuthorizerHost(ts) + "/verify_email?token=" +
			url.QueryEscape(requestMagicLink(t, ts, ctx, email)) + "&redirect_uri=" + url.QueryEscape("http://localhost:3000/cb"))
		require.NoError(t, err)
		defer func() { _ = res.Body.Close() }()
		loc, err := res.Location()
		require.NoError(t, err)
		if loc.Query().Get("error") != "" {
			return errors.New(loc.Query().Get("error"))
		}
		return nil
	},
	"password reset by email": resetPasswordByEmail,
}

func TestMailboxProofDropsPlantedCredentials(t *testing.T) {
	stores := map[string]func(*testing.T) *testSetup{
		"in-memory store": func(t *testing.T) *testSetup { return initTestSetup(t, unvouchedConfig()) },
		"db store": func(t *testing.T) *testSetup {
			return withDBMemoryStore(t, func() *testSetup { return initTestSetup(t, unvouchedConfig()) })
		},
	}
	for storeName, newSetup := range stores {
		for proofName, prove := range mailboxProofs {
			t.Run(storeName+"/"+proofName, func(t *testing.T) {
				ts := newSetup(t)
				req, ctx := createContext(ts)
				a := plantAccount(t, ts, ctx, false)

				require.NoError(t, prove(t, ts, ctx, a.email))

				u := requireNothingPlanted(t, ts, ctx, req, a)
				require.NotNil(t, u.EmailVerifiedAt)
				if proofName == "password reset by email" {
					require.Equal(t, constants.AuthRecipeMethodBasicAuth, u.SignupMethods)
				} else {
					require.Nil(t, u.Password)
					require.Equal(t, constants.AuthRecipeMethodMagicLinkLogin, u.SignupMethods)
				}
				requireRemovalAudited(t, ts, ctx, a.id, "password", "phone_number", "authenticators", "passkeys")

				// The owner can set, and use, a password of their own.
				require.NoError(t, resetPasswordByEmail(t, ts, ctx, a.email))
				res, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &a.email, Password: ownerPassword})
				require.NoError(t, err)
				require.NotEmpty(t, refs.StringValue(res.AccessToken))
			})
		}
	}
}

// TestMailboxProofKeepsVerifiedAccounts: once the address is verified, the
// credentials belong to its owner and a later mailbox proof removes nothing.
func TestMailboxProofKeepsVerifiedAccounts(t *testing.T) {
	for proofName, prove := range mailboxProofs {
		t.Run(proofName, func(t *testing.T) {
			ts := initTestSetup(t, unvouchedConfig())
			_, ctx := createContext(ts)
			a := plantAccount(t, ts, ctx, true)
			before, err := ts.StorageProvider.GetUserByID(ctx, a.id)
			require.NoError(t, err)

			require.NoError(t, prove(t, ts, ctx, a.email))

			requireCredentialsKept(t, ts, ctx, a)
			u, err := ts.StorageProvider.GetUserByID(ctx, a.id)
			require.NoError(t, err)
			if proofName != "password reset by email" {
				require.Equal(t, before.Password, u.Password)
			}
			require.Equal(t, before.EmailVerifiedAt, u.EmailVerifiedAt)
			require.Contains(t, u.SignupMethods, constants.AuthRecipeMethodMicrosoft)
		})
	}
}

// TestMailboxProofKeepsAnMFALock: only an admin may lift a lock. The mailbox
// proof still removes what was planted, but signs nobody in.
func TestMailboxProofKeepsAnMFALock(t *testing.T) {
	ts := initTestSetup(t, unvouchedConfig())
	req, ctx := createContext(ts)
	a := plantAccount(t, ts, ctx, false)
	u, err := ts.StorageProvider.GetUserByID(ctx, a.id)
	require.NoError(t, err)
	now := time.Now().Unix()
	u.MFALockedAt = &now
	_, err = ts.StorageProvider.UpdateUser(ctx, u)
	require.NoError(t, err)

	res, err := ts.GraphQLProvider.VerifyEmail(ctx, &model.VerifyEmailRequest{Token: requestMagicLink(t, ts, ctx, a.email)})
	require.ErrorContains(t, err, "locked")
	require.Nil(t, res)

	u = requireNothingPlanted(t, ts, ctx, req, a)
	require.NotNil(t, u.MFALockedAt)
}

func requireCredentialsKept(t *testing.T, ts *testSetup, ctx context.Context, a plantedAccount) {
	t.Helper()
	u, err := ts.StorageProvider.GetUserByID(ctx, a.id)
	require.NoError(t, err)
	require.NotNil(t, u.Password)
	require.Equal(t, a.phone, refs.StringValue(u.PhoneNumber))
	require.NotNil(t, u.PhoneNumberVerifiedAt)
	require.NotNil(t, u.HasSkippedMFASetupAt)
	require.NotNil(t, u.IsMultiFactorAuthEnabled)
	_, err = ts.StorageProvider.GetAuthenticatorDetailsByUserId(ctx, a.id, constants.EnvKeyTOTPAuthenticator)
	require.NoError(t, err)
	passkeys, err := ts.StorageProvider.ListWebauthnCredentialsByUserID(ctx, a.id)
	require.NoError(t, err)
	require.Len(t, passkeys, 2)
}

// TestSignupLinkKeepsTheAccountsCredentials: the ordinary sign-up confirmation
// must leave the password it confirms, and the phone number, in place.
func TestSignupLinkKeepsTheAccountsCredentials(t *testing.T) {
	ts := initTestSetup(t, unvouchedConfig())
	_, ctx := createContext(ts)
	email, phone := "signup_link_"+uuid.NewString()+"@authorizer.dev", uniqueTestPhone()
	_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{
		Email: &email, PhoneNumber: &phone, Password: ownerPassword, ConfirmPassword: ownerPassword,
	})
	require.NoError(t, err)
	vr, err := ts.StorageProvider.GetVerificationRequestByEmail(ctx, email, constants.VerificationTypeBasicAuthSignup)
	require.NoError(t, err)
	_, err = ts.GraphQLProvider.VerifyEmail(ctx, &model.VerifyEmailRequest{Token: vr.Token})
	require.NoError(t, err)
	u, err := ts.StorageProvider.GetUserByEmail(ctx, email)
	require.NoError(t, err)
	require.NotNil(t, u.EmailVerifiedAt)
	require.NotNil(t, u.Password)
	require.Equal(t, phone, refs.StringValue(u.PhoneNumber))
}

// TestMagicLinkSignupIsUnaffected: an account the magic link itself created has
// nothing to remove, so nothing is reported removed. An MFA requirement set by
// the operator before the first click must survive it.
func TestMagicLinkSignupIsUnaffected(t *testing.T) {
	ts := initTestSetup(t, unvouchedConfig())
	_, ctx := createContext(ts)
	email := "magic_only_" + uuid.NewString() + "@authorizer.dev"
	link := requestMagicLink(t, ts, ctx, email)
	u, err := ts.StorageProvider.GetUserByEmail(ctx, email)
	require.NoError(t, err)
	u.IsMultiFactorAuthEnabled = refs.NewBoolRef(true)
	_, err = ts.StorageProvider.UpdateUser(ctx, u)
	require.NoError(t, err)

	res, err := ts.GraphQLProvider.VerifyEmail(ctx, &model.VerifyEmailRequest{Token: link})
	require.NoError(t, err)
	require.NotEmpty(t, refs.StringValue(res.AccessToken))

	got, err := ts.StorageProvider.GetUserByEmail(ctx, email)
	require.NoError(t, err)
	require.Equal(t, u.ID, got.ID)
	require.NotNil(t, got.EmailVerifiedAt)
	require.Equal(t, constants.AuthRecipeMethodMagicLinkLogin, got.SignupMethods)
	require.True(t, refs.BoolValue(got.IsMultiFactorAuthEnabled))
	// The audit write is asynchronous; the sign-in's own entry is written after
	// the point where a removal would have been.
	require.Eventually(t, func() bool {
		logs, _, err := ts.StorageProvider.ListAuditLogs(ctx, &model.Pagination{Limit: 50, Page: 1},
			map[string]interface{}{"action": constants.AuditEmailVerifiedEvent})
		return err == nil && len(logs) == 1
	}, 5*time.Second, 25*time.Millisecond)
	logs, _, err := ts.StorageProvider.ListAuditLogs(ctx, &model.Pagination{Limit: 50, Page: 1},
		map[string]interface{}{"action": constants.AuditUnvouchedCredentialsRemovedEvent})
	require.NoError(t, err)
	require.Empty(t, logs)
}

// TestPasswordResetKeepsPhoneWithoutEmailVerification: with email verification
// off, nobody verifies addresses and an account that signed up by phone and
// added an email later has an unverified one for good. Resetting its password
// by email must not cost it its phone number and factors.
func TestPasswordResetKeepsPhoneWithoutEmailVerification(t *testing.T) {
	ts := initTestSetup(t, unvouchedConfig())
	_, ctx := createContext(ts)
	a := plantAccount(t, ts, ctx, false)
	ts.Config.EnableEmailVerification = false
	require.NoError(t, resetPasswordByEmail(t, ts, ctx, a.email))
	requireCredentialsKept(t, ts, ctx, a)
}

// faultyStep fails one chosen call of the service layer while on.
type faultyStep struct {
	storage.Provider
	step string
	// skip lets that many calls of the step through before it fails.
	skip int
}

var errStepDown = errors.New("simulated: backend unreachable")

func (s *faultyStep) fail(step string) error {
	if s.step != step {
		return nil
	}
	if s.skip > 0 {
		s.skip--
		return nil
	}
	return errStepDown
}

func (s *faultyStep) UpdateUser(ctx context.Context, u *schemas.User) (*schemas.User, error) {
	if err := s.fail("UpdateUser"); err != nil {
		return nil, err
	}
	return s.Provider.UpdateUser(ctx, u)
}

func (s *faultyStep) GetOTPByPhoneNumber(ctx context.Context, phone string) (*schemas.OTP, error) {
	if err := s.fail("GetOTPByPhoneNumber"); err != nil {
		return nil, err
	}
	return s.Provider.GetOTPByPhoneNumber(ctx, phone)
}

func (s *faultyStep) DeleteOTP(ctx context.Context, otp *schemas.OTP) error {
	if err := s.fail("DeleteOTP"); err != nil {
		return err
	}
	return s.Provider.DeleteOTP(ctx, otp)
}

func (s *faultyStep) GetAuthenticatorDetailsByUserId(ctx context.Context, id, method string) (*schemas.Authenticator, error) {
	if err := s.fail("GetAuthenticatorDetailsByUserId"); err != nil {
		return nil, err
	}
	return s.Provider.GetAuthenticatorDetailsByUserId(ctx, id, method)
}

func (s *faultyStep) DeleteAuthenticatorsByUserID(ctx context.Context, id string) error {
	if err := s.fail("DeleteAuthenticatorsByUserID"); err != nil {
		return err
	}
	return s.Provider.DeleteAuthenticatorsByUserID(ctx, id)
}

func (s *faultyStep) ListWebauthnCredentialsByUserID(ctx context.Context, id string) ([]*schemas.WebauthnCredential, error) {
	if err := s.fail("ListWebauthnCredentialsByUserID"); err != nil {
		return nil, err
	}
	return s.Provider.ListWebauthnCredentialsByUserID(ctx, id)
}

func (s *faultyStep) DeleteWebauthnCredential(ctx context.Context, c *schemas.WebauthnCredential) error {
	if err := s.fail("DeleteWebauthnCredential"); err != nil {
		return err
	}
	return s.Provider.DeleteWebauthnCredential(ctx, c)
}

func (s *faultyStep) ListFederatedIdentitiesByUserID(ctx context.Context, id string) ([]*schemas.FederatedIdentity, error) {
	if err := s.fail("ListFederatedIdentitiesByUserID"); err != nil {
		return nil, err
	}
	return s.Provider.ListFederatedIdentitiesByUserID(ctx, id)
}

func (s *faultyStep) DeleteFederatedIdentity(ctx context.Context, fi *schemas.FederatedIdentity) error {
	if err := s.fail("DeleteFederatedIdentity"); err != nil {
		return err
	}
	return s.Provider.DeleteFederatedIdentity(ctx, fi)
}

func (s *faultyStep) DeleteVerificationRequest(ctx context.Context, r *schemas.VerificationRequest) error {
	if err := s.fail("DeleteVerificationRequest"); err != nil {
		return err
	}
	return s.Provider.DeleteVerificationRequest(ctx, r)
}

type faultyRevocation struct {
	memory_store.Provider
	storage *faultyStep
}

func (m *faultyRevocation) DeleteAllUserSessions(id string) error {
	if err := m.storage.fail("DeleteAllUserSessions"); err != nil {
		return err
	}
	return m.Provider.DeleteAllUserSessions(id)
}

// TestMailboxProofFailsClosed: whichever step of the clean-up fails, the
// address must stay unverified and the owner must be told to retry, and the
// same link must then finish the job.
func TestMailboxProofFailsClosed(t *testing.T) {
	st := &faultyStep{}
	ts := withServiceDeps(t, func(d *service.Dependencies) {
		st.Provider = d.StorageProvider
		d.StorageProvider = st
		d.MemoryStoreProvider = &faultyRevocation{Provider: d.MemoryStoreProvider, storage: st}
	}, func() *testSetup { return initTestSetup(t, unvouchedConfig()) })
	req, ctx := createContext(ts)

	proofs := map[string]func(*testing.T, string) func() error{
		"magic link": func(t *testing.T, email string) func() error {
			link := requestMagicLink(t, ts, ctx, email)
			return func() error {
				_, err := ts.GraphQLProvider.VerifyEmail(ctx, &model.VerifyEmailRequest{Token: link})
				return err
			}
		},
		"password reset by email": func(t *testing.T, email string) func() error {
			_, err := ts.GraphQLProvider.ForgotPassword(ctx, &model.ForgotPasswordRequest{Email: &email})
			require.NoError(t, err)
			vr, err := ts.StorageProvider.GetVerificationRequestByEmail(ctx, email, constants.VerificationTypeForgotPassword)
			require.NoError(t, err)
			return func() error {
				_, err := ts.GraphQLProvider.ResetPassword(ctx, &model.ResetPasswordRequest{
					Token: &vr.Token, Password: ownerPassword, ConfirmPassword: ownerPassword,
				})
				return err
			}
		},
	}
	for proofName, arm := range proofs {
		for _, tc := range []struct {
			name, step string
			skip       int
		}{
			{"clearing the row", "UpdateUser", 0},
			{"marking verified", "UpdateUser", 1},
			{"looking up the phone OTP", "GetOTPByPhoneNumber", 0},
			{"deleting an OTP", "DeleteOTP", 0},
			{"revoking sessions", "DeleteAllUserSessions", 0},
			{"looking up authenticators", "GetAuthenticatorDetailsByUserId", 0},
			{"deleting authenticators", "DeleteAuthenticatorsByUserID", 0},
			{"listing passkeys", "ListWebauthnCredentialsByUserID", 0},
			{"deleting the second passkey", "DeleteWebauthnCredential", 1},
			{"listing SSO links", "ListFederatedIdentitiesByUserID", 0},
			{"deleting an SSO link", "DeleteFederatedIdentity", 0},
			{"deleting other links", "DeleteVerificationRequest", 0},
		} {
			t.Run(proofName+"/"+tc.name, func(t *testing.T) {
				a := plantAccount(t, ts, ctx, false)
				prove := arm(t, a.email)

				st.step, st.skip = tc.step, tc.skip
				err := prove()
				st.step = ""
				require.Error(t, err)
				u, gErr := ts.StorageProvider.GetUserByID(ctx, a.id)
				require.NoError(t, gErr)
				require.Nil(t, u.EmailVerifiedAt, "the address must not be verified while a planted credential may remain")

				require.NoError(t, prove(), "the same link must be usable again")
				u = requireNothingPlanted(t, ts, ctx, req, a)
				require.NotNil(t, u.EmailVerifiedAt)
			})
		}
	}
}

// TestPlantedPhoneCannotReclaimTheAccount runs the whole attack through the API
// alone: register the victim's address with one's own phone number, wait for
// the victim to prove the mailbox, then reset the password by SMS.
func TestPlantedPhoneCannotReclaimTheAccount(t *testing.T) {
	for proofName, prove := range mailboxProofs {
		t.Run(proofName, func(t *testing.T) {
			ts := initTestSetup(t, unvouchedConfig())
			req, ctx := createContext(ts)
			email, phone := "victim_"+uuid.NewString()+"@authorizer.dev", uniqueTestPhone()
			_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{
				Email: &email, PhoneNumber: &phone, Password: plantedPassword, ConfirmPassword: plantedPassword,
			})
			require.NoError(t, err)

			require.NoError(t, prove(t, ts, ctx, email))

			const reclaimed = "Attacker@456"
			resetErr := resetPasswordByPhoneOTP(t, ts, ctx, req, phone, reclaimed)
			res, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &email, Password: reclaimed})
			if err == nil && res.AccessToken != nil {
				t.Fatal("the attacker took the verified account back through the planted phone number")
			}
			require.Error(t, resetErr, "the planted phone number must not reset the password")
		})
	}
}
