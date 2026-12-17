package integration_tests

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/authorization/engine"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
)

// flakyDeleteEngine fails the next failDeletes DeleteTuples calls, as an FGA
// datastore does during a brief outage. It also counts reads of the whole
// store (no user or object filter).
type flakyDeleteEngine struct {
	engine.AuthorizationEngine
	failDeletes atomic.Int32
	fullScans   atomic.Int32
	// beforeRevoke, when set, runs once before the next delete.
	beforeRevoke func()
	// onFullScan, when set, runs on each read of the whole store.
	onFullScan func()
}

func (e *flakyDeleteEngine) ReadTuples(ctx context.Context, filter engine.ReadTuplesFilter) (*engine.ReadTuplesResult, error) {
	if filter.User == "" && filter.Object == "" {
		e.fullScans.Add(1)
		if e.onFullScan != nil {
			e.onFullScan()
		}
	}
	return e.AuthorizationEngine.ReadTuples(ctx, filter)
}

// beforeDelete runs the one-shot hook, then fails if a failure is pending.
func (e *flakyDeleteEngine) beforeDelete() error {
	if hook := e.beforeRevoke; hook != nil {
		e.beforeRevoke = nil
		hook()
	}
	if e.failDeletes.Add(-1) >= 0 {
		return errors.New("fga datastore unavailable")
	}
	return nil
}

func (e *flakyDeleteEngine) DeleteTuples(ctx context.Context, tuples []engine.TupleKey) error {
	if err := e.beforeDelete(); err != nil {
		return err
	}
	return e.AuthorizationEngine.DeleteTuples(ctx, tuples)
}

func (e *flakyDeleteEngine) DeleteTuplesIfPresent(ctx context.Context, tuples []engine.TupleKey) error {
	if err := e.beforeDelete(); err != nil {
		return err
	}
	return e.AuthorizationEngine.DeleteTuplesIfPresent(ctx, tuples)
}

// removeMemberHarness boots an FGA-enabled server whose engine can be made to
// fail, with an org, an org admin and a member.
type removeMemberHarness struct {
	t         *testing.T
	ts        *testSetup
	eng       engine.AuthorizationEngine
	flaky     *flakyDeleteEngine
	ctx       context.Context
	orgID     string
	memberID  string
	memberTok string
	adminTok  string
}

// newRemoveMemberHarness makes the member an org admin too when memberRoles
// says so.
func newRemoveMemberHarness(t *testing.T, memberRoles ...string) *removeMemberHarness {
	h := &removeMemberHarness{t: t}
	h.ts, h.eng = initFGATestSetupWrapped(t, getTestConfig(), func(e engine.AuthorizationEngine) engine.AuthorizationEngine {
		h.flaky = &flakyDeleteEngine{AuthorizationEngine: e}
		return h.flaky
	})
	_, err := h.eng.WriteModel(context.Background(), removeMemberFGAModel)
	require.NoError(t, err)
	_, h.ctx = createContext(h.ts)

	signup := func() (string, string) {
		clearCookies(h.ts)
		h.ts.GinContext.Request.Header.Del("Authorization")
		email := "rmr_" + uuid.NewString() + "@authorizer.test"
		pw := "Password@123"
		res, err := h.ts.GraphQLProvider.SignUp(h.ctx, &model.SignUpRequest{Email: &email, Password: pw, ConfirmPassword: pw})
		require.NoError(t, err)
		return res.User.ID, *res.AccessToken
	}
	clearCookies(h.ts)
	h.ts.GinContext.Request.Header.Del("Authorization")
	setAdminCookie(t, h.ts)
	org, err := h.ts.GraphQLProvider.CreateOrganization(h.ctx, &model.CreateOrganizationRequest{Name: "rmr-" + uuid.NewString()})
	require.NoError(t, err)
	h.orgID = org.ID

	adminID, adminTok := signup()
	memberID, memberTok := signup()
	h.memberID, h.memberTok, h.adminTok = memberID, memberTok, adminTok
	for _, m := range []struct {
		id    string
		roles []string
	}{{adminID, []string{constants.OrgRoleAdmin}}, {memberID, memberRoles}} {
		clearCookies(h.ts)
		h.ts.GinContext.Request.Header.Del("Authorization")
		setAdminCookie(t, h.ts)
		_, err := h.ts.GraphQLProvider.AddOrgMember(h.ctx, &model.AddOrgMemberRequest{OrgID: h.orgID, UserID: m.id, Roles: m.roles})
		require.NoError(t, err)
	}
	return h
}

// grant gives the member viewer on n org documents, in writes OpenFGA accepts.
func (h *removeMemberHarness) grant(n int) []string {
	docs := make([]string, n)
	var batch []engine.TupleKey
	for i := range docs {
		docs[i] = fmt.Sprintf("document:%s/d%d", h.orgID, i)
		batch = append(batch, engine.TupleKey{User: "user:" + h.memberID, Relation: "viewer", Object: docs[i]})
		if len(batch) == engine.MaxTuplesPerWrite || i == n-1 {
			require.NoError(h.t, h.eng.WriteTuples(h.ctx, batch))
			batch = nil
		}
	}
	return docs
}

func (h *removeMemberHarness) remove() error {
	clearCookies(h.ts)
	h.ts.GinContext.Request.Header.Set("Authorization", "Bearer "+h.adminTok)
	_, err := h.ts.GraphQLProvider.RemoveOrgMember(h.ctx, &model.RemoveOrgMemberRequest{OrgID: h.orgID, UserID: h.memberID})
	return err
}

func (h *removeMemberHarness) canView(doc string) bool {
	ok, err := h.eng.Check(h.ctx, "user:"+h.memberID, "viewer", doc)
	require.NoError(h.t, err)
	return ok
}

// TestRemoveOrgMemberRetryAfterFailedPurge: when revoking the member's FGA
// grants fails, the member already holds no org authority (the membership is
// deprovisioned first), and retrying the removal finishes the job. Removing the
// membership first left a retry stuck at "membership not found" with the grants
// still live; keeping it active until the purge succeeded let an FGA outage
// keep a removed org admin in charge.
func TestRemoveOrgMemberRetryAfterFailedPurge(t *testing.T) {
	h := newRemoveMemberHarness(t, constants.OrgRoleAdmin)
	docs := h.grant(3)

	asMember := func() error {
		clearCookies(h.ts)
		h.ts.GinContext.Request.Header.Set("Authorization", "Bearer "+h.memberTok)
		_, err := h.ts.GraphQLProvider.OrgMembers(h.ctx, &model.ListOrgMembersRequest{OrgID: h.orgID})
		return err
	}
	require.NoError(t, asMember(), "precondition: the member is an org admin")

	h.flaky.failDeletes.Store(1)
	require.Error(t, h.remove(), "a failed revocation must be reported")
	m, err := h.ts.StorageProvider.GetOrgMembership(h.ctx, h.orgID, h.memberID)
	require.NoError(t, err, "the membership is kept, so the removal can be retried")
	assert.False(t, m.Active(), "but deprovisioned at once")
	assert.Error(t, asMember(), "a removed org admin must lose org-admin authority even while the purge fails")

	require.NoError(t, h.remove(), "the retry must succeed")
	_, err = h.ts.StorageProvider.GetOrgMembership(h.ctx, h.orgID, h.memberID)
	require.Error(t, err, "membership removed")
	for _, d := range docs {
		assert.False(t, h.canView(d), "grant on %s must be revoked", d)
	}
}

// TestRemoveOrgMemberRevokesMoreGrantsThanOneWrite: a member holding more org
// grants than one OpenFGA write accepts (MaxTuplesPerWrite) loses all of them.
// One delete of every grant was refused whole, so such a member could never be
// removed.
func TestRemoveOrgMemberRevokesMoreGrantsThanOneWrite(t *testing.T) {
	h := newRemoveMemberHarness(t)
	docs := h.grant(engine.MaxTuplesPerWrite + 50)

	require.NoError(t, h.remove())
	for _, d := range docs {
		require.False(t, h.canView(d), "grant on %s must be revoked", d)
	}
}

// TestDeleteUserRevokesMoreGrantsThanOneWrite: deleting a user who holds more
// grants than one OpenFGA write accepts leaves none behind. The purge is
// best-effort (only logged), so a refused single delete left every grant in
// place without any error.
func TestDeleteUserRevokesMoreGrantsThanOneWrite(t *testing.T) {
	h := newRemoveMemberHarness(t)
	docs := h.grant(engine.MaxTuplesPerWrite + 50)

	clearCookies(h.ts)
	h.ts.GinContext.Request.Header.Del("Authorization")
	setAdminCookie(t, h.ts)
	_, err := h.ts.GraphQLProvider.DeleteUser(h.ctx, &model.DeleteUserRequest{ID: h.memberID})
	require.NoError(t, err)
	for _, d := range docs {
		require.False(t, h.canView(d), "grant on %s must be revoked", d)
	}
}
