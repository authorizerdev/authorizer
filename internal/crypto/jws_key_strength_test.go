package crypto

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// WeakJWSKey names a verifying key below current guidance (RSA under 3072
// bits, P-256: NSA's CNSA suite asks for RSA-3072 or P-384), and returns ""
// for everything else.
func TestWeakJWSKey(t *testing.T) {
	rsaKey := func(bits int) *rsa.PublicKey {
		k, err := rsa.GenerateKey(rand.Reader, bits)
		require.NoError(t, err)
		return &k.PublicKey
	}
	ecKey := func(c elliptic.Curve) *ecdsa.PublicKey {
		k, err := ecdsa.GenerateKey(c, rand.Reader)
		require.NoError(t, err)
		return &k.PublicKey
	}
	assert.Equal(t, "RSA-2048", WeakJWSKey(rsaKey(2048)))
	assert.Equal(t, "", WeakJWSKey(rsaKey(3072)))
	assert.Equal(t, "P-256", WeakJWSKey(ecKey(elliptic.P256())))
	assert.Equal(t, "", WeakJWSKey(ecKey(elliptic.P384())))
	assert.Equal(t, "", WeakJWSKey(ecKey(elliptic.P521())))
	assert.Equal(t, "", WeakJWSKey(nil))
	assert.Equal(t, "", WeakJWSKey([]byte("hmac-secret")))
	// Malformed keys never come out of a verified JWKS, but must not panic.
	assert.Equal(t, "", WeakJWSKey((*rsa.PublicKey)(nil)))
	assert.Equal(t, "", WeakJWSKey(&rsa.PublicKey{}))
	assert.Equal(t, "", WeakJWSKey((*ecdsa.PublicKey)(nil)))
	assert.Equal(t, "", WeakJWSKey(&ecdsa.PublicKey{}))
}

func TestTruncateForLog(t *testing.T) {
	assert.Equal(t, "short", TruncateForLog("short"))
	long := strings.Repeat("k", 1<<16)
	assert.Equal(t, strings.Repeat("k", 64)+"...", TruncateForLog(long))
}
