package storage

import (
	"context"
	"sort"

	"github.com/rs/zerolog"

	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// normalizeStoredEmails lower-cases (schemas.NormalizeEmail) the email of
// every user row written before emails were normalised, so those users are
// found by the normalised lookups — they keep logging in, resetting their
// password and receiving OTPs whatever case they type — and a case-variant
// signup is refused for them like for everyone else.
//
// It runs in New on every start. Rows already normalised cost one projected
// read of the users table (id and email only); everything else is a no-op, so
// once a database is clean a start does no writes. Running on every start,
// rather than once behind a marker, also picks up rows that replicas still on
// an older release wrote during a rolling upgrade.
//
// Accounts are never merged or deleted. When normalising would give two
// accounts the same address — two stored case variants of one address, or a
// variant of an address another account already stores in normalised form —
// every account involved is left exactly as it is and a warning names their
// ids so an operator can resolve it. Such a legacy row still resolves when the
// address is typed exactly as stored (see identityGuard.GetUserByEmail).
//
// Best effort: a failure is logged and startup continues; the next start
// retries.
func normalizeStoredEmails(ctx context.Context, p Provider, log *zerolog.Logger) {
	if log == nil {
		nop := zerolog.Nop()
		log = &nop
	}
	candidates, err := p.ListUsersWithUnnormalizedEmail(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("email normalisation: could not list users; stored mixed-case emails stay as they are until the next start")
		return
	}
	if len(candidates) == 0 {
		return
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

	normalized, skipped := 0, 0
	for _, norm := range keys {
		group := groups[norm]
		ids := make([]string, 0, len(group))
		for _, u := range group {
			ids = append(ids, u.ID)
		}
		if len(group) > 1 {
			skipped += len(group)
			log.Warn().Strs("user_ids", ids).
				Msg("email normalisation: these accounts store case variants of one email address; left unchanged — resolve manually")
			continue
		}
		u := group[0]
		other, err := otherHolder(ctx, p, norm, u.ID)
		if err != nil {
			log.Warn().Err(err).Str("user_id", u.ID).Msg("email normalisation: lookup failed; row left unchanged")
			continue
		}
		if other != "" {
			skipped++
			log.Warn().Strs("user_ids", []string{u.ID, other}).
				Msg("email normalisation: these accounts store case variants of one email address; left unchanged — resolve manually")
			continue
		}
		full, err := p.GetUserByID(ctx, u.ID)
		if err != nil {
			log.Warn().Err(err).Str("user_id", u.ID).Msg("email normalisation: could not load user; row left unchanged")
			continue
		}
		if !schemas.EmailNeedsNormalization(full.Email) {
			continue // changed since it was listed
		}
		e := norm
		full.Email = &e
		if _, err := p.UpdateUser(ctx, full); err != nil {
			log.Warn().Err(err).Str("user_id", u.ID).Msg("email normalisation: update failed; row left unchanged")
			continue
		}
		normalized++
	}
	log.Info().Int("normalized", normalized).Int("left_unchanged", skipped).
		Msg("email normalisation: lower-cased stored user emails")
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
