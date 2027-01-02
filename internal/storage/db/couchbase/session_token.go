package couchbase

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/couchbase/gocb/v2"
	"github.com/google/uuid"

	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// AddSessionToken adds a session token to the database
func (p *provider) AddSessionToken(ctx context.Context, token *schemas.SessionToken) error {
	if token.ID == "" {
		token.ID = uuid.New().String()
	}
	if token.CreatedAt == 0 {
		token.CreatedAt = time.Now().Unix()
	}
	if token.UpdatedAt == 0 {
		token.UpdatedAt = time.Now().Unix()
	}
	doc, err := structToDocument(token)
	if err != nil {
		return err
	}
	_, err = p.db.Collection(schemas.Collections.SessionToken).Insert(token.ID, doc, &gocb.InsertOptions{Context: ctx})
	return err
}

// GetSessionTokenByUserIDAndKey retrieves a session token by user ID and key
func (p *provider) GetSessionTokenByUserIDAndKey(ctx context.Context, userId, key string) (*schemas.SessionToken, error) {
	var token schemas.SessionToken
	query := fmt.Sprintf(`SELECT _id, user_id, key_name, token, expires_at, created_at, updated_at FROM %s.%s WHERE user_id = $1 AND key_name = $2 LIMIT 1`,
		p.scopeName, schemas.Collections.SessionToken)
	q, err := p.db.Query(query, &gocb.QueryOptions{
		ScanConsistency:      gocb.QueryScanConsistencyRequestPlus,
		PositionalParameters: []interface{}{userId, key},
	})
	if err != nil {
		return nil, err
	}
	err = q.One(&token)
	if err != nil {
		return nil, err
	}
	return &token, nil
}

// DeleteSessionToken deletes a session token by ID
func (p *provider) DeleteSessionToken(ctx context.Context, id string) error {
	_, err := p.db.Collection(schemas.Collections.SessionToken).Remove(id, &gocb.RemoveOptions{Context: ctx})
	return err
}

// DeleteSessionTokenByUserIDAndKey deletes a session token by user ID and key
func (p *provider) DeleteSessionTokenByUserIDAndKey(ctx context.Context, userId, key string) (bool, error) {
	query := fmt.Sprintf(`SELECT _id FROM %s.%s WHERE user_id = $1 AND key_name = $2`,
		p.scopeName, schemas.Collections.SessionToken)
	q, err := p.db.Query(query, &gocb.QueryOptions{
		ScanConsistency:      gocb.QueryScanConsistencyRequestPlus,
		Context:              ctx,
		PositionalParameters: []interface{}{userId, key},
	})
	if err != nil {
		return false, err
	}
	type idRow struct {
		ID string `json:"_id"`
	}
	// The N1QL SELECT is NOT the race arbiter. A KV Remove on a single document
	// is atomic: the winner removes it, every other caller gets
	// ErrDocumentNotFound.
	deleted := false
	for q.Next() {
		var row idRow
		if err := q.Row(&row); err != nil {
			return false, err
		}
		if _, rErr := p.db.Collection(schemas.Collections.SessionToken).Remove(row.ID, &gocb.RemoveOptions{Context: ctx}); rErr != nil {
			if errors.Is(rErr, gocb.ErrDocumentNotFound) {
				continue
			}
			return false, rErr
		}
		deleted = true
	}
	// Without this, a query that broke off would pass for a session that is gone.
	if err := q.Err(); err != nil {
		return false, err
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
//
// CONTAINS stays as the server-side narrowing filter — it is a superset of what
// we want and keeps the work in the query engine — and the anchored predicate
// is applied in Go. Doing the suffix test in N1QL would mean LIKE '%:'||$1,
// whose wildcards would need escaping to stay literal; this needs no escaping
// to be correct. The previous comment here argued the substring match mirrored
// the SQL provider, which stopped being true when SQL was anchored.
func (p *provider) DeleteAllSessionTokensByUserID(ctx context.Context, userId string) error {
	query := fmt.Sprintf(`SELECT _id, user_id FROM %s.%s WHERE CONTAINS(user_id, $1)`,
		p.scopeName, schemas.Collections.SessionToken)
	q, err := p.db.Query(query, &gocb.QueryOptions{
		ScanConsistency:      gocb.QueryScanConsistencyRequestPlus,
		PositionalParameters: []interface{}{userId},
	})
	if err != nil {
		return err
	}
	type idRow struct {
		ID     string `json:"_id"`
		UserID string `json:"user_id"`
	}
	// One failure does not stop the rest, but the caller must know that a session
	// was left.
	var errs []error
	for q.Next() {
		var row idRow
		if err := q.Row(&row); err != nil {
			errs = append(errs, err)
			continue
		}
		if row.UserID != userId && !strings.HasSuffix(row.UserID, ":"+userId) {
			continue
		}
		_, err := p.db.Collection(schemas.Collections.SessionToken).Remove(row.ID, &gocb.RemoveOptions{Context: ctx})
		if err != nil && !errors.Is(err, gocb.ErrDocumentNotFound) {
			errs = append(errs, err)
		}
	}
	return errors.Join(append(errs, q.Err())...)
}

// DeleteSessionTokensByNamespace deletes all session tokens for a namespace
func (p *provider) DeleteSessionTokensByNamespace(ctx context.Context, namespace string) error {
	prefix := namespace + ":"
	// LIKE narrows server-side, and the exact prefix test runs in Go. LIKE
	// alone is wrong here: `_` is a single-character wildcard and every
	// auth-recipe name contains one ("basic_auth", "magic_link_login",
	// "service_account"), so `basic_auth:%` also matches `basicXauth:...`. The
	// SQL provider escapes for this reason; N1QL has no portable ESCAPE, so the
	// literal comparison happens below instead. Same shape as
	// DeleteAllSessionTokensByUserID above.
	query := fmt.Sprintf(`SELECT _id, user_id FROM %s.%s WHERE user_id LIKE $1`,
		p.scopeName, schemas.Collections.SessionToken)
	q, err := p.db.Query(query, &gocb.QueryOptions{
		ScanConsistency:      gocb.QueryScanConsistencyRequestPlus,
		PositionalParameters: []interface{}{prefix + "%"},
	})
	if err != nil {
		return err
	}
	type idRow struct {
		ID     string `json:"_id"`
		UserID string `json:"user_id"`
	}
	for q.Next() {
		var row idRow
		if err := q.Row(&row); err != nil {
			continue
		}
		if !strings.HasPrefix(row.UserID, prefix) {
			continue
		}
		_, _ = p.db.Collection(schemas.Collections.SessionToken).Remove(row.ID, &gocb.RemoveOptions{Context: ctx})
	}
	return nil
}

// CleanExpiredSessionTokens removes expired session tokens from the database
func (p *provider) CleanExpiredSessionTokens(ctx context.Context) error {
	currentTime := time.Now().Unix()
	query := fmt.Sprintf(`SELECT _id FROM %s.%s WHERE expires_at < $1`,
		p.scopeName, schemas.Collections.SessionToken)
	q, err := p.db.Query(query, &gocb.QueryOptions{
		ScanConsistency:      gocb.QueryScanConsistencyRequestPlus,
		PositionalParameters: []interface{}{currentTime},
	})
	if err != nil {
		return err
	}
	type idRow struct {
		ID string `json:"_id"`
	}
	for q.Next() {
		var row idRow
		if err := q.Row(&row); err != nil {
			continue
		}
		_, _ = p.db.Collection(schemas.Collections.SessionToken).Remove(row.ID, &gocb.RemoveOptions{Context: ctx})
	}
	return nil
}

// GetAllSessionTokens retrieves all session tokens (for testing)
func (p *provider) GetAllSessionTokens(ctx context.Context) ([]*schemas.SessionToken, error) {
	var tokens []*schemas.SessionToken
	query := fmt.Sprintf(`SELECT _id, user_id, key_name, token, expires_at, created_at, updated_at FROM %s.%s`,
		p.scopeName, schemas.Collections.SessionToken)
	q, err := p.db.Query(query, &gocb.QueryOptions{ScanConsistency: gocb.QueryScanConsistencyRequestPlus})
	if err != nil {
		return nil, err
	}
	for q.Next() {
		var token schemas.SessionToken
		if err := q.Row(&token); err != nil {
			continue
		}
		tokens = append(tokens, &token)
	}
	return tokens, nil
}

// AddMFASession adds an MFA session to the database
func (p *provider) AddMFASession(ctx context.Context, session *schemas.MFASession) error {
	if session.ID == "" {
		session.ID = uuid.New().String()
	}
	if session.CreatedAt == 0 {
		session.CreatedAt = time.Now().Unix()
	}
	if session.UpdatedAt == 0 {
		session.UpdatedAt = time.Now().Unix()
	}
	doc, err := structToDocument(session)
	if err != nil {
		return err
	}
	_, err = p.db.Collection(schemas.Collections.MFASession).Insert(session.ID, doc, &gocb.InsertOptions{Context: ctx})
	return err
}

// GetMFASessionByUserIDAndKey retrieves an MFA session by user ID and key
func (p *provider) GetMFASessionByUserIDAndKey(ctx context.Context, userId, key string) (*schemas.MFASession, error) {
	var session schemas.MFASession
	query := fmt.Sprintf(`SELECT _id, user_id, key_name, expires_at, created_at, updated_at FROM %s.%s WHERE user_id = $1 AND key_name = $2 LIMIT 1`,
		p.scopeName, schemas.Collections.MFASession)
	q, err := p.db.Query(query, &gocb.QueryOptions{
		ScanConsistency:      gocb.QueryScanConsistencyRequestPlus,
		PositionalParameters: []interface{}{userId, key},
	})
	if err != nil {
		return nil, err
	}
	err = q.One(&session)
	if err != nil {
		return nil, err
	}
	return &session, nil
}

// DeleteMFASession deletes an MFA session by ID
func (p *provider) DeleteMFASession(ctx context.Context, id string) error {
	_, err := p.db.Collection(schemas.Collections.MFASession).Remove(id, &gocb.RemoveOptions{Context: ctx})
	return err
}

// DeleteMFASessionByUserIDAndKey deletes an MFA session by user ID and key
func (p *provider) DeleteMFASessionByUserIDAndKey(ctx context.Context, userId, key string) error {
	query := fmt.Sprintf(`SELECT _id FROM %s.%s WHERE user_id = $1 AND key_name = $2`,
		p.scopeName, schemas.Collections.MFASession)
	q, err := p.db.Query(query, &gocb.QueryOptions{
		ScanConsistency:      gocb.QueryScanConsistencyRequestPlus,
		PositionalParameters: []interface{}{userId, key},
	})
	if err != nil {
		return err
	}
	type idRow struct {
		ID string `json:"_id"`
	}
	for q.Next() {
		var row idRow
		if err := q.Row(&row); err != nil {
			continue
		}
		_, _ = p.db.Collection(schemas.Collections.MFASession).Remove(row.ID, &gocb.RemoveOptions{Context: ctx})
	}
	return nil
}

// GetAllMFASessionsByUserID retrieves all MFA sessions for a user ID
func (p *provider) GetAllMFASessionsByUserID(ctx context.Context, userId string) ([]*schemas.MFASession, error) {
	var sessions []*schemas.MFASession
	query := fmt.Sprintf(`SELECT _id, user_id, key_name, expires_at, created_at, updated_at FROM %s.%s WHERE user_id = $1`,
		p.scopeName, schemas.Collections.MFASession)
	q, err := p.db.Query(query, &gocb.QueryOptions{
		ScanConsistency:      gocb.QueryScanConsistencyRequestPlus,
		PositionalParameters: []interface{}{userId},
	})
	if err != nil {
		return nil, err
	}
	for q.Next() {
		var session schemas.MFASession
		if err := q.Row(&session); err != nil {
			return nil, err
		}
		sessions = append(sessions, &session)
	}
	if err := q.Err(); err != nil {
		return nil, err
	}
	return sessions, nil
}

// CleanExpiredMFASessions removes expired MFA sessions from the database
func (p *provider) CleanExpiredMFASessions(ctx context.Context) error {
	currentTime := time.Now().Unix()
	query := fmt.Sprintf(`SELECT _id FROM %s.%s WHERE expires_at < $1`,
		p.scopeName, schemas.Collections.MFASession)
	q, err := p.db.Query(query, &gocb.QueryOptions{
		ScanConsistency:      gocb.QueryScanConsistencyRequestPlus,
		PositionalParameters: []interface{}{currentTime},
	})
	if err != nil {
		return err
	}
	type idRow struct {
		ID string `json:"_id"`
	}
	for q.Next() {
		var row idRow
		if err := q.Row(&row); err != nil {
			continue
		}
		_, _ = p.db.Collection(schemas.Collections.MFASession).Remove(row.ID, &gocb.RemoveOptions{Context: ctx})
	}
	return nil
}

// GetAllMFASessions retrieves all MFA sessions (for testing)
func (p *provider) GetAllMFASessions(ctx context.Context) ([]*schemas.MFASession, error) {
	var sessions []*schemas.MFASession
	query := fmt.Sprintf(`SELECT _id, user_id, key_name, expires_at, created_at, updated_at FROM %s.%s`,
		p.scopeName, schemas.Collections.MFASession)
	q, err := p.db.Query(query, &gocb.QueryOptions{ScanConsistency: gocb.QueryScanConsistencyRequestPlus})
	if err != nil {
		return nil, err
	}
	for q.Next() {
		var session schemas.MFASession
		if err := q.Row(&session); err != nil {
			continue
		}
		sessions = append(sessions, &session)
	}
	return sessions, nil
}

// AddOAuthState adds an OAuth state to the database (upsert by state_key)
func (p *provider) AddOAuthState(ctx context.Context, state *schemas.OAuthState) error {
	if state.ID == "" {
		state.ID = uuid.New().String()
	}
	if state.CreatedAt == 0 {
		state.CreatedAt = time.Now().Unix()
	}
	if state.UpdatedAt == 0 {
		state.UpdatedAt = time.Now().Unix()
	}
	// Delete existing state with same state_key first (upsert behavior)
	delQuery := fmt.Sprintf(`SELECT _id FROM %s.%s WHERE state_key = $1`, p.scopeName, schemas.Collections.OAuthState)
	q, _ := p.db.Query(delQuery, &gocb.QueryOptions{
		ScanConsistency:      gocb.QueryScanConsistencyRequestPlus,
		PositionalParameters: []interface{}{state.StateKey},
	})
	if q != nil {
		type idRow struct {
			ID string `json:"_id"`
		}
		for q.Next() {
			var row idRow
			if err := q.Row(&row); err != nil {
				continue
			}
			_, _ = p.db.Collection(schemas.Collections.OAuthState).Remove(row.ID, &gocb.RemoveOptions{Context: ctx})
		}
	}
	doc, err := structToDocument(state)
	if err != nil {
		return err
	}
	_, err = p.db.Collection(schemas.Collections.OAuthState).Insert(state.ID, doc, &gocb.InsertOptions{Context: ctx})
	return err
}

// GetOAuthStateByKey retrieves an OAuth state by key
func (p *provider) GetOAuthStateByKey(ctx context.Context, key string) (*schemas.OAuthState, error) {
	var state schemas.OAuthState
	query := fmt.Sprintf(`SELECT _id, state_key, state, created_at, updated_at FROM %s.%s WHERE state_key = $1 LIMIT 1`,
		p.scopeName, schemas.Collections.OAuthState)
	q, err := p.db.Query(query, &gocb.QueryOptions{
		ScanConsistency:      gocb.QueryScanConsistencyRequestPlus,
		PositionalParameters: []interface{}{key},
	})
	if err != nil {
		return nil, err
	}
	err = q.One(&state)
	if err != nil {
		return nil, err
	}
	return &state, nil
}

// DeleteOAuthStateByKey deletes an OAuth state by key
func (p *provider) DeleteOAuthStateByKey(ctx context.Context, key string) (bool, error) {
	query := fmt.Sprintf(`SELECT _id FROM %s.%s WHERE state_key = $1`,
		p.scopeName, schemas.Collections.OAuthState)
	q, err := p.db.Query(query, &gocb.QueryOptions{
		ScanConsistency:      gocb.QueryScanConsistencyRequestPlus,
		Context:              ctx,
		PositionalParameters: []interface{}{key},
	})
	if err != nil {
		return false, err
	}
	type idRow struct {
		ID string `json:"_id"`
	}
	// The N1QL SELECT is NOT the race arbiter — concurrent callers can both read
	// the id. A KV Remove on a single document is atomic: the winner removes it,
	// every other caller gets ErrDocumentNotFound. That is what distinguishes the
	// caller that consumed the single-use code from one replaying it.
	deleted := false
	for q.Next() {
		var row idRow
		if err := q.Row(&row); err != nil {
			continue
		}
		if _, rErr := p.db.Collection(schemas.Collections.OAuthState).Remove(row.ID, &gocb.RemoveOptions{Context: ctx}); rErr != nil {
			if errors.Is(rErr, gocb.ErrDocumentNotFound) {
				continue
			}
			return false, rErr
		}
		deleted = true
	}
	return deleted, nil
}

// GetAllOAuthStates retrieves all OAuth states (for testing)
func (p *provider) GetAllOAuthStates(ctx context.Context) ([]*schemas.OAuthState, error) {
	var states []*schemas.OAuthState
	query := fmt.Sprintf(`SELECT _id, state_key, state, created_at, updated_at FROM %s.%s`,
		p.scopeName, schemas.Collections.OAuthState)
	q, err := p.db.Query(query, &gocb.QueryOptions{ScanConsistency: gocb.QueryScanConsistencyRequestPlus})
	if err != nil {
		return nil, err
	}
	for q.Next() {
		var state schemas.OAuthState
		if err := q.Row(&state); err != nil {
			continue
		}
		states = append(states, &state)
	}
	return states, nil
}

// ClaimSessionToken inserts token only if no row with its ID exists.
// AddSessionToken is already exclusive here (Insert (not Upsert) rejects an existing document key), so a lost race
// surfaces as its error.
func (p *provider) ClaimSessionToken(ctx context.Context, token *schemas.SessionToken) (bool, error) {
	if err := p.AddSessionToken(ctx, token); err != nil {
		return false, err
	}
	return true, nil
}
