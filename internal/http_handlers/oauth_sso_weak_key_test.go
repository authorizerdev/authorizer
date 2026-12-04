package http_handlers

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"strings"
	"sync"
	"testing"

	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v4"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/metrics"
)

// The verifier reports the key an ID token was actually verified with.
func TestSSOIDTokenReportsVerifyingKey(t *testing.T) {
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	jwks := &jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &ec.PublicKey, KeyID: "ec-kid", Algorithm: "ES256", Use: "sig"}}}
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, ssoValidClaims())
	tok.Header["kid"] = "ec-kid"
	raw, err := tok.SignedString(ec)
	require.NoError(t, err)

	flow, conn := ssoFlowAndConn()
	claims, vk, err := verifyIDTokenKey(flow, conn, raw, jwks)
	require.NoError(t, err, "an ES256 ID token must still verify")
	assert.Equal(t, ssoTestSubject, claims["sub"])
	assert.Equal(t, "ES256", vk.alg)
	assert.Equal(t, "ec-kid", vk.kid)
	assert.Equal(t, &ec.PublicKey, vk.key)
}

// A weak SSO connection key is counted on every login and logged once per
// connection key; a strong one is neither.
func TestSSOWeakKeyCountedAndLoggedOnce(t *testing.T) {
	weakSSOKeyWarned = sync.Map{}
	t.Cleanup(func() { weakSSOKeyWarned = sync.Map{} })

	var buf bytes.Buffer
	logger := zerolog.New(&buf)
	_, conn := ssoFlowAndConn()
	conn.ID = "conn-1"

	weak := ssoGenKey(t) // RSA-2048
	count := func() float64 {
		return testutil.ToFloat64(metrics.WeakSignatureVerificationsTotal.WithLabelValues("sso_id_token", "RS256"))
	}
	before := count()
	for i := 0; i < 3; i++ {
		noteWeakSSOKey(&logger, conn, ssoVerifiedKey{alg: "RS256", kid: "k1", key: &weak.PublicKey})
	}
	assert.Equal(t, before+3, count())
	assert.Equal(t, 1, strings.Count(buf.String(), `"key":"RSA-2048"`))
	assert.Contains(t, buf.String(), `"connection_id":"conn-1"`)

	buf.Reset()
	ec, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	before = testutil.ToFloat64(metrics.WeakSignatureVerificationsTotal.WithLabelValues("sso_id_token", "ES384"))
	noteWeakSSOKey(&logger, conn, ssoVerifiedKey{alg: "ES384", kid: "k2", key: &ec.PublicKey})
	assert.Equal(t, before, testutil.ToFloat64(metrics.WeakSignatureVerificationsTotal.WithLabelValues("sso_id_token", "ES384")))
	assert.Empty(t, buf.String())
}
