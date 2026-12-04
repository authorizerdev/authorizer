package token

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/crypto"
)

func mldsaTestdata(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../crypto/testdata/mldsa/" + name)
	require.NoError(t, err)
	return string(b)
}

func newTokenProvider(t *testing.T, cfg *config.Config) *provider {
	t.Helper()
	logger := zerolog.Nop()
	p, err := New(cfg, &Dependencies{Log: &logger})
	require.NoError(t, err)
	return p.(*provider)
}

func mldsaConfig(t *testing.T, alg string) *config.Config {
	t.Helper()
	priv, pub, err := crypto.NewMLDSAKey(alg)
	require.NoError(t, err)
	return &config.Config{JWTType: alg, JWTPrivateKey: priv, JWTPublicKey: pub}
}

func freshClaims() jwt.MapClaims {
	now := time.Now()
	return jwt.MapClaims{"sub": "user-1", "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
}

// Every ML-DSA parameter set signs and verifies, and the token names its key.
func TestMLDSASignAndVerify(t *testing.T) {
	for _, alg := range []string{"ML-DSA-44", "ML-DSA-65", "ML-DSA-87"} {
		t.Run(alg, func(t *testing.T) {
			p := newTokenProvider(t, mldsaConfig(t, alg))
			tok, err := p.SignJWTToken(freshClaims())
			require.NoError(t, err)

			parsed, _, err := jwt.NewParser().ParseUnverified(tok, jwt.MapClaims{})
			require.NoError(t, err)
			assert.Equal(t, alg, parsed.Header["alg"])
			pk, err := crypto.ParseMLDSAPublicKeyFromPemStr(alg, p.config.JWTPublicKey)
			require.NoError(t, err)
			kid, err := crypto.KeyID(pk)
			require.NoError(t, err)
			assert.Equal(t, kid, parsed.Header["kid"])

			claims, err := p.ParseJWTToken(tok)
			require.NoError(t, err)
			assert.Equal(t, "user-1", claims["sub"])
		})
	}
}

// A JWT signed by OpenSSL (an independent ML-DSA implementation) over the
// RFC 7515 signing input verifies: same signing input, empty context string
// and signature encoding as RFC 9964.
func TestMLDSAVerifiesOpenSSLSignedJWT(t *testing.T) {
	p := newTokenProvider(t, &config.Config{
		JWTType:       "ML-DSA-65",
		JWTPrivateKey: mldsaTestdata(t, "mldsa65-private.pem"),
		JWTPublicKey:  mldsaTestdata(t, "mldsa65-public.pem"),
	})
	claims, err := p.ParseJWTToken(strings.TrimSpace(mldsaTestdata(t, "openssl-signed.jwt")))
	require.NoError(t, err)
	assert.Equal(t, "openssl-interop", claims["sub"])
}

// Tokens that must not verify: tampered, another parameter set, another
// algorithm family, and alg confusion in both directions.
func TestMLDSARejects(t *testing.T) {
	p65 := newTokenProvider(t, mldsaConfig(t, "ML-DSA-65"))
	good, err := p65.SignJWTToken(freshClaims())
	require.NoError(t, err)

	parts := strings.Split(good, ".")
	sig := []byte(parts[2])
	if sig[10] == 'A' {
		sig[10] = 'B'
	} else {
		sig[10] = 'A'
	}
	_, err = p65.ParseJWTToken(parts[0] + "." + parts[1] + "." + string(sig))
	assert.Error(t, err, "tampered signature")

	other65 := newTokenProvider(t, mldsaConfig(t, "ML-DSA-65"))
	_, err = other65.ParseJWTToken(good)
	assert.Error(t, err, "another ML-DSA-65 key")

	p44 := newTokenProvider(t, mldsaConfig(t, "ML-DSA-44"))
	tok44, err := p44.SignJWTToken(freshClaims())
	require.NoError(t, err)
	_, err = p65.ParseJWTToken(tok44)
	assert.Error(t, err, "ML-DSA-44 token under an ML-DSA-65 config")

	_, rsaPriv, rsaPub, _, err := crypto.NewRSAKey("RS256", "k")
	require.NoError(t, err)
	pRSA := newTokenProvider(t, &config.Config{JWTType: "RS256", JWTPrivateKey: rsaPriv, JWTPublicKey: rsaPub})
	rsaTok, err := pRSA.SignJWTToken(freshClaims())
	require.NoError(t, err)
	_, err = p65.ParseJWTToken(rsaTok)
	assert.Error(t, err, "RS256 token under an ML-DSA config")
	_, err = pRSA.ParseJWTToken(good)
	assert.Error(t, err, "ML-DSA token under an RS256 config")

	hsTok := jwt.NewWithClaims(jwt.SigningMethodHS256, freshClaims())
	hsSigned, err := hsTok.SignedString([]byte(p65.config.JWTPublicKey))
	require.NoError(t, err)
	_, err = p65.ParseJWTToken(hsSigned)
	assert.Error(t, err, "HS256 keyed with the ML-DSA public key")

	none := parts[0] + "." + parts[1] + "."
	_, err = p65.ParseJWTToken(none)
	assert.Error(t, err, "empty signature")
}

// Rotation in both directions with the secondary key, so a deployment can
// move from RS256 to ML-DSA (and back) without invalidating tokens.
func TestMLDSARotationWithSecondaryKey(t *testing.T) {
	_, rsaPriv, rsaPub, _, err := crypto.NewRSAKey("RS256", "k")
	require.NoError(t, err)
	ml := mldsaConfig(t, "ML-DSA-65")

	rsaOnly := newTokenProvider(t, &config.Config{JWTType: "RS256", JWTPrivateKey: rsaPriv, JWTPublicKey: rsaPub})
	rsaTok, err := rsaOnly.SignJWTToken(freshClaims())
	require.NoError(t, err)
	mlOnly := newTokenProvider(t, ml)
	mlTok, err := mlOnly.SignJWTToken(freshClaims())
	require.NoError(t, err)

	toML := newTokenProvider(t, &config.Config{
		JWTType: "ML-DSA-65", JWTPrivateKey: ml.JWTPrivateKey, JWTPublicKey: ml.JWTPublicKey,
		JWTSecondaryType: "RS256", JWTSecondaryPublicKey: rsaPub,
	})
	_, err = toML.ParseJWTToken(rsaTok)
	assert.NoError(t, err, "RS256 token verifies by the RS256 secondary after moving to ML-DSA")
	_, err = toML.ParseJWTToken(mlTok)
	assert.NoError(t, err)

	back := newTokenProvider(t, &config.Config{
		JWTType: "RS256", JWTPrivateKey: rsaPriv, JWTPublicKey: rsaPub,
		JWTSecondaryType: "ML-DSA-65", JWTSecondaryPublicKey: ml.JWTPublicKey,
	})
	_, err = back.ParseJWTToken(mlTok)
	assert.NoError(t, err, "ML-DSA token verifies by the ML-DSA secondary")
}

// Misconfigured ML-DSA keys stop the server at start-up instead of failing
// the first login. ML-DSA is new, so no existing deployment can be affected.
func TestNewRejectsBadMLDSAKeys(t *testing.T) {
	logger := zerolog.Nop()
	good := mldsaConfig(t, "ML-DSA-65")
	other := mldsaConfig(t, "ML-DSA-65")
	k44 := mldsaConfig(t, "ML-DSA-44")
	for name, tc := range map[string]struct {
		cfg  config.Config
		want string
	}{
		"missing private key":       {config.Config{JWTType: "ML-DSA-65", JWTPublicKey: good.JWTPublicKey}, "private key"},
		"missing public key":        {config.Config{JWTType: "ML-DSA-65", JWTPrivateKey: good.JWTPrivateKey}, "public key"},
		"seed and expanded private": {config.Config{JWTType: "ML-DSA-65", JWTPrivateKey: mldsaTestdata(t, "mldsa65-private-seed-and-expanded.pem"), JWTPublicKey: good.JWTPublicKey}, "seed-only"},
		"mismatched pair":           {config.Config{JWTType: "ML-DSA-65", JWTPrivateKey: good.JWTPrivateKey, JWTPublicKey: other.JWTPublicKey}, "do not match"},
		"wrong parameter set":       {config.Config{JWTType: "ML-DSA-65", JWTPrivateKey: k44.JWTPrivateKey, JWTPublicKey: k44.JWTPublicKey}, "ML-DSA-44"},
		// Verification tokens (signup, magic link, password reset) are stored in
		// a DynamoDB index key, capped at 2048 bytes; ML-DSA tokens are larger.
		"DynamoDB": {config.Config{JWTType: "ML-DSA-44", JWTPrivateKey: k44.JWTPrivateKey, JWTPublicKey: k44.JWTPublicKey, DatabaseType: "dynamodb"}, "dynamodb"},
		"bad secondary public key": {config.Config{
			JWTType: "ML-DSA-65", JWTPrivateKey: good.JWTPrivateKey, JWTPublicKey: good.JWTPublicKey,
			JWTSecondaryType: "ML-DSA-87", JWTSecondaryPublicKey: good.JWTPublicKey,
		}, "secondary"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := New(&tc.cfg, &Dependencies{Log: &logger})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}
