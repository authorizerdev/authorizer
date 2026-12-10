package storage

import (
	"context"
	"errors"
	"runtime/debug"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/metrics"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// One-time migration of the user identifiers written by releases that did not
// normalise emails. New starts it in the background (startUserIdentifierMigration)
// so startup never waits for it: until it reaches a row, the lookups resolve
// that row by the address exactly as stored, as the older release did.
//
// Bookkeeping reuses the identity guard's storage: rows in
// authorizer_session_tokens under a reserved user_id, written with the
// first-writer-wins ClaimSessionToken. No new table, so no schema change.
//
//   - The DONE row records that the migration completed. Its presence makes
//     every later start skip it with a single point read — no scan.
//   - The LOCK row makes one instance run it while others start. An instance
//     that cannot take the lock skips the migration and starts normally. The
//     holder renews the lock every migrationLease/3 for as long as it runs; a
//     lock not renewed for migrationLease belongs to an instance that died and
//     is taken over. Every step is idempotent, so a migration interrupted at
//     any point (crash, shutdown) resumes by running again at the next start.
//
// The migration makes two passes, migrationRecheckDelay apart, and records
// completion only after the second. During a rolling upgrade, instances still
// on an older release keep writing un-normalised emails after the first pass;
// the second pass catches the rows they wrote in the meantime. Rows an older
// release writes after the second pass started are not normalised (see
// migrateUserIdentifiers).
const (
	migrationNamespace = "__authorizer_migration__"
	// userIdentifiersMigration names this migration. Bump the suffix only to
	// make every database run a changed migration again.
	userIdentifiersMigration = "migration:user-identifiers:v1"
)

// Timings and sizes, variables so tests can change them.
var (
	// migrationLease: a lock not renewed for this long belongs to an instance
	// that died. The holder renews it every migrationLease/3.
	migrationLease = 15 * time.Minute
	// migrationRecheckDelay separates the first pass from the second.
	migrationRecheckDelay = 15 * time.Minute
	// migrationPageSize is the number of user rows read per query.
	migrationPageSize = 500
	// migrationProgressEvery is how often a running pass logs its progress.
	migrationProgressEvery = 10 * time.Second
	// migrationStopWait bounds how long Close waits for the migration to stop.
	migrationStopWait = 10 * time.Second
	// autoMigrateUserIdentifiers makes New start the migration. Tests that
	// drive it directly turn it off.
	autoMigrateUserIdentifiers = true
)

func migrationRow(key string) *schemas.SessionToken {
	now := time.Now().Unix()
	id := uuid.NewSHA1(identityClaimIDNamespace, []byte(key)).String()
	return &schemas.SessionToken{
		ID:        id,
		Key:       id,
		UserID:    migrationNamespace + id,
		KeyName:   key,
		ExpiresAt: identityClaimExpiresAt,
		CreatedAt: now,
		UpdatedAt: now,
	}
}

// goRecover runs fn in a goroutine, logging (not propagating) a panic so the
// migration can never take the process down.
func goRecover(log *zerolog.Logger, fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				metrics.RecordPanicRecovered()
				// The logger itself may be what panicked (a test logger
				// written to after its test ended): never let logging the
				// panic raise another.
				defer func() { _ = recover() }()
				log.Error().Interface("panic", r).Str("stack", string(debug.Stack())).
					Msg("user identifier migration: recovered panic")
			}
		}()
		fn()
	}()
}

// startUserIdentifierMigration runs migrateUserIdentifiers in the background
// and returns the function that stops it — it cancels the run and waits up to
// migrationStopWait for it to release its lock — and a channel closed once the
// first pass has finished (or the run ended without one: already done, running
// elsewhere, failed, stopped). The storage provider's Close calls stop, so the
// run ends with the server's shutdown, before the database handle is closed.
//
// This deliberately does not use asyncutil.Go: that is for one-shot request
// side effects which graceful shutdown drains, while this run lasts at least
// migrationRecheckDelay and must be cancelled at shutdown, not waited for.
func startUserIdentifierMigration(p Provider, log *zerolog.Logger) (stop func(), firstPass <-chan struct{}) {
	if log == nil {
		nop := zerolog.Nop()
		log = &nop
	}
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan struct{})
	first := make(chan struct{})
	var firstOnce sync.Once
	signalFirst := func() { firstOnce.Do(func() { close(first) }) }
	goRecover(log, func() {
		defer close(finished)
		defer signalFirst()
		runUserIdentifierMigration(ctx, p, log, signalFirst)
	})
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			select {
			case <-finished:
			case <-time.After(migrationStopWait):
				log.Warn().Msg("user identifier migration: did not stop in time; continuing shutdown")
			}
		})
	}, first
}

// WaitForUserIdentifierMigration blocks until the background email
// normalisation New started for p has finished its first pass (or ended
// without one), or ctx ends. For tests and tooling that need the migrated
// state; a server never waits for it. It returns at once for a provider that
// runs no such migration.
func WaitForUserIdentifierMigration(ctx context.Context, p Provider) error {
	eb, ok := p.(*errorBoundary)
	if !ok {
		return nil
	}
	g, ok := eb.next.(*identityGuard)
	if !ok || g.migrationFirstPass == nil {
		return nil
	}
	select {
	case <-g.migrationFirstPass:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// migrateUserIdentifiers runs the migration unless a previous run completed it
// or another instance is running it now: a first pass, then a second pass
// migrationRecheckDelay later, then the done marker. Best effort: a failure is
// logged and the next start retries. It returns when ctx is cancelled.
//
// The second pass covers rolling upgrades that finish within
// migrationRecheckDelay of the first upgraded instance starting. A row an
// older release writes after the second pass has started is never normalised
// (the done marker stops later scans): its owner still logs in with the
// address exactly as stored and that exact form cannot be signed up again,
// but a case variant of it can, and the lower-case form does not log in.
// Deleting the done row (or bumping userIdentifiersMigration) runs the
// migration again at the next start.
func migrateUserIdentifiers(ctx context.Context, p Provider, log *zerolog.Logger) {
	runUserIdentifierMigration(ctx, p, log, func() {})
}

// runUserIdentifierMigration is migrateUserIdentifiers, calling firstPassDone
// once the first pass has finished.
func runUserIdentifierMigration(ctx context.Context, p Provider, log *zerolog.Logger, firstPassDone func()) {
	if log == nil {
		nop := zerolog.Nop()
		log = &nop
	}
	done := migrationRow(userIdentifiersMigration + ":done")
	isDone := func(ctx context.Context) (bool, error) {
		_, err := p.GetSessionTokenByUserIDAndKey(ctx, done.UserID, done.KeyName)
		if err == nil {
			return true, nil
		}
		if IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if ok, err := isDone(ctx); err != nil {
		log.Warn().Err(err).Msg("user identifier migration: could not read its state; retrying at the next start")
		return
	} else if ok {
		return
	}

	owner := uuid.New().String()
	if !acquireMigrationLock(ctx, p, log, owner) {
		return
	}
	runCtx, stopRun := context.WithCancel(ctx)
	renewing := make(chan struct{})
	goRecover(log, func() {
		defer close(renewing)
		renewMigrationLock(runCtx, stopRun, p, log, owner)
	})
	defer func() {
		stopRun()
		<-renewing
		// Release with a fresh deadline: ctx may already be cancelled.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		releaseMigrationLock(rctx, p, owner)
	}()
	// Another instance may have completed it between the first check and the
	// lock.
	if ok, err := isDone(runCtx); err != nil || ok {
		return
	}

	stopped := func() bool {
		if runCtx.Err() != nil {
			log.Info().Msg("user identifier migration: stopped before completing; it resumes at the next start")
			return true
		}
		return false
	}
	log.Info().Msg("user identifier migration: started in the background")
	if !migrateUserIdentifiersOnce(runCtx, p, log) {
		if !stopped() {
			log.Warn().Msg("user identifier migration: incomplete; it runs again at the next start")
		}
		return
	}
	firstPassDone()
	log.Info().Dur("after", migrationRecheckDelay).
		Msg("user identifier migration: first pass done; a second pass follows to catch rows written meanwhile by instances still on an older release")
	select {
	case <-runCtx.Done():
		stopped()
		return
	case <-time.After(migrationRecheckDelay):
	}
	if !migrateUserIdentifiersOnce(runCtx, p, log) {
		if !stopped() {
			log.Warn().Msg("user identifier migration: incomplete; it runs again at the next start")
		}
		return
	}
	done.Token = owner
	if ok, err := p.ClaimSessionToken(runCtx, done); !ok && err != nil {
		log.Warn().Err(err).Msg("user identifier migration: completed but could not record it; it runs again at the next start")
		return
	}
	log.Info().Msg("user identifier migration: completed")
}

// acquireMigrationLock takes the migration lock for owner, taking over a lock
// whose holder stopped renewing it. It reports whether owner now holds it.
func acquireMigrationLock(ctx context.Context, p Provider, log *zerolog.Logger, owner string) bool {
	lock := migrationRow(userIdentifiersMigration + ":lock")
	lock.Token = owner
	acquired, err := p.ClaimSessionToken(ctx, lock)
	if acquired {
		return true
	}
	cur, gerr := p.GetSessionTokenByUserIDAndKey(ctx, lock.UserID, lock.KeyName)
	switch {
	case gerr == nil && time.Since(time.Unix(cur.CreatedAt, 0)) >= migrationLease:
		// The holder died. Take over, unless someone else did first.
		if again, aerr := p.GetSessionTokenByUserIDAndKey(ctx, lock.UserID, lock.KeyName); aerr == nil && again.Token == cur.Token && again.CreatedAt == cur.CreatedAt {
			_, _ = p.DeleteSessionTokenByUserIDAndKey(ctx, lock.UserID, lock.KeyName)
		}
		lock = migrationRow(userIdentifiersMigration + ":lock")
		lock.Token = owner
		acquired, err = p.ClaimSessionToken(ctx, lock)
	case gerr == nil:
		log.Info().Msg("user identifier migration: another instance is running it")
		return false
	case IsNotFound(gerr):
		// Released between our claim and the read: the holder finished or
		// gave up; the next start checks again.
		return false
	}
	if !acquired && err != nil {
		log.Warn().Err(err).Msg("user identifier migration: could not take its lock; retrying at the next start")
	}
	return acquired
}

// renewMigrationLock re-creates owner's lock row with a fresh timestamp every
// migrationLease/3 until ctx ends. If another instance holds the lock (this
// one stalled past the lease and was taken over), it calls lost to stop this
// run; the steps are idempotent, so the overlap is harmless.
func renewMigrationLock(ctx context.Context, lost func(), p Provider, log *zerolog.Logger, owner string) {
	t := time.NewTicker(migrationLease / 3)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if !renewMigrationLockOnce(ctx, p, owner) {
			log.Warn().Msg("user identifier migration: another instance took over its lock; stopping here")
			lost()
			return
		}
	}
}

// renewMigrationLockOnce reports false only when another owner holds the lock.
// A storage error counts as still held: the next tick retries, and the lease
// is three renewal intervals long.
func renewMigrationLockOnce(ctx context.Context, p Provider, owner string) bool {
	lock := migrationRow(userIdentifiersMigration + ":lock")
	cur, err := p.GetSessionTokenByUserIDAndKey(ctx, lock.UserID, lock.KeyName)
	switch {
	case err == nil && cur.Token != owner:
		return false
	case err == nil:
		_, _ = p.DeleteSessionTokenByUserIDAndKey(ctx, lock.UserID, lock.KeyName)
	case !IsNotFound(err):
		return true
	}
	lock.Token = owner
	if ok, _ := p.ClaimSessionToken(ctx, lock); ok {
		return true
	}
	cur, err = p.GetSessionTokenByUserIDAndKey(ctx, lock.UserID, lock.KeyName)
	return err != nil || cur.Token == owner
}

// releaseMigrationLock deletes the lock if owner still holds it.
func releaseMigrationLock(ctx context.Context, p Provider, owner string) {
	lock := migrationRow(userIdentifiersMigration + ":lock")
	if cur, err := p.GetSessionTokenByUserIDAndKey(ctx, lock.UserID, lock.KeyName); err == nil && cur.Token == owner {
		_, _ = p.DeleteSessionTokenByUserIDAndKey(ctx, lock.UserID, lock.KeyName)
	}
}

// migrateUserIdentifiersOnce is one pass: it lower-cases
// (schemas.NormalizeEmail) the email of every user row written before emails
// were normalised, so those users are found by the normalised lookups — they
// keep logging in, resetting their password and receiving OTPs whatever case
// they type — and a case-variant signup or email change is refused for them
// like for everyone else.
//
// Accounts are never merged or deleted. When normalising would give two
// accounts the same address — two stored case variants of one address, or a
// variant of an address another account already stores in normalised form —
// every account involved is left exactly as it is and a warning names their
// ids so an operator can resolve it. Such a legacy row still resolves when the
// address is typed exactly as stored (see identityGuard.GetUserByEmail), and
// the normalised address is claimed for one of them (the identity guard's
// claim, see user_identity.go), so no new account can take it in any case.
//
// The users table is read in pages (migrationPageSize), twice, so memory does
// not grow with the number of users:
//
//  1. Claim: each un-normalised row claims its normalised address, exactly as
//     a signup would. A row whose address another account already holds — a
//     normalised row, or the claim of another case variant — is a collision.
//  2. Normalise: each row that holds its claim and is in no collision is
//     lower-cased, and a pending email OTP stored under its old form is moved
//     to the new one.
//
// Only the normalised addresses of collisions are kept in memory, and the
// claims taken in step 1 stay, as a signup's would. Rows already normalised
// are not touched and need no claim: the guard's duplicate check looks the
// normalised form up directly.
//
// Pending verification requests are deliberately left as stored: their emailed
// token is checked against the request's email byte-for-byte, so rewriting it
// would invalidate links already sent; their lookups try the address as given
// first.
//
// It reports whether every row was handled; if not, the caller does not
// record completion and the next start runs it again.
func migrateUserIdentifiersOnce(ctx context.Context, p Provider, log *zerolog.Logger) bool {
	g := newIdentityGuard(p, log)
	collided := map[string]struct{}{}
	complete := true
	warnCollision := func(userID, otherID string) {
		log.Warn().Str("user_id", userID).Str("other_user_id", otherID).
			Msg("user identifier migration: this account stores a case variant of an email address another account holds; left unchanged — resolve manually")
	}

	claimed, err := forEachUnnormalizedUser(ctx, p, log, "claim", func(u *schemas.User) {
		norm := schemas.NormalizeEmail(*u.Email)
		other, err := otherHolder(ctx, p, norm, u.ID)
		if err != nil {
			log.Warn().Err(err).Str("user_id", u.ID).Msg("user identifier migration: lookup failed; row left unchanged")
			complete = false
			return
		}
		if other != "" {
			collided[norm] = struct{}{}
			warnCollision(u.ID, other)
			if !claimLegacyEmail(ctx, p, log, norm, other) {
				complete = false
			}
			return
		}
		id := identifier{kind: identityKindEmail, value: norm}
		switch err := g.claim(ctx, id, u.ID); {
		case err == nil:
		case errors.Is(err, ErrUserEmailTaken):
			collided[norm] = struct{}{}
			holder := ""
			if row, gerr := p.GetSessionTokenByUserIDAndKey(ctx, claimUserID(id.key()), id.key()); gerr == nil {
				holder = row.Token
			}
			warnCollision(u.ID, holder)
		default:
			log.Warn().Err(err).Str("user_id", u.ID).Msg("user identifier migration: could not claim the email address; row left unchanged")
			complete = false
		}
	})
	if err != nil {
		log.Warn().Err(err).Msg("user identifier migration: could not list users")
		return false
	}

	normalized, skipped := 0, 0
	_, err = forEachUnnormalizedUser(ctx, p, log, "normalise", func(u *schemas.User) {
		norm := schemas.NormalizeEmail(*u.Email)
		if _, ok := collided[norm]; ok {
			skipped++
			return
		}
		// An older release may have stored norm for another account since
		// step 1.
		other, err := otherHolder(ctx, p, norm, u.ID)
		if err != nil {
			log.Warn().Err(err).Str("user_id", u.ID).Msg("user identifier migration: lookup failed; row left unchanged")
			complete = false
			return
		}
		if other != "" {
			skipped++
			warnCollision(u.ID, other)
			return
		}
		key := identifier{kind: identityKindEmail, value: norm}.key()
		row, err := p.GetSessionTokenByUserIDAndKey(ctx, claimUserID(key), key)
		if err != nil {
			if !IsNotFound(err) {
				log.Warn().Err(err).Str("user_id", u.ID).Msg("user identifier migration: could not read the email claim; row left unchanged")
				complete = false
			}
			// No claim: the row appeared after step 1. The next pass claims it.
			return
		}
		if !ownerMatches(row.Token, u.ID) {
			return // claimed for another account: handled as a collision
		}
		full, err := p.GetUserByID(ctx, u.ID)
		if err != nil {
			if !IsNotFound(err) {
				log.Warn().Err(err).Str("user_id", u.ID).Msg("user identifier migration: could not load user; row left unchanged")
				complete = false
			}
			return
		}
		if !schemas.EmailNeedsNormalization(full.Email) || schemas.NormalizeEmail(*full.Email) != norm {
			return // changed since it was listed
		}
		stored := *full.Email
		full.Email = &norm
		if _, err := p.UpdateUser(ctx, full); err != nil {
			log.Warn().Err(err).Str("user_id", u.ID).Msg("user identifier migration: update failed; row left unchanged")
			complete = false
			return
		}
		normalized++
		moveEmailOTP(ctx, p, log, stored, norm)
	})
	if err != nil {
		log.Warn().Err(err).Msg("user identifier migration: could not list users")
		return false
	}
	log.Info().Int("mixed_case_users", claimed).Int("normalized", normalized).Int("left_unchanged", skipped).
		Msg("user identifier migration: pass finished")
	return complete
}

// forEachUnnormalizedUser calls fn for every user whose stored email is not
// normalised, reading the users table one page at a time, and logs progress
// every migrationProgressEvery. It returns the number of such users seen.
func forEachUnnormalizedUser(ctx context.Context, p Provider, log *zerolog.Logger, step string, fn func(*schemas.User)) (int, error) {
	cursor := ""
	seen, pages := 0, 0
	lastLog := time.Now()
	for {
		if err := ctx.Err(); err != nil {
			return seen, err
		}
		users, next, err := p.ListUsersWithUnnormalizedEmail(ctx, cursor, migrationPageSize)
		if err != nil {
			return seen, err
		}
		for _, u := range users {
			if err := ctx.Err(); err != nil {
				return seen, err
			}
			fn(u)
			seen++
		}
		pages++
		if time.Since(lastLog) >= migrationProgressEvery {
			lastLog = time.Now()
			log.Info().Str("step", step).Int("users_read", pages*migrationPageSize).Int("mixed_case_users", seen).
				Msg("user identifier migration: in progress")
		}
		if next == "" {
			return seen, nil
		}
		if next == cursor {
			return seen, errors.New("user listing did not advance")
		}
		cursor = next
	}
}

// moveEmailOTP re-stores a pending email OTP kept under from (a user's email
// before normalisation) under to, so the lookups by the user's now-normalised
// email find it. Best effort: an OTP is short-lived, and one that is lost only
// means requesting a new code.
func moveEmailOTP(ctx context.Context, p Provider, log *zerolog.Logger, from, to string) {
	otp, err := p.GetOTPByEmail(ctx, from)
	if err != nil || otp.Email != from || otp.ExpiresAt <= time.Now().Unix() {
		// None, an error, a case-insensitive match of another row (the
		// collation already resolves it), or expired.
		return
	}
	if _, err := p.GetOTPByEmail(ctx, to); !IsNotFound(err) {
		return // one under the normalised form is newer, or the lookup failed
	}
	// Delete first: a backend may hold a unique index on a column both rows
	// share (MongoDB's phone_number, empty on email OTPs).
	if err := p.DeleteOTP(ctx, otp); err != nil {
		log.Debug().Err(err).Msg("user identifier migration: could not move a pending OTP")
		return
	}
	if _, err := p.UpsertOTP(ctx, &schemas.OTP{Email: to, PhoneNumber: otp.PhoneNumber, Otp: otp.Otp, ExpiresAt: otp.ExpiresAt}); err != nil {
		log.Debug().Err(err).Msg("user identifier migration: could not move a pending OTP; the user requests a new code")
	}
}

// claimLegacyEmail claims the normalised address norm for ownerID, so the
// identity guard refuses it to every other account even though no row stores
// it in normalised form. It reports false only when the claim could not be
// decided; a claim already present (whoever holds it) is enough.
func claimLegacyEmail(ctx context.Context, p Provider, log *zerolog.Logger, norm, ownerID string) bool {
	key := identifier{kind: identityKindEmail, value: norm}.key()
	now := time.Now().Unix()
	row := &schemas.SessionToken{
		ID:        claimRowID(key),
		UserID:    claimUserID(key),
		KeyName:   key,
		Token:     ownerID,
		ExpiresAt: identityClaimExpiresAt,
		CreatedAt: now,
		UpdatedAt: now,
	}
	row.Key = row.ID
	ok, err := p.ClaimSessionToken(ctx, row)
	if ok {
		return true
	}
	if _, gerr := p.GetSessionTokenByUserIDAndKey(ctx, row.UserID, row.KeyName); gerr == nil {
		return true
	}
	log.Warn().Err(err).Str("user_id", ownerID).Msg("user identifier migration: could not claim a legacy email address")
	return false
}

// otherHolder returns the id of a user other than selfID whose email is norm
// (already normalised), or "" when there is none.
//
// The exact lookup answers it on every backend that compares emails
// byte-for-byte. Under a case-insensitive SQL collation (MySQL, MariaDB and SQL
// Server by default) that lookup may return selfID's own mixed-case row while
// another row stores norm, so when the lookup matched a row whose stored email
// is not byte-equal to norm, every case-insensitive match is examined.
func otherHolder(ctx context.Context, p Provider, norm, selfID string) (string, error) {
	holder, err := p.GetUserByEmail(ctx, norm)
	if err != nil {
		if IsNotFound(err) {
			return "", nil
		}
		return "", err
	}
	if holder.ID != selfID {
		return holder.ID, nil
	}
	if refs.StringValue(holder.Email) == norm {
		return "", nil
	}
	users, _, err := p.ListUsers(ctx, &model.Pagination{Limit: 100}, schemas.ListUsersOptions{Query: norm})
	if err != nil {
		return "", err
	}
	for _, u := range users {
		if u.ID != selfID && schemas.NormalizeEmail(refs.StringValue(u.Email)) == norm {
			return u.ID, nil
		}
	}
	return "", nil
}
