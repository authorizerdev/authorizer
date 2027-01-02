package clientauth

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

func hashOf(t *testing.T, secret string) string {
	t.Helper()
	h, err := bcrypt.GenerateFromPassword([]byte(secret), bcrypt.MinCost)
	require.NoError(t, err)
	return string(h)
}

func TestVerifiedSecrets(t *testing.T) {
	var v verifiedSecrets
	old := hashOf(t, "old")

	require.False(t, v.matches(old, "wrong"))
	require.Empty(t, v.seen, "a wrong secret must not be remembered")
	require.True(t, v.matches(old, "old"))
	require.True(t, v.matches(old, "old"))
	require.Len(t, v.seen, 1)
	require.False(t, v.matches(old, "wrong"), "another secret's success must not help a wrong one")
	require.False(t, v.matches(old, ""))

	// Rotated: the remembered secret stops working with the next request.
	rotated := hashOf(t, "new")
	require.False(t, v.matches(rotated, "old"))
	require.True(t, v.matches(rotated, "new"))

	// A client without a usable hash is never matched.
	require.False(t, v.matches("", ""))
	require.False(t, v.matches("", "old"))

	// Two clients with the same secret have different hashes, so each is checked.
	n := len(v.seen)
	require.True(t, v.matches(hashOf(t, "new"), "new"))
	require.Len(t, v.seen, n+1)

	// Another process cannot reuse or recompute the fingerprints.
	var other verifiedSecrets
	require.True(t, other.matches(rotated, "new"))
	require.NotEqual(t, v.fingerprint(rotated, "new"), other.fingerprint(rotated, "new"))
}

func TestVerifiedSecretsIsBounded(t *testing.T) {
	var v verifiedSecrets
	h := hashOf(t, "s")
	require.True(t, v.matches(h, "s"))
	for i := range maxVerifiedSecrets {
		v.seen[[32]byte{byte(i), byte(i >> 8), byte(i >> 16), 1}] = struct{}{}
	}
	require.True(t, v.matches(hashOf(t, "s"), "s"))
	require.Len(t, v.seen, 1)
}

func TestVerifiedSecretsConcurrently(t *testing.T) {
	var v verifiedSecrets
	h := hashOf(t, "s")
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if !v.matches(h, "s") || v.matches(h, "x") {
				t.Error("wrong answer")
			}
		})
	}
	wg.Wait()
}

// A disabled client must cost a comparison every time, also when its secret was
// remembered while it was active. A fast refusal would confirm a leaked secret.
func TestInactiveClientAlwaysPaysForBcrypt(t *testing.T) {
	calls, real := 0, bcryptMatches
	bcryptMatches = func(h, s string) bool { calls++; return real(h, s) }
	t.Cleanup(func() { bcryptMatches = real })

	client := confidentialClient(t)
	r := newResolver(t, map[string]*schemas.Client{testClientID: client})
	resolve := func(secret string) error {
		_, err := r.ResolveClient(context.Background(), ResolveParams{BodyClientID: testClientID, BodySecret: secret, RequireSecret: true})
		return err
	}
	require.NoError(t, resolve(testClientSecret))
	require.NoError(t, resolve(testClientSecret))
	require.Equal(t, 1, calls, "an active client pays once")
	for range 2 {
		require.ErrorIs(t, resolve("wrong"), ErrInvalidClient)
	}
	require.Equal(t, 3, calls, "a wrong secret pays every time")

	client.IsActive = false
	for range 2 {
		require.ErrorIs(t, resolve(testClientSecret), ErrInvalidClient)
	}
	require.Equal(t, 5, calls)
}
