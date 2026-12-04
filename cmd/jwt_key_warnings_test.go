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

// rsa512PEM is a fixed 512-bit RSA key (Go refuses to generate one).
const rsa512PEM = `-----BEGIN RSA PRIVATE KEY-----
MIIBOQIBAAJBAMVbQtunK3nSspGJPINcwbInwFb68Dr7LrxdWeasptvSUljL0Pm4
EI7nQiLCLdsMcIicnrZmR+ZVHMssVa09p58CAwEAAQJAOC4ieiS8W5F/A67tavec
q/pk5l3IxQF77GMmlGPRnAFi/7lCArSs6Er5XWXafd49MqwhZ9rzaIS/jYGOmRtI
AQIhAO4ywFmOj/SOqYYuWLVpRFmTYPSm+8K3TCzzcs+4fiYhAiEA1BseUwcq+Aki
fJu5D3JSCY15vfwlNMeDVlft1KEulb8CIDLJJVOy3qSAykoulYFQSV9j2dcvxxvT
4uzulvsM1fChAiAalyu+DO/+GGcSaBNTNGnEeNACWVHww/JbKLrQJUTJ0QIgYMV4
1iixU/nwy0S4jgLspE0hVaY3xaUNdIp9e+rnC1s=
-----END RSA PRIVATE KEY-----`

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
		absent   []string
	}{
		{"RSA-512", config.Config{JWTType: "RS256", JWTPrivateKey: rsa512PEM, JWTPublicKey: pub1024},
			[]string{"512 bits", "cannot be signed or verified", primaryRotation}, []string{"still works"}},
		{"RSA-1024", config.Config{JWTType: "RS256", JWTPrivateKey: p1024, JWTPublicKey: pub1024},
			[]string{"--jwt-type RS256", "1024 bits", "NIST SP 800-131A", "still works", primaryRotation}, nil},
		{"RSA-2048", config.Config{JWTType: "RS256", JWTPrivateKey: p2048, JWTPublicKey: pub2048},
			[]string{"--jwt-type RS256", "2048 bits", "CNSA 1.0", "3072 bits or more", primaryRotation}, nil},
		{"RSA-2048 sized from the signing key", config.Config{JWTType: "RS512", JWTPrivateKey: p2048, JWTPublicKey: pub3072},
			[]string{"2048 bits"}, nil},
		{"unparseable signing key is not sized from the public key", config.Config{JWTType: "RS256", JWTPrivateKey: "garbage", JWTPublicKey: pub2048}, nil, nil},
		{"RSA-3072", config.Config{JWTType: "RS256", JWTPrivateKey: p3072, JWTPublicKey: pub3072}, nil, nil},
		{"ES256", config.Config{JWTType: "ES256", JWTPrivateKey: pES256, JWTPublicKey: pubES256},
			[]string{"--jwt-type ES256", "P-256", "CNSA 1.0", "ES384 or ES512", primaryRotation}, []string{"RS256"}},
		{"ES256 type with an unparseable key", config.Config{JWTType: "ES256", JWTPrivateKey: "garbage", JWTPublicKey: "garbage"}, nil, nil},
		{"ES256 type with an RSA key", config.Config{JWTType: "ES256", JWTPrivateKey: p3072, JWTPublicKey: pub3072}, nil, nil},
		{"ES384", config.Config{JWTType: "ES384", JWTPrivateKey: pES384, JWTPublicKey: pubES384}, nil, nil},
		{"HS256", config.Config{JWTType: "HS256", JWTSecret: "s"}, nil, nil},
		{"unparseable RSA is left to token signing", config.Config{JWTType: "RS256", JWTPrivateKey: "garbage", JWTPublicKey: "garbage"}, nil, nil},
		{"strong primary, weak secondary", config.Config{
			JWTType: "ES384", JWTPrivateKey: pES384, JWTPublicKey: pubES384,
			JWTSecondaryType: "RS256", JWTSecondaryPublicKey: pub2048,
		}, []string{"--jwt-secondary-type RS256", "2048 bits", secondaryAdvice, "--refresh-token-expires-in", "id_token_hint"}, []string{"3072 bits or more", primaryRotation}},
		{"ES256 secondary", config.Config{
			JWTType: "RS256", JWTPrivateKey: p3072, JWTPublicKey: pub3072,
			JWTSecondaryType: "ES256", JWTSecondaryPublicKey: pubES256,
		}, []string{"--jwt-secondary-type ES256", secondaryAdvice}, []string{"ES384 or ES512"}},
		// Each slot is judged as the server uses it: the primary signs with
		// --jwt-private-key, the secondary verifies with --jwt-secondary-public-key.
		// A key of the wrong kind there never works, so it must not be called working.
		{"RSA public key in the signing-key slot", config.Config{JWTType: "RS256", JWTPrivateKey: pub2048, JWTPublicKey: pub2048}, nil, nil},
		{"ES256 public key in the signing-key slot", config.Config{JWTType: "ES256", JWTPrivateKey: pubES256, JWTPublicKey: pubES256}, nil, nil},
		{"RSA private key in the secondary public-key slot", config.Config{
			JWTType: "RS256", JWTPrivateKey: p3072, JWTPublicKey: pub3072,
			JWTSecondaryType: "RS256", JWTSecondaryPublicKey: p2048,
		}, nil, nil},
		{"ES256 private key in the secondary public-key slot", config.Config{
			JWTType: "RS256", JWTPrivateKey: p3072, JWTPublicKey: pub3072,
			JWTSecondaryType: "ES256", JWTSecondaryPublicKey: pES256,
		}, nil, nil},
		{"ES256 secondary with no keys", config.Config{
			JWTType: "RS256", JWTPrivateKey: p3072, JWTPublicKey: pub3072, JWTSecondaryType: "ES256",
		}, nil, nil},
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
			for _, s := range c.absent {
				assert.NotContains(t, w[0], s)
			}
			assert.NotContains(t, w[0], "refused", "a warning must not promise a future breaking change")
		})
	}
}
