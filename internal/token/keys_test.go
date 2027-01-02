package token

import (
	"errors"
	"sync"
	"testing"

	"github.com/golang-jwt/jwt/v4"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/crypto"
)

func TestCachedKey(t *testing.T) {
	var c keyCache
	calls := 0
	parse := func(pem string) (string, error) {
		calls++
		if pem == "bad" {
			return "", errors.New("bad key")
		}
		return "key " + pem, nil
	}
	for range 2 {
		k, err := cachedKey(&c, "a", "one", parse)
		require.NoError(t, err)
		require.Equal(t, "key one", k)
	}
	require.Equal(t, 1, calls, "parsed once")
	_, _ = cachedKey(&c, "b", "one", parse)
	_, _ = cachedKey(&c, "a", "two", parse)
	require.Equal(t, 3, calls, "another type or key is parsed on its own")
	for range 2 {
		_, err := cachedKey(&c, "a", "bad", parse)
		require.Error(t, err)
	}
	require.Equal(t, 5, calls, "a failure is not kept")
}

// A token must verify only with the key pair it was signed with, also when many
// requests share the cached keys. Run with -race.
func TestCachedKeysSignAndVerify(t *testing.T) {
	_, priv, pub, _, err := crypto.NewRSAKey("RS256", "x")
	require.NoError(t, err)
	_, _, otherPub, _, err := crypto.NewRSAKey("RS256", "x")
	require.NoError(t, err)
	p := &provider{config: &config.Config{JWTType: "RS256", JWTPrivateKey: priv, JWTPublicKey: pub}}
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			tok, err := p.SignJWTToken(jwt.MapClaims{"sub": "u"})
			if err != nil {
				t.Error(err)
				return
			}
			if _, err := p.parseJWTWithKey(tok, "RS256", "", pub); err != nil {
				t.Error(err)
			}
			if _, err := p.parseJWTWithKey(tok, "RS256", "", otherPub); err == nil {
				t.Error("verified with another key")
			}
		})
	}
	wg.Wait()
}
