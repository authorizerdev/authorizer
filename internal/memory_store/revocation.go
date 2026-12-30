package memory_store

import (
	"errors"
	"math/rand/v2"
	"strconv"
)

// ErrRevoked reports that the session a caller was exchanging for a new one has
// been, or is being, ended by DeleteAllUserSessions.
var ErrRevoked = errors.New("session revoked")

const (
	revocationKeyPrefix = "session_revocations:"
	// revocationTTLSeconds outlives any single revocation or token exchange. It
	// is also how long a user cannot refresh if a server dies mid-revocation.
	revocationTTLSeconds = 5 * 60
	// The counter's low bits count the revocations still running, the next ones
	// those that finished, and the rest is random, set once per counter so that
	// one created after the last expired never repeats its values. One key, so
	// all parts change and expire together. It stays under 2^53, above which
	// Redis scripts lose precision.
	revocationFinished    = 1 << 12
	revocationRunningMask = revocationFinished - 1
	revocationGeneration  = 1 << 24
	revocationGenerations = 1 << 28
)

// revocationGuard counts each DeleteAllUserSessions on the user's counter, for
// RevocationWatch. Deleting takes time (on Redis it scans the store), and a
// session issued from an old one meanwhile can be missed by it.
type revocationGuard struct{ Provider }

func (g *revocationGuard) DeleteAllUserSessions(userID string) error {
	key := revocationKeyPrefix + userID
	startErr := g.startRevocation(key)
	err := g.Provider.DeleteAllUserSessions(userID)
	if startErr != nil {
		return errors.Join(startErr, err)
	}
	// One fewer running, one more finished.
	count, endErr := g.IncrementCacheBy(key, revocationFinished-1, revocationTTLSeconds)
	if endErr == nil && count == revocationFinished-1 {
		// The counter expired meanwhile and took this revocation's start with
		// it. Put that back, or every running bit stays set.
		endErr = g.startRevocation(key)
	}
	return errors.Join(err, endErr)
}

// startRevocation counts one more running revocation.
func (g *revocationGuard) startRevocation(key string) error {
	count, err := g.IncrementCacheBy(key, 1, revocationTTLSeconds)
	if err != nil || (count != 1 && count != revocationFinished) {
		return err
	}
	// A new counter. Until this is added it reads as running, so a watch started
	// in between can only be refused needlessly.
	generation := (1 + rand.Int64N(revocationGenerations-1)) * revocationGeneration
	// Best effort: without it the counter still works but may repeat, while
	// failing here would leave this revocation counted as running.
	_, _ = g.IncrementCacheBy(key, generation, revocationTTLSeconds)
	return nil
}

// RevocationWatch lets a caller that turns one credential into a new session
// notice that the user's sessions were revoked meanwhile. Start it before
// proving the old credential, and call EndIfRevoked once the new session is
// stored: whichever way a revocation interleaves, either its delete sees the
// new session or EndIfRevoked sees the revocation.
type RevocationWatch struct {
	store  Provider
	userID string
	count  int64
}

// WatchRevocations starts a watch for a credential other than a session, such
// as a password. The caller must read that credential after this returns.
func WatchRevocations(store Provider, userID string) (*RevocationWatch, error) {
	w := &RevocationWatch{store: store, userID: userID}
	var err error
	w.count, err = w.read()
	return w, err
}

// WatchSession starts a watch for exchanging the stored session entry
// (sessionKey, entryKey) for a new one. It returns ErrRevoked if that entry is
// gone, or a revocation that has yet to reach it is running.
func WatchSession(store Provider, userID, sessionKey, entryKey string) (*RevocationWatch, error) {
	return WatchLive(store, userID, func() error {
		_, err := store.GetUserSession(sessionKey, entryKey)
		return err
	})
}

// WatchMfaSession is WatchSession for exchanging a pending MFA session.
func WatchMfaSession(store Provider, userID, mfaSession string) (*RevocationWatch, error) {
	return WatchLive(store, userID, func() error {
		_, err := store.GetMfaSession(userID, mfaSession)
		return err
	})
}

// WatchLive is WatchSession for a credential that live looks up; a not-found
// error or ErrRevoked from it means the credential is gone.
func WatchLive(store Provider, userID string, live func() error) (*RevocationWatch, error) {
	w, err := WatchRevocations(store, userID)
	if err != nil {
		return nil, err
	}
	if w.count&revocationRunningMask != 0 {
		return nil, ErrRevoked
	}
	if err := live(); err != nil {
		if IsNotFound(err) {
			return nil, ErrRevoked
		}
		return nil, err
	}
	return w, nil
}

// Recent reports whether the user's sessions were revoked in the last few
// minutes, so that a credential read before the watch started may be stale.
func (w *RevocationWatch) Recent() bool { return w.count != 0 }

// Revoked reports whether a revocation started since the watch did.
func (w *RevocationWatch) Revoked() (bool, error) {
	now, err := w.read()
	if err != nil {
		return false, err
	}
	if now/revocationGeneration != w.count/revocationGeneration {
		// The counter the watch read has expired, or there was none. Any count
		// now is of a revocation that started since.
		return now != 0, nil
	}
	// A finishing revocation changes the counter too, but one that was already
	// running when the watch started is not a new one.
	return started(now) != started(w.count), nil
}

// EndIfRevoked deletes the new session stored under nonce and returns
// ErrRevoked if a revocation started since the watch did. If that cannot be
// told, the session is deleted as well and the store's error returned.
func (w *RevocationWatch) EndIfRevoked(sessionKey, nonce string) error {
	revoked, err := w.Revoked()
	if err == nil && !revoked {
		return nil
	}
	if delErr := w.store.DeleteUserSession(sessionKey, nonce); delErr != nil {
		return errors.Join(err, delErr)
	}
	if err != nil {
		return err
	}
	return ErrRevoked
}

func (w *RevocationWatch) read() (int64, error) {
	v, err := w.store.GetCache(revocationKeyPrefix + w.userID)
	if err != nil || v == "" {
		return 0, err
	}
	return strconv.ParseInt(v, 10, 64)
}

// started is how many revocations the counter has seen begin.
func started(count int64) int64 {
	return count/revocationFinished + count&revocationRunningMask
}
