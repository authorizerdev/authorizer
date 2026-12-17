package arangodb

import (
	"context"
	"fmt"
	"strings"
	"time"

	arangoDriver "github.com/arangodb/go-driver"
	"github.com/google/uuid"

	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// AddUser to save user information in database
func (p *provider) AddUser(ctx context.Context, user *schemas.User) (*schemas.User, error) {
	if user.ID == "" {
		user.ID = uuid.New().String()
		user.Key = user.ID
	}
	if user.Key == "" {
		// A caller-supplied id becomes the document key, as a generated one
		// does, instead of being replaced by a random key. The storage layer
		// claims the user's email and phone under this id before the insert
		// (see storage/user_identity.go), so the stored id must match it.
		user.Key = user.ID[strings.LastIndex(user.ID, "/")+1:]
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
	userCollection, _ := p.db.Collection(ctx, schemas.Collections.User)
	doc, err := structToDocument(user)
	if err != nil {
		return nil, err
	}
	meta, err := userCollection.CreateDocument(arangoDriver.WithOverwrite(ctx), doc)
	if err != nil {
		return nil, err
	}
	user.Key = meta.Key
	user.ID = meta.ID.String()

	return user, nil
}

// UpdateUser to update user information in database
func (p *provider) UpdateUser(ctx context.Context, user *schemas.User) (*schemas.User, error) {
	user.UpdatedAt = time.Now().Unix()

	collection, _ := p.db.Collection(ctx, schemas.Collections.User)
	doc, err := structToDocument(user)
	if err != nil {
		return nil, err
	}
	meta, err := collection.UpdateDocument(ctx, user.Key, doc)
	if err != nil {
		return nil, err
	}

	user.Key = meta.Key
	user.ID = meta.ID.String()
	return user, nil
}

// DeleteUser to delete user information from database
func (p *provider) DeleteUser(ctx context.Context, user *schemas.User) error {
	// Children first, user row last: ArangoDB runs these as separate queries, so
	// a partial failure must leave the user row intact and retryable rather than
	// stranding orphans that point at a dead id (see
	// schemas.UserOwnedCollections).
	bindVars := map[string]interface{}{
		// user_id is stored as the full document handle (collection/key), which
		// is what user.ID holds after Add/Get. Binding user.Key (bare key) would
		// match zero rows. This cascade is the only cleanup path on user deletion.
		"user_id": user.ID,
	}
	for _, collectionName := range schemas.UserOwnedCollections {
		query := fmt.Sprintf(`FOR d IN %s FILTER d.user_id == @user_id REMOVE { _key: d._key } IN %s`, collectionName, collectionName)
		cursor, err := p.db.Query(ctx, query, bindVars)
		if err != nil {
			return err
		}
		_ = cursor.Close()
	}
	collection, _ := p.db.Collection(ctx, schemas.Collections.User)
	_, err := collection.RemoveDocument(ctx, user.Key)
	return err
}

// ListUsers to get list of users from database, filtered by opts and ordered
// by created_at. Every value is bound; the sort direction is one of two fixed
// literals.
func (p *provider) ListUsers(ctx context.Context, pagination *model.Pagination, opts schemas.ListUsersOptions) ([]*schemas.User, *model.Pagination, error) {
	var users []*schemas.User
	sctx := arangoDriver.WithQueryFullCount(ctx)

	bindVars := map[string]interface{}{
		"offset": pagination.Offset,
		"limit":  pagination.Limit,
	}
	filter := ""
	if q := strings.TrimSpace(opts.Query); q != "" {
		// LIKE(..., true) is case-insensitive; %term% matches substrings.
		filter = "FILTER LIKE(d._id, @q, true) OR LIKE(d.email, @q, true) OR LIKE(d.given_name, @q, true) OR LIKE(d.family_name, @q, true) OR LIKE(d.nickname, @q, true) "
		bindVars["q"] = "%" + q + "%"
	}
	if opts.EmailVerified != nil {
		// A second FILTER statement ANDs with the first.
		if *opts.EmailVerified {
			filter += "FILTER d.email_verified_at != null "
		} else {
			filter += "FILTER d.email_verified_at == null "
		}
	}
	sortDir := "DESC"
	if opts.CreatedAtAsc {
		sortDir = "ASC"
	}
	aql := fmt.Sprintf("FOR d in %s %sSORT d.created_at %s, d._key ASC LIMIT @offset, @limit RETURN d", schemas.Collections.User, filter, sortDir)
	cursor, err := p.db.Query(sctx, aql, bindVars)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = cursor.Close() }()
	paginationClone := pagination
	paginationClone.Total = cursor.Statistics().FullCount()
	for {
		user := &schemas.User{}
		meta, err := readDocument(ctx, cursor, user)
		if arangoDriver.IsNoMoreDocuments(err) {
			break
		} else if err != nil {
			return nil, nil, err
		}
		if meta.Key != "" {
			users = append(users, user)
		}
	}
	return users, paginationClone, nil
}

// GetUserByEmail to get user information from database using email address
func (p *provider) GetUserByEmail(ctx context.Context, email string) (*schemas.User, error) {
	var user *schemas.User
	query := fmt.Sprintf("FOR d in %s FILTER d.email == @email RETURN d", schemas.Collections.User)
	bindVars := map[string]interface{}{
		"email": email,
	}
	cursor, err := p.db.Query(ctx, query, bindVars)
	if err != nil {
		return nil, err
	}
	defer func() { _ = cursor.Close() }()
	for {
		if !cursor.HasMore() {
			if user == nil {
				return nil, fmt.Errorf("user not found: %w", ErrNotFound)
			}
			break
		}
		u := &schemas.User{}
		if _, err := readDocument(ctx, cursor, u); err != nil {
			return nil, err
		}
		user = u
	}
	return user, nil
}

// GetUserByExternalID to get user information from database using the
// org-namespaced external id. external_id is stored as "<orgID>:<externalID>"
// so the same IdP external id can map to distinct users across organizations.
func (p *provider) GetUserByExternalID(ctx context.Context, orgID, externalID string) (*schemas.User, error) {
	var user *schemas.User
	query := fmt.Sprintf("FOR d in %s FILTER d.external_id == @extid RETURN d", schemas.Collections.User)
	bindVars := map[string]interface{}{
		"extid": orgID + ":" + externalID,
	}
	cursor, err := p.db.Query(ctx, query, bindVars)
	if err != nil {
		return nil, err
	}
	defer func() { _ = cursor.Close() }()
	for {
		if !cursor.HasMore() {
			if user == nil {
				return nil, fmt.Errorf("user not found: %w", ErrNotFound)
			}
			break
		}
		u := &schemas.User{}
		if _, err := readDocument(ctx, cursor, u); err != nil {
			return nil, err
		}
		user = u
	}
	return user, nil
}

// GetUserByID to get user information from database using user ID
func (p *provider) GetUserByID(ctx context.Context, id string) (*schemas.User, error) {
	var user *schemas.User
	query := fmt.Sprintf("FOR d in %s FILTER d._id == @id LIMIT 1 RETURN d", schemas.Collections.User)
	bindVars := map[string]interface{}{
		"id": id,
	}
	cursor, err := p.db.Query(ctx, query, bindVars)
	if err != nil {
		return nil, err
	}
	defer func() { _ = cursor.Close() }()
	for {
		if !cursor.HasMore() {
			if user == nil {
				return nil, fmt.Errorf("user not found: %w", ErrNotFound)
			}
			break
		}
		u := &schemas.User{}
		if _, err := readDocument(ctx, cursor, u); err != nil {
			return nil, err
		}
		user = u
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
	bindVars := map[string]interface{}{
		"data": data,
		"ids":  ids,
	}
	query := fmt.Sprintf("FOR u IN %s FILTER u._id IN @ids UPDATE u._key WITH @data IN %s", schemas.Collections.User, schemas.Collections.User)
	_, err := p.db.Query(ctx, query, bindVars)
	if err != nil {
		return err
	}
	return nil
}

// GetUserByPhoneNumber to get user information from database using phone number
func (p *provider) GetUserByPhoneNumber(ctx context.Context, phoneNumber string) (*schemas.User, error) {
	var user *schemas.User
	query := fmt.Sprintf("FOR d in %s FILTER d.phone_number == @phone_number RETURN d", schemas.Collections.User)
	bindVars := map[string]interface{}{
		"phone_number": phoneNumber,
	}
	cursor, err := p.db.Query(ctx, query, bindVars)
	if err != nil {
		return nil, err
	}
	defer func() { _ = cursor.Close() }()
	for {
		if !cursor.HasMore() {
			if user == nil {
				return nil, fmt.Errorf("user not found: %w", ErrNotFound)
			}
			break
		}
		u := &schemas.User{}
		if _, err := readDocument(ctx, cursor, u); err != nil {
			return nil, err
		}
		user = u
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
	// The primary index serves the _key range and order.
	query := fmt.Sprintf("FOR d IN %s FILTER d._key > @after SORT d._key LIMIT @limit RETURN {_id: d._id, _key: d._key, email: d.email}", schemas.Collections.User)
	cur, err := p.db.Query(ctx, query, map[string]interface{}{"after": cursor, "limit": limit})
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = cur.Close() }()
	var out []*schemas.User
	last, n := "", 0
	for cur.HasMore() {
		u := &schemas.User{}
		if _, err := readDocument(ctx, cur, u); err != nil {
			return nil, "", err
		}
		last, n = u.Key, n+1
		if schemas.EmailNeedsNormalization(u.Email) {
			out = append(out, &schemas.User{ID: u.ID, Email: u.Email})
		}
	}
	if n < limit {
		last = ""
	}
	return out, last, nil
}
