package crypto

import (
	"crypto/mldsa"
	"encoding/base64"
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readTestdata(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/mldsa/" + name)
	require.NoError(t, err)
	return string(b)
}

func TestIsMLDSA(t *testing.T) {
	for _, a := range []string{"ML-DSA-44", "ML-DSA-65", "ML-DSA-87"} {
		assert.True(t, IsMLDSA(a), a)
	}
	for _, a := range []string{"", "RS256", "ES256", "HS256", "ML-DSA", "ml-dsa-65", "ML-DSA-65 "} {
		assert.False(t, IsMLDSA(a), a)
	}
}

// RFC 9964 §6 and Appendix A.1: the kid of an AKP key is its RFC 7638
// thumbprint over {"alg","kty","pub"}. The appendix key is ML-DSA-44 from an
// all-zero seed, with kid T4xl70S7MT6Zeq6r9V9fPJGVn76wfnXJ21-gyo0Gu6o.
func TestMLDSAKeyIDMatchesRFC9964Example(t *testing.T) {
	sk, err := mldsa.NewPrivateKey(mldsa.MLDSA44(), make([]byte, 32))
	require.NoError(t, err)
	kid, err := KeyID(sk.PublicKey())
	require.NoError(t, err)
	assert.Equal(t, "T4xl70S7MT6Zeq6r9V9fPJGVn76wfnXJ21-gyo0Gu6o", kid)
}

// Keys as OpenSSL writes them: a seed-only PKCS#8 private key and a PKIX
// public key (testdata generated with OpenSSL 4.1).
func TestParseMLDSAKeysFromOpenSSL(t *testing.T) {
	sk, err := ParseMLDSAPrivateKeyFromPemStr("ML-DSA-65", readTestdata(t, "mldsa65-private.pem"))
	require.NoError(t, err)
	pk, err := ParseMLDSAPublicKeyFromPemStr("ML-DSA-65", readTestdata(t, "mldsa65-public.pem"))
	require.NoError(t, err)
	assert.True(t, sk.PublicKey().Equal(pk), "the pair matches")

	_, err = ParseMLDSAPrivateKeyFromPemStr("ML-DSA-44", readTestdata(t, "mldsa65-private.pem"))
	assert.ErrorContains(t, err, "ML-DSA-65", "a key for another parameter set is refused")
	_, err = ParseMLDSAPublicKeyFromPemStr("ML-DSA-87", readTestdata(t, "mldsa65-public.pem"))
	assert.Error(t, err)

	// OpenSSL's default output carries the seed and the expanded key; Go only
	// reads seed-only keys, so the error must say how to convert.
	_, err = ParseMLDSAPrivateKeyFromPemStr("ML-DSA-65", readTestdata(t, "mldsa65-private-seed-and-expanded.pem"))
	assert.ErrorContains(t, err, "seed-only")

	_, err = ParseMLDSAPrivateKeyFromPemStr("ML-DSA-65", readTestdata(t, "mldsa65-public.pem"))
	assert.Error(t, err)
	_, err = ParseMLDSAPublicKeyFromPemStr("ML-DSA-65", "garbage")
	assert.Error(t, err)
	_, rsaPub, err := func() (string, string, error) {
		_, priv, pub, _, err := NewRSAKey("RS256", "k")
		return priv, pub, err
	}()
	require.NoError(t, err)
	_, err = ParseMLDSAPublicKeyFromPemStr("ML-DSA-65", rsaPub)
	assert.Error(t, err, "an RSA key is not an ML-DSA key")
}

func TestNewMLDSAKeyRoundTrips(t *testing.T) {
	for _, alg := range []string{"ML-DSA-44", "ML-DSA-65", "ML-DSA-87"} {
		priv, pub, err := NewMLDSAKey(alg)
		require.NoError(t, err)
		sk, err := ParseMLDSAPrivateKeyFromPemStr(alg, priv)
		require.NoError(t, err)
		pk, err := ParseMLDSAPublicKeyFromPemStr(alg, pub)
		require.NoError(t, err)
		assert.True(t, sk.PublicKey().Equal(pk), alg)
	}
}

// RFC 9964 §3: an AKP public JWK has kty "AKP", a REQUIRED alg, the public
// key in "pub" (base64url), and MUST NOT carry "priv".
func TestMLDSAPublicJWK(t *testing.T) {
	pk, err := ParseMLDSAPublicKeyFromPemStr("ML-DSA-65", readTestdata(t, "mldsa65-public.pem"))
	require.NoError(t, err)
	kid, err := KeyID(pk)
	require.NoError(t, err)
	raw, err := GetPubJWK("ML-DSA-65", kid, pk)
	require.NoError(t, err)
	var jwk map[string]string
	require.NoError(t, json.Unmarshal([]byte(raw), &jwk))
	assert.Equal(t, "AKP", jwk["kty"])
	assert.Equal(t, "ML-DSA-65", jwk["alg"])
	assert.Equal(t, "sig", jwk["use"])
	assert.Equal(t, kid, jwk["kid"])
	assert.Equal(t, base64.RawURLEncoding.EncodeToString(pk.Bytes()), jwk["pub"])
	_, hasPriv := jwk["priv"]
	assert.False(t, hasPriv)
	assert.Len(t, jwk, 5)
}
