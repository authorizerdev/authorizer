package integration_tests

import (
	"crypto/mldsa"
	"crypto/sha3"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/graph/model"
)

// verifyWithPublishedKey checks a JWS the way a relying party would, using
// only the JWKS entry and the standard library, not Authorizer's own parser.
func verifyWithPublishedKey(t *testing.T, jwk map[string]any, token string) {
	t.Helper()
	params, ok := crypto.MLDSAParameters(jwk["alg"].(string))
	require.True(t, ok)
	pubBytes, err := base64.RawURLEncoding.DecodeString(jwk["pub"].(string))
	require.NoError(t, err)
	pk, err := mldsa.NewPublicKey(params, pubBytes)
	require.NoError(t, err)
	parts := strings.Split(token, ".")
	require.Len(t, parts, 3)
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	require.NoError(t, err)
	require.Len(t, sig, params.SignatureSize())
	require.NoError(t, mldsa.Verify(pk, []byte(parts[0]+"."+parts[1]), sig, nil), "signature verifies with the published key")
}

func getJSON(t *testing.T, h gin.HandlerFunc, path string, header http.Header) (int, map[string]any) {
	t.Helper()
	router := gin.New()
	router.GET(path, h)
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", path, nil)
	for k, v := range header {
		req.Header[k] = v
	}
	router.ServeHTTP(w, req)
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body
}

// With --jwt-type=ML-DSA-65 every token Authorizer issues is an RFC 9964
// ML-DSA JWS: login, refresh, userinfo, id_token_hint, JWKS and discovery all
// work, and a relying party can verify the tokens from the JWKS alone.
func TestMLDSATokensEndToEnd(t *testing.T) {
	cfg := getTestConfig()
	priv, pub, err := crypto.NewMLDSAKey("ML-DSA-65")
	require.NoError(t, err)
	cfg.JWTType = "ML-DSA-65"
	cfg.JWTPrivateKey = priv
	cfg.JWTPublicKey = pub
	cfg.JWTSecret = ""
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)

	email := "mldsa_" + uuid.New().String() + "@authorizer.dev"
	password := "Password@123"
	_, err = ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: password, ConfirmPassword: password})
	require.NoError(t, err)
	login, err := ts.GraphQLProvider.Login(ctx, &model.LoginRequest{
		Email: &email, Password: password,
		Scope: []string{"openid", "email", "profile", "offline_access"},
	})
	require.NoError(t, err)
	require.NotNil(t, login.AccessToken)
	require.NotNil(t, login.IDToken)
	require.NotNil(t, login.RefreshToken)
	access, idToken := *login.AccessToken, *login.IDToken
	t.Logf("token sizes: access %d, id %d, refresh %d bytes", len(access), len(idToken), len(*login.RefreshToken))

	// JWKS publishes exactly the signing key as an AKP JWK, with no private part.
	code, jwks := getJSON(t, ts.HttpProvider.JWKsHandler(), "/.well-known/jwks.json", nil)
	require.Equal(t, http.StatusOK, code)
	keys := jwks["keys"].([]any)
	require.Len(t, keys, 1)
	jwk := keys[0].(map[string]any)
	assert.Equal(t, "AKP", jwk["kty"])
	assert.Equal(t, "ML-DSA-65", jwk["alg"])
	assert.NotContains(t, jwk, "priv")

	for name, tok := range map[string]string{"access": access, "id": idToken, "refresh": *login.RefreshToken} {
		h := tokenHeader(t, tok)
		assert.Equal(t, "ML-DSA-65", h["alg"], name)
		assert.Equal(t, jwk["kid"], h["kid"], name)
		verifyWithPublishedKey(t, jwk, tok)
	}

	// at_hash uses SHAKE256 for ML-DSA (OpenID token hash guide).
	idClaims, err := ts.TokenProvider.ParseJWTToken(idToken)
	require.NoError(t, err)
	sum := sha3.SumSHAKE256([]byte(access), 64)
	assert.Equal(t, base64.RawURLEncoding.EncodeToString(sum[:32]), idClaims["at_hash"])

	// Discovery advertises the algorithm.
	code, disc := getJSON(t, ts.HttpProvider.OpenIDConfigurationHandler(), "/.well-known/openid-configuration", nil)
	require.Equal(t, http.StatusOK, code)
	assert.Contains(t, disc["id_token_signing_alg_values_supported"], "ML-DSA-65")

	// The access token is accepted by /userinfo.
	code, info := getJSON(t, ts.HttpProvider.UserInfoHandler(), "/userinfo", http.Header{
		"Authorization":    {"Bearer " + access},
		"X-Authorizer-Url": {testAuthorizerHost(ts)},
	})
	require.Equal(t, http.StatusOK, code, "userinfo: %v", info)
	assert.Equal(t, email, info["email"])

	// The refresh token is accepted and the new tokens are ML-DSA too.
	router := gin.New()
	router.POST("/oauth/token", ts.HttpProvider.TokenHandler())
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {*login.RefreshToken}, "client_id": {cfg.ClientID}}
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/oauth/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Authorizer-URL", testAuthorizerHost(ts))
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var refreshed map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &refreshed))
	verifyWithPublishedKey(t, jwk, refreshed["access_token"].(string))

	// id_token_hint (logout, CIBA) verifies.
	_, err = ts.TokenProvider.ParseIDTokenHint(idToken, time.Hour)
	require.NoError(t, err)
}
