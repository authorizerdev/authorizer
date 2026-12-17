package couchbase

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/couchbase/gocb/v2"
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

	// ponytail: check-then-insert has no atomic uniqueness guard on email/phone_number.
	// Collection.Insert only enforces uniqueness on the document key (user.ID), so two
	// concurrent AddUser calls can both pass this pre-check and insert duplicate emails.
	// Accepted for now (shared by the other NoSQL providers); a real fix needs a Couchbase
	// unique secondary index plus a conditional/index-backed insert.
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
	insertOpt := gocb.InsertOptions{
		Context: ctx,
	}
	doc, err := structToDocument(user)
	if err != nil {
		return nil, err
	}
	_, err = p.db.Collection(schemas.Collections.User).Insert(user.ID, doc, &insertOpt)
	if err != nil {
		return nil, err
	}
	return user, nil
}

// UpdateUser to update user information in database
func (p *provider) UpdateUser(ctx context.Context, user *schemas.User) (*schemas.User, error) {
	user.UpdatedAt = time.Now().Unix()
	upsertOpt := gocb.UpsertOptions{
		Context: ctx,
	}
	doc, err := structToDocument(user)
	if err != nil {
		return nil, err
	}
	_, err = p.db.Collection(schemas.Collections.User).Upsert(user.ID, doc, &upsertOpt)
	if err != nil {
		return nil, err
	}
	return user, nil
}

// DeleteUser to delete user information from database
func (p *provider) DeleteUser(ctx context.Context, user *schemas.User) error {
	// Children first, user row last: Couchbase runs these as separate statements,
	// so a partial failure must leave the user row intact and retryable rather
	// than stranding orphans that point at a dead id (see
	// schemas.UserOwnedCollections). Sessions were not cleaned up here at all
	// before — every other backend did it, this one did not.
	for _, collection := range schemas.UserOwnedCollections {
		query := fmt.Sprintf("DELETE FROM %s.%s WHERE user_id = $1", p.scopeName, collection)
		if _, err := p.db.Query(query, &gocb.QueryOptions{
			ScanConsistency:      gocb.QueryScanConsistencyRequestPlus,
			Context:              ctx,
			PositionalParameters: []interface{}{user.ID},
		}); err != nil {
			return err
		}
	}
	removeOpt := gocb.RemoveOptions{
		Context: ctx,
	}
	_, err := p.db.Collection(schemas.Collections.User).Remove(user.ID, &removeOpt)
	return err
}

// countUsers returns the total user count, honouring the optional WHERE filter
// used by ListUsers search. When whereClause is empty it delegates to the
// unfiltered GetTotalDocs; otherwise it runs a filtered COUNT with the same
// positional parameters.
func (p *provider) countUsers(ctx context.Context, whereClause string, params []interface{}) (int64, error) {
	if whereClause == "" {
		return p.GetTotalDocs(ctx, schemas.Collections.User)
	}
	countQuery := fmt.Sprintf("SELECT COUNT(*) as Total FROM %s.%s%s", p.scopeName, schemas.Collections.User, whereClause)
	res, err := p.db.Query(countQuery, &gocb.QueryOptions{
		ScanConsistency:      gocb.QueryScanConsistencyRequestPlus,
		Context:              ctx,
		PositionalParameters: params,
	})
	if err != nil {
		return 0, err
	}
	totalDocs := TotalDocs{}
	_ = res.One(&totalDocs)
	return totalDocs.Total, nil
}

// ListUsers to get list of users from database, filtered by opts and ordered
// by created_at. Every value is a positional parameter; the sort direction is
// one of two fixed literals.
func (p *provider) ListUsers(ctx context.Context, pagination *model.Pagination, opts schemas.ListUsersOptions) ([]*schemas.User, *model.Pagination, error) {
	users := []*schemas.User{}
	paginationClone := pagination

	// Build the optional filters. Positional parameter indices are computed
	// dynamically so offset/limit shift when the search pattern occupies $1.
	conds := []string{}
	params := []interface{}{}
	if q := strings.TrimSpace(opts.Query); q != "" {
		conds = append(conds, "(LOWER(_id) LIKE $1 OR LOWER(email) LIKE $1 OR LOWER(given_name) LIKE $1 OR LOWER(family_name) LIKE $1 OR LOWER(nickname) LIKE $1)")
		params = append(params, "%"+strings.ToLower(q)+"%")
	}
	if opts.EmailVerified != nil {
		// IS VALUED is false for both NULL and MISSING.
		if *opts.EmailVerified {
			conds = append(conds, "email_verified_at IS VALUED")
		} else {
			conds = append(conds, "email_verified_at IS NOT VALUED")
		}
	}
	whereClause := ""
	if len(conds) > 0 {
		whereClause = " WHERE " + strings.Join(conds, " AND ")
	}
	sortDir := "DESC"
	if opts.CreatedAtAsc {
		sortDir = "ASC"
	}

	userQuery := fmt.Sprintf("SELECT _id, email, email_verified_at, `password`, signup_methods, given_name, family_name, middle_name, nickname, birthdate, phone_number, phone_number_verified_at, picture, `roles`, revoked_timestamp, is_multi_factor_auth_enabled, has_skipped_mfa_setup_at, mfa_locked_at, app_data, is_active, external_id, created_at, updated_at FROM %s.%s%s ORDER BY created_at %s, _id ASC OFFSET $%d LIMIT $%d", p.scopeName, schemas.Collections.User, whereClause, sortDir, len(params)+1, len(params)+2)
	queryResult, err := p.db.Query(userQuery, &gocb.QueryOptions{
		ScanConsistency:      gocb.QueryScanConsistencyRequestPlus,
		Context:              ctx,
		PositionalParameters: append(append([]interface{}{}, params...), paginationClone.Offset, paginationClone.Limit),
	})
	if err != nil {
		return nil, nil, err
	}
	total, err := p.countUsers(ctx, whereClause, params)
	if err != nil {
		return nil, nil, err
	}
	paginationClone.Total = total
	for queryResult.Next() {
		var raw json.RawMessage
		if err := queryResult.Row(&raw); err != nil {
			return nil, nil, err
		}
		user := &schemas.User{}
		if err := decodeDocument(raw, user); err != nil {
			return nil, nil, err
		}
		users = append(users, user)
	}
	if err := queryResult.Err(); err != nil {
		return nil, nil, err
	}
	return users, paginationClone, nil
}

// GetUserByEmail to get user information from database using email address
func (p *provider) GetUserByEmail(ctx context.Context, email string) (*schemas.User, error) {
	query := fmt.Sprintf("SELECT _id, email, email_verified_at, `password`, signup_methods, given_name, family_name, middle_name, nickname, birthdate, phone_number, phone_number_verified_at, picture, `roles`, revoked_timestamp, is_multi_factor_auth_enabled, has_skipped_mfa_setup_at, mfa_locked_at, app_data, is_active, external_id, created_at, updated_at FROM %s.%s WHERE email = $1 LIMIT 1", p.scopeName, schemas.Collections.User)
	q, err := p.db.Query(query, &gocb.QueryOptions{
		ScanConsistency:      gocb.QueryScanConsistencyRequestPlus,
		Context:              ctx,
		PositionalParameters: []interface{}{email},
	})
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	if err := q.One(&raw); err != nil {
		return nil, err
	}
	user := &schemas.User{}
	if err := decodeDocument(raw, user); err != nil {
		return nil, err
	}
	return user, nil
}

// GetUserByExternalID to get user information from database using the
// org-namespaced external ID. external_id is stored as "<orgID>:<externalID>"
// so IdP identifiers never collide across organizations.
func (p *provider) GetUserByExternalID(ctx context.Context, orgID, externalID string) (*schemas.User, error) {
	query := fmt.Sprintf("SELECT _id, email, email_verified_at, `password`, signup_methods, given_name, family_name, middle_name, nickname, birthdate, phone_number, phone_number_verified_at, picture, `roles`, revoked_timestamp, is_multi_factor_auth_enabled, has_skipped_mfa_setup_at, mfa_locked_at, app_data, is_active, external_id, created_at, updated_at FROM %s.%s WHERE external_id = $1 LIMIT 1", p.scopeName, schemas.Collections.User)
	q, err := p.db.Query(query, &gocb.QueryOptions{
		ScanConsistency:      gocb.QueryScanConsistencyRequestPlus,
		Context:              ctx,
		PositionalParameters: []interface{}{orgID + ":" + externalID},
	})
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	if err := q.One(&raw); err != nil {
		return nil, err
	}
	user := &schemas.User{}
	if err := decodeDocument(raw, user); err != nil {
		return nil, err
	}
	return user, nil
}

// GetUserByID to get user information from database using user ID
func (p *provider) GetUserByID(ctx context.Context, id string) (*schemas.User, error) {
	query := fmt.Sprintf("SELECT _id, email, email_verified_at, `password`, signup_methods, given_name, family_name, middle_name, nickname, birthdate, phone_number, phone_number_verified_at, picture, `roles`, revoked_timestamp, is_multi_factor_auth_enabled, has_skipped_mfa_setup_at, mfa_locked_at, app_data, is_active, external_id, created_at, updated_at FROM %s.%s WHERE _id = $1 LIMIT 1", p.scopeName, schemas.Collections.User)
	q, err := p.db.Query(query, &gocb.QueryOptions{
		ScanConsistency:      gocb.QueryScanConsistencyRequestPlus,
		Context:              ctx,
		PositionalParameters: []interface{}{id},
	})
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	if err := q.One(&raw); err != nil {
		return nil, err
	}
	user := &schemas.User{}
	if err := decodeDocument(raw, user); err != nil {
		return nil, err
	}
	return user, nil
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
	updateFields, params := GetSetFields(data)
	for _, id := range ids {
		params["id"] = id
		userQuery := fmt.Sprintf("UPDATE %s.%s SET %s WHERE _id = $id", p.scopeName, schemas.Collections.User, updateFields)

		_, err := p.db.Query(userQuery, &gocb.QueryOptions{
			ScanConsistency: gocb.QueryScanConsistencyRequestPlus,
			Context:         ctx,
			NamedParameters: params,
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// GetUserByPhoneNumber to get user information from database using phone number
func (p *provider) GetUserByPhoneNumber(ctx context.Context, phoneNumber string) (*schemas.User, error) {
	query := fmt.Sprintf("SELECT _id, email, email_verified_at, `password`, signup_methods, given_name, family_name, middle_name, nickname, birthdate, phone_number, phone_number_verified_at, picture, `roles`, revoked_timestamp, is_multi_factor_auth_enabled, has_skipped_mfa_setup_at, mfa_locked_at, app_data, is_active, external_id, created_at, updated_at FROM %s.%s WHERE phone_number = $1 LIMIT 1", p.scopeName, schemas.Collections.User)
	q, err := p.db.Query(query, &gocb.QueryOptions{
		ScanConsistency:      gocb.QueryScanConsistencyRequestPlus,
		Context:              ctx,
		PositionalParameters: []interface{}{phoneNumber},
	})
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	if err := q.One(&raw); err != nil {
		return nil, err
	}
	user := &schemas.User{}
	if err := decodeDocument(raw, user); err != nil {
		return nil, err
	}
	return user, nil
}

// ListUsersWithUnnormalizedEmail reads one page of at most limit users after
// cursor ("" for the first page) and returns the id and email of each user in
// it whose stored email is not in schemas.NormalizeEmail form (rows written
// before emails were normalised), plus the cursor of the next page ("" once
// the table is exhausted). Only those two fields are read, and the rule is
// applied in Go so every backend — and every SQL collation — agrees on it.
// Background migration only, never a request path.
func (p *provider) ListUsersWithUnnormalizedEmail(ctx context.Context, cursor string, limit int) ([]*schemas.User, string, error) {
	query := fmt.Sprintf("SELECT _id, email FROM %s.%s WHERE _id > $1 ORDER BY _id LIMIT $2", p.scopeName, schemas.Collections.User)
	queryResult, err := p.db.Query(query, &gocb.QueryOptions{
		ScanConsistency:      gocb.QueryScanConsistencyRequestPlus,
		PositionalParameters: []interface{}{cursor, limit},
		Context:              ctx,
	})
	if err != nil {
		return nil, "", err
	}
	var out []*schemas.User
	last, n := "", 0
	for queryResult.Next() {
		var raw json.RawMessage
		if err := queryResult.Row(&raw); err != nil {
			return nil, "", err
		}
		u := &schemas.User{}
		if err := decodeDocument(raw, u); err != nil {
			return nil, "", err
		}
		last, n = u.ID, n+1
		if schemas.EmailNeedsNormalization(u.Email) {
			out = append(out, &schemas.User{ID: u.ID, Email: u.Email})
		}
	}
	if err := queryResult.Err(); err != nil {
		return nil, "", err
	}
	if n < limit {
		last = ""
	}
	return out, last, nil
}
