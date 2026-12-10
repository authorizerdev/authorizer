package integration_tests

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// scimSSOJITFixture is an org with an OIDC SSO connection and a SCIM endpoint,
// in an org with no verified domain.
type scimSSOJITFixture struct {
	ts     *testSetup
	r      *gin.Engine
	idp    *mockOIDCIdP
	orgID  string
	slug   string
	base   string
	token  string
	ctx    context.Context
	req    *http.Request
	domain string
}

func newSCIMSSOJITFixture(t *testing.T, ts *testSetup) *scimSSOJITFixture {
	t.Helper()
	f := &scimSSOJITFixture{ts: ts, r: orgSSORouter(ts), idp: newMockOIDCIdP(t), domain: "tenant-o.example"}
	f.base = bootSCIMServer(t, ts)
	f.orgID, f.slug = orgWithOIDC(t, ts, f.idp)
	f.req, f.ctx = createContext(ts)
	setAdminCookie(t, ts)
	ep, err := ts.GraphQLProvider.CreateScimEndpoint(f.ctx, &model.CreateScimEndpointRequest{OrgID: f.orgID})
	require.NoError(t, err)
	f.token = ep.Token
	clearCookies(ts)
	return f
}

// jit signs a new principal in through the org's SSO and returns the
// provisioned user id and the browser session cookie.
func (f *scimSSOJITFixture) jit(t *testing.T) (string, string) {
	t.Helper()
	email := "jit_" + uuid.NewString()[:8] + "@" + f.domain
	f.idp.setPrincipal("jit-"+uuid.NewString(), email)
	state, lw := oidcLoginStart(t, f.r, f.idp, f.slug)
	w := oidcCallback(f.r, f.slug, state, browserCookies(lw))
	require.Equal(t, http.StatusFound, w.Code, w.Body.String())
	u, err := f.ts.StorageProvider.GetUserByEmail(f.ctx, email)
	require.NoError(t, err)
	return u.ID, appSessionCookie(w)
}

func (f *scimSSOJITFixture) patch(t *testing.T, uid, path string, value any) (*http.Response, map[string]any) {
	t.Helper()
	return scimDo(t, f.base, http.MethodPatch, "/scim/v2/Users/"+uid, f.token, map[string]any{
		"schemas":    []string{"urn:ietf:params:scim:api:messages:2.0:PatchOp"},
		"Operations": []map[string]any{{"op": "replace", "path": path, "value": value}},
	})
}

// sessionAlive reports whether the browser session cookie still yields a
// token, and whether that token is still accepted by profile. The session
// query rotates the cookie, so the replacement is returned for a later call.
func (f *scimSSOJITFixture) sessionAlive(t *testing.T, sessCookie string) (bool, string) {
	t.Helper()
	req := f.ts.GinContext.Request
	defer func() {
		clearCookies(f.ts)
		req.Header.Del("Authorization")
	}()
	req.Header.Set("Cookie", constants.AppCookieName+"_session="+sessCookie)
	sess, err := f.ts.GraphQLProvider.Session(f.ctx, &model.SessionQueryRequest{})
	if err != nil || sess == nil || sess.AccessToken == nil {
		return false, ""
	}
	next := latestAppSessionCookie(f.ts)
	clearCookies(f.ts)
	req.Header.Set("Authorization", "Bearer "+*sess.AccessToken)
	p, err := f.ts.GraphQLProvider.Profile(f.ctx)
	return err == nil && p != nil, next
}

func scimSSOJITConfig() *config.Config {
	cfg := getTestConfig()
	cfg.Env = constants.E2EEnv
	return cfg
}

// An account that exists only through this org's SSO is the org's to offboard
// and to re-address, even when the org has no verified domain.
func TestSCIMManagesOrgSSOOnlyAccount(t *testing.T) {
	ts := initTestSetup(t, scimSSOJITConfig())
	f := newSCIMSSOJITFixture(t, ts)

	t.Run("deprovision_deactivates_and_revokes", func(t *testing.T) {
		uid, sess := f.jit(t)
		alive, sess := f.sessionAlive(t, sess)
		require.True(t, alive, "precondition: SSO session works")
		resp, body := f.patch(t, uid, "active", false)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		require.Equal(t, false, body["active"])
		u, err := ts.StorageProvider.GetUserByID(f.ctx, uid)
		require.NoError(t, err)
		require.False(t, u.IsActive)
		require.NotNil(t, u.RevokedTimestamp)
		alive, _ = f.sessionAlive(t, sess)
		require.False(t, alive, "session must not survive deprovision")

		// Reprovision lifts what this org's deprovision did.
		resp, body = f.patch(t, uid, "active", true)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		u, err = ts.StorageProvider.GetUserByID(f.ctx, uid)
		require.NoError(t, err)
		require.True(t, u.IsActive)
		require.Nil(t, u.RevokedTimestamp)
	})

	t.Run("delete_deactivates_and_revokes", func(t *testing.T) {
		uid, sess := f.jit(t)
		resp, _ := scimDo(t, f.base, http.MethodDelete, "/scim/v2/Users/"+uid, f.token, nil)
		require.Equal(t, http.StatusNoContent, resp.StatusCode)
		u, err := ts.StorageProvider.GetUserByID(f.ctx, uid)
		require.NoError(t, err)
		require.False(t, u.IsActive)
		require.NotNil(t, u.RevokedTimestamp)
		alive, _ := f.sessionAlive(t, sess)
		require.False(t, alive)
	})

	t.Run("email_change_allowed", func(t *testing.T) {
		uid, _ := f.jit(t)
		newEmail := "renamed_" + uuid.NewString()[:8] + "@" + f.domain
		resp, body := f.patch(t, uid, "userName", newEmail)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		u, err := ts.StorageProvider.GetUserByID(f.ctx, uid)
		require.NoError(t, err)
		require.Equal(t, newEmail, *u.Email)
	})

	t.Run("phone_change_allowed", func(t *testing.T) {
		uid, _ := f.jit(t)
		phone := fmt.Sprintf("+1415%07d", time.Now().UnixNano()%10000000)
		resp, body := f.patch(t, uid, "phoneNumbers", []map[string]any{{"value": phone, "primary": true}})
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		u, err := ts.StorageProvider.GetUserByID(f.ctx, uid)
		require.NoError(t, err)
		require.Equal(t, phone, *u.PhoneNumber)
	})
}

// The SSO-only rule must not reach accounts the org does not solely control.
func TestSCIMLeavesSharedSSOAccountAlone(t *testing.T) {
	ts := initTestSetup(t, scimSSOJITConfig())
	f := newSCIMSSOJITFixture(t, ts)

	// assertProtected: deprovision ends only the membership; the global
	// account, its session and its email stay as they are.
	assertProtected := func(t *testing.T, uid, sess string) {
		t.Helper()
		resp, body := f.patch(t, uid, "userName", "moved_"+uuid.NewString()[:8]+"@"+f.domain)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, body)
		require.Equal(t, "mutability", body["scimType"])

		resp, body = f.patch(t, uid, "active", false)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		require.Equal(t, false, body["active"])
		u, err := ts.StorageProvider.GetUserByID(f.ctx, uid)
		require.NoError(t, err)
		require.True(t, u.IsActive, "global account must stay active")
		require.Nil(t, u.RevokedTimestamp)
		m, err := ts.StorageProvider.GetOrgMembership(f.ctx, f.orgID, uid)
		require.NoError(t, err)
		require.False(t, m.Active(), "membership must be ended")
		if sess != "" {
			alive, _ := f.sessionAlive(t, sess)
			require.True(t, alive, "sessions must survive")
		}
	}

	t.Run("also_has_password", func(t *testing.T) {
		uid, sess := f.jit(t)
		u, err := ts.StorageProvider.GetUserByID(f.ctx, uid)
		require.NoError(t, err)
		u.SignupMethods = constants.AuthRecipeMethodSSO + "," + constants.AuthRecipeMethodBasicAuth
		_, err = ts.StorageProvider.UpdateUser(f.ctx, u)
		require.NoError(t, err)
		assertProtected(t, uid, sess)
	})

	t.Run("member_of_another_org", func(t *testing.T) {
		uid, sess := f.jit(t)
		setAdminCookie(t, ts)
		other, err := ts.GraphQLProvider.CreateOrganization(f.ctx, &model.CreateOrganizationRequest{Name: "other-" + uuid.NewString()[:8]})
		require.NoError(t, err)
		clearCookies(ts)
		_, err = ts.StorageProvider.AddOrgMembership(f.ctx, &schemas.OrgMembership{OrgID: other.ID, UserID: uid})
		require.NoError(t, err)
		assertProtected(t, uid, sess)
	})

	t.Run("federated_identity_only_at_another_org", func(t *testing.T) {
		// JIT-provisioned by a DIFFERENT org's SSO, then (somehow) a member of
		// this org only.
		otherIdP := newMockOIDCIdP(t)
		otherOrgID, otherSlug := orgWithOIDC(t, ts, otherIdP)
		f.req, f.ctx = createContext(ts) // orgWithOIDC replaced the shared request
		email := "foreign_" + uuid.NewString()[:8] + "@" + f.domain
		otherIdP.setPrincipal("foreign-"+uuid.NewString(), email)
		state, lw := oidcLoginStart(t, f.r, otherIdP, otherSlug)
		w := oidcCallback(f.r, otherSlug, state, browserCookies(lw))
		require.Equal(t, http.StatusFound, w.Code, w.Body.String())
		u, err := ts.StorageProvider.GetUserByEmail(f.ctx, email)
		require.NoError(t, err)
		m, err := ts.StorageProvider.GetOrgMembership(f.ctx, otherOrgID, u.ID)
		require.NoError(t, err)
		require.NoError(t, ts.StorageProvider.DeleteOrgMembership(f.ctx, m))
		_, err = ts.StorageProvider.AddOrgMembership(f.ctx, &schemas.OrgMembership{OrgID: f.orgID, UserID: u.ID})
		require.NoError(t, err)
		alive, sess := f.sessionAlive(t, appSessionCookie(w))
		require.True(t, alive, "precondition")
		assertProtected(t, u.ID, sess)
	})
}
