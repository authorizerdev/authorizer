package cassandradb

import (
	"context"
	"fmt"
	"time"

	"github.com/gocql/gocql"
	"github.com/google/uuid"

	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// AddVerificationRequest saves a verification request, replacing any pending
// request for the same (email, identifier).
func (p *provider) AddVerificationRequest(ctx context.Context, verificationRequest *schemas.VerificationRequest) (*schemas.VerificationRequest, error) {
	verificationRequest.CreatedAt = time.Now().Unix()
	verificationRequest.UpdatedAt = time.Now().Unix()

	// Upsert on (email, identifier), matching every other backend. The table
	// is keyed by id only, so reuse the pending request's id when one exists:
	// a CQL INSERT on an existing primary key overwrites that row in place.
	var existingIDs []string
	iter := p.db.Query(fmt.Sprintf("SELECT id, created_at FROM %s WHERE email = ? AND identifier = ? ALLOW FILTERING", KeySpace+"."+schemas.Collections.VerificationRequest), verificationRequest.Email, verificationRequest.Identifier).WithContext(ctx).Iter()
	var id string
	var createdAt int64
	for iter.Scan(&id, &createdAt) {
		if len(existingIDs) == 0 {
			verificationRequest.ID = id
			verificationRequest.CreatedAt = createdAt
		}
		existingIDs = append(existingIDs, id)
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	if verificationRequest.ID == "" {
		verificationRequest.ID = uuid.New().String()
	}

	query := fmt.Sprintf("INSERT INTO %s (id, jwt_token, identifier, expires_at, email, nonce, redirect_uri, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)", KeySpace+"."+schemas.Collections.VerificationRequest)
	err := p.db.Query(query, verificationRequest.ID, verificationRequest.Token, verificationRequest.Identifier, verificationRequest.ExpiresAt, verificationRequest.Email, verificationRequest.Nonce, verificationRequest.RedirectURI, verificationRequest.CreatedAt, verificationRequest.UpdatedAt).WithContext(ctx).Exec()
	if err != nil {
		return nil, err
	}
	// Older versions inserted a fresh row per request, so a pair may still
	// have extra pending rows. Remove them so only the newest token is valid.
	if len(existingIDs) > 1 {
		for _, extra := range existingIDs[1:] {
			if err := p.db.Query(fmt.Sprintf("DELETE FROM %s WHERE id = ?", KeySpace+"."+schemas.Collections.VerificationRequest), extra).WithContext(ctx).Exec(); err != nil {
				return nil, err
			}
		}
	}
	return verificationRequest, nil
}

// GetVerificationRequestByToken to get verification request from database using token
func (p *provider) GetVerificationRequestByToken(ctx context.Context, token string) (*schemas.VerificationRequest, error) {
	var verificationRequest schemas.VerificationRequest
	query := fmt.Sprintf(`SELECT id, jwt_token, identifier, expires_at, email, nonce, redirect_uri, created_at, updated_at FROM %s WHERE jwt_token = ? LIMIT 1`, KeySpace+"."+schemas.Collections.VerificationRequest)

	err := p.db.Query(query, token).Consistency(gocql.One).Scan(&verificationRequest.ID, &verificationRequest.Token, &verificationRequest.Identifier, &verificationRequest.ExpiresAt, &verificationRequest.Email, &verificationRequest.Nonce, &verificationRequest.RedirectURI, &verificationRequest.CreatedAt, &verificationRequest.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &verificationRequest, nil
}

// GetVerificationRequestByEmail to get verification request by email from database
func (p *provider) GetVerificationRequestByEmail(ctx context.Context, email string, identifier string) (*schemas.VerificationRequest, error) {
	var verificationRequest schemas.VerificationRequest
	query := fmt.Sprintf(`SELECT id, jwt_token, identifier, expires_at, email, nonce, redirect_uri, created_at, updated_at FROM %s WHERE email = ? AND identifier = ? LIMIT 1 ALLOW FILTERING`, KeySpace+"."+schemas.Collections.VerificationRequest)

	err := firstRow(p.db.Query(query, email, identifier).Consistency(gocql.One))(&verificationRequest.ID, &verificationRequest.Token, &verificationRequest.Identifier, &verificationRequest.ExpiresAt, &verificationRequest.Email, &verificationRequest.Nonce, &verificationRequest.RedirectURI, &verificationRequest.CreatedAt, &verificationRequest.UpdatedAt)
	if err != nil {
		return nil, err
	}

	return &verificationRequest, nil
}

// ListVerificationRequests to get list of verification requests from database
func (p *provider) ListVerificationRequests(ctx context.Context, pagination *model.Pagination) ([]*schemas.VerificationRequest, *model.Pagination, error) {
	var verificationRequests []*schemas.VerificationRequest
	paginationClone := pagination
	totalCountQuery := fmt.Sprintf(`SELECT COUNT(*) FROM %s`, KeySpace+"."+schemas.Collections.VerificationRequest)
	err := p.db.Query(totalCountQuery).Consistency(gocql.One).Scan(&paginationClone.Total)
	if err != nil {
		return nil, nil, err
	}
	// there is no offset in cassandra
	// so we fetch till limit + offset
	// and return the results from offset to limit
	query := fmt.Sprintf(`SELECT id, jwt_token, identifier, expires_at, email, nonce, redirect_uri, created_at, updated_at FROM %s LIMIT %d`, KeySpace+"."+schemas.Collections.VerificationRequest, pagination.Limit+pagination.Offset)

	scanner := p.db.Query(query).Iter().Scanner()
	counter := int64(0)
	for scanner.Next() {
		if counter >= pagination.Offset {
			var verificationRequest schemas.VerificationRequest
			err := scanner.Scan(&verificationRequest.ID, &verificationRequest.Token, &verificationRequest.Identifier, &verificationRequest.ExpiresAt, &verificationRequest.Email, &verificationRequest.Nonce, &verificationRequest.RedirectURI, &verificationRequest.CreatedAt, &verificationRequest.UpdatedAt)
			if err != nil {
				return nil, nil, err
			}
			verificationRequests = append(verificationRequests, &verificationRequest)
		}
		counter++
	}

	return verificationRequests, paginationClone, nil
}

// DeleteVerificationRequest to delete verification request from database
func (p *provider) DeleteVerificationRequest(ctx context.Context, verificationRequest *schemas.VerificationRequest) error {
	query := fmt.Sprintf("DELETE FROM %s WHERE id = ?", KeySpace+"."+schemas.Collections.VerificationRequest)
	err := p.db.Query(query, verificationRequest.ID).Exec()
	if err != nil {
		return err
	}
	return nil
}
