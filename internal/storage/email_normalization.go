package storage

import (
	"context"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// One-time migration of the user identifiers written by releases that did not
// normalise emails. It runs from New; see migrateUserIdentifiers.
//
// Bookkeeping reuses the identity guard's storage: rows in
// authorizer_session_tokens under a reserved user_id, written with the
// first-writer-wins ClaimSessionToken. No new table, so no schema change.
//
//   - The DONE row records that the migration completed. Its presence makes
//     every later start skip it with a single point read — no scan.
//   - The LOCK row makes one instance run it while others start. An instance
//     that cannot take the lock skips the migration and starts normally (the
//     lookups resolve un-normalised rows in the meantime). A lock older than
//     migrationLease is assumed to belong to an instance that died and is
//     taken over; every step is idempotent, so a migration interrupted at any
//     point resumes by running again.
const (
	migrationNamespace = "__authorizer_migration__"
	// userIdentifiersMigration names this migration. Bump the suffix only to
	// make every database run a changed migration again.
	userIdentifiersMigration = "migration:user-identifiers:v1"
)

// migrationLease: a lock older than this belongs to an instance that died.
// Variable so tests can shorten it.
var migrationLease = 15 * time.Minute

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

// migrateUserIdentifiers runs migrateUserIdentifiersOnce unless a previous
// start completed it or another instance is running it now. Best effort: a
// failure is logged, startup continues, and the next start retries.
func migrateUserIdentifiers(ctx context.Context, p Provider, log *zerolog.Logger) {
	if log == nil {
		nop := zerolog.Nop()
		log = &nop
	}
	done := migrationRow(userIdentifiersMigration + ":done")
	lock := migrationRow(userIdentifiersMigration + ":lock")

	isDone := func() (bool, error) {
		_, err := p.GetSessionTokenByUserIDAndKey(ctx, done.UserID, done.KeyName)
		if err == nil {
			return true, nil
		}
		if IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if ok, err := isDone(); err != nil {
		log.Warn().Err(err).Msg("user identifier migration: could not read its state; retrying at the next start")
		return
	} else if ok {
		return
	}

	owner := uuid.New().String()
	lock.Token = owner
	acquired, err := p.ClaimSessionToken(ctx, lock)
	if !acquired {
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
			log.Info().Msg("user identifier migration: another instance is running it; starting without waiting")
			return
		case IsNotFound(gerr):
			// Released between our claim and the read: the holder finished
			// or gave up; the next start checks again.
			return
		}
		if !acquired {
			if err != nil {
				log.Warn().Err(err).Msg("user identifier migration: could not take its lock; retrying at the next start")
			}
			return
		}
	}
	defer func() {
		if cur, err := p.GetSessionTokenByUserIDAndKey(ctx, lock.UserID, lock.KeyName); err == nil && cur.Token == owner {
			_, _ = p.DeleteSessionTokenByUserIDAndKey(ctx, lock.UserID, lock.KeyName)
		}
	}()
	// Another instance may have completed it between the first check and the
	// lock.
	if ok, err := isDone(); err != nil || ok {
		return
	}

	if !migrateUserIdentifiersOnce(ctx, p, log) {
		log.Warn().Msg("user identifier migration: incomplete; it runs again at the next start")
		return
	}
	done.Token = owner
	if ok, err := p.ClaimSessionToken(ctx, done); !ok && err != nil {
		log.Warn().Err(err).Msg("user identifier migration: completed but could not record it; it runs again at the next start")
	}
}

// migrateUserIdentifiersOnce lower-cases (schemas.NormalizeEmail) the email of
// every user row written before emails were normalised, so those users are
// found by the normalised lookups — they keep logging in, resetting their
// password and receiving OTPs whatever case they type — and a case-variant
// signup or email change is refused for them like for everyone else.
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
// Rows already normalised are not touched and need no claim: the guard's
// duplicate check looks the normalised form up directly.
//
// It reports whether every row was handled; if not, the caller does not
// record completion and the next start runs it again.
func migrateUserIdentifiersOnce(ctx context.Context, p Provider, log *zerolog.Logger) bool {
	candidates, err := p.ListUsersWithUnnormalizedEmail(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("user identifier migration: could not list users")
		return false
	}
	if len(candidates) == 0 {
		return true
	}

	groups := map[string][]*schemas.User{}
	for _, u := range candidates {
		n := schemas.NormalizeEmail(*u.Email)
		groups[n] = append(groups[n], u)
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	complete := true
	normalized, skipped := 0, 0
	for _, norm := range keys {
		group := groups[norm]
		ids := make([]string, 0, len(group))
		for _, u := range group {
			ids = append(ids, u.ID)
		}
		sort.Strings(ids)
		other := ""
		if len(group) == 1 {
			o, err := otherHolder(ctx, p, norm, group[0].ID)
			if err != nil {
				log.Warn().Err(err).Str("user_id", group[0].ID).Msg("user identifier migration: lookup failed; row left unchanged")
				complete = false
				continue
			}
			other = o
		}
		if len(group) > 1 || other != "" {
			skipped += len(group)
			owner := ids[0]
			if other != "" {
				owner = other
				ids = append(ids, other)
			}
			log.Warn().Strs("user_ids", ids).
				Msg("user identifier migration: these accounts store case variants of one email address; left unchanged — resolve manually")
			if !claimLegacyEmail(ctx, p, log, norm, owner) {
				complete = false
			}
			continue
		}
		u := group[0]
		full, err := p.GetUserByID(ctx, u.ID)
		if err != nil {
			if !IsNotFound(err) {
				log.Warn().Err(err).Str("user_id", u.ID).Msg("user identifier migration: could not load user; row left unchanged")
				complete = false
			}
			continue
		}
		if !schemas.EmailNeedsNormalization(full.Email) {
			continue // changed since it was listed
		}
		e := norm
		full.Email = &e
		if _, err := p.UpdateUser(ctx, full); err != nil {
			log.Warn().Err(err).Str("user_id", u.ID).Msg("user identifier migration: update failed; row left unchanged")
			complete = false
			continue
		}
		normalized++
	}
	log.Info().Int("normalized", normalized).Int("left_unchanged", skipped).
		Msg("user identifier migration: lower-cased stored user emails")
	return complete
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
