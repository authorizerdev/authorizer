package http_handlers

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// storedSAMLKey returns a SAML IdP key row as the IdP stores it, for an RSA key
// of the given size, under a fresh ID.
func storedSAMLKey(t *testing.T, secret string, bits int) *schemas.SAMLIDPKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, bits)
	require.NoError(t, err)
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "idp"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	enc, err := crypto.EncryptAES(secret, crypto.ExportRsaPrivateKeyAsPemStr(key))
	require.NoError(t, err)
	return &schemas.SAMLIDPKey{
		ID: uuid.NewString(), OrgID: "org-" + uuid.NewString(), PrivateKeyEnc: enc,
		CertPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
	}
}

// A signing key below 3072 bits (every key made before this release) keeps
// working and is logged once per key, not on every assertion. A 3072-bit key
// is not logged.
func TestParseSigningKeyWarnsOncePerWeakKey(t *testing.T) {
	var buf bytes.Buffer
	logger := zerolog.New(&buf)
	secret := "test-client-secret"
	h := &httpProvider{
		Config:       &config.Config{ClientSecret: secret},
		Dependencies: Dependencies{Log: &logger},
	}

	weak := storedSAMLKey(t, secret, 2048)
	for i := 0; i < 3; i++ {
		priv, _, err := h.parseSigningKey(weak)
		require.NoError(t, err, "a 2048-bit key must keep signing")
		assert.Equal(t, 2048, priv.N.BitLen())
	}
	assert.Equal(t, 1, strings.Count(buf.String(), weak.ID), "one warning per weak key")
	assert.Contains(t, buf.String(), "_rotate_saml_idp_cert")
	assert.Contains(t, buf.String(), `"bits":2048`)

	buf.Reset()
	strong := storedSAMLKey(t, secret, crypto.SAMLSigningKeyBits)
	_, _, err := h.parseSigningKey(strong)
	require.NoError(t, err)
	assert.Empty(t, buf.String(), "a 3072-bit key is not warned about")
}
