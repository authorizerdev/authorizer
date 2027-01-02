package service

import (
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/crypto"
)

// recordWork counts the bcrypt work and the Argon2id checks that are spent.
// Only the password "right" matches.
func recordWork(t *testing.T) (bcryptWork, argon2idChecks *int) {
	t.Helper()
	bcryptWork, argon2idChecks = new(int), new(int)
	orig := compareHashAndPassword
	compareHashAndPassword = func(hash, password []byte) error {
		if crypto.IsArgon2idHash(hash) {
			*argon2idChecks++
		} else {
			c, err := bcrypt.Cost(hash)
			require.NoError(t, err)
			*bcryptWork += work(c)
		}
		if string(password) == "right" {
			return nil
		}
		return bcrypt.ErrMismatchedHashAndPassword
	}
	t.Cleanup(func() { compareHashAndPassword = orig })
	return bcryptWork, argon2idChecks
}

// With both kinds of hash in use, every failed login must cost the same, or the
// time would tell which accounts exist and which are old.
func TestFailedLoginsCostTheSameForEveryHash(t *testing.T) {
	stored := map[string]string{"argon2id": string(crypto.DecoyArgon2idHash)}
	for name, cost := range map[string]int{"old bcrypt": 10, "bcrypt": crypto.PasswordHashCost} {
		h, err := bcrypt.GenerateFromPassword([]byte("x"), cost)
		require.NoError(t, err)
		stored[name] = string(h)
	}
	full := work(crypto.PasswordHashCost)

	for name, p := range map[string]*provider{
		"switched on": {Config: &config.Config{PasswordHash: crypto.PasswordHashArgon2id}},
		"switched back, after an argon2id login": func() *provider {
			p := &provider{Config: &config.Config{PasswordHash: crypto.PasswordHashBcrypt}}
			recordWork(t)
			require.NoError(t, p.checkPassword(stored["argon2id"], "right"))
			return p
		}(),
	} {
		for account, hash := range stored {
			b, a := recordWork(t)
			require.Error(t, p.checkPassword(hash, "wrong"))
			require.Equal(t, []int{full, 1}, []int{*b, *a}, "%s: wrong password, %s account", name, account)
		}
		b, a := recordWork(t)
		p.performDecoyLoginCheck("wrong")
		require.Equal(t, []int{full, 1}, []int{*b, *a}, "%s: unknown account", name)

		// A correct password pays for its own hash only.
		b, a = recordWork(t)
		require.NoError(t, p.checkPassword(stored["argon2id"], "right"))
		require.Equal(t, []int{0, 1}, []int{*b, *a}, name)
		b, a = recordWork(t)
		require.NoError(t, p.checkPassword(stored["bcrypt"], "right"))
		require.Equal(t, []int{full, 0}, []int{*b, *a}, name)
	}

	// Never switched on: bcrypt alone, as before.
	p := &provider{Config: &config.Config{}}
	b, a := recordWork(t)
	require.Error(t, p.checkPassword(stored["bcrypt"], "wrong"))
	require.Equal(t, []int{full, 0}, []int{*b, *a})
	b, a = recordWork(t)
	p.performDecoyLoginCheck("wrong")
	require.Equal(t, []int{full, 0}, []int{*b, *a})
}

// A registered address must cost what hashing the password of a new one does.
func TestSignupDecoyFollowsThePasswordHash(t *testing.T) {
	b, a := recordWork(t)
	(&provider{Config: &config.Config{PasswordHash: crypto.PasswordHashArgon2id}}).performDecoySignupHash()
	require.Equal(t, []int{0, 1}, []int{*b, *a})
}

func TestNewRejectsAnUnknownPasswordHash(t *testing.T) {
	_, err := New(&config.Config{PasswordHash: "md5"}, &Dependencies{})
	require.ErrorContains(t, err, "--password-hash=md5 is not supported")
	for _, ok := range []string{"", crypto.PasswordHashBcrypt, crypto.PasswordHashArgon2id} {
		_, err := New(&config.Config{PasswordHash: ok}, &Dependencies{})
		require.NoError(t, err)
	}
}
