package http_handlers

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// recordingStore records the memory-store operations cibaUserCanBeAsked makes.
type recordingStore struct {
	memory_store.Provider
	mu    sync.Mutex
	ops   []string
	cache map[string]string
	count map[string]int64
}

func (r *recordingStore) GetCache(key string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ops = append(r.ops, "GetCache")
	return r.cache[key], nil
}

func (r *recordingStore) IncrementCache(key string, _ int64) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ops = append(r.ops, "IncrementCache")
	r.count[key]++
	return r.count[key], nil
}

// recordingStorage records the storage operations and serves one user and,
// optionally, one membership.
type recordingStorage struct {
	storage.Provider
	ops        *[]string
	user       *schemas.User
	membership *schemas.OrgMembership
}

func (s recordingStorage) GetUserByID(_ context.Context, id string) (*schemas.User, error) {
	*s.ops = append(*s.ops, "GetUserByID")
	if s.user != nil && s.user.ID == id {
		return s.user, nil
	}
	return nil, gorm.ErrRecordNotFound
}

func (s recordingStorage) GetOrgMembership(_ context.Context, orgID, userID string) (*schemas.OrgMembership, error) {
	*s.ops = append(*s.ops, "GetOrgMembership")
	if s.membership != nil && s.membership.OrgID == orgID && s.membership.UserID == userID {
		return s.membership, nil
	}
	return nil, gorm.ErrRecordNotFound
}

// TestCIBAUserCanBeAskedStorageParity is the deterministic form of the
// spec's timing probe: whether a request will reach the user or not, it must
// make exactly the same storage and memory-store calls, in the same order. A
// timing test cannot see an extra round trip behind a bcrypt-dominated
// request, and on the database memory store one IncrementCache is several
// statements while one GetCache is one.
func TestCIBAUserCanBeAskedStorageParity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const realID = "11111111-1111-1111-1111-111111111111"
	revoked := int64(1)
	org := "org-1"

	type scenario struct {
		name       string
		userID     string
		user       *schemas.User
		member     bool
		orgClient  bool
		blocked    string // "", "1h" or "24h"
		priorCalls int    // earlier requests from this client for this user
		wantUser   bool
	}
	scenarios := []scenario{
		{name: "deliverable", userID: realID, user: &schemas.User{ID: realID}, wantUser: true},
		{name: "unknown user", userID: "22222222-2222-2222-2222-222222222222"},
		{name: "revoked user", userID: realID, user: &schemas.User{ID: realID, RevokedTimestamp: &revoked}},
		{name: "blocked 1h", userID: realID, user: &schemas.User{ID: realID}, blocked: "1h"},
		{name: "blocked 24h", userID: realID, user: &schemas.User{ID: realID}, blocked: "24h"},
		{name: "over the per-client cap", userID: realID, user: &schemas.User{ID: realID}, priorCalls: 3},
		{name: "org: member", userID: realID, user: &schemas.User{ID: realID}, orgClient: true, member: true, wantUser: true},
		{name: "org: not a member", userID: realID, user: &schemas.User{ID: realID}, orgClient: true},
		{name: "org: unknown user", userID: "33333333-3333-3333-3333-333333333333", orgClient: true},
	}

	run := func(sc scenario) (bool, []string) {
		log := zerolog.Nop()
		mem := &recordingStore{cache: map[string]string{}, count: map[string]int64{}}
		var storageOps []string
		st := recordingStorage{ops: &storageOps, user: sc.user}
		if sc.member {
			st.membership = &schemas.OrgMembership{OrgID: org, UserID: sc.userID}
		}
		client := &schemas.Client{ClientID: "agent"}
		if sc.orgClient {
			client.OrgID = &org
		}
		hash := cibaHash(sc.userID)
		switch sc.blocked {
		case "1h":
			mem.cache[cibaBlockKey("agent", hash)] = "1"
		case "24h":
			mem.cache[cibaStrongBlockKey("agent", hash)] = "1"
		}
		h := &httpProvider{
			Config: &config.Config{CIBARequestTTL: 300, CIBAMaxRequestsPerUser: 3, CIBAMaxRequestsPerUserTotal: 10},
			Dependencies: Dependencies{
				Log: &log, MemoryStoreProvider: mem, StorageProvider: st,
			},
		}
		gc, _ := gin.CreateTestContext(nil)
		for i := 0; i < sc.priorCalls; i++ {
			_, err := h.cibaUserCanBeAsked(gc, client, sc.userID)
			require.NoError(t, err)
		}
		mem.ops, storageOps = nil, nil
		u, err := h.cibaUserCanBeAsked(gc, client, sc.userID)
		require.NoError(t, err)
		return u != nil, append(append([]string{}, mem.ops...), storageOps...)
	}

	_, plainOps := run(scenarios[0])
	_, orgOps := run(scenarios[6])
	for _, sc := range scenarios {
		got, ops := run(sc)
		assert.Equal(t, sc.wantUser, got, sc.name)
		want := plainOps
		if sc.orgClient {
			want = orgOps
		}
		assert.Equal(t, want, ops, "%s: storage calls must not depend on the outcome", sc.name)
	}
	assert.Equal(t, []string{"GetCache", "GetCache", "IncrementCache", "IncrementCache", "GetUserByID"}, plainOps)
}

func TestCIBALoginURLCarriesMFAGate(t *testing.T) {
	got := cibaLoginURLWith("https://auth.example.com", "abc", url.Values{
		"mfa_required": {"1"}, "mfa_methods": {"totp"}, "mfa_gate": {"verify"}, "evil": {"x"},
	})
	u, err := url.Parse(got)
	require.NoError(t, err)
	assert.Equal(t, "/app", u.Path)
	q := u.Query()
	assert.Equal(t, "https://auth.example.com/oauth/bc-approve?id=abc", q.Get("redirect_uri"))
	assert.Equal(t, "1", q.Get("mfa_required"))
	assert.Equal(t, "totp", q.Get("mfa_methods"))
	assert.Equal(t, "verify", q.Get("mfa_gate"))
	assert.Empty(t, q.Get("evil"), "only the MFA-gate parameters are carried")
	assert.False(t, strings.Contains(cibaLoginURL("https://a", "x"), "mfa_"))
}
