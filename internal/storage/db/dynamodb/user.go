package dynamodb

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/expression"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/google/uuid"

	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// normalizeUserOptionalPtrs clears *int64 fields that round-trip as 0 from DynamoDB where other
// providers use SQL NULL — tests and handlers treat nil as "unset" for these fields.
func normalizeUserOptionalPtrs(u *schemas.User) {
	if u == nil {
		return
	}
	if u.EmailVerifiedAt != nil && *u.EmailVerifiedAt == 0 {
		u.EmailVerifiedAt = nil
	}
	if u.PhoneNumberVerifiedAt != nil && *u.PhoneNumberVerifiedAt == 0 {
		u.PhoneNumberVerifiedAt = nil
	}
	if u.RevokedTimestamp != nil && *u.RevokedTimestamp == 0 {
		u.RevokedTimestamp = nil
	}
}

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
	if err := p.putItem(ctx, schemas.Collections.User, user); err != nil {
		return nil, err
	}
	return user, nil
}

// userDynamoRemoveAttrsIfNil lists attribute names to REMOVE so that optional nil-pointer fields
// match SQL NULL semantics (omitting them from SET in DynamoDB would otherwise leave old values).
func userDynamoRemoveAttrsIfNil(u *schemas.User) []string {
	if u == nil {
		return nil
	}
	// Every nullable pointer field on schemas.User must clear its stored
	// attribute when nil (see schemas/user.go: "do not add omitempty to fields
	// that must clear stored values when nil"). A nil pointer is omitted from the
	// SET clause, so without an explicit REMOVE the old value survives — matching
	// SQL NULL / Mongo null semantics requires listing every such field here.
	var remove []string
	if u.Email == nil {
		remove = append(remove, "email")
	}
	if u.EmailVerifiedAt == nil {
		remove = append(remove, "email_verified_at")
	}
	if u.Password == nil {
		remove = append(remove, "password")
	}
	if u.GivenName == nil {
		remove = append(remove, "given_name")
	}
	if u.FamilyName == nil {
		remove = append(remove, "family_name")
	}
	if u.MiddleName == nil {
		remove = append(remove, "middle_name")
	}
	if u.Nickname == nil {
		remove = append(remove, "nickname")
	}
	if u.Gender == nil {
		remove = append(remove, "gender")
	}
	if u.Birthdate == nil {
		remove = append(remove, "birthdate")
	}
	if u.PhoneNumber == nil {
		remove = append(remove, "phone_number")
	}
	if u.PhoneNumberVerifiedAt == nil {
		remove = append(remove, "phone_number_verified_at")
	}
	if u.Picture == nil {
		remove = append(remove, "picture")
	}
	if u.RevokedTimestamp == nil {
		remove = append(remove, "revoked_timestamp")
	}
	if u.IsMultiFactorAuthEnabled == nil {
		remove = append(remove, "is_multi_factor_auth_enabled")
	}
	if u.HasSkippedMFASetupAt == nil {
		remove = append(remove, "has_skipped_mfa_setup_at")
	}
	if u.MFALockedAt == nil {
		remove = append(remove, "mfa_locked_at")
	}
	if u.AppData == nil {
		remove = append(remove, "app_data")
	}
	return remove
}

// UpdateUser to update user information in database
func (p *provider) UpdateUser(ctx context.Context, user *schemas.User) (*schemas.User, error) {
	if user.ID != "" {
		user.UpdatedAt = time.Now().Unix()
		remove := userDynamoRemoveAttrsIfNil(user)
		if err := p.updateByHashKeyWithRemoves(ctx, schemas.Collections.User, "id", user.ID, user, remove); err != nil {
			return nil, err
		}
	}
	return user, nil
}

// DeleteUser to delete user information from database
func (p *provider) DeleteUser(ctx context.Context, user *schemas.User) error {
	if user.ID == "" {
		return nil
	}
	// Children first, user row last: DynamoDB has no transaction here, so a
	// partial failure must leave the user row intact and retryable rather than
	// stranding orphans that point at a dead id (see
	// schemas.UserOwnedCollections). Every one of these tables hashes on "id" and
	// carries a "user_id" GSI (see tables.go), so one query/delete loop serves
	// them all.
	for _, table := range schemas.UserOwnedCollections {
		items, err := p.queryEq(ctx, table, "user_id", "user_id", user.ID, nil)
		if err != nil {
			return err
		}
		for _, it := range items {
			id, ok := it["id"].(*types.AttributeValueMemberS)
			if !ok || id.Value == "" {
				continue
			}
			if err := p.deleteItemByHash(ctx, table, "id", id.Value); err != nil {
				return err
			}
		}
	}
	return p.deleteItemByHash(ctx, schemas.Collections.User, "id", user.ID)
}

// ListUsers to get list of users from database, filtered by opts and ordered
// by created_at.
//
// ponytail: DynamoDB has no substring index, contains() is case-sensitive,
// and a Scan returns items in hash order, not created_at order. So the list
// scans the whole table — projecting only the attributes needed to filter and
// sort, never password/app_data — filters and sorts in application code, then
// BatchGets the full rows for the requested page only. Still O(n) in users;
// the upgrade path is a GSI keyed on created_at (and lowercased search fields).
func (p *provider) ListUsers(ctx context.Context, pagination *model.Pagination, opts schemas.ListUsersOptions) ([]*schemas.User, *model.Pagination, error) {
	paginationClone := pagination
	attrs := []string{"id", "created_at", "email_verified_at"}
	if strings.TrimSpace(opts.Query) != "" {
		attrs = append(attrs, "email", "given_name", "family_name", "nickname")
	}
	items, err := p.scanProjectedAll(ctx, schemas.Collections.User, attrs)
	if err != nil {
		return nil, nil, err
	}
	matched := []*schemas.User{}
	for _, it := range items {
		var u schemas.User
		if err := unmarshalItem(it, &u); err != nil {
			return nil, nil, err
		}
		normalizeUserOptionalPtrs(&u)
		if opts.Matches(&u) {
			matched = append(matched, &u)
		}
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
	full, err := p.batchGetByHash(ctx, schemas.Collections.User, "id", pageIDs)
	if err != nil {
		return nil, nil, err
	}
	// Preserve the sorted order; a row deleted between scan and fetch is skipped.
	users := make([]*schemas.User, 0, len(pageIDs))
	for _, id := range pageIDs {
		it, ok := full[id]
		if !ok {
			continue
		}
		var u schemas.User
		if err := unmarshalItem(it, &u); err != nil {
			return nil, nil, err
		}
		normalizeUserOptionalPtrs(&u)
		users = append(users, &u)
	}
	return users, paginationClone, nil
}

// GetUserByEmail to get user information from database using email address
func (p *provider) GetUserByEmail(ctx context.Context, email string) (*schemas.User, error) {
	items, err := p.queryEq(ctx, schemas.Collections.User, "email", "email", email, nil)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("no record found: %w", ErrNotFound)
	}
	var u schemas.User
	if err := unmarshalItem(items[0], &u); err != nil {
		return nil, err
	}
	normalizeUserOptionalPtrs(&u)
	return &u, nil
}

// GetUserByExternalID fetches an IdP-provisioned user by its org-namespaced
// external id via the external_id GSI. The lookup key is composed as
// "<orgID>:<externalID>" so one org's SCIM/SSO connection can never resolve
// another org's user by external id (design §4.4 H6).
func (p *provider) GetUserByExternalID(ctx context.Context, orgID, externalID string) (*schemas.User, error) {
	items, err := p.queryEq(ctx, schemas.Collections.User, "external_id", "external_id", orgID+":"+externalID, nil)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("no record found: %w", ErrNotFound)
	}
	var u schemas.User
	if err := unmarshalItem(items[0], &u); err != nil {
		return nil, err
	}
	normalizeUserOptionalPtrs(&u)
	return &u, nil
}

// GetUserByID to get user information from database using user ID
func (p *provider) GetUserByID(ctx context.Context, id string) (*schemas.User, error) {
	var user schemas.User
	// Return the underlying error rather than replacing it: getItemByHash already
	// distinguishes absence (wrapped ErrNotFound) from failure, and flattening
	// both into one opaque error reported a DynamoDB outage as a missing user.
	if err := p.getItemByHash(ctx, schemas.Collections.User, "id", id, &user); err != nil {
		return nil, err
	}
	normalizeUserOptionalPtrs(&user)
	return &user, nil
}

// UpdateUsers updates the users identified by ids. An empty ids slice is
// rejected with schemas.ErrUpdateUsersEmptyIDs — global updates are disabled so
// a missing filter can never mutate every user row.
func (p *provider) UpdateUsers(ctx context.Context, data map[string]interface{}, ids []string) error {
	if len(ids) == 0 {
		return schemas.ErrUpdateUsersEmptyIDs
	}
	var res int64
	var err error
	for _, v := range ids {
		if err = p.updateByHashKey(ctx, schemas.Collections.User, "id", v, data); err != nil {
			return err
		}
		res++
	}
	p.dependencies.Log.Info().Int64("modified_count", res).Msg("users updated")
	return nil
}

// GetUserByPhoneNumber to get user information from database using phone number
func (p *provider) GetUserByPhoneNumber(ctx context.Context, phoneNumber string) (*schemas.User, error) {
	f := expression.Name("phone_number").Equal(expression.Value(phoneNumber))
	items, err := p.scanFilteredAll(ctx, schemas.Collections.User, nil, &f)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("no record found: %w", ErrNotFound)
	}
	var u schemas.User
	if err := unmarshalItem(items[0], &u); err != nil {
		return nil, err
	}
	normalizeUserOptionalPtrs(&u)
	return &u, nil
}

// ListUsersWithUnnormalizedEmail reads one page of at most limit users after
// cursor ("" for the first page) and returns the id and email of each user in
// it whose stored email is not in schemas.NormalizeEmail form (rows written
// before emails were normalised), plus the cursor of the next page ("" once
// the table is exhausted). Only those two fields are read, and the rule is
// applied in Go so every backend — and every SQL collation — agrees on it.
// Background migration only, never a request path.
func (p *provider) ListUsersWithUnnormalizedEmail(ctx context.Context, cursor string, limit int) ([]*schemas.User, string, error) {
	items, next, err := p.scanProjectedPage(ctx, schemas.Collections.User, []string{"id", "email"}, "id", cursor, limit)
	if err != nil {
		return nil, "", err
	}
	var out []*schemas.User
	for _, it := range items {
		var u schemas.User
		if err := unmarshalItem(it, &u); err != nil {
			return nil, "", err
		}
		if schemas.EmailNeedsNormalization(u.Email) {
			out = append(out, &schemas.User{ID: u.ID, Email: u.Email})
		}
	}
	return out, next, nil
}
