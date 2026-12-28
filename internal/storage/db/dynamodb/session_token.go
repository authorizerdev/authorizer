package dynamodb

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/expression"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"
	"github.com/google/uuid"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// sessionTokenUserKeyAttr is a DynamoDB-only attribute holding the bare user id,
// i.e. user_id without its "<loginMethod>:" prefix. DynamoDB cannot query by
// suffix, so sessionTokenUserKeyIndex on it is what finds all of a user's
// tokens without knowing their login methods.
const (
	sessionTokenUserKeyAttr  = "user_key"
	sessionTokenUserKeyIndex = "user_key"
)

// keylessLoginMethods are the login methods used by versions that did not write
// user_key. The list is closed: tokens of any later login method carry user_key,
// so do not add new methods here.
var keylessLoginMethods = []string{
	constants.AuthRecipeMethodBasicAuth,
	constants.AuthRecipeMethodMobileBasicAuth,
	constants.AuthRecipeMethodMagicLinkLogin,
	constants.AuthRecipeMethodMobileOTP,
	constants.AuthRecipeMethodWebauthn,
	constants.AuthRecipeMethodGoogle,
	constants.AuthRecipeMethodGithub,
	constants.AuthRecipeMethodFacebook,
	constants.AuthRecipeMethodLinkedIn,
	constants.AuthRecipeMethodApple,
	constants.AuthRecipeMethodDiscord,
	constants.AuthRecipeMethodTwitter,
	constants.AuthRecipeMethodMicrosoft,
	constants.AuthRecipeMethodTwitch,
	constants.AuthRecipeMethodRoblox,
	constants.AuthRecipeMethodSSO,
	constants.AuthRecipeMethodServiceAccount,
}

// sessionTokenUserKey returns the part of a stored user_id after its last ":".
func sessionTokenUserKey(userID string) string {
	return userID[strings.LastIndex(userID, ":")+1:]
}

// marshalSessionToken marshals token and adds user_key if its user_id has a
// login-method prefix. Without one, user_id is already the bare id and the
// user_id index finds the token. Those rows include every cache entry, all
// stored under one user_id, so indexing them again would double their write
// cost on a single hot partition.
func marshalSessionToken(token *schemas.SessionToken) (map[string]types.AttributeValue, error) {
	item, err := marshalStruct(token)
	if err != nil {
		return nil, err
	}
	// DynamoDB rejects an empty string as an index key.
	if key := sessionTokenUserKey(token.UserID); key != "" && key != token.UserID {
		item[sessionTokenUserKeyAttr] = &types.AttributeValueMemberS{Value: key}
	}
	return item, nil
}

// AddSessionToken adds a session token to the database
func (p *provider) AddSessionToken(ctx context.Context, token *schemas.SessionToken) error {
	if token.ID == "" {
		token.ID = uuid.New().String()
	}
	token.Key = token.ID
	if token.CreatedAt == 0 {
		token.CreatedAt = time.Now().Unix()
	}
	if token.UpdatedAt == 0 {
		token.UpdatedAt = time.Now().Unix()
	}
	item, err := marshalSessionToken(token)
	if err != nil {
		return err
	}
	return p.putRawItem(ctx, schemas.Collections.SessionToken, item)
}

// GetSessionTokenByUserIDAndKey retrieves a session token by user ID and key
func (p *provider) GetSessionTokenByUserIDAndKey(ctx context.Context, userId, key string) (*schemas.SessionToken, error) {
	f := expression.Name("key_name").Equal(expression.Value(key))
	// Not queryEqLimit(..., 1): DynamoDB applies Limit BEFORE the filter, so
	// a limit of 1 examines only the partition's first item and reports
	// "not found" whenever that item has another key_name — every lookup
	// but one under a user_id shared by several rows.
	items, err := p.queryEq(ctx, schemas.Collections.SessionToken, "user_id", "user_id", userId, &f)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("session token not found: %w", ErrNotFound)
	}
	var t schemas.SessionToken
	if err := unmarshalItem(items[0], &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// DeleteSessionToken deletes a session token by ID
func (p *provider) DeleteSessionToken(ctx context.Context, id string) error {
	return p.deleteItemByHash(ctx, schemas.Collections.SessionToken, "id", id)
}

// DeleteSessionTokenByUserIDAndKey deletes a session token by user ID and key
func (p *provider) DeleteSessionTokenByUserIDAndKey(ctx context.Context, userId, key string) (bool, error) {
	f := expression.Name("key_name").Equal(expression.Value(key))
	items, err := p.queryEq(ctx, schemas.Collections.SessionToken, "user_id", "user_id", userId, &f)
	if err != nil {
		return false, err
	}
	// The query is NOT the race arbiter — concurrent callers can both see the
	// item. The conditional delete is: DynamoDB evaluates attribute_exists(id)
	// atomically, so exactly one caller's delete succeeds and the rest get
	// ConditionalCheckFailed.
	deleted := false
	for _, it := range items {
		var t schemas.SessionToken
		if err := unmarshalItem(it, &t); err != nil {
			return false, err
		}
		ok, err := p.deleteItemByHashIfExists(ctx, schemas.Collections.SessionToken, "id", t.ID)
		if err != nil {
			return false, err
		}
		if ok {
			deleted = true
		}
	}
	return deleted, nil
}

// DeleteAllSessionTokensByUserID deletes all session tokens for a user ID.
//
// The match is anchored: the exact value, or a ":<userId>" suffix. Stored
// user_id is "[<loginMethod>:]<userID>" (memory_store SetUserSession), so the
// user id is always the final segment.
//
// It used to be an unanchored substring match, which let a delete for "42"
// also take out tokens belonging to "142" or "provider:427". The SQL provider
// was anchored long ago; these backends kept the defect because the assertion
// covering it lived inside a SQL-only subtest. It now runs on every backend as
// "Anchored Session Token Delete".
func (p *provider) DeleteAllSessionTokensByUserID(ctx context.Context, userId string) error {
	items, err := p.sessionTokensByUserID(ctx, userId)
	if err != nil {
		return err
	}
	for _, it := range items {
		var t schemas.SessionToken
		if err := unmarshalItem(it, &t); err != nil {
			return err
		}
		// The key is only the last segment, so a userId that itself contains
		// ":" shares it with other ids. Keep the exact predicate.
		if t.UserID == userId || strings.HasSuffix(t.UserID, ":"+userId) {
			if err := p.deleteItemByHash(ctx, schemas.Collections.SessionToken, "id", t.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// sessionTokensByUserID returns every session token that may belong to userId
// under any login method, reading only that user's items. While the user_key
// index is missing or still being built it falls back to scanning the table.
func (p *provider) sessionTokensByUserID(ctx context.Context, userId string) ([]map[string]types.AttributeValue, error) {
	items, err := p.queryEq(ctx, schemas.Collections.SessionToken, sessionTokenUserKeyIndex, sessionTokenUserKeyAttr, sessionTokenUserKey(userId), nil)
	if err != nil {
		if p.indexUnusable(ctx, schemas.Collections.SessionToken, sessionTokenUserKeyIndex, err) {
			return p.scanAllRaw(ctx, schemas.Collections.SessionToken, nil, nil)
		}
		return nil, err
	}
	// Tokens stored under the bare id have no user_key. Neither do tokens
	// written by a version without it (before the upgrade, or by an old replica
	// during a rolling deploy). Missing one would leave a revoked session
	// alive, so look them up by exact user_id.
	keyless := expression.Name(sessionTokenUserKeyAttr).AttributeNotExists()
	storedIDs := []string{userId}
	for _, method := range keylessLoginMethods {
		storedIDs = append(storedIDs, method+":"+userId)
	}
	for _, storedID := range storedIDs {
		old, err := p.queryEq(ctx, schemas.Collections.SessionToken, "user_id", "user_id", storedID, &keyless)
		if err != nil {
			return nil, err
		}
		items = append(items, old...)
	}
	return items, nil
}

// indexUnusable reports whether queryErr, returned by a query on index, is due
// to the index being missing or not ACTIVE yet. AWS does not document the error
// for an index that is still being built, and DynamoDB Local answers with an
// InternalFailure, so the index status decides. The two codes used for a
// missing index are accepted as is, which keeps the fallback working without
// the dynamodb:DescribeTable permission.
func (p *provider) indexUnusable(ctx context.Context, table, index string, queryErr error) bool {
	var apiErr smithy.APIError
	if errors.As(queryErr, &apiErr) {
		switch apiErr.ErrorCode() {
		case "ValidationException", "ResourceNotFoundException":
			return true
		}
	}
	desc, err := p.client.DescribeTable(ctx, &dynamodb.DescribeTableInput{TableName: aws.String(table)})
	if err != nil {
		return false
	}
	for _, idx := range desc.Table.GlobalSecondaryIndexes {
		if aws.ToString(idx.IndexName) == index {
			return idx.IndexStatus != types.IndexStatusActive
		}
	}
	return true
}

// DeleteSessionTokensByNamespace deletes all session tokens for a namespace.
//
// This still reads the whole table: a namespace is a login method, so an index
// on it would put most of the table's writes on one partition. Only the
// matching items are returned.
func (p *provider) DeleteSessionTokensByNamespace(ctx context.Context, namespace string) error {
	f := expression.Name("user_id").BeginsWith(namespace + ":")
	items, err := p.scanFilteredAll(ctx, schemas.Collections.SessionToken, nil, &f)
	if err != nil {
		return err
	}
	for _, it := range items {
		var t schemas.SessionToken
		if err := unmarshalItem(it, &t); err != nil {
			return err
		}
		if err := p.deleteItemByHash(ctx, schemas.Collections.SessionToken, "id", t.ID); err != nil {
			return err
		}
	}
	return nil
}

// CleanExpiredSessionTokens removes expired session tokens from the database
func (p *provider) CleanExpiredSessionTokens(ctx context.Context) error {
	currentTime := time.Now().Unix()
	f := expression.Name("expires_at").LessThan(expression.Value(currentTime))
	items, err := p.scanFilteredAll(ctx, schemas.Collections.SessionToken, nil, &f)
	if err != nil {
		return err
	}
	for _, it := range items {
		var t schemas.SessionToken
		if err := unmarshalItem(it, &t); err != nil {
			return err
		}
		if err := p.deleteItemByHash(ctx, schemas.Collections.SessionToken, "id", t.ID); err != nil {
			return err
		}
	}
	return nil
}

// GetAllSessionTokens retrieves all session tokens (for testing)
func (p *provider) GetAllSessionTokens(ctx context.Context) ([]*schemas.SessionToken, error) {
	items, err := p.scanAllRaw(ctx, schemas.Collections.SessionToken, nil, nil)
	if err != nil {
		return nil, err
	}
	var result []*schemas.SessionToken
	for _, it := range items {
		var t schemas.SessionToken
		if err := unmarshalItem(it, &t); err != nil {
			return nil, err
		}
		result = append(result, &t)
	}
	return result, nil
}

// AddMFASession adds an MFA session to the database
func (p *provider) AddMFASession(ctx context.Context, session *schemas.MFASession) error {
	if session.ID == "" {
		session.ID = uuid.New().String()
	}
	session.Key = session.ID
	if session.CreatedAt == 0 {
		session.CreatedAt = time.Now().Unix()
	}
	if session.UpdatedAt == 0 {
		session.UpdatedAt = time.Now().Unix()
	}
	return p.putItem(ctx, schemas.Collections.MFASession, session)
}

// GetMFASessionByUserIDAndKey retrieves an MFA session by user ID and key
func (p *provider) GetMFASessionByUserIDAndKey(ctx context.Context, userId, key string) (*schemas.MFASession, error) {
	f := expression.Name("key_name").Equal(expression.Value(key))
	// Not queryEqLimit(..., 1): Limit is applied before the filter, so it
	// would miss every session of a user but the partition's first.
	items, err := p.queryEq(ctx, schemas.Collections.MFASession, "user_id", "user_id", userId, &f)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("MFA session not found: %w", ErrNotFound)
	}
	var s schemas.MFASession
	if err := unmarshalItem(items[0], &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// DeleteMFASession deletes an MFA session by ID
func (p *provider) DeleteMFASession(ctx context.Context, id string) error {
	return p.deleteItemByHash(ctx, schemas.Collections.MFASession, "id", id)
}

// DeleteMFASessionByUserIDAndKey deletes an MFA session by user ID and key
func (p *provider) DeleteMFASessionByUserIDAndKey(ctx context.Context, userId, key string) error {
	f := expression.Name("key_name").Equal(expression.Value(key))
	items, err := p.queryEq(ctx, schemas.Collections.MFASession, "user_id", "user_id", userId, &f)
	if err != nil {
		return err
	}
	for _, it := range items {
		var s schemas.MFASession
		if err := unmarshalItem(it, &s); err != nil {
			return err
		}
		if err := p.deleteItemByHash(ctx, schemas.Collections.MFASession, "id", s.ID); err != nil {
			return err
		}
	}
	return nil
}

// GetAllMFASessionsByUserID retrieves all MFA sessions for a user ID
func (p *provider) GetAllMFASessionsByUserID(ctx context.Context, userId string) ([]*schemas.MFASession, error) {
	items, err := p.queryEq(ctx, schemas.Collections.MFASession, "user_id", "user_id", userId, nil)
	if err != nil {
		return nil, err
	}
	var result []*schemas.MFASession
	for _, it := range items {
		var s schemas.MFASession
		if err := unmarshalItem(it, &s); err != nil {
			return nil, err
		}
		result = append(result, &s)
	}
	return result, nil
}

// CleanExpiredMFASessions removes expired MFA sessions from the database
func (p *provider) CleanExpiredMFASessions(ctx context.Context) error {
	currentTime := time.Now().Unix()
	f := expression.Name("expires_at").LessThan(expression.Value(currentTime))
	items, err := p.scanFilteredAll(ctx, schemas.Collections.MFASession, nil, &f)
	if err != nil {
		return err
	}
	for _, it := range items {
		var s schemas.MFASession
		if err := unmarshalItem(it, &s); err != nil {
			return err
		}
		if err := p.deleteItemByHash(ctx, schemas.Collections.MFASession, "id", s.ID); err != nil {
			return err
		}
	}
	return nil
}

// GetAllMFASessions retrieves all MFA sessions (for testing)
func (p *provider) GetAllMFASessions(ctx context.Context) ([]*schemas.MFASession, error) {
	items, err := p.scanAllRaw(ctx, schemas.Collections.MFASession, nil, nil)
	if err != nil {
		return nil, err
	}
	var result []*schemas.MFASession
	for _, it := range items {
		var s schemas.MFASession
		if err := unmarshalItem(it, &s); err != nil {
			return nil, err
		}
		result = append(result, &s)
	}
	return result, nil
}

// AddOAuthState adds an OAuth state to the database (upsert by state_key)
func (p *provider) AddOAuthState(ctx context.Context, state *schemas.OAuthState) error {
	if state.ID == "" {
		state.ID = uuid.New().String()
	}
	state.Key = state.ID
	if state.CreatedAt == 0 {
		state.CreatedAt = time.Now().Unix()
	}
	if state.UpdatedAt == 0 {
		state.UpdatedAt = time.Now().Unix()
	}
	existing, _ := p.queryEq(ctx, schemas.Collections.OAuthState, "state_key", "state_key", state.StateKey, nil)
	for _, it := range existing {
		var e schemas.OAuthState
		if err := unmarshalItem(it, &e); err != nil {
			continue
		}
		_ = p.deleteItemByHash(ctx, schemas.Collections.OAuthState, "id", e.ID)
	}
	return p.putItem(ctx, schemas.Collections.OAuthState, state)
}

// GetOAuthStateByKey retrieves an OAuth state by key
func (p *provider) GetOAuthStateByKey(ctx context.Context, key string) (*schemas.OAuthState, error) {
	items, err := p.queryEqLimit(ctx, schemas.Collections.OAuthState, "state_key", "state_key", key, nil, 1)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("OAuth state not found: %w", ErrNotFound)
	}
	var s schemas.OAuthState
	if err := unmarshalItem(items[0], &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// DeleteOAuthStateByKey deletes an OAuth state by key
func (p *provider) DeleteOAuthStateByKey(ctx context.Context, key string) (bool, error) {
	items, err := p.queryEq(ctx, schemas.Collections.OAuthState, "state_key", "state_key", key, nil)
	if err != nil {
		return false, err
	}
	// The GSI query is NOT the race arbiter — concurrent callers can both see the
	// item. The conditional delete is: DynamoDB evaluates attribute_exists(id)
	// atomically against the item, so exactly one caller's delete succeeds and
	// every other gets ConditionalCheckFailed. That distinguishes the caller that
	// consumed the single-use code from one replaying it.
	deleted := false
	for _, it := range items {
		var s schemas.OAuthState
		if err := unmarshalItem(it, &s); err != nil {
			return false, err
		}
		ok, err := p.deleteItemByHashIfExists(ctx, schemas.Collections.OAuthState, "id", s.ID)
		if err != nil {
			return false, err
		}
		if ok {
			deleted = true
		}
	}
	return deleted, nil
}

// GetAllOAuthStates retrieves all OAuth states (for testing)
func (p *provider) GetAllOAuthStates(ctx context.Context) ([]*schemas.OAuthState, error) {
	items, err := p.scanAllRaw(ctx, schemas.Collections.OAuthState, nil, nil)
	if err != nil {
		return nil, err
	}
	var result []*schemas.OAuthState
	for _, it := range items {
		var s schemas.OAuthState
		if err := unmarshalItem(it, &s); err != nil {
			return nil, err
		}
		result = append(result, &s)
	}
	return result, nil
}

// ClaimSessionToken inserts token only if no item with its ID exists. A plain
// PutItem (AddSessionToken) overwrites, so two concurrent claims would both
// succeed; the conditional write lets DynamoDB decide the race atomically.
func (p *provider) ClaimSessionToken(ctx context.Context, token *schemas.SessionToken) (bool, error) {
	if token.ID == "" {
		token.ID = uuid.New().String()
	}
	token.Key = token.ID
	if token.CreatedAt == 0 {
		token.CreatedAt = time.Now().Unix()
	}
	if token.UpdatedAt == 0 {
		token.UpdatedAt = time.Now().Unix()
	}
	item, err := marshalSessionToken(token)
	if err != nil {
		return false, err
	}
	err = p.putRawItemIfAbsent(ctx, schemas.Collections.SessionToken, "id", item)
	var lost *types.ConditionalCheckFailedException
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &lost):
		return false, nil
	default:
		return false, err
	}
}
