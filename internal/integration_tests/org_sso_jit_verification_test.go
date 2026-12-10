package integration_tests

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	jwtv4 "github.com/golang-jwt/jwt/v4"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
)

// An org's IdP is configured by that org's admin, so it may vouch for an email
// address (mark it verified) only inside a domain the org has verified. Outside
// that, SSO JIT still provisions and logs the user in, but unverified.

// TestOrgSSOJITDoesNotVerifyForeignEmail: an org's IdP asserting an address in
// a domain the org has not verified yields an UNVERIFIED account, and the
// session's ID token does not claim email_verified.
func TestOrgSSOJITDoesNotVerifyForeignEmail(t *testing.T) {
	cfg := getTestConfig()
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)

	_, slug, issuer, idp := orgWithSAML(t, ts, true)
	r := orgSSORouter(ts)
	foreign := "ceo_" + uuid.NewString()[:8] + "@victim-corp.example"

	w := samlIdPInitiatedLogin(t, r, idp, issuer, slug, "subject-foreign", foreign)
	require.Equal(t, http.StatusFound, w.Code, "an out-of-domain address must not refuse the login: %s", w.Body.String())

	u, err := ts.StorageProvider.GetUserByEmail(ctx, foreign)
	require.NoError(t, err)
	assert.Nil(t, u.EmailVerifiedAt, "an org IdP must not mint a verified account for a domain the org has not verified")

	sc := appSessionCookie(w)
	require.NotEmpty(t, sc)
	ts.GinContext.Request.Header.Set("Cookie", constants.AppCookieName+"_session="+sc)
	sess, err := ts.GraphQLProvider.Session(ctx, &model.SessionQueryRequest{})
	require.NoError(t, err)
	clearCookies(ts)
	require.NotNil(t, sess.IDToken)
	parts := strings.Split(*sess.IDToken, ".")
	require.Len(t, parts, 3)
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	claims := map[string]interface{}{}
	require.NoError(t, json.Unmarshal(raw, &claims))
	assert.NotEqual(t, true, claims["email_verified"])
}

// TestOrgSSOProvisionedForeignEmailNotCapturedBySocialLogin: when the real
// owner of an address later signs in with Google, they must not land in an
// account an org's IdP provisioned for that address.
func TestOrgSSOProvisionedForeignEmailNotCapturedBySocialLogin(t *testing.T) {
	cfg := getTestConfig()
	cfg.Env = constants.E2EEnv
	cfg.GoogleClientID = "gcid"
	cfg.GoogleClientSecret = "gsecret"
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)

	_, slug, issuer, idp := orgWithSAML(t, ts, true)
	r := orgSSORouter(ts)
	ownerEmail := "owner_" + uuid.NewString()[:8] + "@gmail.com"

	require.Equal(t, http.StatusFound, samlIdPInitiatedLogin(t, r, idp, issuer, slug, "planted-subject", ownerEmail).Code)
	provisioned, err := ts.StorageProvider.GetUserByEmail(ctx, ownerEmail)
	require.NoError(t, err)
	require.Nil(t, provisioned.EmailVerifiedAt)

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	var g *httptest.Server
	g = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"issuer": g.URL, "authorization_endpoint": g.URL + "/authorize", "token_endpoint": g.URL + "/token",
				"jwks_uri": g.URL + "/jwks", "id_token_signing_alg_values_supported": []string{"RS256"},
			})
		case "/jwks":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"keys": []map[string]string{{
				"kty": "RSA", "kid": "g1", "alg": "RS256", "use": "sig",
				"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
			}}})
		case "/token":
			tok := jwtv4.NewWithClaims(jwtv4.SigningMethodRS256, jwtv4.MapClaims{
				"iss": g.URL, "aud": "gcid", "sub": "google-real-owner", "email": ownerEmail, "email_verified": true,
				"exp": time.Now().Add(5 * time.Minute).Unix(), "iat": time.Now().Unix(),
			})
			tok.Header["kid"] = "g1"
			s, _ := tok.SignedString(key)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"access_token": "at", "token_type": "Bearer", "expires_in": 3600, "id_token": s})
		default:
			http.NotFound(w, req)
		}
	}))
	defer g.Close()
	config.TestOAuthMockBaseOverride = g.URL
	t.Cleanup(func() { config.TestOAuthMockBaseOverride = "" })

	w := serveSSO(r, http.MethodGet, "/oauth_login/google?redirect_uri="+url.QueryEscape(orgSSOAppRedirect)+"&state=vs", nil, "")
	require.Equal(t, http.StatusTemporaryRedirect, w.Code, w.Body.String())
	loc, err := url.Parse(w.Header().Get("Location"))
	require.NoError(t, err)
	w2 := serveSSO(r, http.MethodGet, "/oauth_callback/google?code=c&state="+url.QueryEscape(loc.Query().Get("state")), nil, browserCookies(w))
	// The provisioned account is unverified and holds state (federated
	// identity, org membership), so the social login refuses rather than
	// linking or deleting it.
	assert.Equal(t, http.StatusBadRequest, w2.Code, w2.Body.String())
	assert.Contains(t, w2.Body.String(), "email_already_registered")

	if sc := appSessionCookie(w2); sc != "" {
		ts.GinContext.Request.Header.Set("Cookie", constants.AppCookieName+"_session="+sc)
		sess, err := ts.GraphQLProvider.Session(ctx, &model.SessionQueryRequest{})
		require.NoError(t, err)
		clearCookies(ts)
		assert.NotEqual(t, provisioned.ID, sess.User.ID, "the Google login must not land in the SSO-provisioned account")
	}
	after, err := ts.StorageProvider.GetUserByID(ctx, provisioned.ID)
	if err == nil {
		assert.NotContains(t, after.SignupMethods, "google", "Google must not be linked into the SSO-provisioned account")
		assert.Nil(t, after.EmailVerifiedAt)
	}
}

// TestOrgSSOJITVerifiesEmailInOrgVerifiedDomain: inside a domain the org has
// verified, the IdP's attestation still marks the account verified (SAML and
// OIDC, case-insensitively); a domain the org has only REQUESTED (a pending
// DNS challenge) does not count.
func TestOrgSSOJITVerifiesEmailInOrgVerifiedDomain(t *testing.T) {
	cfg := getTestConfig()
	cfg.Env = constants.E2EEnv
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)
	r := orgSSORouter(ts)

	verifyDomain := func(t *testing.T, orgID, domain string) {
		t.Helper()
		setAdminCookie(t, ts)
		_, err := ts.GraphQLProvider.AddVerifiedOrgDomain(ctx, &model.AddVerifiedOrgDomainRequest{OrgID: orgID, Domain: domain})
		require.NoError(t, err)
		clearCookies(ts)
	}

	t.Run("SAML", func(t *testing.T) {
		orgID, slug, issuer, idp := orgWithSAML(t, ts, true)
		domain := "saml-" + uuid.NewString()[:8] + ".example"
		verifyDomain(t, orgID, domain)

		email := "Mixed.Case@" + strings.ToUpper(domain)
		require.Equal(t, http.StatusFound, samlIdPInitiatedLogin(t, r, idp, issuer, slug, "in-domain-subject", email).Code)
		u, err := ts.StorageProvider.GetUserByEmail(ctx, email)
		require.NoError(t, err)
		assert.NotNil(t, u.EmailVerifiedAt, "an in-domain address asserted by the org's IdP stays verified")

		// Requested but not proven: no verified row exists yet.
		pending := "pending-" + uuid.NewString()[:8] + ".example"
		setAdminCookie(t, ts)
		_, err = ts.GraphQLProvider.RequestOrgDomain(ctx, &model.RequestOrgDomainRequest{OrgID: orgID, Domain: pending})
		require.NoError(t, err)
		clearCookies(ts)
		pendingEmail := "someone@" + pending
		require.Equal(t, http.StatusFound, samlIdPInitiatedLogin(t, r, idp, issuer, slug, "pending-subject", pendingEmail).Code)
		u, err = ts.StorageProvider.GetUserByEmail(ctx, pendingEmail)
		require.NoError(t, err)
		assert.Nil(t, u.EmailVerifiedAt, "a pending domain claim must not let the IdP vouch for addresses")
	})

	t.Run("OIDC", func(t *testing.T) {
		idp := newMockOIDCIdP(t)
		orgID, slug := orgWithOIDC(t, ts, idp)
		domain := "oidc-" + uuid.NewString()[:8] + ".example"
		verifyDomain(t, orgID, domain)

		for _, tc := range []struct {
			email        string
			wantVerified bool
		}{
			{"alice@" + domain, true},
			{"mallory@other-" + uuid.NewString()[:8] + ".example", false},
		} {
			idp.setPrincipal("sub-"+uuid.NewString(), tc.email)
			state, lw := oidcLoginStart(t, r, idp, slug)
			w := oidcCallback(r, slug, state, browserCookies(lw))
			require.Equal(t, http.StatusFound, w.Code, w.Body.String())
			u, err := ts.StorageProvider.GetUserByEmail(ctx, tc.email)
			require.NoError(t, err)
			assert.Equal(t, tc.wantVerified, u.EmailVerifiedAt != nil, tc.email)
		}
	})
}
