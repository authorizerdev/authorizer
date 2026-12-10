package token

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// clientRegistry is a storage.Provider that answers only GetClientByClientID,
// from a map, and counts the calls. down makes every call fail.
type clientRegistry struct {
	storage.Provider
	clients map[string]*schemas.Client
	down    atomic.Bool
	lookups atomic.Int64
}

func (r *clientRegistry) GetClientByClientID(_ context.Context, id string) (*schemas.Client, error) {
	r.lookups.Add(1)
	if r.down.Load() {
		return nil, errors.New("database unreachable")
	}
	// (nil, nil) for an absent row: GetClientByClientID's documented contract.
	return r.clients[id], nil
}

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func newAudienceProvider(t *testing.T) (*provider, *clientRegistry, *fakeClock) {
	t.Helper()
	logger := zerolog.Nop()
	reg := &clientRegistry{clients: map[string]*schemas.Client{
		"admin-app":   {ClientID: "admin-app", Kind: constants.ClientKindInteractive},
		"machine":     {ClientID: "machine", Kind: constants.ClientKindServiceAccount},
		"legacy":      {ClientID: "legacy", Kind: ""},
		"self-signed": {ClientID: "self-signed", Kind: constants.ClientKindDynamic},
	}}
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	p := &provider{
		config:       &config.Config{ClientID: "deployment-client"},
		dependencies: &Dependencies{Log: &logger, StorageProvider: reg},
	}
	p.clientKinds.now = clock.now
	return p, reg, clock
}

func TestFirstPartyAudienceDeploymentClientNeedsNoLookup(t *testing.T) {
	p, reg, _ := newAudienceProvider(t)
	reg.down.Store(true)
	for i := 0; i < 3; i++ {
		assert.NoError(t, p.firstPartyAudienceOK(nil, "deployment-client"))
	}
	assert.Zero(t, reg.lookups.Load(), "the deployment client (and client_credentials tokens, whose audience it is) is never looked up")
}

func TestFirstPartyAudienceVerdicts(t *testing.T) {
	p, _, _ := newAudienceProvider(t)
	assert.NoError(t, p.firstPartyAudienceOK(nil, "admin-app"))
	assert.NoError(t, p.firstPartyAudienceOK(nil, "machine"))
	assert.NoError(t, p.firstPartyAudienceOK(nil, "legacy"))
	for _, aud := range []string{"self-signed", "never-registered", "https://app.example.com/client.json"} {
		err := p.firstPartyAudienceOK(nil, aud)
		require.Error(t, err, aud)
		assert.NotErrorIs(t, err, ErrTemporarilyUnavailable, aud)
	}
}

// A storage failure is refused (never accepted) but reported as unavailable,
// not as an auth failure, and is not remembered: the next request retries.
func TestFirstPartyAudienceStorageErrorIsUnavailable(t *testing.T) {
	p, reg, _ := newAudienceProvider(t)
	reg.down.Store(true)

	err := p.firstPartyAudienceOK(nil, "admin-app")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrTemporarilyUnavailable)

	err = p.firstPartyAudienceOK(nil, "self-signed")
	require.Error(t, err, "an unverifiable audience is never accepted")
	assert.ErrorIs(t, err, ErrTemporarilyUnavailable)

	reg.down.Store(false)
	before := reg.lookups.Load()
	assert.NoError(t, p.firstPartyAudienceOK(nil, "admin-app"))
	assert.Equal(t, before+1, reg.lookups.Load(), "a failed lookup is not cached")
}

func TestFirstPartyAudienceLookupIsCached(t *testing.T) {
	p, reg, clock := newAudienceProvider(t)

	for i := 0; i < 5; i++ {
		require.NoError(t, p.firstPartyAudienceOK(nil, "admin-app"))
		require.Error(t, p.firstPartyAudienceOK(nil, "self-signed"))
		require.Error(t, p.firstPartyAudienceOK(nil, "never-registered"))
	}
	assert.Equal(t, int64(3), reg.lookups.Load(), "one lookup per audience within the TTL, refusals included")

	// A cached answer also rides out a storage outage until it expires.
	reg.down.Store(true)
	assert.NoError(t, p.firstPartyAudienceOK(nil, "admin-app"))
	assert.Error(t, p.firstPartyAudienceOK(nil, "self-signed"))

	clock.t = clock.t.Add(clientKindCacheTTL)
	assert.ErrorIs(t, p.firstPartyAudienceOK(nil, "admin-app"), ErrTemporarilyUnavailable, "expired entries are looked up again")
}

// A deleted client's tokens are accepted for at most clientKindCacheTTL after
// the delete, then refused.
func TestFirstPartyAudienceDeletedClientRefusedAfterTTL(t *testing.T) {
	p, reg, clock := newAudienceProvider(t)
	require.NoError(t, p.firstPartyAudienceOK(nil, "admin-app"))

	delete(reg.clients, "admin-app")
	clock.t = clock.t.Add(clientKindCacheTTL - time.Second)
	assert.NoError(t, p.firstPartyAudienceOK(nil, "admin-app"), "still inside the documented staleness window")

	clock.t = clock.t.Add(time.Second)
	err := p.firstPartyAudienceOK(nil, "admin-app")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrTemporarilyUnavailable)
}

func TestClientKindCacheIsBounded(t *testing.T) {
	var c clientKindCache
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	c.now = clock.now
	for i := 0; i < 3*clientKindCacheMaxEntries; i++ {
		c.put(fmt.Sprintf("client-%d", i), true, constants.ClientKindInteractive)
		require.LessOrEqual(t, len(c.m), clientKindCacheMaxEntries)
	}
	// The most recent entry survives a reset.
	e, ok := c.get(fmt.Sprintf("client-%d", 3*clientKindCacheMaxEntries-1))
	assert.True(t, ok)
	assert.True(t, e.exists)

	// Expired entries are swept before a reset is needed.
	clock.t = clock.t.Add(clientKindCacheTTL)
	c.put("fresh", false, "")
	assert.Len(t, c.m, 1)
}
