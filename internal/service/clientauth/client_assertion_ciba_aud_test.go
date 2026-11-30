package clientauth

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// CIBA Core 1.0 §7.1: at the backchannel endpoint the issuer, token endpoint
// and backchannel endpoint URLs must all be accepted as a client assertion's
// audience. The trust row pins the token endpoint (testExpectedAud).
func TestClientAssertion_EquivalentAudiences(t *testing.T) {
	const issuer = "https://authorizer.example.com"
	equivalent := []string{issuer, issuer + "/oauth/token", issuer + "/oauth/bc-authorize"}

	for _, aud := range equivalent {
		t.Run("accepted: "+aud, func(t *testing.T) {
			key := genKey(t)
			r := buildResolver(t, jwksBytes(t, &key.PublicKey, testKID), testSubject)
			claims := validClaims()
			claims["aud"] = aud
			params := assertionParams(signRS256(t, key, testKID, claims))
			params.EquivalentAudiences = equivalent
			client, err := r.ResolveClient(context.Background(), params)
			require.NoError(t, err)
			assert.Equal(t, testSAClientPK, client.ID)
		})
	}

	t.Run("without EquivalentAudiences the match stays exact", func(t *testing.T) {
		key := genKey(t)
		r := buildResolver(t, jwksBytes(t, &key.PublicKey, testKID), testSubject)
		claims := validClaims()
		claims["aud"] = issuer
		_, err := r.ResolveClient(context.Background(), assertionParams(signRS256(t, key, testKID, claims)))
		assert.ErrorIs(t, err, ErrInvalidClient)
	})

	t.Run("an unrelated audience is still refused", func(t *testing.T) {
		key := genKey(t)
		r := buildResolver(t, jwksBytes(t, &key.PublicKey, testKID), testSubject)
		claims := validClaims()
		claims["aud"] = "https://some-other-service.example.com"
		params := assertionParams(signRS256(t, key, testKID, claims))
		params.EquivalentAudiences = equivalent
		_, err := r.ResolveClient(context.Background(), params)
		assert.ErrorIs(t, err, ErrInvalidClient)
	})

	t.Run("no widening when expected_aud is not one of them", func(t *testing.T) {
		key := genKey(t)
		r := buildResolver(t, jwksBytes(t, &key.PublicKey, testKID), testSubject)
		claims := validClaims()
		claims["aud"] = "https://other.example.com"
		params := assertionParams(signRS256(t, key, testKID, claims))
		params.EquivalentAudiences = []string{"https://other.example.com", "https://other.example.com/oauth/token"}
		_, err := r.ResolveClient(context.Background(), params)
		assert.ErrorIs(t, err, ErrInvalidClient)
	})
}
