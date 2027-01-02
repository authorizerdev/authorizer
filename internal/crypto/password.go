package crypto

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"runtime"
	"strings"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/bcrypt"
)

// Values of --password-hash.
const (
	PasswordHashBcrypt   = "bcrypt"
	PasswordHashArgon2id = "argon2id"
)

// Argon2id settings for new hashes, chosen to be about as hard to attack on a
// GPU as bcrypt at PasswordHashCost. Like bcrypt's cost they are stored in the
// hash, so changing them does not affect existing ones.
const (
	argon2idMemoryKiB  = 64 * 1024
	argon2idIterations = 4
	argon2idThreads    = 1
	argon2idSaltLen    = 16
	argon2idKeyLen     = 32

	argon2idPrefix = "$argon2id$"
	argon2idFormat = argon2idPrefix + "v=%d$m=%d,t=%d,p=%d$"
)

// argon2idSlots bounds how many Argon2id computations run at once, as each
// needs argon2idMemoryKiB. More than one per CPU would not be faster, and a
// burst of logins could use up the server's memory.
var argon2idSlots = make(chan struct{}, runtime.GOMAXPROCS(0))

func argon2idKey(password string, salt []byte, iterations, memoryKiB uint32, threads uint8, keyLen uint32) []byte {
	argon2idSlots <- struct{}{}
	defer func() {
		// Give the memory back before the next one starts. Left to itself, the
		// garbage collector lets used blocks pile up to twice the live heap,
		// which got servers with 512 MB killed under load. This costs about a
		// tenth of the computation.
		runtime.GC()
		<-argon2idSlots
	}()
	return argon2.IDKey([]byte(password), salt, iterations, memoryKiB, threads, keyLen)
}

// HashPassword hashes a user's password with algorithm, one of the values of
// --password-hash. Empty means bcrypt.
func HashPassword(algorithm, password string) (string, error) {
	switch algorithm {
	case "", PasswordHashBcrypt:
		return EncryptPassword(password)
	case PasswordHashArgon2id:
		salt := make([]byte, argon2idSaltLen)
		if _, err := rand.Read(salt); err != nil {
			return "", err
		}
		key := argon2idKey(password, salt, argon2idIterations, argon2idMemoryKiB, argon2idThreads, argon2idKeyLen)
		b64 := base64.RawStdEncoding
		return fmt.Sprintf(argon2idFormat, argon2.Version, argon2idMemoryKiB, argon2idIterations, argon2idThreads) +
			b64.EncodeToString(salt) + "$" + b64.EncodeToString(key), nil
	}
	return "", fmt.Errorf("unknown password hash %q: use %s or %s", algorithm, PasswordHashBcrypt, PasswordHashArgon2id)
}

// DecoyArgon2idHash costs as much to check as a new Argon2id hash. No password
// matches it.
var DecoyArgon2idHash = []byte(fmt.Sprintf(argon2idFormat, argon2.Version, argon2idMemoryKiB, argon2idIterations, argon2idThreads) +
	base64.RawStdEncoding.EncodeToString(make([]byte, argon2idSaltLen)) + "$" +
	base64.RawStdEncoding.EncodeToString(make([]byte, argon2idKeyLen)))

// IsArgon2idHash reports whether hash was written by Argon2id.
func IsArgon2idHash(hash []byte) bool {
	return strings.HasPrefix(string(hash), argon2idPrefix)
}

// ComparePassword returns nil if password matches hash. The hash says which
// algorithm wrote it, so it does not depend on --password-hash.
func ComparePassword(hash, password []byte) error {
	if !IsArgon2idHash(hash) {
		return bcrypt.CompareHashAndPassword(hash, password)
	}
	errMalformed := errors.New("malformed argon2id password hash")
	parts := strings.Split(string(hash), "$") // "", argon2id, v, m/t/p, salt, key
	if len(parts) != 6 {
		return errMalformed
	}
	var version int
	var memoryKiB, iterations uint32
	var threads uint8
	settings := strings.Join(parts[:4], "$") + "$"
	if _, err := fmt.Sscanf(settings, argon2idFormat, &version, &memoryKiB, &iterations, &threads); err != nil {
		return errMalformed
	}
	// argon2.IDKey panics on zero iterations or threads.
	if version != argon2.Version || iterations == 0 || threads == 0 {
		return errMalformed
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return errMalformed
	}
	key, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(key) < argon2idKeyLen {
		return errMalformed
	}
	got := argon2idKey(string(password), salt, iterations, memoryKiB, threads, uint32(len(key))) // #nosec G115 -- length of a stored hash
	if subtle.ConstantTimeCompare(got, key) != 1 {
		return bcrypt.ErrMismatchedHashAndPassword
	}
	return nil
}
