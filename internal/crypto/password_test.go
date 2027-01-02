package crypto

import (
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHashAndComparePassword(t *testing.T) {
	for algorithm, prefix := range map[string]string{
		"": "$2a$12$", PasswordHashBcrypt: "$2a$12$", PasswordHashArgon2id: "$argon2id$v=19$m=65536,t=4,p=1$",
	} {
		hash, err := HashPassword(algorithm, "Password@123")
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(hash, prefix), hash)
		require.NoError(t, ComparePassword([]byte(hash), []byte("Password@123")))
		require.Error(t, ComparePassword([]byte(hash), []byte("Password@124")))
		again, err := HashPassword(algorithm, "Password@123")
		require.NoError(t, err)
		require.NotEqual(t, hash, again, "every hash needs its own salt")
	}
	_, err := HashPassword("md5", "Password@123")
	require.Error(t, err)
}

// From the reference implementation's test suite (phc-winner-argon2, test.c).
func TestComparePasswordReadsOtherArgon2idHashes(t *testing.T) {
	hash := "$argon2id$v=19$m=65536,t=2,p=1$c29tZXNhbHQ$CTFhFdXPJO1aFaMaO6Mm5c8y7cJHAph8ArZWb2GRPPc"
	require.NoError(t, ComparePassword([]byte(hash), []byte("password")))
	require.Error(t, ComparePassword([]byte(hash), []byte("Password")))
}

func TestComparePasswordRefusesMalformedHashes(t *testing.T) {
	valid := string(DecoyArgon2idHash)
	require.ErrorContains(t, ComparePassword([]byte(valid), []byte("x")), "not the hash", "the decoy itself is well formed")
	for _, hash := range []string{
		"", "plain", "$argon2id$", "$argon2id$v=19$m=65536,t=4,p=1$$",
		strings.Replace(valid, "t=4", "t=0", 1), strings.Replace(valid, "p=1", "p=0", 1),
		strings.Replace(valid, "v=19", "v=16", 1), strings.Replace(valid, "m=", "x=", 1),
		strings.Replace(valid, "$argon2id", "$argon2i", 1), valid[:len(valid)-20], valid + "$",
	} {
		require.Error(t, ComparePassword([]byte(hash), []byte("x")), hash)
	}
}

// Used blocks must not pile up: a burst of logins would run the server out of
// memory.
func TestArgon2idGivesItsMemoryBack(t *testing.T) {
	heap := func() uint64 {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	runtime.GC()
	before := heap()
	var wg sync.WaitGroup
	for range 2 * cap(argon2idSlots) {
		wg.Go(func() { _ = ComparePassword(DecoyArgon2idHash, []byte("x")) })
	}
	wg.Wait()
	require.Less(t, heap(), before+argon2idMemoryKiB*1024/2)
}
