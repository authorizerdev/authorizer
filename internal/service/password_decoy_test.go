package service

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/authorizerdev/authorizer/internal/crypto"
)

// recordCompareCosts replaces the decoy comparison with one that only records
// the bcrypt cost it was asked to spend, and returns the recorded costs.
func recordCompareCosts(t *testing.T) *[]int {
	t.Helper()
	var costs []int
	orig := compareHashAndPassword
	compareHashAndPassword = func(hash, _ []byte) error {
		c, err := bcrypt.Cost(hash)
		require.NoError(t, err)
		costs = append(costs, c)
		return nil
	}
	t.Cleanup(func() { compareHashAndPassword = orig })
	return &costs
}

// work is the relative bcrypt work of checking a hash at each cost: it
// doubles with every cost step.
func work(costs ...int) int {
	total := 0
	for _, c := range costs {
		total += 1 << c
	}
	return total
}

// The decoy hash checked for an unknown account must cost the same as a real
// password hash. A cheaper decoy answers faster for accounts that do not exist,
// which lets anyone enumerate registered emails and phone numbers by timing.
func TestLoginDecoyCostMatchesPasswordHashCost(t *testing.T) {
	cost, err := bcrypt.Cost(decoyHash(crypto.PasswordHashCost))
	require.NoError(t, err)
	assert.Equal(t, crypto.PasswordHashCost, cost)

	costs := recordCompareCosts(t)
	loginPerformDummyPasswordCheck("anything")
	assert.Equal(t, []int{crypto.PasswordHashCost}, *costs)
}

// Signup's "address already registered" path uses the same decoy.
func TestSignupDecoyCostMatchesPasswordHashCost(t *testing.T) {
	costs := recordCompareCosts(t)
	performDecoyPasswordCheck("timing-equalization")
	assert.Equal(t, []int{crypto.PasswordHashCost}, *costs)
}

// Checking a hash written at a lower cost (cost 10 before 2.4.0) is padded so
// the total work equals one check at PasswordHashCost; otherwise older
// accounts answer faster than the decoy for an unknown account.
func TestPasswordCheckIsPaddedToPasswordHashCost(t *testing.T) {
	for _, stored := range []int{bcrypt.MinCost, 10, 11, crypto.PasswordHashCost, crypto.PasswordHashCost + 1} {
		hash, err := bcrypt.GenerateFromPassword([]byte("pw"), stored)
		require.NoError(t, err)
		costs := recordCompareCosts(t)
		padPasswordCheck(hash, "pw")

		want := work(crypto.PasswordHashCost)
		if stored > crypto.PasswordHashCost {
			want = work(stored)
		}
		assert.Equal(t, want, work(append([]int{stored}, *costs...)...), "stored cost %d", stored)
	}
}

// A stored value that is not a bcrypt hash gets no padding (and no panic).
func TestPasswordCheckPaddingIgnoresNonBcrypt(t *testing.T) {
	costs := recordCompareCosts(t)
	padPasswordCheck([]byte("not-a-bcrypt-hash"), "pw")
	assert.Empty(t, *costs)
}
