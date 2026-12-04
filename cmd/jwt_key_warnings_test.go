package cmd

import (
	"crypto/rand"
	"crypto/rsa"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/crypto"
)

func rsaKeyPEM(t *testing.T, bits int) (string, string) {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, bits)
	require.NoError(t, err)
	priv, pub, err := crypto.AsRSAStr(k, &k.PublicKey)
	require.NoError(t, err)
	return priv, pub
}

// Weak JWT signing keys keep working; the server logs one warning per weak
// key at start-up, with how to rotate. Strong and HMAC keys log nothing.
func TestJWTKeyStrengthWarnings(t *testing.T) {
	p1024, pub1024 := rsaKeyPEM(t, 1024)
	p2048, pub2048 := rsaKeyPEM(t, 2048)
	p3072, pub3072 := rsaKeyPEM(t, 3072)
	_, pES256, pubES256, _, err := crypto.NewECDSAKey("ES256", "k")
	require.NoError(t, err)
	_, pES384, pubES384, _, err := crypto.NewECDSAKey("ES384", "k")
	require.NoError(t, err)

	const primaryRotation = "the current key as --jwt-secondary-*"
	const secondaryAdvice = "only verifies tokens issued before the rotation"

	cases := []struct {
		name     string
		cfg      config.Config
		contains []string
	}{
		{"RSA-1024", config.Config{JWTType: "RS256", JWTPrivateKey: p1024, JWTPublicKey: pub1024},
			[]string{"--jwt-type RS256", "1024 bits", "NIST SP 800-131A", primaryRotation}},
		{"RSA-2048", config.Config{JWTType: "RS256", JWTPrivateKey: p2048, JWTPublicKey: pub2048},
			[]string{"--jwt-type RS256", "2048 bits", "CNSA", primaryRotation}},
		{"RSA-2048 sized from the signing key", config.Config{JWTType: "RS512", JWTPrivateKey: p2048, JWTPublicKey: pub3072},
			[]string{"2048 bits"}},
		{"RSA-3072", config.Config{JWTType: "RS256", JWTPrivateKey: p3072, JWTPublicKey: pub3072}, nil},
		{"ES256", config.Config{JWTType: "ES256", JWTPrivateKey: pES256, JWTPublicKey: pubES256},
			[]string{"--jwt-type ES256", "P-256", "CNSA", primaryRotation}},
		{"ES384", config.Config{JWTType: "ES384", JWTPrivateKey: pES384, JWTPublicKey: pubES384}, nil},
		{"HS256", config.Config{JWTType: "HS256", JWTSecret: "s"}, nil},
		{"unparseable RSA is left to token signing", config.Config{JWTType: "RS256", JWTPrivateKey: "garbage", JWTPublicKey: "garbage"}, nil},
		{"strong primary, weak secondary", config.Config{
			JWTType: "ES384", JWTPrivateKey: pES384, JWTPublicKey: pubES384,
			JWTSecondaryType: "RS256", JWTSecondaryPublicKey: pub2048,
		}, []string{"--jwt-secondary-type RS256", "2048 bits", secondaryAdvice}},
		{"ES256 secondary", config.Config{
			JWTType: "RS256", JWTPrivateKey: p3072, JWTPublicKey: pub3072,
			JWTSecondaryType: "ES256", JWTSecondaryPublicKey: pubES256,
		}, []string{"--jwt-secondary-type ES256", secondaryAdvice}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := jwtKeyStrengthWarnings(&c.cfg)
			if c.contains == nil {
				assert.Empty(t, w)
				return
			}
			require.Len(t, w, 1)
			for _, s := range c.contains {
				assert.Contains(t, w[0], s)
			}
			assert.NotContains(t, w[0], "refused", "a warning must not promise a future breaking change")
		})
	}
}
