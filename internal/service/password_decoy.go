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

// compareHashAndPassword is crypto.ComparePassword, held in a variable
// so tests can see which costs a password check spends.
var compareHashAndPassword = crypto.ComparePassword

// decoyHash returns the decoy hash at cost, for bcrypt.MinCost <= cost <=
// crypto.PasswordHashCost.
func decoyHash(cost int) []byte {
	decoyOnce[cost].Do(func() {
		decoyHashes[cost], _ = bcrypt.GenerateFromPassword([]byte("dummy-password-for-timing"), cost)
	})
	return decoyHashes[cost]
}

// checkPassword returns nil if password matches storedHash. It must not tell
// anyone without the password whether the account exists, or how old it is, so
// every failure costs the same as performDecoyLoginCheck. A success costs only
// its own check: whoever knows the password knows that the account exists.
func (p *provider) checkPassword(storedHash, password string) error {
	isArgon2id := crypto.IsArgon2idHash([]byte(storedHash))
	if isArgon2id {
		p.argon2idSeen.Store(true)
	}
	err := compareHashAndPassword([]byte(storedHash), []byte(password))
	if !isArgon2id {
		padPasswordCheck([]byte(storedHash), password)
	}
	if err == nil {
		return nil
	}
	if isArgon2id {
		_ = compareHashAndPassword(decoyHash(crypto.PasswordHashCost), []byte(password))
	} else if p.mayHaveArgon2id() {
		_ = compareHashAndPassword(crypto.DecoyArgon2idHash, []byte(password))
	}
	return err
}

// performDecoyLoginCheck spends the work of a failed password check where there
// is no hash to check: an unknown account, or one without a password. A cheaper
// decoy would answer faster for accounts that do not exist and let anyone
// enumerate registered emails and phone numbers by timing.
func (p *provider) performDecoyLoginCheck(password string) {
	_ = compareHashAndPassword(decoyHash(crypto.PasswordHashCost), []byte(password))
	if p.mayHaveArgon2id() {
		_ = compareHashAndPassword(crypto.DecoyArgon2idHash, []byte(password))
	}
}

// performDecoySignupHash spends the work of hashing a new password, for an
// address that is already registered.
func (p *provider) performDecoySignupHash() {
	hash := decoyHash(crypto.PasswordHashCost)
	if p.PasswordHash == crypto.PasswordHashArgon2id {
		hash = crypto.DecoyArgon2idHash
	}
	_ = compareHashAndPassword(hash, []byte("timing-equalization"))
}

// mayHaveArgon2id reports whether some accounts may have an Argon2id hash next
// to others with bcrypt: it is switched on, or was before and this server has
// met such an account since it started. Deployments that never switch it on pay
// for bcrypt alone.
func (p *provider) mayHaveArgon2id() bool {
	return p.PasswordHash == crypto.PasswordHashArgon2id || p.argon2idSeen.Load()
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
