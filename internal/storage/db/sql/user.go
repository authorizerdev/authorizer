package sql

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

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
	user.Key = user.ID
	result := p.db.WithContext(ctx).Create(&user)

	if result.Error != nil {
		return user, result.Error
	}

	return user, nil
}

// UpdateUser to update user information in database.
//
// Callers MUST load the existing record (e.g. GetUserByID / GetUserByEmail)
// before mutating and passing it here. GORM's Save writes every column, so a
// partially-populated struct would silently blank Password, Roles and any other
// unset field. A zero CreatedAt means the struct was never loaded from the
// database, so reject it to prevent that data loss.
func (p *provider) UpdateUser(ctx context.Context, user *schemas.User) (*schemas.User, error) {
	if user.CreatedAt == 0 {
		return user, fmt.Errorf("cannot update user: record not loaded (created_at is zero — partial struct detected)")
	}
	user.UpdatedAt = time.Now().Unix()

	result := p.db.WithContext(ctx).Save(&user)

	if result.Error != nil {
		return user, result.Error
	}

	return user, nil
}

// userOwnedModels are the GORM models behind schemas.UserOwnedCollections, in
// the same order. TestUserOwnedModelsMatchCollections asserts the two lists
// resolve to the same table names, so adding a collection there without a model
// here fails the build's tests rather than silently skipping a table.
var userOwnedModels = []interface{}{
	&schemas.Session{},
	&schemas.FederatedIdentity{},
	&schemas.OrgMembership{},
	&schemas.Authenticator{},
	&schemas.WebauthnCredential{},
	&schemas.SessionToken{},
	&schemas.MFASession{},
}

// DeleteUser to delete user information from database
func (p *provider) DeleteUser(ctx context.Context, user *schemas.User) error {
	// Hard delete: the user row and every row keyed on their id go together, in
	// one transaction, so a failure cannot leave orphans behind. See
	// schemas.UserOwnedCollections for why an orphan here is a lockout.
	err := p.transaction(ctx, func(tx *gorm.DB) error {
		for _, m := range userOwnedModels {
			if err := tx.Where("user_id = ?", user.ID).Delete(m).Error; err != nil {
				return err
			}
		}
		return tx.Delete(&user).Error
	})
	if err != nil {
		p.dependencies.Log.Warn().Err(err).Str("user_id", user.ID).Msg("DeleteUser: cascade transaction failed, rolled back")
	}
	return err
}

// ListUsers to get list of users from database. When opts.Query is non-empty
// it is applied as a case-insensitive substring filter (id/email/given_name/
// family_name/nickname are matched with LOWER(...) LIKE). opts.EmailVerified
// filters on email_verified_at being set/null. Every value is bound; the sort
// direction is one of two fixed literals.
func (p *provider) ListUsers(ctx context.Context, pagination *model.Pagination, opts schemas.ListUsersOptions) ([]*schemas.User, *model.Pagination, error) {
	var users []*schemas.User
	listQuery := p.db.WithContext(ctx).Model(&schemas.User{})
	countQuery := p.db.WithContext(ctx).Model(&schemas.User{})
	if q := strings.TrimSpace(opts.Query); q != "" {
		pattern := "%" + strings.ToLower(q) + "%"
		const where = "LOWER(id) LIKE ? OR LOWER(email) LIKE ? OR LOWER(given_name) LIKE ? OR LOWER(family_name) LIKE ? OR LOWER(nickname) LIKE ?"
		listQuery = listQuery.Where(where, pattern, pattern, pattern, pattern, pattern)
		countQuery = countQuery.Where(where, pattern, pattern, pattern, pattern, pattern)
	}
	if opts.EmailVerified != nil {
		where := "email_verified_at IS NULL"
		if *opts.EmailVerified {
			where = "email_verified_at IS NOT NULL"
		}
		listQuery = listQuery.Where(where)
		countQuery = countQuery.Where(where)
	}

	order := "created_at DESC, id ASC"
	if opts.CreatedAtAsc {
		order = "created_at ASC, id ASC"
	}
	result := listQuery.Limit(int(pagination.Limit)).Offset(int(pagination.Offset)).Order(order).Find(&users)
	if result.Error != nil {
		return nil, nil, result.Error
	}

	var total int64
	totalRes := countQuery.Count(&total)
	if totalRes.Error != nil {
		return nil, nil, totalRes.Error
	}

	paginationClone := pagination
	paginationClone.Total = total

	return users, paginationClone, nil
}

// GetUserByEmail to get user information from database using email address
func (p *provider) GetUserByEmail(ctx context.Context, email string) (*schemas.User, error) {
	var user *schemas.User
	result := p.db.WithContext(ctx).Where("email = ?", email).First(&user)
	if result.Error != nil {
		return nil, result.Error
	}
	return user, nil
}

// ListUsersByEmail returns up to 100 users whose email compares equal to email
// under the column's collation: every letter-case variant on MySQL, MariaDB
// and SQL Server (case-insensitive by default), the exact address elsewhere.
// It uses the email index, unlike ListUsers' substring search. The user
// identifier migration uses it to find case variants on those databases.
func (p *provider) ListUsersByEmail(ctx context.Context, email string) ([]*schemas.User, error) {
	var users []*schemas.User
	if err := p.db.WithContext(ctx).Where("email = ?", email).Limit(100).Find(&users).Error; err != nil {
		return nil, err
	}
	return users, nil
}

// GetUserByID to get user information from database using user ID
func (p *provider) GetUserByID(ctx context.Context, id string) (*schemas.User, error) {
	var user *schemas.User
	result := p.db.WithContext(ctx).Where("id = ?", id).First(&user)
	if result.Error != nil {
		return nil, result.Error
	}
	return user, nil
}

// UpdateUsers to update multiple users, identified by the ids slice.
// If ids is nil / empty NO update is performed: GORM's AllowGlobalUpdate is
// disabled (see NewProvider), so the call returns gorm.ErrMissingWhereClause
// rather than silently updating every user — a deliberate fail-safe.
func (p *provider) UpdateUsers(ctx context.Context, data map[string]interface{}, ids []string) error {
	// set updated_at time for all users
	data["updated_at"] = time.Now().Unix()
	var res *gorm.DB
	if len(ids) > 0 {
		res = p.db.WithContext(ctx).Model(&schemas.User{}).Where("id in ?", ids).Updates(data)
	} else {
		res = p.db.WithContext(ctx).Model(&schemas.User{}).Updates(data)
	}
	if res.Error != nil {
		return res.Error
	}
	return nil
}

// GetUserByExternalID fetches an IdP-provisioned user by its org-namespaced
// external ID. The lookup key is the composite "<orgID>:<externalID>".
func (p *provider) GetUserByExternalID(ctx context.Context, orgID, externalID string) (*schemas.User, error) {
	var user *schemas.User
	result := p.db.WithContext(ctx).Where("external_id = ?", orgID+":"+externalID).First(&user)
	if result.Error != nil {
		return nil, result.Error
	}
	return user, nil
}

// GetUserByPhoneNumber to get user information from database using phone number
func (p *provider) GetUserByPhoneNumber(ctx context.Context, phoneNumber string) (*schemas.User, error) {
	var user *schemas.User
	result := p.db.WithContext(ctx).Where("phone_number = ?", phoneNumber).First(&user)
	if result.Error != nil {
		return nil, result.Error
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
	q := p.db.WithContext(ctx).Model(&schemas.User{}).Select("id", "email").Where("email IS NOT NULL")
	if cursor != "" {
		q = q.Where("id > ?", cursor)
	}
	rows, err := q.Order("id").Limit(limit).Rows()
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = rows.Close() }()
	var out []*schemas.User
	last, n := "", 0
	for rows.Next() {
		var id string
		var email *string
		if err := rows.Scan(&id, &email); err != nil {
			return nil, "", err
		}
		last, n = id, n+1
		if schemas.EmailNeedsNormalization(email) {
			out = append(out, &schemas.User{ID: id, Email: email})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	if n < limit {
		last = ""
	}
	return out, last, nil
}
