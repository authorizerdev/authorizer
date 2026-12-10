package dynamodb

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// AddWebauthnCredential persists a newly registered passkey.
//
// credential_id uniqueness is enforced check-then-insert, matching this
// backend's existing convention for other unique fields (see AddUser's email/
// phone number check) - DynamoDB has no native unique-index primitive for a
// non-primary-key attribute short of a multi-item transaction, which nothing
// else in this provider uses either. Real WebAuthn credential IDs are ≥16
// bytes of random/key-wrapped data from the authenticator, so a genuine
// collision here is cryptographically negligible; this check exists for
// defense-in-depth and data-integrity, not because a collision is a realistic
// attack path.
func (p *provider) AddWebauthnCredential(ctx context.Context, cred *schemas.WebauthnCredential) (*schemas.WebauthnCredential, error) {
	if cred.CredentialID != "" {
		if existing, _ := p.GetWebauthnCredentialByCredentialID(ctx, cred.CredentialID); existing != nil {
			return nil, fmt.Errorf("a passkey with this credential id already exists")
		}
	}
	if cred.ID == "" {
		cred.ID = uuid.New().String()
	}
	cred.Key = cred.ID
	now := time.Now().Unix()
	cred.CreatedAt = now
	cred.UpdatedAt = now
	if err := p.putItem(ctx, schemas.Collections.WebauthnCredential, cred); err != nil {
		return nil, err
	}
	return cred, nil
}

// UpdateWebauthnCredential updates a passkey record.
// Callers MUST load the existing record and mutate it before calling this
// method — UpdateItem applies a partial SET/REMOVE merge that overwrites every
// supplied field, so a partial struct blanks untouched columns to their zero
// values.
func (p *provider) UpdateWebauthnCredential(ctx context.Context, cred *schemas.WebauthnCredential) (*schemas.WebauthnCredential, error) {
	if cred.CreatedAt == 0 {
		return nil, fmt.Errorf("UpdateWebauthnCredential: caller must load record before updating (CreatedAt is zero — partial struct detected)")
	}
	cred.UpdatedAt = time.Now().Unix()
	if err := p.updateByHashKey(ctx, schemas.Collections.WebauthnCredential, "id", cred.ID, cred); err != nil {
		return nil, err
	}
	return cred, nil
}

// DeleteWebauthnCredential removes a passkey.
func (p *provider) DeleteWebauthnCredential(ctx context.Context, cred *schemas.WebauthnCredential) error {
	if cred == nil {
		return nil
	}
	return p.deleteItemByHash(ctx, schemas.Collections.WebauthnCredential, "id", cred.ID)
}

// GetWebauthnCredentialByID fetches a passkey by primary key.
func (p *provider) GetWebauthnCredentialByID(ctx context.Context, id string) (*schemas.WebauthnCredential, error) {
	var cred schemas.WebauthnCredential
	err := p.getItemByHash(ctx, schemas.Collections.WebauthnCredential, "id", id, &cred)
	if err != nil {
		return nil, err
	}
	if cred.ID == "" {
		return nil, fmt.Errorf("no document found: %w", ErrNotFound)
	}
	return &cred, nil
}

// GetWebauthnCredentialByCredentialID resolves a passkey by its unique WebAuthn
// credential id — served by the credential_id GSI.
func (p *provider) GetWebauthnCredentialByCredentialID(ctx context.Context, credentialID string) (*schemas.WebauthnCredential, error) {
	items, err := p.queryEqLimit(ctx, schemas.Collections.WebauthnCredential, "credential_id", "credential_id", credentialID, nil, 1)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("no document found: %w", ErrNotFound)
	}
	var cred schemas.WebauthnCredential
	if err := unmarshalItem(items[0], &cred); err != nil {
		return nil, err
	}
	return &cred, nil
}

// ListWebauthnCredentialsByUserID returns all of a user's passkeys, newest first.
func (p *provider) ListWebauthnCredentialsByUserID(ctx context.Context, userID string) ([]*schemas.WebauthnCredential, error) {
	items, err := p.queryEq(ctx, schemas.Collections.WebauthnCredential, "user_id", "user_id", userID, nil)
	if err != nil {
		return nil, err
	}
	var creds []*schemas.WebauthnCredential
	for _, it := range items {
		var cred schemas.WebauthnCredential
		if err := unmarshalItem(it, &cred); err != nil {
			return nil, err
		}
		creds = append(creds, &cred)
	}
	sort.Slice(creds, func(i, j int) bool { return creds[i].CreatedAt > creds[j].CreatedAt })
	return creds, nil
}
