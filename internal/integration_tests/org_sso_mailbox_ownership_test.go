package integration_tests

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
)

// An org SSO link on an account whose email is outside that org's verified
// domains is removed once the mailbox owner proves control of the address, so
// the org's IdP no longer reaches the account. Links from the org that owns the
// domain are kept.

func mailboxOwnershipConfig() *config.Config {
	cfg := getTestConfig()
	cfg.Env = constants.E2EEnv
	cfg.IsEmailServiceEnabled = true
	cfg.EnableEmailVerification = true
	cfg.EnableMagicLinkLogin = true
	return cfg
}

// resetPasswordViaEmail completes forgot_password -> reset_password with the
// token that was emailed to email.
func resetPasswordViaEmail(t *testing.T, ts *testSetup, ctx context.Context, email string) {
	t.Helper()
	_, err := ts.GraphQLProvider.ForgotPassword(ctx, &model.ForgotPasswordRequest{Email: &email})
	require.NoError(t, err)
	vr, err := ts.StorageProvider.GetVerificationRequestByEmail(ctx, email, constants.VerificationTypeForgotPassword)
	require.NoError(t, err)
	const pw = "Owner@Reset123"
	_, err = ts.GraphQLProvider.ResetPassword(ctx, &model.ResetPasswordRequest{Token: &vr.Token, Password: pw, ConfirmPassword: pw})
	require.NoError(t, err)
}

// magicLinkLoginViaEmail completes magic_link_login -> verify_email with the
// token that was emailed to email.
func magicLinkLoginViaEmail(t *testing.T, ts *testSetup, ctx context.Context, email string) {
	t.Helper()
	_, err := ts.GraphQLProvider.MagicLinkLogin(ctx, &model.MagicLinkLoginRequest{Email: email})
	require.NoError(t, err)
	vr, err := ts.StorageProvider.GetVerificationRequestByEmail(ctx, email, constants.VerificationTypeMagicLinkLogin)
	require.NoError(t, err)
	_, err = ts.GraphQLProvider.VerifyEmail(ctx, &model.VerifyEmailRequest{Token: vr.Token})
	require.NoError(t, err)
}

func TestOrgSSOForeignLinkRemovedWhenMailboxOwnershipProven(t *testing.T) {
	for _, proof := range []struct {
		name string
		run  func(t *testing.T, ts *testSetup, ctx context.Context, email string)
	}{
		{"password reset", resetPasswordViaEmail},
		{"magic link", magicLinkLoginViaEmail},
	} {
		t.Run(proof.name, func(t *testing.T) {
			ts := initTestSetup(t, mailboxOwnershipConfig())
			_, ctx := createContext(ts)
			_, slug, issuer, idp := orgWithSAML(t, ts, true)
			r := orgSSORouter(ts)

			// The org's IdP provisions an address the org does not own.
			owner := "owner_" + uuid.NewString()[:8] + "@gmail.com"
			const subject = "planted-subject"
			require.Equal(t, http.StatusFound, samlIdPInitiatedLogin(t, r, idp, issuer, slug, subject, owner).Code)
			planted, err := ts.StorageProvider.GetUserByEmail(ctx, owner)
			require.NoError(t, err)
			links, err := ts.StorageProvider.ListFederatedIdentitiesByUserID(ctx, planted.ID)
			require.NoError(t, err)
			require.Len(t, links, 1)

			// The mailbox owner proves control of the address.
			proof.run(t, ts, ctx, owner)

			links, err = ts.StorageProvider.ListFederatedIdentitiesByUserID(ctx, planted.ID)
			require.NoError(t, err)
			assert.Empty(t, links, "the org that does not own the domain must lose its link")

			// The same upstream principal is now a first-time one, and its email
			// belongs to an existing account: the collision guard refuses it.
			w := samlIdPInitiatedLogin(t, r, idp, issuer, slug, subject, owner)
			assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), "provisioning failed")
			assert.Empty(t, appSessionCookie(w), "the org's IdP must no longer reach the account")
			still, err := ts.StorageProvider.GetUserByEmail(ctx, owner)
			require.NoError(t, err)
			assert.Equal(t, planted.ID, still.ID, "no second account is created for the address")
			links, err = ts.StorageProvider.ListFederatedIdentitiesByUserID(ctx, planted.ID)
			require.NoError(t, err)
			assert.Empty(t, links)
		})
	}
}

func TestOrgSSOInDomainLinkKeptWhenMailboxOwnershipProven(t *testing.T) {
	ts := initTestSetup(t, mailboxOwnershipConfig())
	_, ctx := createContext(ts)
	orgID, slug, issuer, idp := orgWithSAML(t, ts, true)
	r := orgSSORouter(ts)

	domain := "owned-" + uuid.NewString()[:8] + ".example"
	setAdminCookie(t, ts)
	_, err := ts.GraphQLProvider.AddVerifiedOrgDomain(ctx, &model.AddVerifiedOrgDomainRequest{OrgID: orgID, Domain: domain})
	require.NoError(t, err)
	clearCookies(ts)

	email := "employee@" + domain
	const subject = "employee-subject"
	require.Equal(t, http.StatusFound, samlIdPInitiatedLogin(t, r, idp, issuer, slug, subject, email).Code)
	u, err := ts.StorageProvider.GetUserByEmail(ctx, email)
	require.NoError(t, err)

	resetPasswordViaEmail(t, ts, ctx, email)

	links, err := ts.StorageProvider.ListFederatedIdentitiesByUserID(ctx, u.ID)
	require.NoError(t, err)
	require.Len(t, links, 1, "the org that owns the domain keeps its link")
	assert.Equal(t, orgID, links[0].OrgID)

	w := samlIdPInitiatedLogin(t, r, idp, issuer, slug, subject, email)
	require.Equal(t, http.StatusFound, w.Code, w.Body.String())
	assert.NotEmpty(t, appSessionCookie(w), "SSO still signs the employee in")
}

// An email address change verifies a mailbox the account holder already
// controls; it is not a takeover, so SSO links are left alone.
func TestOrgSSOLinkKeptOnEmailChangeVerification(t *testing.T) {
	ts := initTestSetup(t, mailboxOwnershipConfig())
	_, slug, issuer, idp := orgWithSAML(t, ts, true)
	r := orgSSORouter(ts)
	// After the org setup, which replaces the request context.
	req, ctx := createContext(ts)

	email := "mover_" + uuid.NewString()[:8] + "@tenant-a.example"
	const subject = "mover-subject"
	w := samlIdPInitiatedLogin(t, r, idp, issuer, slug, subject, email)
	require.Equal(t, http.StatusFound, w.Code)
	u, err := ts.StorageProvider.GetUserByEmail(ctx, email)
	require.NoError(t, err)

	req.Header.Set("Cookie", constants.AppCookieName+"_session="+appSessionCookie(w))
	sess, err := ts.GraphQLProvider.Session(ctx, &model.SessionQueryRequest{})
	require.NoError(t, err)
	clearCookies(ts)
	require.NotNil(t, sess.AccessToken)
	req.Header.Set("Authorization", "Bearer "+*sess.AccessToken)
	newEmail := "mover_" + uuid.NewString()[:8] + "@elsewhere.example"
	_, err = ts.GraphQLProvider.UpdateProfile(ctx, &model.UpdateProfileRequest{Email: &newEmail})
	require.NoError(t, err)
	req.Header.Del("Authorization")
	vr, err := ts.StorageProvider.GetVerificationRequestByEmail(ctx, newEmail, constants.VerificationTypeUpdateEmail)
	require.NoError(t, err)
	_, err = ts.GraphQLProvider.VerifyEmail(ctx, &model.VerifyEmailRequest{Token: vr.Token})
	require.NoError(t, err)

	links, err := ts.StorageProvider.ListFederatedIdentitiesByUserID(ctx, u.ID)
	require.NoError(t, err)
	assert.Len(t, links, 1)
}
