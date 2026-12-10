package mongodb

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"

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
	userCollection := p.db.Collection(schemas.Collections.User, options.Collection())
	_, err := userCollection.InsertOne(ctx, user)
	if err != nil {
		return nil, err
	}
	return user, nil
}

// UpdateUser to update user information in database
// Callers MUST load the existing record and mutate it before calling this
// method — the $set write replaces every column and will blank zero-value
// fields on a partial struct.
func (p *provider) UpdateUser(ctx context.Context, user *schemas.User) (*schemas.User, error) {
	if user.CreatedAt == 0 {
		return nil, fmt.Errorf("UpdateUser: caller must load record before updating (CreatedAt is zero — partial struct detected)")
	}
	user.UpdatedAt = time.Now().Unix()
	userCollection := p.db.Collection(schemas.Collections.User, options.Collection())
	_, err := userCollection.UpdateOne(ctx, bson.M{"_id": bson.M{"$eq": user.ID}}, bson.M{"$set": user}, options.MergeUpdateOptions())
	if err != nil {
		return nil, err
	}
	return user, nil
}

// DeleteUser to delete user information from database
func (p *provider) DeleteUser(ctx context.Context, user *schemas.User) error {
	// Children first, user row last: MongoDB has no transaction here, so a
	// partial failure must leave the user row intact and retryable rather than
	// stranding orphans that point at a dead id (see
	// schemas.UserOwnedCollections).
	for _, collection := range schemas.UserOwnedCollections {
		if _, err := p.db.Collection(collection, options.Collection()).DeleteMany(ctx, bson.M{"user_id": user.ID}, options.Delete()); err != nil {
			return err
		}
	}
	userCollection := p.db.Collection(schemas.Collections.User, options.Collection())
	_, err := userCollection.DeleteOne(ctx, bson.M{"_id": user.ID}, options.Delete())
	return err
}

// ListUsers to get list of users from database, filtered by opts and ordered
// by created_at (ties broken by _id).
func (p *provider) ListUsers(ctx context.Context, pagination *model.Pagination, opts schemas.ListUsersOptions) ([]*schemas.User, *model.Pagination, error) {
	var users []*schemas.User
	findOpts := options.Find()
	findOpts.SetLimit(pagination.Limit)
	findOpts.SetSkip(pagination.Offset)
	sortDir := -1
	if opts.CreatedAtAsc {
		sortDir = 1
	}
	findOpts.SetSort(bson.D{{Key: "created_at", Value: sortDir}, {Key: "_id", Value: 1}})
	paginationClone := pagination
	filter := bson.M{}
	if q := strings.TrimSpace(opts.Query); q != "" {
		// QuoteMeta so user input is treated as a literal substring, not a regex.
		rx := bson.M{"$regex": regexp.QuoteMeta(q), "$options": "i"}
		filter["$or"] = []bson.M{
			{"_id": rx},
			{"email": rx},
			{"given_name": rx},
			{"family_name": rx},
			{"nickname": rx},
		}
	}
	if opts.EmailVerified != nil {
		// {$ne: null} excludes both null and missing; {$eq: null} matches both.
		if *opts.EmailVerified {
			filter["email_verified_at"] = bson.M{"$ne": nil}
		} else {
			filter["email_verified_at"] = nil
		}
	}
	userCollection := p.db.Collection(schemas.Collections.User, options.Collection())
	count, err := userCollection.CountDocuments(ctx, filter, options.Count())
	if err != nil {
		return nil, nil, err
	}
	paginationClone.Total = count
	cursor, err := userCollection.Find(ctx, filter, findOpts)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = cursor.Close(ctx) }()
	for cursor.Next(ctx) {
		var user *schemas.User
		err := cursor.Decode(&user)
		if err != nil {
			return nil, nil, err
		}
		users = append(users, user)
	}
	return users, paginationClone, nil
}

// GetUserByEmail to get user information from database using email address
func (p *provider) GetUserByEmail(ctx context.Context, email string) (*schemas.User, error) {
	var user *schemas.User
	userCollection := p.db.Collection(schemas.Collections.User, options.Collection())
	err := userCollection.FindOne(ctx, bson.M{"email": email}).Decode(&user)
	if err != nil {
		return nil, err
	}
	return user, nil
}

// GetUserByID to get user information from database using user ID
func (p *provider) GetUserByID(ctx context.Context, id string) (*schemas.User, error) {
	var user *schemas.User
	userCollection := p.db.Collection(schemas.Collections.User, options.Collection())
	err := userCollection.FindOne(ctx, bson.M{"_id": id}).Decode(&user)
	if err != nil {
		return nil, err
	}
	return user, nil
}

// GetUserByExternalID to get user information from database using the
// org-namespaced external ID. external_id is stored as "<orgID>:<externalID>"
// so a SCIM externalId is only ever matched within its own organization.
func (p *provider) GetUserByExternalID(ctx context.Context, orgID, externalID string) (*schemas.User, error) {
	var user *schemas.User
	userCollection := p.db.Collection(schemas.Collections.User, options.Collection())
	err := userCollection.FindOne(ctx, bson.M{"external_id": orgID + ":" + externalID}).Decode(&user)
	if err != nil {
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
	userCollection := p.db.Collection(schemas.Collections.User, options.Collection())
	res, err := userCollection.UpdateMany(ctx, bson.M{"_id": bson.M{"$in": ids}}, bson.M{"$set": data})
	if err != nil {
		return err
	}
	p.dependencies.Log.Info().Int64("modified_count", res.ModifiedCount).Msg("users updated")
	return nil
}

// GetUserByPhoneNumber to get user information from database using phone number
func (p *provider) GetUserByPhoneNumber(ctx context.Context, phoneNumber string) (*schemas.User, error) {
	var user *schemas.User
	userCollection := p.db.Collection(schemas.Collections.User, options.Collection())
	err := userCollection.FindOne(ctx, bson.M{"phone_number": phoneNumber}).Decode(&user)
	if err != nil {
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
	userCollection := p.db.Collection(schemas.Collections.User, options.Collection())
	filter := bson.M{"email": bson.M{"$type": "string"}}
	if cursor != "" {
		filter["_id"] = bson.M{"$gt": cursor}
	}
	cur, err := userCollection.Find(ctx, filter, options.Find().
		SetProjection(bson.M{"_id": 1, "email": 1}).
		SetSort(bson.D{{Key: "_id", Value: 1}}).
		SetLimit(int64(limit)))
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = cur.Close(ctx) }()
	var out []*schemas.User
	last, n := "", 0
	for cur.Next(ctx) {
		var row struct {
			ID    string  `bson:"_id"`
			Email *string `bson:"email"`
		}
		if err := cur.Decode(&row); err != nil {
			return nil, "", err
		}
		last, n = row.ID, n+1
		if schemas.EmailNeedsNormalization(row.Email) {
			out = append(out, &schemas.User{ID: row.ID, Email: row.Email})
		}
	}
	if err := cur.Err(); err != nil {
		return nil, "", err
	}
	if n < limit {
		last = ""
	}
	return out, last, nil
}
