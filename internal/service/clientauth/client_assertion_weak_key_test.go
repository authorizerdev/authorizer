package clientauth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v4"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/metrics"
)

// Client assertions from a trusted issuer signed with a weak key (ES256 or
// RSA under 3072 bits) keep authenticating. Each is counted, and logged once
// per issuer key. A 3072-bit key is neither counted nor logged.
func TestWeakIssuerKeysAcceptedCountedAndLoggedOnce(t *testing.T) {
	weakAssertionKeyWarned = sync.Map{}
	t.Cleanup(func() { weakAssertionKeyWarned = sync.Map{} })

	withLog := func(p *provider) *bytes.Buffer {
		var buf bytes.Buffer
		l := zerolog.New(&buf)
		p.Log = &l
		return &buf
	}
	count := func(alg string) float64 {
		return testutil.ToFloat64(metrics.WeakSignatureVerificationsTotal.WithLabelValues("client_assertion", alg))
	}

	// ES256
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	set, err := json.Marshal(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &ec.PublicKey, KeyID: "ec-kid", Algorithm: "ES256", Use: "sig"}}})
	require.NoError(t, err)
	r := buildResolver(t, set, testSubject)
	buf := withLog(r)
	before := count("ES256")
	for i := 0; i < 2; i++ {
		tok := jwt.NewWithClaims(jwt.SigningMethodES256, validClaims())
		tok.Header["kid"] = "ec-kid"
		signed, err := tok.SignedString(ec)
		require.NoError(t, err)
		client, err := r.ResolveClient(context.Background(), assertionParams(signed))
		require.NoError(t, err, "an ES256 assertion must still authenticate")
		assert.Equal(t, testSAClientPK, client.ID)
	}
	assert.Equal(t, before+2, count("ES256"), "each weak verification is counted")
	assert.Equal(t, 1, strings.Count(buf.String(), `"key":"P-256"`), "logged once per issuer key")
	assert.Contains(t, buf.String(), `"kid":"ec-kid"`)

	// RSA-2048
	rk, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	r = buildResolver(t, jwksBytes(t, &rk.PublicKey, testKID), testSubject)
	buf = withLog(r)
	before = count("RS256")
	_, err = r.ResolveClient(context.Background(), assertionParams(signRS256(t, rk, testKID, validClaims())))
	require.NoError(t, err, "an RSA-2048 assertion must still authenticate")
	assert.Equal(t, before+1, count("RS256"))
	assert.Contains(t, buf.String(), `"key":"RSA-2048"`)

	// A weak-key assertion that is then rejected (expired, or replayed) is
	// neither counted nor logged: the metric and the warning mean "accepted".
	// (buildResolver reuses one issuer row, already warned about for
	// RSA-2048 above; start this section with an empty warn-once set.)
	weakAssertionKeyWarned = sync.Map{}
	ex, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	r = buildResolver(t, jwksBytes(t, &ex.PublicKey, "expired-kid"), testSubject)
	buf = withLog(r)
	before = count("RS256")
	expired := validClaims()
	expired["iat"] = time.Now().Add(-time.Hour).Unix()
	expired["exp"] = time.Now().Add(-30 * time.Minute).Unix()
	_, err = r.ResolveClient(context.Background(), assertionParams(signRS256(t, ex, "expired-kid", expired)))
	require.Error(t, err)
	replayed := signRS256(t, ex, "expired-kid", validClaims())
	_, err = r.ResolveClient(context.Background(), assertionParams(replayed))
	require.NoError(t, err)
	for i := 0; i < 3; i++ {
		_, err = r.ResolveClient(context.Background(), assertionParams(replayed))
		require.Error(t, err, "replay is rejected")
	}
	assert.Equal(t, before+1, count("RS256"), "only the one accepted assertion is counted")
	assert.Equal(t, 1, strings.Count(buf.String(), `"key":"RSA-2048"`))

	// RSA-3072: not weak.
	strong, err := rsa.GenerateKey(rand.Reader, 3072)
	require.NoError(t, err)
	r = buildResolver(t, jwksBytes(t, &strong.PublicKey, "strong-kid"), testSubject)
	buf = withLog(r)
	before = count("RS256")
	_, err = r.ResolveClient(context.Background(), assertionParams(signRS256(t, strong, "strong-kid", validClaims())))
	require.NoError(t, err)
	assert.Equal(t, before, count("RS256"))
	assert.NotContains(t, buf.String(), "below")
}
