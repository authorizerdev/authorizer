package storage

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// TestConcurrentSingleUseDeleteHasOneWinner: the single-use claim (refresh-token rotation, auth-code redemption)
// must have exactly one winner under concurrency.
func TestConcurrentSingleUseDeleteHasOneWinner(t *testing.T) {
	const racers = 16
	const rounds = 10
	for _, dbType := range getTestDBTypes() {
		t.Run(dbType, func(t *testing.T) {
			p, _ := identityTestProvider(t, dbType)
			ctx := context.Background()
			for r := 0; r < rounds; r++ {
				userID := "single-use-" + uuid.NewString()
				key := "refresh_token_" + uuid.NewString()
				id := uuid.NewString()
				require.NoError(t, p.AddSessionToken(ctx, &schemas.SessionToken{ID: id, Key: id, UserID: userID, KeyName: key, Token: "x", ExpiresAt: time.Now().Add(time.Hour).Unix(), CreatedAt: time.Now().Unix(), UpdatedAt: time.Now().Unix()}))
				stateKey := "single-use-state-" + uuid.NewString()
				sid := uuid.NewString()
				require.NoError(t, p.AddOAuthState(ctx, &schemas.OAuthState{ID: sid, Key: sid, StateKey: stateKey, State: "s", CreatedAt: time.Now().Unix(), UpdatedAt: time.Now().Unix()}))

				var mu sync.Mutex
				tokWins, stateWins := 0, 0
				var wg sync.WaitGroup
				start := make(chan struct{})
				for i := 0; i < racers; i++ {
					wg.Add(2)
					go func() {
						defer wg.Done()
						<-start
						ok, err := p.DeleteSessionTokenByUserIDAndKey(ctx, userID, key)
						if err == nil && ok {
							mu.Lock()
							tokWins++
							mu.Unlock()
						}
					}()
					go func() {
						defer wg.Done()
						<-start
						ok, err := p.DeleteOAuthStateByKey(ctx, stateKey)
						if err == nil && ok {
							mu.Lock()
							stateWins++
							mu.Unlock()
						}
					}()
				}
				close(start)
				wg.Wait()
				if tokWins != 1 || stateWins != 1 {
					t.Errorf("%s round %d: session-token claim winners=%d, oauth-state claim winners=%d (want exactly 1 each)", dbType, r, tokWins, stateWins)
				}
			}
		})
	}
}
