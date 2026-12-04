package service

import (
	"sync"

	"golang.org/x/crypto/bcrypt"

	"github.com/authorizerdev/authorizer/internal/crypto"
)

// Decoy bcrypt hashes, one per cost, built on first use rather than at package
// load: a hash at crypto.PasswordHashCost takes about 200ms to build, and every
// binary and test that imports this package would otherwise pay it at start-up.
// Each cost has its own sync.Once, so building one decoy never makes a request
// that needs another wait.
var (
	decoyOnce   [crypto.PasswordHashCost + 1]sync.Once
	decoyHashes [crypto.PasswordHashCost + 1][]byte
)

// compareHashAndPassword is bcrypt.CompareHashAndPassword, held in a variable
// so tests can see which costs a password check spends.
var compareHashAndPassword = bcrypt.CompareHashAndPassword

// decoyHash returns the decoy hash at cost, for bcrypt.MinCost <= cost <=
// crypto.PasswordHashCost.
func decoyHash(cost int) []byte {
	decoyOnce[cost].Do(func() {
		decoyHashes[cost], _ = bcrypt.GenerateFromPassword([]byte("dummy-password-for-timing"), cost)
	})
	return decoyHashes[cost]
}

// performDecoyPasswordCheck spends the same bcrypt work as checking a password
// hash written today, on paths that have no hash to check: an unknown account,
// an account without a password, or an address that is already registered at
// signup. A cheaper decoy would answer faster for accounts that do not exist
// and let anyone enumerate registered emails and phone numbers by timing.
func performDecoyPasswordCheck(password string) {
	_ = compareHashAndPassword(decoyHash(crypto.PasswordHashCost), []byte(password))
}

// padPasswordCheck tops up the bcrypt work spent checking storedHash so the
// total matches a check at crypto.PasswordHashCost. Hashes written before
// 2.4.0 have cost 10 and would otherwise answer faster than the decoy, so
// dormant older accounts would stand out by timing.
//
// bcrypt work doubles with each cost step, so a cost-c check followed by decoy
// checks at c, c+1, ..., PasswordHashCost-1 costs
// 2^c + (2^c + ... + 2^(PasswordHashCost-1)) = 2^PasswordHashCost.
// It runs whether or not the password matched, and writes nothing.
func padPasswordCheck(storedHash []byte, password string) {
	cost, err := bcrypt.Cost(storedHash)
	if err != nil {
		return
	}
	for c := cost; c < crypto.PasswordHashCost; c++ {
		_ = compareHashAndPassword(decoyHash(c), []byte(password))
	}
}
