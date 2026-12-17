package storage

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// TestUserIDAndKeyLookupFindsEveryRow: with several rows under one user_id,
// GetSessionTokenByUserIDAndKey and GetMFASessionByUserIDAndKey must find each
// of them by its key. DynamoDB used to apply its query Limit of 1 before the
// key_name filter, so only the partition's first row was ever found — every
// other cache entry or MFA session of the same user_id read as absent.
func TestUserIDAndKeyLookupFindsEveryRow(t *testing.T) {
	const rows = 5
	for _, dbType := range getTestDBTypes() {
		t.Run(dbType, func(t *testing.T) {
			p, _ := identityTestProvider(t, dbType)
			ctx := context.Background()
			userID := "lookup-" + uuid.NewString()
			now := time.Now().Unix()
			t.Cleanup(func() {
				_ = p.DeleteAllSessionTokensByUserID(ctx, userID)
				for i := 0; i < rows; i++ {
					_ = p.DeleteMFASessionByUserIDAndKey(ctx, userID, fmt.Sprintf("k%d", i))
				}
			})
			for i := 0; i < rows; i++ {
				key := fmt.Sprintf("k%d", i)
				require.NoError(t, p.AddSessionToken(ctx, &schemas.SessionToken{ID: uuid.NewString(), UserID: userID, KeyName: key,
					Token: "t" + key, ExpiresAt: now + 3600, CreatedAt: now, UpdatedAt: now}))
				require.NoError(t, p.AddMFASession(ctx, &schemas.MFASession{ID: uuid.NewString(), UserID: userID, KeyName: key,
					ExpiresAt: now + 3600, CreatedAt: now, UpdatedAt: now}))
			}
			for i := 0; i < rows; i++ {
				key := fmt.Sprintf("k%d", i)
				tok, err := p.GetSessionTokenByUserIDAndKey(ctx, userID, key)
				require.NoError(t, err, "session token %s", key)
				assert.Equal(t, "t"+key, tok.Token)
				s, err := p.GetMFASessionByUserIDAndKey(ctx, userID, key)
				require.NoError(t, err, "mfa session %s", key)
				assert.Equal(t, key, s.KeyName)
			}
		})
	}
}
