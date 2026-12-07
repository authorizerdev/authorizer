package integration_tests

import (
	"context"
	"encoding/json"
	"net/url"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/token"
)

const delegatedProfileWriteScope = "authorizer:profile:write"

// exchangeForProfileWriteToken mints a delegated token for subjectToken through the real
// /oauth/token endpoint, via an agent whose ceiling includes profile:write.
func exchangeForProfileWriteToken(t *testing.T, ts *testSetup, subjectToken string) string {
	t.Helper()
	router := gin.New()
	router.POST("/oauth/token", ts.HttpProvider.TokenHandler())
	agentID, secret := newDelegationAgent(t, ts, "openid,profile,email,"+delegatedProfileWriteScope)
	actor := agentAccessToken(t, ts, router, agentID, secret)
	form := url.Values{}
	form.Set("grant_type", tokenExchangeGrant)
	form.Set("subject_token", subjectToken)
	form.Set("subject_token_type", accessTokenType)
	form.Set("actor_token", actor)
	form.Set("actor_token_type", accessTokenType)
	form.Set("resource", testAuthorizerHost(ts))
	rec := postTokenExchange(ts, router, form, agentID, secret)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	var out struct {
		AccessToken string `json:"access_token"`
		Scope       string `json:"scope"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	t.Logf("delegated token scope: %q", out.Scope)
	return out.AccessToken
}

func graphqlAs(t *testing.T, ts *testSetup, bearer, query string) string {
	t.Helper()
	router := setupTestRouter(ts)
	w := sendTestRequest(t, router, "POST", "/graphql", `{"query":`+jsonQuote(query)+`}`, map[string]string{
		"Content-Type":     "application/json",
		"Authorization":    "Bearer " + bearer,
		"Origin":           "http://localhost:3000",
		"X-Authorizer-URL": testAuthorizerHost(ts),
	})
	return w.Body.String()
}

// A delegated agent cannot give a passwordless (social) user a password and
// turn MFA off, then log in as the user first-party (GHSA-x74r-v2fv-4cg6).
func TestDelegatedTokenCannotTakeOverPasswordlessAccount(t *testing.T) {
	cfg := getTestConfig()
	cfg.EnableMFA = true
	cfg.EnableTOTPLogin = true
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)

	email := "social_" + uuid.NewString() + "@authorizer.dev"
	now := time.Now().Unix()
	user, err := ts.StorageProvider.AddUser(context.Background(), &schemas.User{
		Email:                    &email,
		EmailVerifiedAt:          &now,
		SignupMethods:            constants.AuthRecipeMethodGoogle,
		Roles:                    "user",
		IsMultiFactorAuthEnabled: refs.NewBoolRef(true),
	})
	require.NoError(t, err)
	require.Nil(t, user.Password)

	// What the OAuth callback does: mint tokens and record the session.
	nonce := uuid.NewString()
	at, err := ts.TokenProvider.CreateAuthToken(ts.GinContext, &token.AuthTokenConfig{
		User:        user,
		Roles:       []string{"user"},
		Scope:       []string{"openid", "email", "profile", delegatedProfileWriteScope},
		LoginMethod: constants.AuthRecipeMethodGoogle,
		Nonce:       nonce,
		HostName:    testAuthorizerHost(ts),
	})
	require.NoError(t, err)
	sessionKey := constants.AuthRecipeMethodGoogle + ":" + user.ID
	require.NoError(t, ts.MemoryStoreProvider.SetUserSession(sessionKey, constants.TokenTypeSessionToken+"_"+at.FingerPrint, crypto.HashSessionValue(at.FingerPrintHash), at.SessionTokenExpiresAt))
	require.NoError(t, ts.MemoryStoreProvider.SetUserSession(sessionKey, constants.TokenTypeAccessToken+"_"+at.FingerPrint, crypto.HashSessionValue(at.AccessToken.Token), at.AccessToken.ExpiresAt))

	delegated := exchangeForProfileWriteToken(t, ts, at.AccessToken.Token)

	out := graphqlAs(t, ts, delegated, `mutation { update_profile(params: {new_password: "Agent@Pwned123", confirm_new_password: "Agent@Pwned123", is_multi_factor_auth_enabled: false}) { message } }`)
	t.Logf("delegated update_profile(new_password, mfa=false): %s", out)

	u, err := ts.StorageProvider.GetUserByID(context.Background(), user.ID)
	require.NoError(t, err)
	t.Logf("after: password set=%v signup_methods=%q mfa=%v", u.Password != nil, u.SignupMethods, refs.BoolValue(u.IsMultiFactorAuthEnabled))

	res, lerr := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &email, Password: "Agent@Pwned123"})
	if lerr != nil {
		t.Logf("first-party login with agent-set password: ERROR %v", lerr)
	} else {
		t.Logf("first-party login with agent-set password: access_token=%v should_show_totp=%v", res.AccessToken != nil && *res.AccessToken != "", refs.BoolValue(res.ShouldShowTotpScreen))
	}
	require.Error(t, lerr, "delegated agent minted a first-party credential for a passwordless user")
}

// A delegated agent cannot move a password user's email to its own address and
// take the account over through forgot/reset password (GHSA-x74r-v2fv-4cg6).
func TestDelegatedTokenCannotRedirectAccountEmail(t *testing.T) {
	cfg := getTestConfig()
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)

	email := "pw_" + uuid.NewString() + "@authorizer.dev"
	pw := "Password@123"
	su, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{
		Email: &email, Password: pw, ConfirmPassword: pw,
		Scope: []string{"openid", "email", "profile", delegatedProfileWriteScope},
	})
	require.NoError(t, err)
	delegated := exchangeForProfileWriteToken(t, ts, *su.AccessToken)

	attacker := "attacker_" + uuid.NewString() + "@evil.dev"
	out := graphqlAs(t, ts, delegated, `mutation { update_profile(params: {email: "`+attacker+`"}) { message } }`)
	t.Logf("delegated update_profile(email): %s", out)

	_, ctx = createContext(ts)
	_, err = ts.GraphQLProvider.ForgotPassword(ctx, &model.ForgotPasswordRequest{Email: &attacker})
	require.NoError(t, err)
	vr, verr := ts.StorageProvider.GetVerificationRequestByEmail(context.Background(), attacker, constants.VerificationTypeForgotPassword)
	if verr != nil {
		t.Logf("no forgot_password token for attacker address: %v", verr)
		return
	}
	_, err = ts.GraphQLProvider.ResetPassword(ctx, &model.ResetPasswordRequest{Token: &vr.Token, Password: "Agent@Pwned123", ConfirmPassword: "Agent@Pwned123"})
	t.Logf("reset_password via attacker mailbox: err=%v", err)
	res, lerr := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{Email: &attacker, Password: "Agent@Pwned123"})
	if lerr == nil {
		t.Logf("first-party login as victim: access_token=%v user_id_matches=%v", res.AccessToken != nil, res.User != nil && res.User.ID == su.User.ID)
	}
	require.Error(t, lerr, "delegated agent took over a password account via email change")
}
