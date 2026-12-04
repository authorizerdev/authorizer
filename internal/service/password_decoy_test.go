package service

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/authorizerdev/authorizer/internal/crypto"
)

// The decoy hash checked for an unknown account must cost the same as a real
// password hash. A cheaper decoy answers faster for accounts that do not exist,
// which lets anyone enumerate registered emails and phone numbers by timing.
func TestLoginDecoyCostMatchesPasswordHashCost(t *testing.T) {
	loginPerformDummyPasswordCheck("anything")
	cost, err := bcrypt.Cost(loginDummyBcryptHash)
	require.NoError(t, err)
	assert.Equal(t, crypto.PasswordHashCost, cost)
}

func TestSignupDecoyCostMatchesPasswordHashCost(t *testing.T) {
	cost, err := bcrypt.Cost(dummyHash)
	require.NoError(t, err)
	assert.Equal(t, crypto.PasswordHashCost, cost)
}
