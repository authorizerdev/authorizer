package scim

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// orgFakeState is the organization / verified-domain state of a fakeStore. It
// lives beside the fake rather than in it so scim_test.go stays untouched.
type orgFakeState struct {
	disabled map[string]bool   // org ids that read back Enabled=false; any other id is an enabled org
	domains  map[string]string // verified domain -> owning org id
}

var (
	orgFakeMu     sync.Mutex
	orgFakeStates = map[*fakeStore]*orgFakeState{}
)

func orgState(f *fakeStore) *orgFakeState {
	orgFakeMu.Lock()
	defer orgFakeMu.Unlock()
	st, ok := orgFakeStates[f]
	if !ok {
		st = &orgFakeState{disabled: map[string]bool{}, domains: map[string]string{}}
		orgFakeStates[f] = st
	}
	return st
}

func (f *fakeStore) GetOrganizationByID(_ context.Context, id string) (*schemas.Organization, error) {
	return &schemas.Organization{ID: id, Name: id, Enabled: !orgState(f).disabled[id]}, nil
}

// GetOrgDomainByDomain reports an unknown domain with the SQL backend's
// not-found error, the canonical form storage.IsNotFound recognises.
func (f *fakeStore) GetOrgDomainByDomain(_ context.Context, domain string) (*schemas.OrgDomain, error) {
	if orgID, ok := orgState(f).domains[domain]; ok {
		return &schemas.OrgDomain{ID: domain, Domain: domain, OrgID: orgID, VerifiedAt: 1}, nil
	}
	return nil, gorm.ErrRecordNotFound
}

// eventsAudit records every synchronously logged audit event.
type eventsAudit struct {
	audit.Provider
	mu     sync.Mutex
	events []audit.Event
}

func (r *eventsAudit) LogEvent(audit.Event) {}

func (r *eventsAudit) LogEventSync(_ context.Context, e audit.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
	return nil
}

func (r *eventsAudit) actions() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.events))
	for _, e := range r.events {
		out = append(out, e.Action)
	}
	return out
}

// seedMember stores a verified, active user who is a member of orgID only.
func seedMember(store *fakeStore, orgID, id, email, signupMethods string) *schemas.User {
	verified := int64(1)
	u := &schemas.User{ID: id, Email: refs.NewStringRef(email), EmailVerifiedAt: &verified, SignupMethods: signupMethods, IsActive: true}
	store.users[id] = u
	store.memberships[orgID+"|"+id] = true
	return u
}

func patchEmail(email string) UserPatch { return UserPatch{Email: &email} }

func TestAuthenticate_DisabledOrganizationRejected(t *testing.T) {
	p, store, _ := newSvc(t)
	seedEndpoint(t, store, "ep-a", "org-a", "s3cr3t", true)
	ctx := context.Background()

	orgState(store).disabled["org-a"] = true
	_, err := p.Authenticate(ctx, "ep-a.s3cr3t")
	assert.ErrorIs(t, err, ErrUnauthorized, "a disabled org's SCIM token must stop working")

	orgState(store).disabled["org-a"] = false
	org, err := p.Authenticate(ctx, "ep-a.s3cr3t")
	require.NoError(t, err, "re-enabling the org restores its SCIM token")
	assert.Equal(t, "org-a", org)
}

func TestPatchUser_EmailChangeRequiresOrgOwnership(t *testing.T) {
	ctx := context.Background()

	t.Run("account the org did not provision and outside its domains is refused", func(t *testing.T) {
		p, store, mem := newSvc(t)
		seedMember(store, "org-a", "u1", "victim@elsewhere.test", constants.AuthRecipeMethodBasicAuth)
		_, err := p.PatchUser(ctx, "org-a", "u1", patchEmail("attacker@evil.test"))
		assert.ErrorIs(t, err, ErrUnmanagedIdentifier)
		assert.ErrorIs(t, err, ErrSharedIdentifier, "maps to the same 400/mutability response")
		assert.Equal(t, "victim@elsewhere.test", refs.StringValue(store.users["u1"].Email))
		assert.Empty(t, mem.deleted)
	})

	t.Run("phone change on such an account is refused too", func(t *testing.T) {
		p, store, _ := newSvc(t)
		seedMember(store, "org-a", "u1", "victim@elsewhere.test", constants.AuthRecipeMethodBasicAuth)
		phone := "+15550001111"
		_, err := p.PatchUser(ctx, "org-a", "u1", UserPatch{PhoneNumber: &phone})
		assert.ErrorIs(t, err, ErrUnmanagedIdentifier)
		assert.Nil(t, store.users["u1"].PhoneNumber)
	})

	t.Run("case-only change of such an account is still allowed", func(t *testing.T) {
		p, store, _ := newSvc(t)
		seedMember(store, "org-a", "u1", "victim@elsewhere.test", constants.AuthRecipeMethodBasicAuth)
		_, err := p.PatchUser(ctx, "org-a", "u1", patchEmail("VICTIM@elsewhere.test"))
		require.NoError(t, err)
	})

	t.Run("non-identifier attributes of such an account can still be changed", func(t *testing.T) {
		p, store, _ := newSvc(t)
		seedMember(store, "org-a", "u1", "victim@elsewhere.test", constants.AuthRecipeMethodBasicAuth)
		gn := "Renamed"
		_, err := p.PatchUser(ctx, "org-a", "u1", UserPatch{GivenName: &gn})
		require.NoError(t, err)
		assert.Equal(t, "Renamed", refs.StringValue(store.users["u1"].GivenName))
	})

	t.Run("a patched externalId does not confer ownership", func(t *testing.T) {
		p, store, _ := newSvc(t)
		seedMember(store, "org-a", "u1", "victim@elsewhere.test", constants.AuthRecipeMethodBasicAuth)
		ext := "planted"
		_, err := p.PatchUser(ctx, "org-a", "u1", UserPatch{ExternalID: &ext})
		require.NoError(t, err)
		_, err = p.PatchUser(ctx, "org-a", "u1", patchEmail("attacker@evil.test"))
		assert.ErrorIs(t, err, ErrUnmanagedIdentifier)
	})

	t.Run("SCIM-provisioned account: email may change anywhere, verification unchanged, sessions revoked", func(t *testing.T) {
		p, store, mem := newSvc(t)
		seedMember(store, "org-a", "u1", "bob@acme.test", signupMethodSCIM)
		_, err := p.PatchUser(ctx, "org-a", "u1", patchEmail("bob@other.test"))
		require.NoError(t, err)
		u := store.users["u1"]
		assert.Equal(t, "bob@other.test", refs.StringValue(u.Email))
		assert.NotNil(t, u.EmailVerifiedAt, "an account the org created keeps its verification state, as before")
		assert.Contains(t, mem.deleted, "u1", "sessions must be revoked on an email change")
		assert.Contains(t, store.deletedTok, "u1")
	})

	t.Run("SCIM-provisioned account with appended signup methods still counts as provisioned", func(t *testing.T) {
		p, store, _ := newSvc(t)
		seedMember(store, "org-a", "u1", "bob@acme.test", signupMethodSCIM+","+constants.AuthRecipeMethodBasicAuth)
		_, err := p.PatchUser(ctx, "org-a", "u1", patchEmail("bob2@acme.test"))
		require.NoError(t, err)
	})

	t.Run("new address inside a verified domain keeps verification", func(t *testing.T) {
		p, store, mem := newSvc(t)
		orgState(store).domains["acme.test"] = "org-a"
		seedMember(store, "org-a", "u1", "bob@acme.test", signupMethodSCIM)
		_, err := p.PatchUser(ctx, "org-a", "u1", patchEmail("robert@ACME.test"))
		require.NoError(t, err)
		u := store.users["u1"]
		assert.Equal(t, "robert@acme.test", refs.StringValue(u.Email))
		assert.NotNil(t, u.EmailVerifiedAt)
		assert.Contains(t, mem.deleted, "u1")
	})

	t.Run("in-domain account moved outside the org's verified domains loses verification", func(t *testing.T) {
		p, store, mem := newSvc(t)
		orgState(store).domains["acme.test"] = "org-a"
		seedMember(store, "org-a", "u1", "bob@acme.test", constants.AuthRecipeMethodBasicAuth)
		_, err := p.PatchUser(ctx, "org-a", "u1", patchEmail("bob@acme-new.test"))
		require.NoError(t, err)
		assert.Equal(t, "bob@acme-new.test", refs.StringValue(store.users["u1"].Email))
		assert.Nil(t, store.users["u1"].EmailVerifiedAt)
		assert.Contains(t, mem.deleted, "u1")
	})

	t.Run("in-domain account moved within the org's verified domains keeps verification", func(t *testing.T) {
		p, store, _ := newSvc(t)
		orgState(store).domains["acme.test"] = "org-a"
		orgState(store).domains["acme-eu.test"] = "org-a"
		seedMember(store, "org-a", "u1", "bob@acme.test", constants.AuthRecipeMethodBasicAuth)
		_, err := p.PatchUser(ctx, "org-a", "u1", patchEmail("bob@acme-eu.test"))
		require.NoError(t, err)
		assert.NotNil(t, store.users["u1"].EmailVerifiedAt)
	})

	t.Run("another org's verified domain and a subdomain do not count", func(t *testing.T) {
		p, store, _ := newSvc(t)
		orgState(store).domains["acme.test"] = "org-b"
		orgState(store).domains["corp.test"] = "org-a"
		seedMember(store, "org-a", "u1", "bob@acme.test", constants.AuthRecipeMethodBasicAuth)
		seedMember(store, "org-a", "u2", "eve@sub.corp.test", constants.AuthRecipeMethodBasicAuth)
		_, err := p.PatchUser(ctx, "org-a", "u1", patchEmail("x@evil.test"))
		assert.ErrorIs(t, err, ErrUnmanagedIdentifier)
		_, err = p.PatchUser(ctx, "org-a", "u2", patchEmail("y@evil.test"))
		assert.ErrorIs(t, err, ErrUnmanagedIdentifier)
	})

	t.Run("a member of another org stays protected even when SCIM-provisioned", func(t *testing.T) {
		p, store, _ := newSvc(t)
		seedMember(store, "org-a", "u1", "bob@acme.test", signupMethodSCIM)
		store.memberships["org-b|u1"] = true
		_, err := p.PatchUser(ctx, "org-a", "u1", patchEmail("bob@other.test"))
		assert.ErrorIs(t, err, ErrSharedIdentifier)
	})
}

func TestDeprovision_GlobalAccountOnlyForManagedUsers(t *testing.T) {
	ctx := context.Background()

	t.Run("unmanaged sole member: membership deprovisioned, global account untouched", func(t *testing.T) {
		p, store, mem := newSvc(t)
		seedMember(store, "org-a", "u1", "victim@elsewhere.test", constants.AuthRecipeMethodBasicAuth)
		got, err := p.SetActive(ctx, "org-a", "u1", false)
		require.NoError(t, err)
		assert.False(t, got.IsActive, "the org's SCIM view reports the user inactive")
		assert.True(t, store.users["u1"].IsActive, "the global account must stay active")
		assert.Nil(t, store.users["u1"].RevokedTimestamp)
		assert.Empty(t, mem.deleted)
		assert.False(t, store.membershipRec("org-a", "u1").Active())

		// Reactivation brings the membership back and leaves the account alone.
		got, err = p.SetActive(ctx, "org-a", "u1", true)
		require.NoError(t, err)
		assert.True(t, got.IsActive)
		assert.True(t, store.membershipRec("org-a", "u1").Active())
	})

	t.Run("unmanaged account revoked elsewhere is not reactivated by SCIM", func(t *testing.T) {
		p, store, _ := newSvc(t)
		u := seedMember(store, "org-a", "u1", "victim@elsewhere.test", constants.AuthRecipeMethodBasicAuth)
		_, err := p.SetActive(ctx, "org-a", "u1", false)
		require.NoError(t, err)
		revoked := int64(5)
		u.IsActive = false
		u.RevokedTimestamp = &revoked
		_, err = p.SetActive(ctx, "org-a", "u1", true)
		require.NoError(t, err)
		assert.False(t, store.users["u1"].IsActive)
		assert.NotNil(t, store.users["u1"].RevokedTimestamp)
	})

	t.Run("SCIM-provisioned sole member: global account deactivated and sessions revoked", func(t *testing.T) {
		p, store, mem := newSvc(t)
		seedMember(store, "org-a", "u1", "bob@acme.test", signupMethodSCIM)
		_, err := p.SetActive(ctx, "org-a", "u1", false)
		require.NoError(t, err)
		assert.False(t, store.users["u1"].IsActive)
		assert.Contains(t, mem.deleted, "u1")
		_, err = p.SetActive(ctx, "org-a", "u1", true)
		require.NoError(t, err)
		assert.True(t, store.users["u1"].IsActive)
	})

	t.Run("in-domain sole member: global account deactivated", func(t *testing.T) {
		p, store, _ := newSvc(t)
		orgState(store).domains["acme.test"] = "org-a"
		seedMember(store, "org-a", "u1", "bob@acme.test", constants.AuthRecipeMethodBasicAuth)
		_, err := p.SetActive(ctx, "org-a", "u1", false)
		require.NoError(t, err)
		assert.False(t, store.users["u1"].IsActive)
	})
}

func TestEmailInVerifiedOrgDomain(t *testing.T) {
	_, store, _ := newSvc(t)
	orgState(store).domains["acme.test"] = "org-a"
	ctx := context.Background()
	cases := map[string]bool{
		"bob@acme.test":      true,
		"Bob@ACME.Test":      true,
		" bob@acme.test. ":   true,
		"bob@sub.acme.test":  false,
		"bob@acme.test.evil": false,
		"bob@other.test":     false,
		"acme.test":          false,
		"@acme.test":         false,
		"bob@":               false,
		"":                   false,
	}
	for email, want := range cases {
		got, err := EmailInVerifiedOrgDomain(ctx, store, "org-a", email)
		require.NoError(t, err, email)
		assert.Equal(t, want, got, email)
	}
	got, err := EmailInVerifiedOrgDomain(ctx, store, "org-b", "bob@acme.test")
	require.NoError(t, err)
	assert.False(t, got, "another org's domain")
}

func TestSCIMWritesAreAudited(t *testing.T) {
	ctx := context.Background()
	p, store, _ := newSvc(t)
	ap := &eventsAudit{}
	p.AuditProvider = ap

	u, _, err := p.CreateUser(ctx, "org-a", User{UserName: "new@acme.test", Active: true})
	require.NoError(t, err)
	// Idempotent replay writes nothing and records nothing.
	_, existed, err := p.CreateUser(ctx, "org-a", User{UserName: "new@acme.test", Active: true})
	require.NoError(t, err)
	require.True(t, existed)
	_, err = p.PatchUser(ctx, "org-a", u.ID, patchEmail("renamed@acme.test"))
	require.NoError(t, err)
	// No-op patch records nothing.
	_, err = p.PatchUser(ctx, "org-a", u.ID, patchEmail("renamed@acme.test"))
	require.NoError(t, err)
	_, err = p.ReplaceUser(ctx, "org-a", u.ID, User{GivenName: "R", Active: true})
	require.NoError(t, err)
	_, err = p.SetActive(ctx, "org-a", u.ID, false)
	require.NoError(t, err)
	_, err = p.SetActive(ctx, "org-a", u.ID, true)
	require.NoError(t, err)
	// A refused write is recorded as a failure.
	seedMember(store, "org-a", "victim", "victim@elsewhere.test", constants.AuthRecipeMethodBasicAuth)
	_, err = p.PatchUser(ctx, "org-a", "victim", patchEmail("attacker@evil.test"))
	require.Error(t, err)
	_, _, err = p.CreateUser(ctx, "org-a", User{UserName: ""})
	require.Error(t, err)

	assert.Equal(t, []string{
		constants.AuditScimUserProvisionedEvent,
		constants.AuditScimUserUpdatedEvent,
		constants.AuditScimUserUpdatedEvent,
		constants.AuditScimUserDeprovisionedEvent,
		constants.AuditScimUserReprovisionedEvent,
		constants.AuditScimUserUpdateFailedEvent,
		constants.AuditScimUserProvisionFailedEvent,
	}, ap.actions())
	for _, e := range ap.events {
		assert.Equal(t, constants.AuditActorTypeScim, e.ActorType)
		assert.Equal(t, "org-a", e.ActorID)
		assert.Contains(t, e.Metadata, `"org_id":"org-a"`)
	}
	assert.Equal(t, u.ID, ap.events[0].ResourceID)
	assert.Contains(t, ap.events[1].Metadata, `"changed":["email"]`)
	assert.Equal(t, "victim", ap.events[5].ResourceID)
}

func TestSCIMGroupWritesAreAudited(t *testing.T) {
	ctx := context.Background()
	p, store := newGroupSvc(t)
	ap := &eventsAudit{}
	p.AuditProvider = ap
	store.memberships["org-a|u1"] = true

	g, _, err := p.CreateGroup(ctx, "org-a", Group{DisplayName: "eng", Members: []string{"u1"}})
	require.NoError(t, err)
	_, err = p.ReplaceGroup(ctx, "org-a", g.ID, Group{DisplayName: "engineering"})
	require.NoError(t, err)
	_, err = p.PatchGroup(ctx, "org-a", g.ID, nil, nil, []MemberOp{{Op: "add", Members: []string{"u1"}}})
	require.NoError(t, err)
	_, err = p.PatchGroup(ctx, "org-a", "missing", nil, nil, nil)
	require.ErrorIs(t, err, ErrNotFound)
	require.NoError(t, p.DeleteGroup(ctx, "org-a", g.ID))

	assert.Equal(t, []string{
		constants.AuditScimGroupCreatedEvent,
		constants.AuditScimGroupUpdatedEvent,
		constants.AuditScimGroupUpdatedEvent,
		constants.AuditScimGroupUpdateFailedEvent,
		constants.AuditScimGroupDeletedEvent,
	}, ap.actions())
	for _, e := range ap.events {
		assert.Equal(t, constants.AuditResourceTypeScimGroup, e.ResourceType)
		assert.Equal(t, "org-a", e.ActorID)
	}
	assert.Equal(t, g.ID, ap.events[0].ResourceID)

	// Without the FGA engine every group op is refused the same way; that is
	// configuration and records nothing.
	p.AuthzEngine = nil
	_, _, err = p.CreateGroup(ctx, "org-a", Group{DisplayName: "x"})
	require.ErrorIs(t, err, ErrGroupsUnavailable)
	assert.Len(t, ap.actions(), 5)
}

func TestSCIMWrites_AuditFailureDoesNotFailTheWrite(t *testing.T) {
	p, _, _ := newSvc(t)
	p.AuditProvider = &recordingAudit{err: errors.New("audit store down")}
	_, _, err := p.CreateUser(context.Background(), "org-a", User{UserName: "a@acme.test", Active: true})
	require.NoError(t, err)
}

func TestSSOOnlySignup(t *testing.T) {
	for methods, want := range map[string]bool{
		"sso":                  true,
		" sso , sso":           true,
		"":                     false,
		"scim":                 false,
		"sso,basic_auth":       false,
		"basic_auth,sso":       false,
		"sso,magic_link_login": false,
		"sso,webauthn":         false,
		"google":               false,
	} {
		if got := ssoOnlySignup(&schemas.User{SignupMethods: methods}); got != want {
			t.Errorf("ssoOnlySignup(%q) = %v, want %v", methods, got, want)
		}
	}
}
