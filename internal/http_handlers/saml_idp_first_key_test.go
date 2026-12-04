package http_handlers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// blockingKeyStore has no SAML keys and blocks AddSAMLIDPKey until released.
type blockingKeyStore struct {
	storage.Provider
	release chan struct{}
}

func (s *blockingKeyStore) ListSAMLIDPKeys(context.Context, string) ([]*schemas.SAMLIDPKey, error) {
	return nil, nil
}

func (s *blockingKeyStore) AddSAMLIDPKey(_ context.Context, k *schemas.SAMLIDPKey) (*schemas.SAMLIDPKey, error) {
	<-s.release
	k.ID = uuid.NewString()
	return k, nil
}

// A request waiting on another request's first-key creation stops waiting
// when its own context is cancelled, while the shared creation carries on.
func TestFirstSAMLKeyWaiterHonoursItsOwnCancellation(t *testing.T) {
	logger := zerolog.Nop()
	store := &blockingKeyStore{release: make(chan struct{})}
	h := &httpProvider{
		Config:       &config.Config{ClientSecret: "test-client-secret"},
		Dependencies: Dependencies{Log: &logger, StorageProvider: store},
	}
	orgID := "org-" + uuid.NewString()

	leader := make(chan error, 1)
	go func() {
		_, err := h.getOrCreateCurrentSAMLKey(context.Background(), orgID, "slug")
		leader <- err
	}()
	time.Sleep(50 * time.Millisecond) // let the leader start the shared creation

	ctx, cancel := context.WithCancel(context.Background())
	waiter := make(chan error, 1)
	go func() {
		_, err := h.getOrCreateCurrentSAMLKey(ctx, orgID, "slug")
		waiter <- err
	}()
	cancel()
	select {
	case err := <-waiter:
		assert.True(t, errors.Is(err, context.Canceled), "got %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("waiter still blocked after its context was cancelled")
	}

	close(store.release)
	select {
	case err := <-leader:
		require.NoError(t, err, "the shared creation completes for the leader")
	case <-time.After(10 * time.Second):
		t.Fatal("leader never finished")
	}
}

// Metadata lists the signing ("current") cert first, whatever order storage
// returns keys in; service providers that take one cert take the first.
func TestPublishedSAMLKeysListsCurrentFirst(t *testing.T) {
	keys := []*schemas.SAMLIDPKey{
		{ID: "old", Status: schemas.SAMLIDPKeyStatusActive},
		{ID: "gone", Status: schemas.SAMLIDPKeyStatusRetired},
		{ID: "new", Status: schemas.SAMLIDPKeyStatusCurrent},
		{ID: "older", Status: schemas.SAMLIDPKeyStatusActive},
	}
	var ids []string
	for _, k := range publishedSAMLKeys(keys) {
		ids = append(ids, k.ID)
	}
	assert.Equal(t, []string{"new", "old", "older"}, ids)
}
