package token

import (
	"bytes"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/crypto"
)

// forgeHS signs claims with HMAC under key, as an attacker who knows (or
// guesses) the key would.
func forgeHS(t *testing.T, alg string, key []byte) string {
	t.Helper()
	now := time.Now()
	s, err := jwt.NewWithClaims(jwt.GetSigningMethod(alg), jwt.MapClaims{
		"sub": "victim", "token_type": "id_token", "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	}).SignedString(key)
	require.NoError(t, err)
	return s
}

// An HMAC secondary configured without --jwt-secondary-secret has no key to
// verify with. Its empty secret must never be used as the HMAC key: anyone can
// sign with an empty key, so every token would be forgeable. The server still
// starts (the secondary never verified a legitimate token, so nothing that
// worked stops working), says the secondary is ignored, and the primary keeps
// working.
func TestHMACSecondaryWithoutSecretNeverVerifies(t *testing.T) {
	_, priv, pub, _, err := crypto.NewRSAKey("RS256", "k")
	require.NoError(t, err)
	for _, alg := range []string{"HS256", "HS384", "HS512"} {
		t.Run(alg, func(t *testing.T) {
			var logs bytes.Buffer
			logger := zerolog.New(&logs)
			p, err := New(&config.Config{
				JWTType: "RS256", JWTPrivateKey: priv, JWTPublicKey: pub,
				JWTSecondaryType: alg,
			}, &Dependencies{Log: &logger})
			require.NoError(t, err, "a config that started before still starts")
			assert.Contains(t, logs.String(), "--jwt-secondary-secret")

			forged := forgeHS(t, alg, []byte(""))
			_, err = p.ParseJWTToken(forged)
			assert.Error(t, err, "a token signed with an empty HMAC key must not verify")
			_, err = p.ParseIDTokenHint(forged, 30*24*time.Hour)
			assert.Error(t, err, "nor as an id_token_hint")
		})
	}
}

// An empty HMAC key is refused on the primary path too, whatever the config.
func TestParseRefusesEmptyHMACKey(t *testing.T) {
	logger := zerolog.Nop()
	p := &provider{config: &config.Config{JWTType: "HS256"}, dependencies: &Dependencies{Log: &logger}}
	_, err := p.parseJWTWithKey(forgeHS(t, "HS256", []byte("")), "HS256", "", "")
	assert.Error(t, err)
}

// A correctly configured HMAC secondary keeps verifying the tokens it signed.
func TestHMACSecondaryWithSecretStillVerifies(t *testing.T) {
	_, priv, pub, _, err := crypto.NewRSAKey("RS256", "k")
	require.NoError(t, err)
	logger := zerolog.Nop()
	p, err := New(&config.Config{
		JWTType: "RS256", JWTPrivateKey: priv, JWTPublicKey: pub,
		JWTSecondaryType: "HS256", JWTSecondarySecret: "old-secret",
	}, &Dependencies{Log: &logger})
	require.NoError(t, err)
	_, err = p.ParseJWTToken(forgeHS(t, "HS256", []byte("old-secret")))
	assert.NoError(t, err)
}
