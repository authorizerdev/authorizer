package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// User identity guard: one email address, and one phone number, per account.
//
// Two problems are solved here, once, for every backend.
//
// CASE. Emails are stored and looked up in their normalised form
// (schemas.NormalizeEmail: trimmed, lower-cased). Before this, every backend
// but MySQL compared emails byte-for-byte, so "Victim@Example.com" signed up as
// a second account beside "victim@example.com". Rows written by older releases
// keep their address exactly as stored: at startup each gets a claim on its
// normalised address (migrateUserIdentifiers), and GetUserByEmail resolves any
// case through that claim. A lookup also tries the address exactly as given
// first, so a legacy row resolves exactly as it did before.
//
// Where the database can, it also refuses a second account for one address
// itself (a case-insensitive unique index on the email, and a unique index on
// the phone number, both ignoring empty values; see the backends'
// EnsureIdentifierIndexes). That covers writes from instances still on an
// older release during a rolling upgrade, which bypass this guard.
//
// RACES. Every backend enforced uniqueness with check-then-insert, and no
// backend has a uniqueness constraint behind it (v2 deliberately dropped the
// UNIQUE column constraints so email and phone stay optional, and several
// backends have no unique secondary index at all). Concurrent signups for one
// address all passed the check. The guard now CLAIMS each identifier before
// the write with storage's existing first-writer-wins primitive,
// ClaimSessionToken — a primary-key insert on SQL, MongoDB, ArangoDB, Couchbase
// and SurrealDB, a conditional PutItem on DynamoDB and INSERT ... IF NOT EXISTS
// on Cassandra/ScyllaDB — so exactly one racer wins on every backend. This
// mirrors how the database-backed memory store already keeps its single-use
// cache rows (memory_store/db/cache.go): rows in authorizer_session_tokens
// under a reserved user_id, with a deterministic UUIDv5 primary key derived
// from the claimed value. No new table, so no schema change on any backend.
//
// A claim row: key_name = "<kind>:<hex sha256 of the normalised value>" (see
// claimKey), id = UUIDv5 of that key, user_id = identityClaimNamespace + that
// id (one claim per user_id, so the user_id index lookup is a point read on
// every backend rather than a scan of one shared partition), token = the
// owning user's id, expires_at = far future (never reaped).
//
// The claim is released when the owner is deleted or changes the identifier,
// and when the write it guarded fails. A claim left behind by a crash between
// claim and write is reclaimed once it is older than staleClaimAge and no user
// holds the value. Users created before this change have no claim; their rows
// are still found by the ordinary lookup every write also performs, and a
// concurrent race needs two writers, both of which go through a claim.
const (
	// identityClaimNamespace prefixes the session-token user_id of claim rows
	// (claimUserID). The result contains no ":" so DeleteSessionTokensByNamespace
	// (prefix "<ns>:") cannot match it, and DeleteAllSessionTokensByUserID
	// matches only an exact user id or a ":<userId>" suffix — neither can hit
	// it.
	identityClaimNamespace = "__authorizer_identity__"

	identityKindEmail = "email"
	identityKindPhone = "phone"
)

// identityClaimIDNamespace seeds the deterministic claim-row UUIDs. Arbitrary
// but FIXED: changing it re-points every claim at a new primary key.
var identityClaimIDNamespace = uuid.MustParse("8d7b6a0c-55a3-4f53-9b0c-1c1e4c3f7a21")

// identityClaimExpiresAt keeps claim rows out of CleanExpiredSessionTokens.
// 9999-12-31T23:59:59Z.
const identityClaimExpiresAt int64 = 253402300799

var (
	// ErrUserEmailTaken is returned by AddUser/UpdateUser/UpdateUsers when
	// another account already holds the (normalised) email address.
	ErrUserEmailTaken = errors.New("user with given email already exists")
	// ErrUserPhoneTaken is the phone-number counterpart of ErrUserEmailTaken.
	ErrUserPhoneTaken = errors.New("user with given phone number already exists")
	// ErrUpdateUsersIdentifier rejects a bulk update that would set one email
	// or phone number on several users at once.
	ErrUpdateUsersIdentifier = errors.New("UpdateUsers: email and phone_number can only be changed for a single user")
)

// Timings, variables so tests can shorten them.
var (
	// staleClaimAge: a claim younger than this whose value no user holds is
	// assumed to be a write in flight, never a leftover.
	staleClaimAge = 5 * time.Minute
	// holderWait bounds how long a losing racer waits for the winner's row to
	// become visible, so the caller's follow-up lookup (the services' conflict
	// probe) sees it and reports "already exists" instead of a storage error.
	holderWait = 3 * time.Second
	// holderPoll is the polling interval within holderWait.
	holderPoll = 25 * time.Millisecond
)

// identityGuard decorates a backend Provider with email normalisation and
// atomic per-identifier uniqueness. See the comment block above.
type identityGuard struct {
	Provider
	log *zerolog.Logger
	// stopMigration stops the background email migration New started, if any;
	// migrationFirstPass is closed once its first pass has finished.
	stopMigration      func()
	migrationFirstPass <-chan struct{}
}

func newIdentityGuard(next Provider, log *zerolog.Logger) *identityGuard {
	if log == nil {
		nop := zerolog.Nop()
		log = &nop
	}
	return &identityGuard{Provider: next, log: log}
}

type identifier struct {
	kind  string
	value string // normalised
	// raw is the email exactly as submitted (trimmed) when that differs from
	// value. ensureFree looks it up too, so a row an older release stored in
	// exactly that form is found even if it was never normalised.
	raw string
}

func (i identifier) key() string { return claimKey(i.kind, i.value) }

// claimKey is the key_name of the claim on value: the kind and the hex SHA-256
// of the (normalised) value, never the value itself. It is a fixed 70
// characters whatever the value's length, so it always fits the 255-character
// key_name column (a valid email address alone may be 254), and the table
// holds no plaintext email address or phone number. The row id and user_id
// derive from this key (claimRowID, claimUserID).
func claimKey(kind, value string) string {
	sum := sha256.Sum256([]byte(value))
	return kind + ":" + hex.EncodeToString(sum[:])
}

func (i identifier) takenErr() error {
	if i.kind == identityKindPhone {
		return ErrUserPhoneTaken
	}
	return ErrUserEmailTaken
}

// ownerMatches reports whether a claim's owner token names userID. ArangoDB
// reports a stored user's id as "<collection>/<key>" while the claim was taken
// with the bare key, so a "/<token>" suffix also matches.
func ownerMatches(token, userID string) bool {
	return token != "" && (token == userID || strings.HasSuffix(userID, "/"+token))
}

func claimRowID(key string) string {
	return uuid.NewSHA1(identityClaimIDNamespace, []byte(key)).String()
}

// claimUserID is the session-token user_id a claim on key is stored under.
func claimUserID(key string) string {
	return identityClaimNamespace + claimRowID(key)
}

func trimmedPtr(p *string) string { return strings.TrimSpace(refs.StringValue(p)) }

// userIdentifiers returns the identifiers a user row holds, normalised.
func userIdentifiers(u *schemas.User) []identifier {
	var out []identifier
	if e := schemas.NormalizeEmail(refs.StringValue(u.Email)); e != "" {
		out = append(out, identifier{kind: identityKindEmail, value: e})
	}
	if ph := trimmedPtr(u.PhoneNumber); ph != "" {
		out = append(out, identifier{kind: identityKindPhone, value: ph})
	}
	return out
}

// lookup returns the user holding id, exactly as stored.
func (g *identityGuard) lookup(ctx context.Context, id identifier) (*schemas.User, error) {
	if id.kind == identityKindPhone {
		return g.Provider.GetUserByPhoneNumber(ctx, id.value)
	}
	return g.Provider.GetUserByEmail(ctx, id.value)
}

// claim takes id for ownerID, atomically. It returns id.takenErr() when another
// account holds it, nil when ownerID now (or already) holds it, and a storage
// error when the claim could not be decided — fail closed.
func (g *identityGuard) claim(ctx context.Context, id identifier, ownerID string) error {
	key := id.key()
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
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
		ok, err := g.Provider.ClaimSessionToken(ctx, row)
		if ok {
			return nil
		}
		lastErr = err
		// Not inserted: either held already, or the insert failed. The row
		// itself tells which.
		existing, gerr := g.Provider.GetSessionTokenByUserIDAndKey(ctx, claimUserID(key), key)
		if gerr != nil {
			if IsNotFound(gerr) {
				continue // released meanwhile, or the insert failed: retry
			}
			return gerr
		}
		if ownerMatches(existing.Token, ownerID) {
			return nil
		}
		state, serr := g.claimState(ctx, id, existing)
		if serr != nil {
			return serr
		}
		switch state {
		case claimHeld:
			return id.takenErr()
		case claimStale:
			g.removeClaimIfUnchanged(ctx, existing)
		}
		// claimStale or claimGone: try again.
	}
	if lastErr != nil {
		return lastErr
	}
	return id.takenErr()
}

type claimStateKind int

const (
	claimHeld claimStateKind = iota
	claimStale
	claimGone
)

// claimState decides what an existing claim row held by someone else means.
//
//   - A user visibly holds the value: held.
//   - Nobody holds it and the claim is older than staleClaimAge: a leftover
//     (crash between claim and write, or a release that failed): stale.
//   - Nobody holds it yet and the claim is young: the owner's write is in
//     flight. Wait up to holderWait for it to land (held) or for the claim to
//     be released (gone); if it does neither, report held — fail closed.
func (g *identityGuard) claimState(ctx context.Context, id identifier, row *schemas.SessionToken) (claimStateKind, error) {
	deadline := time.Now().Add(holderWait)
	for {
		u, err := g.lookup(ctx, id)
		if err == nil && u != nil {
			return claimHeld, nil
		}
		if err != nil && !IsNotFound(err) {
			return claimHeld, err
		}
		// The claim's owner may hold the value in a form the lookup does not
		// match: a legacy row the startup migration could not normalise
		// (case-variant duplicates), whose claim it backfilled.
		if held, err := g.ownerHolds(ctx, id, row.Token); err != nil || held {
			return claimHeld, err
		}
		if time.Since(time.Unix(row.CreatedAt, 0)) >= staleClaimAge {
			return claimStale, nil
		}
		if !time.Now().Before(deadline) {
			return claimHeld, nil
		}
		select {
		case <-ctx.Done():
			return claimHeld, ctx.Err()
		case <-time.After(holderPoll):
		}
		cur, err := g.Provider.GetSessionTokenByUserIDAndKey(ctx, claimUserID(id.key()), id.key())
		if err != nil {
			if IsNotFound(err) {
				return claimGone, nil
			}
			return claimHeld, err
		}
		if cur.Token != row.Token || cur.CreatedAt != row.CreatedAt {
			return claimGone, nil
		}
	}
}

// ownerHolds reports whether the user named by a claim's owner token still
// exists and holds id.
func (g *identityGuard) ownerHolds(ctx context.Context, id identifier, owner string) (bool, error) {
	if owner == "" {
		return false, nil
	}
	u, err := g.Provider.GetUserByID(ctx, owner)
	if err != nil {
		if IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	for _, have := range userIdentifiers(u) {
		if have.kind == id.kind && have.value == id.value {
			return true, nil
		}
	}
	return false, nil
}

// removeClaimIfUnchanged deletes a stale claim, re-reading it first so a claim
// that was meanwhile replaced by a fresh one is left alone.
func (g *identityGuard) removeClaimIfUnchanged(ctx context.Context, stale *schemas.SessionToken) {
	cur, err := g.Provider.GetSessionTokenByUserIDAndKey(ctx, stale.UserID, stale.KeyName)
	if err != nil || cur.Token != stale.Token || cur.CreatedAt != stale.CreatedAt {
		return
	}
	if _, err := g.Provider.DeleteSessionTokenByUserIDAndKey(ctx, stale.UserID, stale.KeyName); err != nil {
		g.log.Debug().Err(err).Msg("identity guard: could not remove a stale identifier claim")
	}
}

// release drops ownerID's claim on id. Best effort: a claim left behind is
// reclaimed by the next writer once stale.
func (g *identityGuard) release(ctx context.Context, id identifier, ownerID string) {
	row, err := g.Provider.GetSessionTokenByUserIDAndKey(ctx, claimUserID(id.key()), id.key())
	if err != nil {
		if !IsNotFound(err) {
			g.log.Warn().Err(err).Str("user_id", ownerID).Str("kind", id.kind).Msg("identity guard: could not read identifier claim to release it")
		}
		return
	}
	if !ownerMatches(row.Token, ownerID) {
		return
	}
	if _, err := g.Provider.DeleteSessionTokenByUserIDAndKey(ctx, claimUserID(id.key()), id.key()); err != nil {
		g.log.Warn().Err(err).Str("user_id", ownerID).Str("kind", id.kind).Msg("identity guard: could not release identifier claim")
	}
}

func (g *identityGuard) releaseAll(ctx context.Context, ids []identifier, ownerID string) {
	for _, id := range ids {
		g.release(ctx, id, ownerID)
	}
}

// claimAll claims every id for ownerID, releasing those it took if any fails.
func (g *identityGuard) claimAll(ctx context.Context, ids []identifier, ownerID string) ([]identifier, error) {
	var taken []identifier
	for _, id := range ids {
		if err := g.claim(ctx, id, ownerID); err != nil {
			g.releaseAll(ctx, taken, ownerID)
			return nil, err
		}
		taken = append(taken, id)
	}
	return taken, nil
}

// ensureFree rejects ids another user already holds. Rows created before
// claims existed have no claim, so the lookup is what finds them: the
// normalised form finds every row the startup migration normalised, the form
// as submitted finds a row stored exactly that way, and the rows the migration
// could not normalise hold a claim it backfilled (migrateUserIdentifiers).
func (g *identityGuard) ensureFree(ctx context.Context, ids []identifier, userID string) error {
	for _, id := range ids {
		forms := []identifier{id}
		if id.raw != "" && id.raw != id.value {
			forms = append(forms, identifier{kind: id.kind, value: id.raw})
		}
		for _, f := range forms {
			u, err := g.lookup(ctx, f)
			if err != nil {
				if IsNotFound(err) {
					continue
				}
				return err
			}
			if u != nil && !ownerMatches(userID, u.ID) && !ownerMatches(u.ID, userID) {
				return id.takenErr()
			}
		}
	}
	return nil
}

// withRawEmail records the email as submitted on the email identifier in ids.
func withRawEmail(ids []identifier, raw string) []identifier {
	for i := range ids {
		if ids[i].kind == identityKindEmail && raw != ids[i].value {
			ids[i].raw = raw
		}
	}
	return ids
}

func normalizeUserInPlace(u *schemas.User) {
	if u.Email != nil {
		e := schemas.NormalizeEmail(*u.Email)
		u.Email = &e
	}
	if u.PhoneNumber != nil {
		ph := strings.TrimSpace(*u.PhoneNumber)
		u.PhoneNumber = &ph
	}
}

// Close stops the background email migration, then closes the backend.
func (g *identityGuard) Close() error {
	if g.stopMigration != nil {
		g.stopMigration()
	}
	return g.Provider.Close()
}

// AddUser stores the email normalised and claims the email and phone number
// before the insert, so concurrent signups for one identifier have exactly one
// winner on every backend.
func (g *identityGuard) AddUser(ctx context.Context, user *schemas.User) (*schemas.User, error) {
	rawEmail := trimmedPtr(user.Email)
	normalizeUserInPlace(user)
	// An empty email or phone number is "none": store it as absent, so the
	// databases' unique indexes, which skip absent values, never see two
	// phone-only (or email-only) accounts as sharing an empty identifier.
	if refs.StringValue(user.Email) == "" {
		user.Email = nil
	}
	if refs.StringValue(user.PhoneNumber) == "" {
		user.PhoneNumber = nil
	}
	if user.ID == "" {
		// The claim needs the owner's id before the insert. Every backend
		// stores a caller-supplied id as is (ArangoDB as the document key).
		user.ID = uuid.New().String()
	}
	ownerID := user.ID
	ids := withRawEmail(userIdentifiers(user), rawEmail)
	claimed, err := g.claimAll(ctx, ids, ownerID)
	if err != nil {
		return user, err
	}
	// Accounts created before claims existed hold no claim; the lookup finds
	// them (the backends repeat this check, but report it untyped).
	if err := g.ensureFree(ctx, ids, ownerID); err != nil {
		g.releaseAll(ctx, claimed, ownerID)
		return user, err
	}
	created, err := g.Provider.AddUser(ctx, user)
	if err != nil {
		g.releaseAll(ctx, claimed, ownerID)
		return created, g.writeError(ctx, err, ids, ownerID)
	}
	return created, nil
}

// writeError explains a failed write: when another account now holds one of
// ids — the backend's own duplicate check, or the database's unique index,
// refused the write — it returns that identifier's typed "already exists"
// error, so callers answer with a conflict rather than a server error.
// Otherwise it returns err unchanged.
func (g *identityGuard) writeError(ctx context.Context, err error, ids []identifier, selfID string) error {
	for _, id := range ids {
		var holder *schemas.User
		var lerr error
		if id.kind == identityKindPhone {
			holder, lerr = g.Provider.GetUserByPhoneNumber(ctx, id.value)
		} else {
			typed := id.raw
			if typed == "" {
				typed = id.value
			}
			holder, lerr = g.GetUserByEmail(ctx, typed)
		}
		if lerr == nil && holder != nil && !ownerMatches(selfID, holder.ID) && !ownerMatches(holder.ID, selfID) {
			return id.takenErr()
		}
	}
	return err
}

// identifierChanges compares the identifiers being saved with the stored row.
// An identifier is changed when its trimmed value differs from what is stored;
// an unchanged one is saved byte-for-byte as stored, so a legacy row whose
// mixed-case address could not be normalised keeps working.
func identifierChanges(user, cur *schemas.User) (added, removed []identifier) {
	if user.Email != nil && trimmedPtr(user.Email) == refs.StringValue(cur.Email) {
		user.Email = cur.Email
	} else {
		rawEmail := trimmedPtr(user.Email)
		if user.Email != nil {
			e := schemas.NormalizeEmail(*user.Email)
			user.Email = &e
		}
		newE := schemas.NormalizeEmail(refs.StringValue(user.Email))
		oldE := schemas.NormalizeEmail(refs.StringValue(cur.Email))
		if newE != "" && (newE != oldE || refs.StringValue(user.Email) != refs.StringValue(cur.Email)) {
			added = append(added, identifier{kind: identityKindEmail, value: newE, raw: rawEmail})
		}
		if oldE != "" && oldE != newE {
			removed = append(removed, identifier{kind: identityKindEmail, value: oldE})
		}
	}
	newP, oldP := trimmedPtr(user.PhoneNumber), trimmedPtr(cur.PhoneNumber)
	if newP != oldP {
		if user.PhoneNumber != nil {
			user.PhoneNumber = &newP
		}
		if newP != "" {
			added = append(added, identifier{kind: identityKindPhone, value: newP})
		}
		if oldP != "" {
			removed = append(removed, identifier{kind: identityKindPhone, value: oldP})
		}
	}
	return added, removed
}

// UpdateUser claims a changed email or phone number before saving (and checks
// no existing account holds it), then releases the identifiers the user gave
// up. Unchanged identifiers are left exactly as stored.
func (g *identityGuard) UpdateUser(ctx context.Context, user *schemas.User) (*schemas.User, error) {
	cur, err := g.Provider.GetUserByID(ctx, user.ID)
	if err != nil {
		if !IsNotFound(err) {
			return user, err
		}
		// No stored row: nothing to compare with or release. Let the backend
		// decide what saving an unknown user means, as before.
		normalizeUserInPlace(user)
		return g.Provider.UpdateUser(ctx, user)
	}
	added, removed := identifierChanges(user, cur)
	claimed, err := g.claimAll(ctx, added, user.ID)
	if err != nil {
		return user, err
	}
	if err := g.ensureFree(ctx, added, user.ID); err != nil {
		g.releaseAll(ctx, claimed, user.ID)
		return user, err
	}
	updated, err := g.Provider.UpdateUser(ctx, user)
	if err != nil {
		g.releaseAll(ctx, claimed, user.ID)
		return updated, g.writeError(ctx, err, added, user.ID)
	}
	g.dropPendingOTPs(ctx, cur, user)
	g.releaseAll(ctx, removed, user.ID)
	return updated, nil
}

// UpdateUsers routes an email or phone change through the same claim as
// UpdateUser. Setting one identifier on several users is refused outright.
func (g *identityGuard) UpdateUsers(ctx context.Context, data map[string]interface{}, ids []string) error {
	var newEmail, newPhone *string
	for k, v := range data {
		var s *string
		switch k {
		case "email", "phone_number":
		default:
			continue
		}
		switch t := v.(type) {
		case string:
			s = &t
		case *string:
			s = t
		case nil:
		default:
			return fmt.Errorf("UpdateUsers: %s must be a string", k)
		}
		if k == "email" {
			if s != nil {
				// Normalised by identifierChanges below, which also keeps
				// the form as submitted for ensureFree.
				e := strings.TrimSpace(*s)
				s = &e
				data[k] = schemas.NormalizeEmail(e)
			}
			newEmail = s
		} else {
			if s != nil {
				ph := strings.TrimSpace(*s)
				s = &ph
				data[k] = ph
			}
			newPhone = s
		}
	}
	_, hasEmail := data["email"]
	_, hasPhone := data["phone_number"]
	if !hasEmail && !hasPhone {
		return g.Provider.UpdateUsers(ctx, data, ids)
	}
	if len(ids) != 1 {
		if len(ids) == 0 {
			return g.Provider.UpdateUsers(ctx, data, ids) // backend's own empty-ids error
		}
		return ErrUpdateUsersIdentifier
	}
	cur, err := g.Provider.GetUserByID(ctx, ids[0])
	if err != nil {
		return err
	}
	want := *cur
	if hasEmail {
		want.Email = newEmail
	}
	if hasPhone {
		want.PhoneNumber = newPhone
	}
	added, removed := identifierChanges(&want, cur)
	if hasEmail && want.Email != nil {
		data["email"] = *want.Email
	}
	claimed, err := g.claimAll(ctx, added, cur.ID)
	if err != nil {
		return err
	}
	if err := g.ensureFree(ctx, added, cur.ID); err != nil {
		g.releaseAll(ctx, claimed, cur.ID)
		return err
	}
	if err := g.Provider.UpdateUsers(ctx, data, ids); err != nil {
		g.releaseAll(ctx, claimed, cur.ID)
		return g.writeError(ctx, err, added, cur.ID)
	}
	g.dropPendingOTPs(ctx, cur, &want)
	g.releaseAll(ctx, removed, cur.ID)
	return nil
}

// DeleteUser releases the user's identifier claims once the row is gone, so the
// address and number can be used again.
func (g *identityGuard) DeleteUser(ctx context.Context, user *schemas.User) error {
	ids := userIdentifiers(user)
	if len(ids) == 0 {
		// A caller may pass only the id; the claims are keyed on the values.
		if cur, err := g.Provider.GetUserByID(ctx, user.ID); err == nil {
			ids = userIdentifiers(cur)
		}
	}
	if err := g.Provider.DeleteUser(ctx, user); err != nil {
		return err
	}
	g.releaseAll(ctx, ids, user.ID)
	return nil
}

// lookupEmail resolves an email-keyed row: the address exactly as given first
// (only when that differs from its normalised form — a legacy row that could
// not be normalised), then the normalised form.
func lookupEmail[T any](email string, get func(string) (*T, error)) (*T, error) {
	exact := strings.TrimSpace(email)
	norm := schemas.NormalizeEmail(email)
	if exact != norm {
		r, err := get(exact)
		if err == nil {
			return r, nil
		}
		if !IsNotFound(err) {
			return nil, err
		}
	}
	return get(norm)
}

// GetUserByEmail finds the account for an address regardless of letter case.
//
// The row stored under the address (exactly as typed, then normalised) is the
// candidate. The claim on the normalised address names the account that holds
// it: an account created through this guard, or one the startup migration
// claimed. When the claim names another account that still holds the address,
// that account wins, unless the candidate existed before the migration first
// ran:
//
//   - A pre-existing pair of accounts differing only by case keeps resolving
//     exactly as stored, as it did before the upgrade.
//   - A row an older release created later — during a rolling upgrade, on a
//     backend whose database cannot refuse it — cannot take the address from
//     the account that holds it. It is reported once per lookup at WARN.
//
// Without a claim (no migration yet, or a row written after it), the
// candidate is the answer, as before.
func (g *identityGuard) GetUserByEmail(ctx context.Context, email string) (*schemas.User, error) {
	cand, err := lookupEmail(email, func(e string) (*schemas.User, error) { return g.Provider.GetUserByEmail(ctx, e) })
	if err != nil && !IsNotFound(err) {
		return nil, err
	}
	norm := schemas.NormalizeEmail(email)
	if norm == "" {
		return cand, err
	}
	key := identifier{kind: identityKindEmail, value: norm}.key()
	claim, cerr := g.Provider.GetSessionTokenByUserIDAndKey(ctx, claimUserID(key), key)
	if cerr != nil {
		if IsNotFound(cerr) {
			return cand, err
		}
		return nil, cerr
	}
	if cand != nil && ownerMatches(claim.Token, cand.ID) {
		return cand, nil
	}
	owner, oerr := g.Provider.GetUserByID(ctx, claim.Token)
	if oerr != nil {
		if IsNotFound(oerr) {
			return cand, err // a claim left by a deleted account
		}
		return nil, oerr
	}
	if schemas.NormalizeEmail(refs.StringValue(owner.Email)) != norm {
		return cand, err // the owner has moved to another address
	}
	if cand == nil {
		return owner, nil
	}
	started := migrationStartedAt(ctx, g.Provider)
	if started == 0 || cand.CreatedAt <= started {
		return cand, nil
	}
	g.log.Warn().Str("user_id", cand.ID).Str("holder_user_id", owner.ID).
		Msg("identity guard: an account created by an older release duplicates an address another account holds; resolved to the holder — resolve the duplicate manually")
	return owner, nil
}

// GetOTPByEmail finds an OTP regardless of the letter case of the address.
func (g *identityGuard) GetOTPByEmail(ctx context.Context, emailAddress string) (*schemas.OTP, error) {
	return lookupEmail(emailAddress, func(e string) (*schemas.OTP, error) { return g.Provider.GetOTPByEmail(ctx, e) })
}

// GetVerificationRequestByEmail finds a verification request regardless of
// the letter case of the address.
func (g *identityGuard) GetVerificationRequestByEmail(ctx context.Context, email string, identifier string) (*schemas.VerificationRequest, error) {
	return lookupEmail(email, func(e string) (*schemas.VerificationRequest, error) {
		return g.Provider.GetVerificationRequestByEmail(ctx, e, identifier)
	})
}

// maxStaleOTPs bounds how many OTP rows dropOTPs removes in one call. Rows
// accumulate on a number only when several accounts held it one after the other.
const maxStaleOTPs = 100

// dropOTPs deletes the rows next returns, one at a time, until it finds none or
// one that stale rejects. Best effort: a row that survives is not accepted as
// another account's code (service.pendingOTP compares both identifiers), so a
// failure is logged and must not fail the caller's write.
func (g *identityGuard) dropOTPs(ctx context.Context, next func() (*schemas.OTP, error), stale func(*schemas.OTP) bool) {
	for i := 0; i < maxStaleOTPs; i++ {
		otp, err := next()
		if err != nil {
			if !IsNotFound(err) {
				g.log.Warn().Err(err).Msg("identity guard: failed to look up stale OTPs")
			}
			return
		}
		if !stale(otp) {
			return
		}
		if err := g.Provider.DeleteOTP(ctx, otp); err != nil {
			g.log.Warn().Err(err).Msg("identity guard: failed to delete a stale OTP")
			return
		}
	}
}

// dropPendingOTPs deletes the OTPs issued to an account before its email or
// phone number changed, so that no code outlives the change and waits for the
// next holder of either. It does nothing when neither changed. Call it while
// the account still holds its claims on the old values: until those are
// released no other account can be issued a code there.
func (g *identityGuard) dropPendingOTPs(ctx context.Context, before, after *schemas.User) {
	email, phone := refs.StringValue(before.Email), trimmedPtr(before.PhoneNumber)
	if schemas.NormalizeEmail(email) == schemas.NormalizeEmail(refs.StringValue(after.Email)) && phone == trimmedPtr(after.PhoneNumber) {
		return
	}
	all := func(*schemas.OTP) bool { return true }
	if email != "" {
		// The exact stored form: any-case resolution could reach the row of a
		// legacy account whose address differs only in letter case.
		g.dropOTPs(ctx, func() (*schemas.OTP, error) { return g.Provider.GetOTPByEmail(ctx, email) }, all)
	}
	if phone != "" {
		g.dropOTPs(ctx, func() (*schemas.OTP, error) { return g.Provider.GetOTPByPhoneNumber(ctx, phone) }, all)
	}
}

// storedEmailForm is the form an OTP or verification request for email is
// written under: normalised, unless the address as given is exactly what a
// legacy (not normalisable) user row stores. Verification tokens carry the
// stored user email as their subject and are checked against the request's
// email byte-for-byte, so the two must agree.
func (g *identityGuard) storedEmailForm(ctx context.Context, email string) string {
	exact := strings.TrimSpace(email)
	norm := schemas.NormalizeEmail(email)
	if exact == norm {
		return norm
	}
	if u, err := g.Provider.GetUserByEmail(ctx, exact); err == nil && u != nil && refs.StringValue(u.Email) == exact {
		return exact
	}
	return norm
}

// UpsertOTP stores the OTP under the normalised address.
//
// An OTP without an email is found by its phone number alone, so rows other
// accounts left behind on that number would hide it. They are removed first: a
// number belongs to one account, the one this OTP is issued to, so a row that
// pairs it with an email is stale.
func (g *identityGuard) UpsertOTP(ctx context.Context, otp *schemas.OTP) (*schemas.OTP, error) {
	if otp.Email != "" {
		otp.Email = g.storedEmailForm(ctx, otp.Email)
	} else if otp.PhoneNumber != "" {
		g.dropOTPs(ctx, func() (*schemas.OTP, error) { return g.Provider.GetOTPByPhoneNumber(ctx, otp.PhoneNumber) },
			func(o *schemas.OTP) bool { return o.Email != "" })
	}
	return g.Provider.UpsertOTP(ctx, otp)
}

// AddVerificationRequest stores the request under the normalised address.
func (g *identityGuard) AddVerificationRequest(ctx context.Context, verificationRequest *schemas.VerificationRequest) (*schemas.VerificationRequest, error) {
	if verificationRequest.Email != "" {
		verificationRequest.Email = g.storedEmailForm(ctx, verificationRequest.Email)
	}
	return g.Provider.AddVerificationRequest(ctx, verificationRequest)
}
