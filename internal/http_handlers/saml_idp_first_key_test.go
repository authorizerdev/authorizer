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

// panickingKeyStore has no SAML keys and panics when one is added, as a
// driver can on a nil handle after a transient error.
type panickingKeyStore struct{ storage.Provider }

func (panickingKeyStore) ListSAMLIDPKeys(context.Context, string) ([]*schemas.SAMLIDPKey, error) {
	return nil, nil
}

func (panickingKeyStore) AddSAMLIDPKey(context.Context, *schemas.SAMLIDPKey) (*schemas.SAMLIDPKey, error) {
	panic("storage driver bug")
}

// A panic during the shared first-key creation becomes an error for the
// request. singleflight re-raises a panic it cannot hand to a DoChan waiter in
// a fresh goroutine, where nothing can recover it and the process dies.
func TestFirstSAMLKeyCreationPanicIsAnError(t *testing.T) {
	logger := zerolog.Nop()
	h := &httpProvider{
		Config:       &config.Config{ClientSecret: "test-client-secret"},
		Dependencies: Dependencies{Log: &logger, StorageProvider: panickingKeyStore{}},
	}
	key, err := h.getOrCreateCurrentSAMLKey(context.Background(), "org-"+uuid.NewString(), "slug")
	require.Error(t, err)
	assert.Nil(t, key)
}

// The shared creation runs without the request's cancellation, so it has its
// own deadline: a hung store must not keep the org's creation slot forever.
func TestFirstSAMLKeyCreationHasADeadline(t *testing.T) {
	prev := samlFirstKeyTimeout
	samlFirstKeyTimeout = 100 * time.Millisecond
	defer func() { samlFirstKeyTimeout = prev }()

	logger := zerolog.Nop()
	store := &ctxBlockingKeyStore{}
	h := &httpProvider{
		Config:       &config.Config{ClientSecret: "test-client-secret"},
		Dependencies: Dependencies{Log: &logger, StorageProvider: store},
	}
	done := make(chan error, 1)
	go func() {
		_, err := h.getOrCreateCurrentSAMLKey(context.Background(), "org-"+uuid.NewString(), "slug")
		done <- err
	}()
	select {
	case err := <-done:
		assert.True(t, errors.Is(err, context.DeadlineExceeded), "got %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("first-key creation never gave up on a hung store")
	}
}

// ctxBlockingKeyStore has no SAML keys and blocks AddSAMLIDPKey until its
// context ends, like a database call against a hung server.
type ctxBlockingKeyStore struct{ storage.Provider }

func (*ctxBlockingKeyStore) ListSAMLIDPKeys(context.Context, string) ([]*schemas.SAMLIDPKey, error) {
	return nil, nil
}

func (*ctxBlockingKeyStore) AddSAMLIDPKey(ctx context.Context, _ *schemas.SAMLIDPKey) (*schemas.SAMLIDPKey, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// listKeysStore returns a fixed list of SAML keys.
type listKeysStore struct {
	storage.Provider
	keys []*schemas.SAMLIDPKey
}

func (s listKeysStore) ListSAMLIDPKeys(context.Context, string) ([]*schemas.SAMLIDPKey, error) {
	return s.keys, nil
}

// Two "current" keys created in the same second (two replicas racing) tie on
// CreatedAt. The signing key and the first cert in metadata must still be the
// same key, whatever order storage lists them in.
func TestTiedCurrentSAMLKeysSignAndPublishTheSameKey(t *testing.T) {
	a := &schemas.SAMLIDPKey{ID: "aaaa", Status: schemas.SAMLIDPKeyStatusCurrent, CreatedAt: 100}
	b := &schemas.SAMLIDPKey{ID: "bbbb", Status: schemas.SAMLIDPKeyStatusCurrent, CreatedAt: 100}
	old := &schemas.SAMLIDPKey{ID: "zzzz", Status: schemas.SAMLIDPKeyStatusCurrent, CreatedAt: 50}
	logger := zerolog.Nop()
	for _, order := range [][]*schemas.SAMLIDPKey{{a, b, old}, {b, a, old}, {old, a, b}, {old, b, a}} {
		h := &httpProvider{Dependencies: Dependencies{Log: &logger, StorageProvider: listKeysStore{keys: order}}}
		signing, err := h.currentSAMLKey(context.Background(), "org")
		require.NoError(t, err)
		published := publishedSAMLKeys(order)
		require.Len(t, published, 3)
		assert.Equal(t, "bbbb", signing.ID, "order %s,%s,%s", order[0].ID, order[1].ID, order[2].ID)
		assert.Equal(t, signing.ID, published[0].ID, "metadata lists the signing key first")
	}
}
