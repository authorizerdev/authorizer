package memory_store

import (
	"context"
	"errors"
	"math/rand/v2"
	"runtime/debug"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

const (
	// pendingCleanupOwner is the reserved user_id of unfinished cleanups. They
	// are kept as rows of the MFA session table, which is otherwise unused with
	// Redis, can be listed by user_id on every database and needs no new schema.
	// It is never a real user's id, so no MFA lookup can match one.
	pendingCleanupOwner = "__authorizer_session_cleanup__"
	// pendingSignOutOwner is the same for a single session that could not be
	// ended. Its rows hold the session's two keys, see DeleteUserSession.
	pendingSignOutOwner     = "__authorizer_session_sign_out__"
	pendingSignOutSeparator = "\n"
	// pendingSignOutMaxKey is the size of the column.
	pendingSignOutMaxKey      = 255
	pendingSignOutMaxFailures = 3
	// pendingCleanupExpiresAt keeps the rows out of the expired-session reaper,
	// should the server later run without Redis. 9999-12-31T23:59:59Z.
	pendingCleanupExpiresAt int64 = 253402300799
	pendingCleanupLease           = "session_cleanup:"
	// The lease outlives a deletion on all but the largest stores, where a second
	// one could start meanwhile.
	pendingCleanupLeaseSecs = 120
	// pendingCleanupAge is how old a row must be before it is retried. A younger
	// one may belong to a request that is still deleting, for the same reason. A
	// deletion that failed does not wait for it, see failedCleanupCreatedAt.
	pendingCleanupAge = 10 * time.Minute
	// failedCleanupCreatedAt marks a row as due at once. Not zero, which storage
	// replaces with the current time.
	failedCleanupCreatedAt int64 = 1
	pendingCleanupTimeout        = 10 * time.Second
	// SessionCleanupInterval is how often RunSessionCleanup should retry.
	SessionCleanupInterval = 30 * time.Second
)

// ErrRetryScheduled is part of the error of a DeleteUserSession or
// DeleteAllUserSessions that failed but will be repeated until it succeeds.
// Without it, nothing ends the sessions unless the caller tries again.
var ErrRetryScheduled = errors.New("the session will be ended later")

// cleanupRetrier makes DeleteAllUserSessions survive a Redis outage. The
// credential change that calls it is already saved in the database by then, so
// without a retry a session Redis could not delete would outlive it. Each
// cleanup is written to the database first and removed once it has succeeded;
// RunSessionCleanup repeats the ones left behind by an error, or by a server that
// stopped while deleting. One that stops between saving the credential and
// calling this leaves no record.
//
// A retry ends all of the user's sessions, including one started since the
// failure. That user has to sign in once more, or again after each attempt while
// only a part of Redis is down: an old session may be in the part that is.
type cleanupRetrier struct {
	Provider
	storage storage.Provider
	log     *zerolog.Logger
	minAge  time.Duration
}

func (r *cleanupRetrier) DeleteAllUserSessions(userID string) error {
	row := &schemas.MFASession{UserID: pendingCleanupOwner, KeyName: userID, ExpiresAt: pendingCleanupExpiresAt}
	ctx, cancel := context.WithTimeout(context.Background(), pendingCleanupTimeout)
	defer cancel()
	// Not being able to record it is no reason not to try.
	recordErr := r.storage.AddMFASession(ctx, row)
	if recordErr != nil {
		r.log.Error().Err(recordErr).Str("user_id", userID).Msg("failed to record a session cleanup; it will not be retried if it fails")
	}
	if err := r.Provider.DeleteAllUserSessions(userID); err != nil {
		if recordErr == nil {
			r.log.Warn().Err(err).Str("user_id", userID).Msg("failed to end all of a user's sessions; will retry")
			r.markFailed(row)
			return errors.Join(ErrRetryScheduled, err)
		}
		return err
	}
	if recordErr == nil {
		r.finish(row)
	}
	return nil
}

// DeleteUserSession records the session for a retry if it could not be ended.
// Unlike above, nothing is written up front: this runs on every token refresh.
// The retry ends the session under that nonce only. It does not follow one that
// was refreshed meanwhile, so callers must not rely on it against a token thief.
func (r *cleanupRetrier) DeleteUserSession(sessionKey, nonce string) error {
	err := r.Provider.DeleteUserSession(sessionKey, nonce)
	if err == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), pendingCleanupTimeout)
	defer cancel()
	if recordErr := r.recordSignOut(ctx, sessionKey+pendingSignOutSeparator+nonce); recordErr != nil {
		r.log.Error().Err(errors.Join(err, recordErr)).Str("session_key", sessionKey).Msg("failed to end a session, and to record it for a retry")
		return err
	}
	r.log.Warn().Err(err).Str("session_key", sessionKey).Msg("failed to end a session; will retry")
	return errors.Join(ErrRetryScheduled, err)
}

func (r *cleanupRetrier) recordSignOut(ctx context.Context, key string) error {
	// A nonce can be the client's own, of any length. Some databases would cut it
	// off, and the retry would then end nothing.
	if len(key) > pendingSignOutMaxKey {
		return errors.New("the session's key is too long to record")
	}
	// The same old cookie can be sent again and again.
	if _, err := r.storage.GetMFASessionByUserIDAndKey(ctx, pendingSignOutOwner, key); err == nil {
		return nil
	}
	return r.storage.AddMFASession(ctx, &schemas.MFASession{
		UserID: pendingSignOutOwner, KeyName: key, ExpiresAt: pendingCleanupExpiresAt,
	})
}

// retrySignOuts ends the sessions DeleteUserSession could not. It gives up after
// a few failures in a row, not the first: one part of a cluster may be down. The
// order is random so that the same few never hold up the others.
func (r *cleanupRetrier) retrySignOuts(ctx context.Context) {
	listCtx, cancel := context.WithTimeout(ctx, pendingCleanupTimeout)
	defer cancel()
	rows, err := r.storage.GetAllMFASessionsByUserID(listCtx, pendingSignOutOwner)
	if err != nil {
		if ctx.Err() == nil {
			r.log.Error().Err(err).Msg("failed to list sessions that could not be ended")
		}
		return
	}
	rand.Shuffle(len(rows), func(i, j int) { rows[i], rows[j] = rows[j], rows[i] })
	failed := 0
	for _, row := range rows {
		if ctx.Err() != nil || failed == pendingSignOutMaxFailures {
			return
		}
		sessionKey, nonce, _ := strings.Cut(row.KeyName, pendingSignOutSeparator)
		if err := r.Provider.DeleteUserSession(sessionKey, nonce); err != nil {
			r.log.Warn().Err(err).Int("pending", len(rows)).Msg("sessions that could not be ended are still waiting for the memory store")
			failed++
			continue
		}
		failed = 0
		r.finish(row)
		r.log.Info().Str("session_key", sessionKey).Msg("ended a session after an earlier failure")
	}
}

// markFailed makes row due for a retry now. If it cannot, the row is retried
// once it is old enough.
func (r *cleanupRetrier) markFailed(row *schemas.MFASession) {
	ctx, cancel := context.WithTimeout(context.Background(), pendingCleanupTimeout)
	defer cancel()
	due := &schemas.MFASession{
		UserID: pendingCleanupOwner, KeyName: row.KeyName,
		ExpiresAt: pendingCleanupExpiresAt, CreatedAt: failedCleanupCreatedAt,
	}
	if err := r.storage.AddMFASession(ctx, due); err != nil {
		r.log.Warn().Err(err).Str("user_id", row.KeyName).Msg("failed to schedule a session cleanup at once; it will be retried later")
		return
	}
	r.finish(row)
}

// finish removes the record of a cleanup that succeeded, and reports whether it
// is gone. If not, the cleanup runs once more.
func (r *cleanupRetrier) finish(row *schemas.MFASession) bool {
	ctx, cancel := context.WithTimeout(context.Background(), pendingCleanupTimeout)
	defer cancel()
	if err := r.storage.DeleteMFASession(ctx, row.ID); err != nil && !storage.IsNotFound(err) {
		r.log.Warn().Err(err).Str("row_id", row.ID).Msg("failed to remove a finished session cleanup; it will run again")
		return false
	}
	return true
}

// retry repeats the unfinished cleanups. It stops at the first failure: the
// store is most likely still down, and the rest wait for the next run.
func (r *cleanupRetrier) retry(ctx context.Context) {
	_, due, err := r.unfinished(ctx)
	if err != nil {
		return
	}
	for userID := range due {
		if ctx.Err() != nil {
			return
		}
		// One server at a time: on Redis a cleanup scans every key.
		lease := pendingCleanupLease + userID
		holder := uuid.NewString()
		claimed, err := r.SetCacheNX(lease, holder, pendingCleanupLeaseSecs)
		if err != nil {
			r.log.Warn().Err(err).Int("pending", len(due)).Msg("session cleanups are still waiting for the memory store")
			return
		}
		if !claimed {
			continue
		}
		// Read again now that no other server can be working on this user. One may
		// have finished since, and the user may have signed in again.
		byUser, stillDue, err := r.unfinished(ctx)
		if err == nil && stillDue[userID] {
			if err := r.Provider.DeleteAllUserSessions(userID); err != nil {
				// The lease is left to expire. This may have ended a new session, so
				// it must not repeat on every run of every server.
				r.log.Warn().Err(err).Str("user_id", userID).Msg("failed to end all of a user's sessions; will retry")
				return
			}
			finished := true
			for _, row := range byUser[userID] {
				finished = r.finish(row) && finished
			}
			if !finished {
				// Keep the lease here too: the cleanup will run again.
				continue
			}
			r.log.Info().Str("user_id", userID).Msg("ended a user's sessions after an earlier failure")
		}
		// Only after the rows are gone, and only if this server still holds it.
		if v, getErr := r.GetCache(lease); getErr == nil && v == holder {
			_ = r.DeleteCache(lease)
		}
		if err != nil {
			return
		}
	}
}

// unfinished returns the rows of every unfinished cleanup by user, and the users
// for whom one is due. One deletion covers every row a user has by now, also the
// recent ones: each was written after the change it belongs to.
func (r *cleanupRetrier) unfinished(ctx context.Context) (byUser map[string][]*schemas.MFASession, due map[string]bool, err error) {
	listCtx, cancel := context.WithTimeout(ctx, pendingCleanupTimeout)
	defer cancel()
	rows, err := r.storage.GetAllMFASessionsByUserID(listCtx, pendingCleanupOwner)
	if err != nil {
		if ctx.Err() == nil {
			r.log.Error().Err(err).Msg("failed to list unfinished session cleanups")
		}
		return nil, nil, err
	}
	byUser, due = map[string][]*schemas.MFASession{}, map[string]bool{}
	for _, row := range rows {
		byUser[row.KeyName] = append(byUser[row.KeyName], row)
		if time.Since(time.Unix(row.CreatedAt, 0)) >= r.minAge {
			due[row.KeyName] = true
		}
	}
	return byUser, due, nil
}

// RunSessionCleanup retries unfinished session cleanups, once at startup and
// then every interval, until ctx is cancelled. It returns at once for a store
// that does not need it: the in-memory one cannot fail, and the database-backed
// one fails only together with the database that would hold the record.
func RunSessionCleanup(ctx context.Context, p Provider, interval time.Duration) {
	b, ok := p.(*errorBoundary)
	if !ok {
		return
	}
	r, ok := b.next.(*cleanupRetrier)
	if !ok {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		// Redis calls do not stop with ctx and can block for a minute while it is
		// unreachable. Shutdown must not wait for that, as the rows remain, so this
		// is not an asyncutil.Go goroutine: those are waited for.
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer func() {
				if p := recover(); p != nil {
					r.log.Error().Interface("panic", p).Str("stack", string(debug.Stack())).Msg("recovered panic in session cleanup")
				}
			}()
			r.retrySignOuts(ctx)
			r.retry(ctx)
		}()
		select {
		case <-ctx.Done():
			return
		case <-done:
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
