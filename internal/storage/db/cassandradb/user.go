package cassandradb

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gocql/gocql"
	"github.com/google/uuid"

	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// AddUser to save user information in database
func (p *provider) AddUser(ctx context.Context, user *schemas.User) (*schemas.User, error) {
	if user.ID == "" {
		user.ID = uuid.New().String()
	}

	if user.Roles == "" {
		user.Roles = strings.Join(p.config.DefaultRoles, ",")
	}

	// Check email and phone uniqueness independently: a signup supplying both
	// must be rejected if EITHER already exists. These were previously chained
	// with else-if, which skipped the email check whenever a phone number was
	// also supplied and let duplicate emails persist.
	if user.PhoneNumber != nil && strings.TrimSpace(refs.StringValue(user.PhoneNumber)) != "" {
		if u, _ := p.GetUserByPhoneNumber(ctx, refs.StringValue(user.PhoneNumber)); u != nil && u.ID != user.ID {
			return user, fmt.Errorf("user with given phone number already exists")
		}
	}
	if user.Email != nil && strings.TrimSpace(refs.StringValue(user.Email)) != "" {
		if u, _ := p.GetUserByEmail(ctx, refs.StringValue(user.Email)); u != nil && u.ID != user.ID {
			return user, fmt.Errorf("user with given email already exists")
		}
	}

	user.CreatedAt = time.Now().Unix()
	user.UpdatedAt = time.Now().Unix()

	// Column names are sourced from the `cql` struct tag (not json.Marshal, which
	// drops json:"-" fields such as password — see buildCQLColumnMap).
	userMap := buildCQLColumnMap(user)

	fields := "("
	placeholders := "("
	var insertValues []interface{}
	for key, value := range userMap {
		if value != nil {
			fields += key + ","
			placeholders += "?,"
			insertValues = append(insertValues, value)
		}
	}

	fields = fields[:len(fields)-1] + ")"
	placeholders = placeholders[:len(placeholders)-1] + ")"

	// Plain INSERT, deliberately not IF NOT EXISTS.
	//
	// The guard was never load-bearing: it only ever constrained the partition
	// key (id), a freshly generated UUID that never collides, so it did NOT
	// enforce email/phone uniqueness. That is enforced by the
	// GetUserByEmail/GetUserByPhoneNumber check-then-insert above, which carries
	// the same inherent TOCTOU race as any non-partition-key guard in Cassandra.
	// Its applied flag was never read either — Exec() discards it.
	//
	// It was also harmful. IF NOT EXISTS makes this a lightweight transaction, so
	// the row marker came from the Paxos ballot (server clock), while DeleteUser
	// below writes a plain row tombstone carrying gocql's client-side timestamp.
	// A tombstone only shadows a row whose marker it exceeds, so with the server
	// clock ahead the delete is discarded with no error — measured at 46 of 50 on
	// scylladb/scylla. Dropping the pointless guard puts every write to this table
	// in one timestamp domain, and saves a Paxos round-trip on every signup.
	query := fmt.Sprintf("INSERT INTO %s %s VALUES %s", KeySpace+"."+schemas.Collections.User, fields, placeholders)
	err := p.db.Query(query, insertValues...).Exec()

	if err != nil {
		return nil, err
	}

	return user, nil
}

// UpdateUser to update user information in database
// Callers MUST load the existing record and mutate it before calling this
// method — a partial struct blanks columns it does not carry.
func (p *provider) UpdateUser(ctx context.Context, user *schemas.User) (*schemas.User, error) {
	if user.CreatedAt == 0 {
		return nil, fmt.Errorf("UpdateUser: caller must load record before updating (CreatedAt is zero — partial struct detected)")
	}
	user.UpdatedAt = time.Now().Unix()

	// Column names are sourced from the `cql` struct tag (not json.Marshal, which
	// drops json:"-" fields such as password — see buildCQLColumnMap).
	userMap := buildCQLColumnMap(user)

	updateFields := ""
	var updateValues []interface{}
	for key, value := range userMap {
		if key == "id" {
			continue
		}

		if key == "_key" {
			continue
		}

		if value == nil {
			updateFields += fmt.Sprintf("%s = null, ", key)
			continue
		}

		updateFields += fmt.Sprintf("%s = ?, ", key)
		updateValues = append(updateValues, value)
	}
	updateFields = strings.Trim(updateFields, " ")
	updateFields = strings.TrimSuffix(updateFields, ",")

	updateValues = append(updateValues, user.ID)
	query := fmt.Sprintf("UPDATE %s SET %s WHERE id = ?", KeySpace+"."+schemas.Collections.User, updateFields)
	err := p.db.Query(query, updateValues...).Exec()
	if err != nil {
		return nil, err
	}

	return user, nil
}

// DeleteUser to delete user information from database
func (p *provider) DeleteUser(ctx context.Context, user *schemas.User) error {
	// Children first, user row last: Cassandra has no cross-table transaction, so
	// a partial failure must leave the user row intact and retryable rather than
	// stranding orphans that point at a dead id (see
	// schemas.UserOwnedCollections). Every one of these tables is keyed on `id`.
	for _, table := range schemas.UserOwnedCollections {
		selectQuery := fmt.Sprintf("SELECT id FROM %s WHERE user_id = ? ALLOW FILTERING", KeySpace+"."+table)
		scanner := p.db.Query(selectQuery, user.ID).WithContext(ctx).Iter().Scanner()
		var ids []string
		for scanner.Next() {
			var id string
			if err := scanner.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		if err := scanner.Err(); err != nil {
			return err
		}
		if len(ids) == 0 {
			continue
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
		deleteValues := make([]interface{}, len(ids))
		for i, id := range ids {
			deleteValues[i] = id
		}
		deleteQuery := fmt.Sprintf("DELETE FROM %s WHERE id IN (%s)", KeySpace+"."+table, placeholders)
		// This one statement writes to every table in UserOwnedCollections, so
		// it has to be stamped the way each target table is stamped. Two of the
		// seven are server-domain — authenticators and session_tokens — because
		// a lightweight transaction on them is load-bearing; a client-stamped
		// delete here would put them straight back into the mixed state that
		// loses writes silently. (serverDomainTables also lists oauth_states,
		// which is not user-owned and so never reached from here.)
		//
		// The live beneficiary today is authenticators, whose user_id is the
		// bare id this query matches. Session tokens are stored under
		// "<loginMethod>:<id>" by memory_store, so this `user_id = ?` select
		// does not find them on ANY backend — stamping that half is correct and
		// defensive rather than currently active. (That those rows are not
		// cascaded at all is a separate, pre-existing gap, uniform across
		// backends, and not this change's to fix.)
		//
		// TestEveryTableUsesOneTimestampDomain cannot catch that: this
		// statement names its table through a loop variable rather than
		// schemas.Collections.X, so it is invisible to a source scan. The test
		// cross-checks serverDomainTables against what it detected instead.
		cascadeDelete := p.db.Query(deleteQuery, deleteValues...)
		if serverDomainTables[table] {
			cascadeDelete = cascadeDelete.DefaultTimestamp(false)
		}
		if err := cascadeDelete.Exec(); err != nil {
			return err
		}
	}

	query := fmt.Sprintf("DELETE FROM %s WHERE id = ?", KeySpace+"."+schemas.Collections.User)
	return p.db.Query(query, user.ID).WithContext(ctx).Exec()
}

// ListUsers to get list of users from database, filtered by opts and ordered
// by created_at.
func (p *provider) ListUsers(ctx context.Context, pagination *model.Pagination, opts schemas.ListUsersOptions) ([]*schemas.User, *model.Pagination, error) {
	paginationClone := pagination
	const columns = "id, email, email_verified_at, password, signup_methods, given_name, family_name, middle_name, nickname, birthdate, phone_number, phone_number_verified_at, picture, roles, revoked_timestamp, is_multi_factor_auth_enabled, has_skipped_mfa_setup_at, mfa_locked_at, app_data, external_id, is_active, created_at, updated_at"
	scanUser := func(scanner gocql.Scanner) (*schemas.User, error) {
		var user schemas.User
		err := scanner.Scan(&user.ID, &user.Email, &user.EmailVerifiedAt, &user.Password, &user.SignupMethods,
			&user.GivenName, &user.FamilyName, &user.MiddleName, &user.Nickname, &user.Birthdate, &user.PhoneNumber,
			&user.PhoneNumberVerifiedAt, &user.Picture, &user.Roles, &user.RevokedTimestamp, &user.IsMultiFactorAuthEnabled,
			&user.HasSkippedMFASetupAt, &user.MFALockedAt, &user.AppData, &user.ExternalID, &user.IsActive, &user.CreatedAt, &user.UpdatedAt)
		return &user, err
	}

	// ponytail: Cassandra/ScyllaDB has no substring index on non-key columns
	// and cannot ORDER BY created_at across partitions, so the list does a
	// full-table scan of only the columns needed to filter and sort (never
	// password/app_data), filters and sorts in application code, then fetches
	// full rows for the requested page only (WHERE id IN ?). Still O(n) in
	// users; upgrade path is a created_at-clustered lookup table or an
	// external search service at scale.
	searching := strings.TrimSpace(opts.Query) != ""
	keyCols := "id, created_at, email_verified_at"
	if searching {
		keyCols += ", email, given_name, family_name, nickname"
	}
	q := fmt.Sprintf("SELECT %s FROM %s", keyCols, KeySpace+"."+schemas.Collections.User)
	scanner := p.db.Query(q).WithContext(ctx).Iter().Scanner()
	matched := []*schemas.User{}
	for scanner.Next() {
		var user schemas.User
		dest := []interface{}{&user.ID, &user.CreatedAt, &user.EmailVerifiedAt}
		if searching {
			dest = append(dest, &user.Email, &user.GivenName, &user.FamilyName, &user.Nickname)
		}
		if err := scanner.Scan(dest...); err != nil {
			return nil, nil, err
		}
		if opts.Matches(&user) {
			matched = append(matched, &user)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, nil, err
	}
	opts.SortUsersByCreatedAt(matched)
	paginationClone.Total = int64(len(matched))
	start := pagination.Offset
	if start > int64(len(matched)) {
		start = int64(len(matched))
	}
	end := start + pagination.Limit
	if end > int64(len(matched)) {
		end = int64(len(matched))
	}
	pageIDs := make([]string, 0, end-start)
	for _, u := range matched[start:end] {
		pageIDs = append(pageIDs, u.ID)
	}
	if len(pageIDs) == 0 {
		return []*schemas.User{}, paginationClone, nil
	}
	fullQuery := fmt.Sprintf("SELECT %s FROM %s WHERE id IN ?", columns, KeySpace+"."+schemas.Collections.User)
	fullScanner := p.db.Query(fullQuery, pageIDs).WithContext(ctx).Iter().Scanner()
	byID := make(map[string]*schemas.User, len(pageIDs))
	for fullScanner.Next() {
		user, err := scanUser(fullScanner)
		if err != nil {
			return nil, nil, err
		}
		byID[user.ID] = user
	}
	if err := fullScanner.Err(); err != nil {
		return nil, nil, err
	}
	// Preserve the sorted order; a row deleted between scan and fetch is skipped.
	responseUsers := make([]*schemas.User, 0, len(pageIDs))
	for _, id := range pageIDs {
		if u, ok := byID[id]; ok {
			responseUsers = append(responseUsers, u)
		}
	}
	return responseUsers, paginationClone, nil
}

// GetUserByEmail to get user information from database using email address
func (p *provider) GetUserByEmail(ctx context.Context, email string) (*schemas.User, error) {
	var user schemas.User
	query := fmt.Sprintf("SELECT id, email, email_verified_at, password, signup_methods, given_name, family_name, middle_name, nickname, birthdate, phone_number, phone_number_verified_at, picture, roles, revoked_timestamp, is_multi_factor_auth_enabled, has_skipped_mfa_setup_at, mfa_locked_at, app_data, external_id, is_active, created_at, updated_at FROM %s WHERE email = ? LIMIT 1 ALLOW FILTERING", KeySpace+"."+schemas.Collections.User)
	err := p.db.Query(query, email).Consistency(gocql.One).Scan(&user.ID, &user.Email, &user.EmailVerifiedAt, &user.Password, &user.SignupMethods, &user.GivenName, &user.FamilyName, &user.MiddleName, &user.Nickname, &user.Birthdate, &user.PhoneNumber, &user.PhoneNumberVerifiedAt, &user.Picture, &user.Roles, &user.RevokedTimestamp, &user.IsMultiFactorAuthEnabled, &user.HasSkippedMFASetupAt, &user.MFALockedAt, &user.AppData, &user.ExternalID, &user.IsActive, &user.CreatedAt, &user.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &user, nil
}

// GetUserByID to get user information from database using user ID
func (p *provider) GetUserByID(ctx context.Context, id string) (*schemas.User, error) {
	var user schemas.User
	query := fmt.Sprintf("SELECT id, email, email_verified_at, password, signup_methods, given_name, family_name, middle_name, nickname, birthdate, phone_number, phone_number_verified_at, picture, roles, revoked_timestamp, is_multi_factor_auth_enabled, has_skipped_mfa_setup_at, mfa_locked_at, app_data, external_id, is_active, created_at, updated_at FROM %s WHERE id = ? LIMIT 1", KeySpace+"."+schemas.Collections.User)
	err := p.db.Query(query, id).Consistency(gocql.One).Scan(&user.ID, &user.Email, &user.EmailVerifiedAt, &user.Password, &user.SignupMethods, &user.GivenName, &user.FamilyName, &user.MiddleName, &user.Nickname, &user.Birthdate, &user.PhoneNumber, &user.PhoneNumberVerifiedAt, &user.Picture, &user.Roles, &user.RevokedTimestamp, &user.IsMultiFactorAuthEnabled, &user.HasSkippedMFASetupAt, &user.MFALockedAt, &user.AppData, &user.ExternalID, &user.IsActive, &user.CreatedAt, &user.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &user, nil
}

// UpdateUsers updates the users identified by ids. An empty ids slice is
// rejected with schemas.ErrUpdateUsersEmptyIDs — global updates are disabled so
// a missing filter can never mutate every user row.
func (p *provider) UpdateUsers(ctx context.Context, data map[string]interface{}, ids []string) error {
	if len(ids) == 0 {
		return schemas.ErrUpdateUsersEmptyIDs
	}
	// set updated_at time for all users
	data["updated_at"] = time.Now().Unix()
	convertMapValues(data)

	updateFields := ""
	var updateValues []interface{}
	for key, value := range data {
		if key == "_id" {
			continue
		}

		if key == "_key" {
			continue
		}

		if value == nil {
			updateFields += fmt.Sprintf("%s = null,", key)
			continue
		}

		updateFields += fmt.Sprintf("%s = ?, ", key)
		updateValues = append(updateValues, value)
	}
	updateFields = strings.Trim(updateFields, " ")
	updateFields = strings.TrimSuffix(updateFields, ",")

	for _, id := range ids {
		vals := make([]interface{}, len(updateValues))
		copy(vals, updateValues)
		vals = append(vals, id)
		query := fmt.Sprintf("UPDATE %s SET %s WHERE id = ?", KeySpace+"."+schemas.Collections.User, updateFields)
		err := p.db.Query(query, vals...).Exec()
		if err != nil {
			return err
		}
	}
	return nil
}

// GetUserByPhoneNumber to get user information from database using phone number
func (p *provider) GetUserByPhoneNumber(ctx context.Context, phoneNumber string) (*schemas.User, error) {
	var user schemas.User
	query := fmt.Sprintf("SELECT id, email, email_verified_at, password, signup_methods, given_name, family_name, middle_name, nickname, birthdate, phone_number, phone_number_verified_at, picture, roles, revoked_timestamp, is_multi_factor_auth_enabled, has_skipped_mfa_setup_at, mfa_locked_at, app_data, external_id, is_active, created_at, updated_at FROM %s WHERE phone_number = ? LIMIT 1 ALLOW FILTERING", KeySpace+"."+schemas.Collections.User)
	err := p.db.Query(query, phoneNumber).Consistency(gocql.One).Scan(&user.ID, &user.Email, &user.EmailVerifiedAt, &user.Password, &user.SignupMethods, &user.GivenName, &user.FamilyName, &user.MiddleName, &user.Nickname, &user.Birthdate, &user.PhoneNumber, &user.PhoneNumberVerifiedAt, &user.Picture, &user.Roles, &user.RevokedTimestamp, &user.IsMultiFactorAuthEnabled, &user.HasSkippedMFASetupAt, &user.MFALockedAt, &user.AppData, &user.ExternalID, &user.IsActive, &user.CreatedAt, &user.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &user, nil
}

// GetUserByExternalID fetches an IdP-provisioned user by its org-namespaced
// external ID. The lookup key is the composite "<orgID>:<externalID>".
func (p *provider) GetUserByExternalID(ctx context.Context, orgID, externalID string) (*schemas.User, error) {
	var user schemas.User
	query := fmt.Sprintf("SELECT id, email, email_verified_at, password, signup_methods, given_name, family_name, middle_name, nickname, birthdate, phone_number, phone_number_verified_at, picture, roles, revoked_timestamp, is_multi_factor_auth_enabled, has_skipped_mfa_setup_at, mfa_locked_at, app_data, external_id, is_active, created_at, updated_at FROM %s WHERE external_id = ? LIMIT 1 ALLOW FILTERING", KeySpace+"."+schemas.Collections.User)
	err := p.db.Query(query, orgID+":"+externalID).Consistency(gocql.One).Scan(&user.ID, &user.Email, &user.EmailVerifiedAt, &user.Password, &user.SignupMethods, &user.GivenName, &user.FamilyName, &user.MiddleName, &user.Nickname, &user.Birthdate, &user.PhoneNumber, &user.PhoneNumberVerifiedAt, &user.Picture, &user.Roles, &user.RevokedTimestamp, &user.IsMultiFactorAuthEnabled, &user.HasSkippedMFASetupAt, &user.MFALockedAt, &user.AppData, &user.ExternalID, &user.IsActive, &user.CreatedAt, &user.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &user, nil
}

// ListUsersWithUnnormalizedEmail reads one page of at most limit users after
// cursor ("" for the first page) and returns the id and email of each user in
// it whose stored email is not in schemas.NormalizeEmail form (rows written
// before emails were normalised), plus the cursor of the next page ("" once
// the table is exhausted). Only those two fields are read, and the rule is
// applied in Go so every backend — and every SQL collation — agrees on it.
// Background migration only, never a request path.
func (p *provider) ListUsersWithUnnormalizedEmail(ctx context.Context, cursor string, limit int) ([]*schemas.User, string, error) {
	// Pages follow the partition token order of the primary key.
	table := KeySpace + "." + schemas.Collections.User
	q := p.db.Query(fmt.Sprintf("SELECT id, email FROM %s LIMIT ?", table), limit)
	if cursor != "" {
		q = p.db.Query(fmt.Sprintf("SELECT id, email FROM %s WHERE token(id) > token(?) LIMIT ?", table), cursor, limit)
	}
	scanner := q.WithContext(ctx).Iter().Scanner()
	var out []*schemas.User
	last, n := "", 0
	for scanner.Next() {
		var id string
		var email *string
		if err := scanner.Scan(&id, &email); err != nil {
			return nil, "", err
		}
		last, n = id, n+1
		if schemas.EmailNeedsNormalization(email) {
			out = append(out, &schemas.User{ID: id, Email: email})
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, "", err
	}
	if n < limit {
		last = ""
	}
	return out, last, nil
}
