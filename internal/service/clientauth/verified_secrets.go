package clientauth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"sync"

	"golang.org/x/crypto/bcrypt"
)

// maxVerifiedSecrets bounds the memory used. Past it the cache starts over,
// which costs each client one bcrypt comparison.
const maxVerifiedSecrets = 10000

// verifiedSecrets remembers which client secrets bcrypt has already accepted,
// so that a busy confidential client does not pay for bcrypt on every token
// request. The stored hash stays the only source of truth:
//
//   - Only a success is remembered. A wrong secret always costs a full bcrypt
//     comparison, so guessing is as slow as before, and as slow for a known
//     client as for an unknown one (performDummyCompare).
//   - An entry covers the stored hash as well as the secret, and the caller
//     reads that hash from storage on every request. Rotating the secret
//     therefore takes effect at once, on every server.
//   - Entries are HMACs under a random key that never leaves this process. They
//     reveal nothing about the secret without it, and are never stored.
type verifiedSecrets struct {
	once sync.Once
	key  [sha256.Size]byte
	ok   bool // whether key was generated

	mu   sync.RWMutex
	seen map[[sha256.Size]byte]struct{}
}

// matches reports whether secret is the one storedHash was made from.
func (v *verifiedSecrets) matches(storedHash, secret string) bool {
	v.once.Do(func() {
		_, err := rand.Read(v.key[:])
		v.ok = err == nil
		v.seen = map[[sha256.Size]byte]struct{}{}
	})
	if !v.ok {
		return bcryptMatches(storedHash, secret)
	}
	id := v.fingerprint(storedHash, secret)
	v.mu.RLock()
	_, known := v.seen[id]
	v.mu.RUnlock()
	if known {
		return true
	}
	if !bcryptMatches(storedHash, secret) {
		return false
	}
	v.mu.Lock()
	if len(v.seen) >= maxVerifiedSecrets {
		clear(v.seen)
	}
	v.seen[id] = struct{}{}
	v.mu.Unlock()
	return true
}

func (v *verifiedSecrets) fingerprint(storedHash, secret string) (id [sha256.Size]byte) {
	m := hmac.New(sha256.New, v.key[:])
	// A bcrypt hash never contains a zero byte, so the two cannot run together.
	m.Write([]byte(storedHash))
	m.Write([]byte{0})
	m.Write([]byte(secret))
	m.Sum(id[:0])
	return id
}

// bcryptMatches is held in a variable so tests can count the comparisons.
var bcryptMatches = func(storedHash, secret string) bool {
	return bcrypt.CompareHashAndPassword([]byte(storedHash), []byte(secret)) == nil
}
