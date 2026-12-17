// Package scim implements a per-organization inbound SCIM 2.0 server for user
// provisioning and deprovisioning (RFC 7643/7644, users only). A customer's IdP
// (Okta, Entra, …) authenticates with a per-org bearer token and the org it may
// act on is derived ONLY from the matched endpoint — never from the URL or
// payload (design §4.4 H6, the C3 confused-deputy class).
//
// ponytail: users only. SCIM Groups → org-namespaced FGA roles is deferred to a
// follow-up (needs the FGA engine + org-admin permission model, design §4.4
// CR2). Also deferred: ETag/versioning and pagination cursors.
package scim

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"golang.org/x/crypto/bcrypt"

	"github.com/authorizerdev/authorizer/internal/asyncutil"
	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/authorization/engine"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/events"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// Sentinel errors the transport maps to SCIM status codes.
var (
	// ErrUnauthorized — missing/malformed/invalid bearer token, or a disabled
	// endpoint. Map to 401. Deliberately generic: it never distinguishes an
	// unknown endpoint id from a wrong secret (constant-time, dummy-compare).
	ErrUnauthorized = errors.New("scim: unauthorized")
	// ErrNotFound — the resource does not exist OR belongs to another org (H6:
	// a cross-org id is indistinguishable from a non-existent one). Map to 404.
	ErrNotFound = errors.New("scim: resource not found")
	// ErrConflict — a create collides with an existing userName owned outside
	// this org (global email uniqueness). Map to 409.
	ErrConflict = errors.New("scim: userName already exists")
	// ErrInvalid — malformed input (e.g. missing userName). Map to 400.
	ErrInvalid = errors.New("scim: invalid request")
	// ErrGroupsUnavailable — a Group op was attempted but the FGA engine is not
	// configured (group membership is stored as FGA tuples). Map to 501.
	ErrGroupsUnavailable = errors.New("scim: group provisioning requires the authorization engine")
	// ErrGroupConflict — a Group create/rename collides with an existing
	// displayName in the org (RFC 7644 §3.3 uniqueness). Map to 409/uniqueness.
	// Distinct from ErrConflict, whose message names userName.
	ErrGroupConflict = errors.New("scim: displayName already exists")
	// ErrSharedIdentifier — a PATCH tried to change the email or phone of a user
	// who is also a member of another organization. Those are global login and
	// recovery identifiers, so one org's SCIM token must not rewrite them for an
	// account another org relies on (GHSA-p7g3-2258-8wmp). Map to 400/mutability.
	ErrSharedIdentifier = errors.New("scim: email and phone of a user shared with another organization cannot be changed")
	// ErrUnmanagedIdentifier — a PATCH tried to change the email or phone of an
	// account this organization does not manage: one it did not provision
	// through SCIM and whose email is outside its verified domains. Wraps
	// ErrSharedIdentifier so it maps to the same 400/mutability response.
	ErrUnmanagedIdentifier = fmt.Errorf("scim: email and phone of a user not provisioned by this organization cannot be changed: %w", ErrSharedIdentifier)
)

// tokenCost is the bcrypt cost for SCIM bearer-token secrets. Matches the
// client-secret cost so a dummy compare is timing-indistinguishable.
const tokenCost = 12

var (
	dummyHash []byte
	dummyOnce sync.Once
)

// performDummyCompare burns an equivalent bcrypt cost for an unknown endpoint so
// timing does not reveal whether an endpoint id exists (mirrors clientauth).
func performDummyCompare(secret string) {
	dummyOnce.Do(func() {
		dummyHash, _ = bcrypt.GenerateFromPassword([]byte("dummy-scim-token"), tokenCost)
	})
	_ = bcrypt.CompareHashAndPassword(dummyHash, []byte(secret))
}

// User is the transport-neutral SCIM user projection the handler maps to/from
// SCIM JSON. Only the attributes Okta/Entra send for provisioning are modelled.
type User struct {
	ExternalID string
	UserName   string // SCIM userName → the user's email
	GivenName  string
	FamilyName string
	Active     bool
}

// Dependencies for the SCIM service.
type Dependencies struct {
	Log                 *zerolog.Logger
	StorageProvider     storage.Provider
	MemoryStoreProvider memory_store.Provider
	// AuthzEngine is the FGA engine. SCIM Group membership is stored as FGA
	// relationship tuples (not a DB column), so the Group ops require it. Nil
	// when FGA is not configured — Group ops then return ErrGroupsUnavailable.
	AuthzEngine engine.AuthorizationEngine
	// EventsProvider dispatches provisioning-lifecycle webhooks
	// (user.provisioned/deprovisioned/scim_updated, group.created/updated/deleted).
	// Nil when webhooks are not wired — event firing is then a no-op.
	EventsProvider events.Provider
	// AuditProvider records authorization-relevant SCIM operations. SCIM is
	// driven by an external IdP, so its writes are the least supervised
	// authorization changes in the system — and until this field existed the
	// package could not audit at all.
	//
	// Nil when audit is not wired — logging is then a no-op, matching the
	// EventsProvider convention above.
	AuditProvider audit.Provider
}

// logAuditSync records an audit event synchronously, returning the storage
// error. A nil AuditProvider is a no-op returning nil.
//
// Callers decide what a failure means: the SCIM group paths that treat a tuple
// write as non-fatal must treat a failed audit the same way, or an accepted
// partial failure becomes a failed deprovision.
func (p *provider) logAuditSync(ctx context.Context, event audit.Event) error {
	if p.AuditProvider == nil {
		return nil
	}
	return p.AuditProvider.LogEventSync(ctx, event)
}

// maxFilterScan bounds the org-member scan a non-indexed SCIM filter performs
// (see ListUsers). ponytail: bounded in-Go scan; the upgrade path for very
// large orgs is a per-backend native attribute query, not a bigger cap.
const maxFilterScan = 1000

// filterScanPage is the page size used to walk org memberships during a scan.
const filterScanPage = 100

// UserFilter is a parsed single-term SCIM filter (RFC 7644 §3.4.2.2). Attribute
// is one of the canonical names ListUsers understands (userName, emails.value,
// name.givenName, name.familyName, active, externalId); Operator is one of
// eq/ne/co/sw/pr; Value is empty for pr.
type UserFilter struct {
	Attribute string
	Operator  string
	Value     string
}

// UserPatch is a parsed SCIM User PatchOp (RFC 7644 §3.5.2). Every field is a
// pointer so "attribute absent from the patch" is distinguishable from "set to
// empty": only non-nil fields are applied.
type UserPatch struct {
	GivenName   *string
	FamilyName  *string
	Email       *string
	PhoneNumber *string
	ExternalID  *string
	Active      *bool
}

// Provider is the org-bounded SCIM operation surface. Every method takes the
// orgID resolved by Authenticate — callers MUST NOT source it from the request
// path or body (H6).
type Provider interface {
	// Authenticate verifies the presented bearer token and returns the org it
	// authorizes. The org is derived solely from the matched endpoint.
	Authenticate(ctx context.Context, bearer string) (orgID string, err error)

	// CreateUser provisions a user into the org. Idempotent: a repeat with the
	// same externalId (or an existing org member with the same userName) returns
	// the existing user with existed=true and creates no duplicate.
	CreateUser(ctx context.Context, orgID string, in User) (user *schemas.User, existed bool, err error)
	// GetUser fetches an org member by id (404 if not a member — H6).
	GetUser(ctx context.Context, orgID, userID string) (*schemas.User, error)
	// FindByUserName returns the org member with the given userName, or nil when
	// none (the IdP's pre-create dedup probe). Never leaks another org's user.
	FindByUserName(ctx context.Context, orgID, userName string) (*schemas.User, error)
	// ListUsers evaluates a parsed single-term SCIM filter against the org's
	// members and returns the matches (org-scoped — never another org's users).
	// eq on userName/emails.value/externalId is an indexed lookup; other
	// operators/attributes scan the org's memberships (bounded).
	ListUsers(ctx context.Context, orgID string, filter UserFilter) ([]*schemas.User, error)
	// ReplaceUser (PUT) overwrites the mutable profile + active flag of an org
	// member. A true→false active transition revokes the user's sessions.
	ReplaceUser(ctx context.Context, orgID, userID string, in User) (*schemas.User, error)
	// SetActive (PATCH active / DELETE) flips the active flag. Deactivation
	// synchronously revokes the user's sessions + refresh tokens.
	SetActive(ctx context.Context, orgID, userID string, active bool) (*schemas.User, error)
	// PatchUser applies a parsed SCIM User PatchOp: any non-nil field in patch is
	// updated. Email/phone changes are uniqueness-checked (ErrConflict on a
	// collision with another user); an active:true→false transition revokes the
	// user's sessions. Returns the user unchanged (no event) when nothing changed.
	PatchUser(ctx context.Context, orgID, userID string, patch UserPatch) (*schemas.User, error)

	// --- SCIM Group provisioning (RFC 7643 §4.2 / RFC 7644 §3.5.2). Membership
	// is stored as FGA tuples, never on the Group row. ---

	// CreateGroup provisions a group into the org. When the payload carries an
	// externalId that already identifies a group in the org, the create is
	// idempotent: it adopts a renamed displayName and returns existed=true. A
	// create that instead clashes on displayName (no matching externalId) is a
	// uniqueness conflict (ErrGroupConflict → 409), not a silent 200. Any
	// in.Members are added (org-membership-gated).
	CreateGroup(ctx context.Context, orgID string, in Group) (group *schemas.ScimGroup, existed bool, err error)
	// GetGroup fetches an org's group by id (404 if it belongs to another org — H6).
	GetGroup(ctx context.Context, orgID, groupID string) (*schemas.ScimGroup, error)
	// FindGroupByDisplayName returns the org's group with the given displayName,
	// or nil when none (the IdP's `displayName eq` probe). Never leaks another org.
	FindGroupByDisplayName(ctx context.Context, orgID, displayName string) (*schemas.ScimGroup, error)
	// ReplaceGroup (PUT) overwrites displayName and sets membership to exactly
	// in.Members (org-membership-gated).
	ReplaceGroup(ctx context.Context, orgID, groupID string, in Group) (*schemas.ScimGroup, error)
	// PatchGroup applies a parsed SCIM PatchOp: optional displayName / externalId
	// changes plus member add/remove/replace ops. A remove op with ClearAll (an
	// unfiltered "remove members") or a replace with an empty set removes every
	// member. Idempotent.
	PatchGroup(ctx context.Context, orgID, groupID string, displayName, externalID *string, ops []MemberOp) (*schemas.ScimGroup, error)
	// DeleteGroup removes the group row and all its membership + role-binding
	// tuples.
	DeleteGroup(ctx context.Context, orgID, groupID string) error
	// GroupMembers returns the Authorizer user ids that are direct members of an
	// org's group (for the SCIM `members` response).
	GroupMembers(ctx context.Context, orgID, groupID string) ([]string, error)
}

type provider struct {
	Dependencies
}

var _ Provider = &provider{}

// New constructs a SCIM service provider.
func New(deps *Dependencies) Provider {
	return &provider{Dependencies: *deps}
}

// namespacedExternalID composes the org-scoped external id key. Storing and
// looking up external ids in this form is what makes GetUserByExternalID
// org-isolating without a cross-table join (H6, works identically on all 6 DBs).
func namespacedExternalID(orgID, externalID string) string {
	return orgID + ":" + externalID
}

// Authenticate parses "<endpointID>.<hexSecret>", resolves the endpoint by id,
// and constant-time verifies the secret against its bcrypt hash.
func (p *provider) Authenticate(ctx context.Context, bearer string) (string, error) {
	log := p.Log.With().Str("func", "scim.Authenticate").Logger()
	id, secret, ok := strings.Cut(strings.TrimSpace(bearer), ".")
	if !ok || id == "" || secret == "" {
		performDummyCompare(bearer)
		return "", ErrUnauthorized
	}
	endpoint, err := p.StorageProvider.GetScimEndpointByID(ctx, id)
	if err != nil || endpoint == nil {
		// Unknown endpoint id: burn an equivalent bcrypt cost so an unknown id
		// and a wrong secret take the same time.
		log.Debug().Msg("scim endpoint not found for presented token")
		performDummyCompare(secret)
		return "", ErrUnauthorized
	}
	if bcrypt.CompareHashAndPassword([]byte(endpoint.TokenHash), []byte(secret)) != nil {
		log.Debug().Str("org_id", endpoint.OrgID).Msg("scim token secret mismatch")
		return "", ErrUnauthorized
	}
	if !endpoint.Enabled {
		log.Debug().Str("org_id", endpoint.OrgID).Msg("scim endpoint disabled")
		return "", ErrUnauthorized
	}
	// A disabled organization is suspended: its SCIM connection stops working
	// along with its SSO, until a super-admin re-enables it. A failed lookup
	// denies (fail closed).
	org, err := p.StorageProvider.GetOrganizationByID(ctx, endpoint.OrgID)
	if err != nil || org == nil || !org.Enabled {
		log.Debug().Err(err).Str("org_id", endpoint.OrgID).Msg("scim endpoint's organization is disabled or unavailable")
		return "", ErrUnauthorized
	}
	return endpoint.OrgID, nil
}

// GenerateToken builds "<endpointID>.<hexSecret>" with 256 bits of entropy and
// returns the plaintext plus its bcrypt hash. Only the hash is persisted; the
// plaintext is revealed once at create/rotate. Stateless — the admin surface
// calls it directly when provisioning an endpoint.
func GenerateToken(endpointID string) (plaintext, hash string, err error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", "", err
	}
	secret := hex.EncodeToString(raw)
	h, err := bcrypt.GenerateFromPassword([]byte(secret), tokenCost)
	if err != nil {
		return "", "", err
	}
	return endpointID + "." + secret, string(h), nil
}

// requireMember is the H6 isolation gate: a user is visible/mutable through a
// SCIM connection only if they hold a membership in that connection's org. A
// cross-org id therefore returns ErrNotFound, never another org's data.
func (p *provider) requireMember(ctx context.Context, orgID, userID string) (*schemas.User, error) {
	if _, err := p.StorageProvider.GetOrgMembership(ctx, orgID, userID); err != nil {
		return nil, ErrNotFound
	}
	user, err := p.StorageProvider.GetUserByID(ctx, userID)
	if err != nil || user == nil {
		return nil, ErrNotFound
	}
	return user, nil
}

func (p *provider) CreateUser(ctx context.Context, orgID string, in User) (*schemas.User, bool, error) {
	var a writeAudit
	user, existed, err := p.createUser(ctx, orgID, in, &a)
	p.recordUserWrite(ctx, orgID, "create", "", constants.AuditScimUserProvisionFailedEvent, &a, err)
	return user, existed, err
}

func (p *provider) createUser(ctx context.Context, orgID string, in User, a *writeAudit) (*schemas.User, bool, error) {
	log := p.Log.With().Str("func", "scim.CreateUser").Str("org_id", orgID).Logger()
	userName := strings.TrimSpace(in.UserName)
	if userName == "" {
		return nil, false, ErrInvalid
	}

	// Dedup #1: same externalId already provisioned into this org (org-scoped
	// composite key). Idempotent — return the existing user.
	if in.ExternalID != "" {
		if existing, err := p.StorageProvider.GetUserByExternalID(ctx, orgID, in.ExternalID); err == nil && existing != nil {
			log.Debug().Msg("dedup by external_id")
			// orgViewOf, not the raw row: these two dedup returns were the only
			// SCIM read paths that skipped masking. They reported active:true for
			// a user this org had already deprovisioned (so a re-syncing connector
			// concludes no PATCH is needed), and the answer differed depending on
			// whether some OTHER org still had the user active — a cross-tenant
			// membership oracle.
			return p.orgViewOf(ctx, orgID, existing), true, nil
		}
	}

	// Dedup #2: a user with this userName (email) already exists. If they are a
	// member of this org, return them (idempotent). If they exist but belong to
	// another org, email is globally unique so we cannot re-provision — 409.
	if existing, err := p.StorageProvider.GetUserByEmail(ctx, userName); err == nil && existing != nil {
		if _, mErr := p.StorageProvider.GetOrgMembership(ctx, orgID, existing.ID); mErr == nil {
			log.Debug().Msg("dedup by userName within org")
			return p.orgViewOf(ctx, orgID, existing), true, nil
		}
		// ponytail: accepted risk. Authorizer enforces global email uniqueness, so
		// a userName already owned by another org cannot be re-provisioned here —
		// return 409. This leaks only that *some* account with that email exists
		// (an existence oracle on an email the caller's IdP already knows), never
		// the other org's user data or membership. H6 (by-id read/mutate isolation)
		// is unaffected. Upgrade path if even existence must be hidden: per-org
		// user rows keyed by (org, email) instead of global email uniqueness.
		log.Debug().Msg("userName exists outside this org")
		return nil, false, ErrConflict
	}

	now := time.Now().Unix()
	email := userName
	nsExt := namespacedExternalID(orgID, in.ExternalID)
	newUser := &schemas.User{
		ID:            uuid.New().String(),
		Email:         &email,
		SignupMethods: signupMethodSCIM,
		IsActive:      in.Active,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if in.ExternalID != "" {
		newUser.ExternalID = &nsExt
	}
	if in.GivenName != "" {
		gn := in.GivenName
		newUser.GivenName = &gn
	}
	if in.FamilyName != "" {
		fn := in.FamilyName
		newUser.FamilyName = &fn
	}
	// A user provisioned as active:false is deprovisioned from birth — stamp the
	// revocation marker so no token can ever be minted for them.
	if !in.Active {
		newUser.RevokedTimestamp = &now
	}
	created, err := p.StorageProvider.AddUser(ctx, newUser)
	if err != nil {
		log.Debug().Err(err).Msg("failed to add scim user")
		return nil, false, err
	}
	// GORM's `default:true` on IsActive means a Create with IsActive=false is
	// persisted as true (Go zero-value → column default). Force it via a Save
	// so a user provisioned directly as inactive is actually stored inactive.
	// (RevokedTimestamp above already blocks token issuance regardless.)
	if !in.Active {
		created.IsActive = false
		updated, uErr := p.StorageProvider.UpdateUser(ctx, created)
		if uErr != nil {
			log.Debug().Err(uErr).Msg("failed to persist inactive state on provisioned user")
			return nil, false, uErr
		}
		created = updated
	}
	// Bind the user to the org. Without this membership the user would not be an
	// org member and every subsequent by-id op would (correctly) 404.
	if _, err := p.StorageProvider.AddOrgMembership(ctx, &schemas.OrgMembership{
		OrgID:  orgID,
		UserID: created.ID,
		Roles:  "",
	}); err != nil {
		log.Debug().Err(err).Msg("failed to add org membership for scim user")
		return nil, false, err
	}
	a.set(constants.AuditScimUserProvisionedEvent, created.ID)
	p.fireUserEvent(ctx, constants.UserProvisionedWebhookEvent, created)
	return created, false, nil
}

func (p *provider) GetUser(ctx context.Context, orgID, userID string) (*schemas.User, error) {
	user, err := p.requireMember(ctx, orgID, userID)
	if err != nil {
		return nil, err
	}
	// A deprovisioned member is still returned — SCIM must be able to read
	// active:false and PATCH it back — but `active` reflects THIS org.
	return p.orgViewOf(ctx, orgID, user), nil
}

func (p *provider) FindByUserName(ctx context.Context, orgID, userName string) (*schemas.User, error) {
	userName = strings.TrimSpace(userName)
	if userName == "" {
		return nil, nil
	}
	user, err := p.StorageProvider.GetUserByEmail(ctx, userName)
	if err != nil || user == nil {
		return nil, nil
	}
	// Only surface the user if they belong to this org (H6): otherwise the probe
	// would confirm another org's user exists.
	membership, err := p.StorageProvider.GetOrgMembership(ctx, orgID, user.ID)
	if err != nil {
		return nil, nil
	}
	return orgView(user, membership), nil
}

func (p *provider) ReplaceUser(ctx context.Context, orgID, userID string, in User) (*schemas.User, error) {
	var a writeAudit
	user, err := p.replaceUser(ctx, orgID, userID, in, &a)
	p.recordUserWrite(ctx, orgID, "replace", userID, constants.AuditScimUserUpdateFailedEvent, &a, err)
	return user, err
}

func (p *provider) replaceUser(ctx context.Context, orgID, userID string, in User, a *writeAudit) (*schemas.User, error) {
	user, err := p.requireMember(ctx, orgID, userID)
	if err != nil {
		return nil, err
	}
	membership, err := p.StorageProvider.GetOrgMembership(ctx, orgID, userID)
	if err != nil {
		return nil, err
	}
	wasActive := user.IsActive && membership.Active()
	if in.GivenName != "" {
		gn := in.GivenName
		user.GivenName = &gn
	}
	if in.FamilyName != "" {
		fn := in.FamilyName
		user.FamilyName = &fn
	}
	if membership.Active() && !in.Active {
		// Persist the attribute edits above BEFORE branching, the way PatchUser
		// already does. deprovisionInOrg returns without writing the user row
		// when another organization still has the member active, so a PUT that
		// renames and deactivates in one request silently lost the rename — and
		// only for multi-org users, which is why no existing test caught it.
		user.UpdatedAt = time.Now().Unix()
		saved, err := p.StorageProvider.UpdateUser(ctx, user)
		if err != nil {
			return nil, err
		}
		user = saved
		// Deprovision in THIS org only; the global row goes down only if this was
		// the last active membership. Gated on the membership rather than
		// wasActive — see SetActive.
		updated, err := p.deprovisionInOrg(ctx, orgID, user)
		if err != nil {
			return nil, err
		}
		a.set(constants.AuditScimUserDeprovisionedEvent, userID)
		p.fireUserEvent(ctx, constants.UserDeprovisionedWebhookEvent, updated)
		return p.orgViewOf(ctx, orgID, updated), nil
	}
	if !wasActive && in.Active {
		updated, err := p.reprovisionInOrg(ctx, orgID, user)
		if err != nil {
			return nil, err
		}
		a.set(constants.AuditScimUserReprovisionedEvent, userID)
		p.fireUserEvent(ctx, constants.UserScimUpdatedWebhookEvent, updated)
		return p.orgViewOf(ctx, orgID, updated), nil
	}
	user.UpdatedAt = time.Now().Unix()
	updated, err := p.StorageProvider.UpdateUser(ctx, user)
	if err != nil {
		return nil, err
	}
	a.set(constants.AuditScimUserUpdatedEvent, userID)
	p.fireUserEvent(ctx, constants.UserScimUpdatedWebhookEvent, updated)
	return orgView(updated, membership), nil
}

func (p *provider) SetActive(ctx context.Context, orgID, userID string, active bool) (*schemas.User, error) {
	var a writeAudit
	user, err := p.setActive(ctx, orgID, userID, active, &a)
	p.recordUserWrite(ctx, orgID, "set_active", userID, constants.AuditScimUserUpdateFailedEvent, &a, err)
	return user, err
}

func (p *provider) setActive(ctx context.Context, orgID, userID string, active bool, a *writeAudit) (*schemas.User, error) {
	user, err := p.requireMember(ctx, orgID, userID)
	if err != nil {
		return nil, err
	}
	membership, err := p.StorageProvider.GetOrgMembership(ctx, orgID, userID)
	if err != nil {
		return nil, err
	}
	// Idempotence is judged on the ORG-effective state, not the global row: the
	// account may well be active because another organization still uses it.
	wasActive := user.IsActive && membership.Active()

	if !active {
		// Keyed on the membership, not on wasActive: if the global account is
		// already inactive for an unrelated reason, this org's deprovision must
		// still be recorded, or it silently un-does itself the moment the account
		// is reactivated.
		if !membership.Active() {
			return orgView(user, membership), nil
		}
		updated, err := p.deprovisionInOrg(ctx, orgID, user)
		if err != nil {
			return nil, err
		}
		a.set(constants.AuditScimUserDeprovisionedEvent, userID)
		p.fireUserEvent(ctx, constants.UserDeprovisionedWebhookEvent, updated)
		return p.orgViewOf(ctx, orgID, updated), nil
	}

	if wasActive {
		return orgView(user, membership), nil
	}
	updated, err := p.reprovisionInOrg(ctx, orgID, user)
	if err != nil {
		return nil, err
	}
	a.set(constants.AuditScimUserReprovisionedEvent, userID)
	p.fireUserEvent(ctx, constants.UserScimUpdatedWebhookEvent, updated)
	return p.orgViewOf(ctx, orgID, updated), nil
}

// orgViewOf re-reads the membership and masks the user for the SCIM response.
// Used after a write, when the in-hand membership struct is stale.
func (p *provider) orgViewOf(ctx context.Context, orgID string, user *schemas.User) *schemas.User {
	if user == nil {
		return nil
	}
	membership, err := p.StorageProvider.GetOrgMembership(ctx, orgID, user.ID)
	if err != nil {
		// The membership was readable moments ago; treat an error here as the
		// safer "deprovisioned" rather than reporting the user as active.
		view := *user
		view.IsActive = false
		return &view
	}
	return orgView(user, membership)
}

// orgView returns a copy of user whose IsActive is the ORG-EFFECTIVE value: a
// user deprovisioned from this organization reads as inactive here even while
// their account stays live for another organization.
//
// It returns a COPY on purpose. The SCIM representation must show the per-org
// state, but the global row must never be written from a masked struct, so this
// is applied only to values on their way out to the transport.
func orgView(user *schemas.User, membership *schemas.OrgMembership) *schemas.User {
	if user == nil {
		return nil
	}
	view := *user
	view.IsActive = user.IsActive && membership.Active()
	return &view
}

// activeMembershipsElsewhere counts the user's ACTIVE memberships outside orgID.
//
// ponytail: reads one page of 1000 memberships; a user in more than 1000
// organizations would under-count, and the upgrade path is a storage-level
// count. No deployment is near that. Note the direction of the risk:
// under-counting reports FEWER active memberships elsewhere, so the global
// account is deactivated MORE eagerly — which is the over-broad deactivation
// this fix exists to prevent, not a safe failure.
func (p *provider) activeMembershipsElsewhere(ctx context.Context, orgID, userID string) (int, error) {
	memberships, _, err := p.StorageProvider.ListOrgMembershipsByUser(ctx, userID, &model.Pagination{Limit: 1000})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, m := range memberships {
		if m.OrgID != orgID && m.Active() {
			n++
		}
	}
	return n, nil
}

// requireSoleMembership rejects a change to a global login/recovery identifier
// (email, phone) when the user belongs to any organization other than orgID.
// Email and phone live on the global user row and drive password recovery, so
// letting org A's SCIM token rewrite them would let A redirect a reset for an
// account org B also relies on (GHSA-p7g3-2258-8wmp). Inactive memberships
// count too: a deprovisioned B membership can be reactivated later, and the
// redirected identifier would come back with it.
func (p *provider) requireSoleMembership(ctx context.Context, orgID, userID string) error {
	memberships, _, err := p.StorageProvider.ListOrgMembershipsByUser(ctx, userID, &model.Pagination{Limit: 1000})
	if err != nil {
		return err
	}
	for _, m := range memberships {
		if m.OrgID != orgID {
			return ErrSharedIdentifier
		}
	}
	return nil
}

// deprovisionInOrg deprovisions a user from ONE organization.
//
// The global account row is only touched when this was the user's last active
// membership. That is the whole point: a SCIM token is issued per organization,
// so org A deprovisioning a shared user must not disable the account — or delete
// the sessions — that org B also relies on.
//
// Withholding the global revocation marker means this function has to end access
// to THIS org by itself, because the marker is what the rest of the codebase
// used to rely on. Two mechanisms, and both are needed:
//
//  1. The durable grants are deleted here: every FGA tuple naming this user
//     inside this org. Those tuples are what check_permissions, list_permissions
//     and required_relations answer from, and nothing else would ever remove
//     them — leaving them is a live grant to a dead membership.
//  2. The per-request gate, schemas.OrgMembership.Active, is checked by the
//     org-scoped admin resolvers, SAML assertion issuance, SSO/JIT login and
//     SCIM group writes.
//
// What is NOT covered, deliberately: an access token already issued for this org
// keeps working until it expires (30 minutes by default), and schemas.Session /
// SessionToken carry no org id, so a targeted revocation is impossible without a
// schema change. Scoping tokens per org is the upgrade path; the advisory says so
// rather than claiming an immediacy this does not have.
func (p *provider) deprovisionInOrg(ctx context.Context, orgID string, user *schemas.User) (*schemas.User, error) {
	log := p.Log.With().Str("func", "scim.deprovisionInOrg").Str("org_id", orgID).Str("user_id", user.ID).Logger()

	membership, err := p.StorageProvider.GetOrgMembership(ctx, orgID, user.ID)
	if err != nil {
		return nil, err
	}
	if membership.Active() {
		now := time.Now().Unix()
		membership.DeprovisionedAt = &now
		if _, err := p.StorageProvider.UpdateOrgMembership(ctx, membership); err != nil {
			return nil, err
		}
	}

	// Drop this org's authorization grants. Must run whether or not the
	// membership was already deprovisioned, so a retried deprovision repairs a
	// partial one: the membership write and this are not one transaction.
	if err := p.purgeOrgFgaTuplesForUser(ctx, orgID, user.ID); err != nil {
		// Hard failure, not a warning. If the grants survive, the user still has
		// access to this org and the caller has been told they do not.
		log.Error().Err(err).Msg("failed to purge org fga tuples on deprovision")
		return nil, err
	}

	// Counted AFTER the membership write, never before: with a read-then-write
	// ordering two organizations deprovisioning the same user at the same moment
	// could each still see the other as active and leave a globally ACTIVE
	// account with no active membership at all — a regression on today's
	// behaviour.
	//
	// ponytail: not atomic across the six backends. The residual window is two
	// concurrent deprovisions of the last two memberships; the upgrade path is a
	// conditional update in the storage layer.
	others, err := p.activeMembershipsElsewhere(ctx, orgID, user.ID)
	if err != nil {
		return nil, err
	}
	if others > 0 {
		log.Debug().Int("active_elsewhere", others).Msg("membership deprovisioned, global account left active")
		return user, nil
	}
	if !user.IsActive {
		return user, nil
	}
	// Taking the global account down is reserved for an account this org
	// manages. For any other account the org has just ended its own access
	// (membership + grants above), which is all its SCIM token is entitled to.
	if !p.orgManagesIdentity(ctx, orgID, user) {
		log.Debug().Msg("membership deprovisioned; account not managed by this org, global account left active")
		return user, nil
	}
	return p.deactivate(ctx, user)
}

// reprovisionInOrg reverses deprovisionInOrg for one organization, and lifts the
// global account out of deactivation ONLY when this org's deprovision is what
// took it down.
//
// It used to clear user.RevokedTimestamp unconditionally, which let ANY
// organization's SCIM token undo a super-admin's global revocation — the same
// defect class as the advisory this fix is for, in the reactivate direction. The
// test is that the account had no active membership anywhere before this call:
// deprovisionInOrg only ever deactivates when it is the last active membership,
// so "nothing was active" is the state it leaves behind and the only state SCIM
// is entitled to reverse. A user globally revoked by an admin while still an
// active member somewhere is therefore left revoked, and the membership alone
// comes back.
//
// ponytail: residual false positive — an admin who revokes a user whose every
// membership also happens to be deprovisioned is indistinguishable from the SCIM
// case without recording who revoked the account. A provenance column on the
// user row is the upgrade path if that matters.
func (p *provider) reprovisionInOrg(ctx context.Context, orgID string, user *schemas.User) (*schemas.User, error) {
	membership, err := p.StorageProvider.GetOrgMembership(ctx, orgID, user.ID)
	if err != nil {
		return nil, err
	}
	// Counted BEFORE the membership write, the opposite order to
	// deprovisionInOrg: the question here is what the account looked like when
	// SCIM found it, and reactivating this membership first would answer it.
	activeElsewhere, err := p.activeMembershipsElsewhere(ctx, orgID, user.ID)
	if err != nil {
		return nil, err
	}
	if !membership.Active() {
		membership.DeprovisionedAt = nil
		if _, err := p.StorageProvider.UpdateOrgMembership(ctx, membership); err != nil {
			return nil, err
		}
	}
	if user.IsActive {
		return user, nil
	}
	if activeElsewhere > 0 {
		// Globally inactive while another org still had an active membership, so
		// SCIM is not what deactivated it. Leave the global row alone: the
		// membership is live again and this org's SCIM view reports active, but a
		// super-admin's revocation stands until a super-admin lifts it.
		p.Log.Debug().Str("func", "scim.reprovisionInOrg").Str("org_id", orgID).Str("user_id", user.ID).
			Int("active_elsewhere", activeElsewhere).
			Msg("membership reprovisioned, global revocation left in place")
		return user, nil
	}
	// deprovisionInOrg never takes down an account this org does not manage, so
	// such an account being down is not this org's to reverse either.
	if !p.orgManagesIdentity(ctx, orgID, user) {
		p.Log.Debug().Str("func", "scim.reprovisionInOrg").Str("org_id", orgID).Str("user_id", user.ID).
			Msg("membership reprovisioned; account not managed by this org, global revocation left in place")
		return user, nil
	}
	user.IsActive = true
	user.RevokedTimestamp = nil
	user.UpdatedAt = time.Now().Unix()
	return p.StorageProvider.UpdateUser(ctx, user)
}

// deactivate is the enterprise-offboarding path: mark the user inactive+revoked
// and SYNCHRONOUSLY drop every session and refresh/session token so a held
// access token stops working immediately (across instances via the shared
// store). This is the whole point of SCIM deprovisioning.
func (p *provider) deactivate(ctx context.Context, user *schemas.User) (*schemas.User, error) {
	log := p.Log.With().Str("func", "scim.deactivate").Str("user_id", user.ID).Logger()
	now := time.Now().Unix()
	user.IsActive = false
	user.RevokedTimestamp = &now
	user.UpdatedAt = now
	updated, err := p.StorageProvider.UpdateUser(ctx, user)
	if err != nil {
		log.Debug().Err(err).Msg("failed to update user on deactivate")
		return nil, err
	}
	// Kill live sessions/access/refresh tokens in the shared memory store
	// (validation for all three token types routes through GetUserSession,
	// keyed by user id) and any DB-backed session tokens. Synchronous — the
	// caller must not observe a still-valid token after deprovision returns.
	if err := p.MemoryStoreProvider.DeleteAllUserSessions(updated.ID); err != nil {
		log.Debug().Err(err).Msg("failed to delete user sessions from memory store")
	}
	if err := p.StorageProvider.DeleteAllSessionTokensByUserID(ctx, updated.ID); err != nil {
		log.Debug().Err(err).Msg("failed to delete session tokens from storage")
	}
	return updated, nil
}

// ListUsers evaluates a parsed single-term SCIM filter against the org's
// members. The common dedup-probe shapes (eq on userName/emails.value/
// externalId) are indexed O(1) lookups; every other operator/attribute falls
// back to a bounded scan of the org's memberships with the predicate applied in
// Go (ponytail: bounded scan, upgrade path = per-backend native attribute
// query). Results are always org-scoped: a user who is not a member of orgID is
// never returned (H6).
func (p *provider) ListUsers(ctx context.Context, orgID string, f UserFilter) ([]*schemas.User, error) {
	// Indexed fast paths for the pre-create dedup probe.
	if f.Operator == "eq" {
		switch f.Attribute {
		case "userName", "emails.value":
			user, err := p.FindByUserName(ctx, orgID, f.Value)
			if err != nil || user == nil {
				return nil, err
			}
			return []*schemas.User{user}, nil
		case "externalId":
			user, err := p.StorageProvider.GetUserByExternalID(ctx, orgID, f.Value)
			if err != nil || user == nil {
				return nil, nil
			}
			membership, err := p.StorageProvider.GetOrgMembership(ctx, orgID, user.ID)
			if err != nil {
				return nil, nil
			}
			return []*schemas.User{orgView(user, membership)}, nil
		}
	}

	// General path: scan the org's members and apply the predicate in Go.
	var matches []*schemas.User
	scanned := 0
	page := int64(1)
	for scanned < maxFilterScan {
		memberships, _, err := p.StorageProvider.ListOrgMembershipsByOrg(ctx, orgID, &model.Pagination{
			Limit:  filterScanPage,
			Page:   page,
			Offset: (page - 1) * filterScanPage,
		})
		if err != nil {
			return nil, err
		}
		if len(memberships) == 0 {
			break
		}
		for _, m := range memberships {
			scanned++
			user, err := p.StorageProvider.GetUserByID(ctx, m.UserID)
			if err != nil || user == nil {
				continue
			}
			// Mask BEFORE the predicate: an `active eq false` filter must select
			// the members deprovisioned from THIS org, not those whose global
			// account happens to be down.
			view := orgView(user, m)
			if matchesFilter(orgID, view, f) {
				matches = append(matches, view)
			}
		}
		if len(memberships) < filterScanPage {
			break
		}
		page++
	}
	return matches, nil
}

// matchesFilter applies a single-term SCIM filter predicate to a user. String
// comparisons are case-insensitive (RFC 7644 default for these attributes);
// externalId is compared against the de-namespaced (raw IdP) value.
func matchesFilter(orgID string, u *schemas.User, f UserFilter) bool {
	// active is boolean-valued; only eq/ne are meaningful.
	if f.Attribute == "active" {
		want := strings.EqualFold(strings.TrimSpace(f.Value), "true")
		switch f.Operator {
		case "eq":
			return u.IsActive == want
		case "ne":
			return u.IsActive != want
		case "pr":
			return true // a boolean is always present
		default:
			return false
		}
	}

	attr := userAttrValue(orgID, u, f.Attribute)
	if f.Operator == "pr" {
		return attr != ""
	}
	val := f.Value
	la, lv := strings.ToLower(attr), strings.ToLower(val)
	switch f.Operator {
	case "eq":
		return la == lv
	case "ne":
		return la != lv
	case "co":
		return strings.Contains(la, lv)
	case "sw":
		return strings.HasPrefix(la, lv)
	default:
		return false
	}
}

// userAttrValue maps a canonical SCIM attribute name to the user's stored value.
func userAttrValue(orgID string, u *schemas.User, attr string) string {
	switch attr {
	case "userName", "emails.value":
		return refs.StringValue(u.Email)
	case "name.givenName":
		return refs.StringValue(u.GivenName)
	case "name.familyName":
		return refs.StringValue(u.FamilyName)
	case "externalId":
		if u.ExternalID == nil {
			return ""
		}
		return strings.TrimPrefix(refs.StringValue(u.ExternalID), orgID+":")
	default:
		return ""
	}
}

// PatchUser applies a parsed SCIM User PatchOp. Only non-nil fields are touched;
// email/phone changes are uniqueness-checked (global uniqueness, mirroring
// AddUser/GetUserByEmail) and allowed only for an account this org manages (see
// orgManagesIdentity); an active:true→false transition revokes sessions. It
// returns the user unchanged with no event when the patch is a no-op.
func (p *provider) PatchUser(ctx context.Context, orgID, userID string, patch UserPatch) (*schemas.User, error) {
	var a writeAudit
	user, err := p.patchUser(ctx, orgID, userID, patch, &a)
	p.recordUserWrite(ctx, orgID, "patch", userID, constants.AuditScimUserUpdateFailedEvent, &a, err)
	return user, err
}

func (p *provider) patchUser(ctx context.Context, orgID, userID string, patch UserPatch, a *writeAudit) (*schemas.User, error) {
	user, err := p.requireMember(ctx, orgID, userID)
	if err != nil {
		return nil, err
	}
	membership, err := p.StorageProvider.GetOrgMembership(ctx, orgID, userID)
	if err != nil {
		return nil, err
	}
	// The org-effective state, not the global row — see SetActive.
	wasActive := user.IsActive && membership.Active()
	// Snapshot before any field is applied: whether this org manages the account
	// is judged on the account as SCIM found it, never on a value this same
	// patch is writing.
	original := *user
	changed := false
	emailChanged := false
	if patch.GivenName != nil {
		gn := strings.TrimSpace(*patch.GivenName)
		if gn != refs.StringValue(user.GivenName) {
			user.GivenName = &gn
			changed = true
			a.changed = append(a.changed, "name.givenName")
		}
	}
	if patch.FamilyName != nil {
		fn := strings.TrimSpace(*patch.FamilyName)
		if fn != refs.StringValue(user.FamilyName) {
			user.FamilyName = &fn
			changed = true
			a.changed = append(a.changed, "name.familyName")
		}
	}
	if patch.Email != nil {
		email := strings.ToLower(strings.TrimSpace(*patch.Email))
		if email == "" {
			return nil, ErrInvalid
		}
		if email != refs.StringValue(user.Email) {
			// Global email uniqueness: a PATCH must not set an email another user
			// already holds (same guard AddUser/CreateUser rely on).
			if existing, err := p.StorageProvider.GetUserByEmail(ctx, email); err == nil && existing != nil && existing.ID != user.ID {
				return nil, ErrConflict
			}
			// A case-only change is the same mailbox, so it stays allowed for
			// shared users (an IdP normalising case must not start failing sync).
			if !strings.EqualFold(email, refs.StringValue(user.Email)) {
				if err := p.requireIdentifierOwnership(ctx, orgID, &original); err != nil {
					return nil, err
				}
				// An account the org created through SCIM keeps its verification
				// state, as before. An account the org manages only because its
				// address is in one of the org's verified domains loses that basis
				// when moved outside them: the new address is an unproven IdP
				// assertion, so it is no longer verified.
				if !scimProvisioned(&original) && !p.inVerifiedOrgDomain(ctx, orgID, email) {
					user.EmailVerifiedAt = nil
				}
				emailChanged = true
			}
			user.Email = &email
			changed = true
			a.changed = append(a.changed, "email")
		}
	}
	if patch.PhoneNumber != nil {
		phone := strings.TrimSpace(*patch.PhoneNumber)
		if phone == "" {
			return nil, ErrInvalid
		}
		if phone != refs.StringValue(user.PhoneNumber) {
			if existing, err := p.StorageProvider.GetUserByPhoneNumber(ctx, phone); err == nil && existing != nil && existing.ID != user.ID {
				return nil, ErrConflict
			}
			if err := p.requireIdentifierOwnership(ctx, orgID, &original); err != nil {
				return nil, err
			}
			user.PhoneNumber = &phone
			changed = true
			a.changed = append(a.changed, "phoneNumber")
		}
	}
	if patch.ExternalID != nil {
		ext := strings.TrimSpace(*patch.ExternalID)
		if ext != "" {
			nsExt := namespacedExternalID(orgID, ext)
			if user.ExternalID == nil || *user.ExternalID != nsExt {
				user.ExternalID = &nsExt
				changed = true
				a.changed = append(a.changed, "externalId")
			}
		}
	}

	deactivating := false
	reactivating := false
	if patch.Active != nil {
		if membership.Active() && !*patch.Active {
			// Gated on the membership rather than wasActive — see SetActive.
			deactivating = true
			changed = true
		} else if !wasActive && *patch.Active {
			// Reactivation — reported as an attribute change (scim_updated), not a
			// distinct event.
			reactivating = true
			changed = true
		}
	}

	if !changed {
		// Idempotent replay that changes nothing — no write, no event.
		return orgView(user, membership), nil
	}

	// An active-flag flip is org-scoped and owns the whole write, because it may
	// also have to take the global row down or bring it back up.
	if deactivating || reactivating {
		// Persist any attribute edits that came in the same PATCH first, so they
		// are not lost by the active-flag path below.
		user.UpdatedAt = time.Now().Unix()
		if _, err := p.StorageProvider.UpdateUser(ctx, user); err != nil {
			return nil, err
		}
		if emailChanged {
			p.revokeSessions(ctx, user.ID)
		}
		var updated *schemas.User
		if deactivating {
			updated, err = p.deprovisionInOrg(ctx, orgID, user)
		} else {
			updated, err = p.reprovisionInOrg(ctx, orgID, user)
		}
		if err != nil {
			return nil, err
		}
		event := constants.UserScimUpdatedWebhookEvent
		a.set(constants.AuditScimUserReprovisionedEvent, userID)
		if deactivating {
			event = constants.UserDeprovisionedWebhookEvent
			a.set(constants.AuditScimUserDeprovisionedEvent, userID)
		}
		p.fireUserEvent(ctx, event, updated)
		return p.orgViewOf(ctx, orgID, updated), nil
	}

	user.UpdatedAt = time.Now().Unix()
	updated, err := p.StorageProvider.UpdateUser(ctx, user)
	if err != nil {
		return nil, err
	}
	if emailChanged {
		p.revokeSessions(ctx, updated.ID)
	}
	a.set(constants.AuditScimUserUpdatedEvent, userID)
	p.fireUserEvent(ctx, constants.UserScimUpdatedWebhookEvent, updated)
	return orgView(updated, membership), nil
}

// requireIdentifierOwnership gates a change to a global login/recovery
// identifier (email, phone): the user must belong to no other organization
// (requireSoleMembership, GHSA-p7g3-2258-8wmp) AND be an account this org
// manages (orgManagesIdentity). Sole membership alone is not ownership — a
// membership can exist for an account the org has no claim to.
func (p *provider) requireIdentifierOwnership(ctx context.Context, orgID string, user *schemas.User) error {
	if err := p.requireSoleMembership(ctx, orgID, user.ID); err != nil {
		return err
	}
	if !p.orgManagesIdentity(ctx, orgID, user) {
		return ErrUnmanagedIdentifier
	}
	return nil
}

// revokeSessions drops every session and session token of the user, the same
// way deactivate does. Used when SCIM moves the account to a new email address:
// sessions established under the old address must not survive the change.
func (p *provider) revokeSessions(ctx context.Context, userID string) {
	log := p.Log.With().Str("func", "scim.revokeSessions").Str("user_id", userID).Logger()
	if err := p.MemoryStoreProvider.DeleteAllUserSessions(userID); err != nil {
		log.Debug().Err(err).Msg("failed to delete user sessions from memory store")
	}
	if err := p.StorageProvider.DeleteAllSessionTokensByUserID(ctx, userID); err != nil {
		log.Debug().Err(err).Msg("failed to delete session tokens from storage")
	}
}

// fireUserEvent dispatches a user provisioning-lifecycle webhook off the request
// path (asyncutil.Go: tracked for graceful-shutdown drain, panic-recovered). A
// nil EventsProvider (webhooks not wired) is a no-op.
func (p *provider) fireUserEvent(ctx context.Context, eventName string, user *schemas.User) {
	if p.EventsProvider == nil || user == nil {
		return
	}
	asyncutil.Go(p.Log, func() {
		ctx := context.WithoutCancel(ctx)
		_ = p.EventsProvider.RegisterEvent(ctx, eventName, "", user)
	})
}

// fireGroupEvent dispatches a SCIM group provisioning-lifecycle webhook off the
// request path. A nil EventsProvider is a no-op.
func (p *provider) fireGroupEvent(ctx context.Context, eventName string, group *schemas.ScimGroup) {
	if p.EventsProvider == nil || group == nil {
		return
	}
	asyncutil.Go(p.Log, func() {
		ctx := context.WithoutCancel(ctx)
		_ = p.EventsProvider.RegisterScimGroupEvent(ctx, eventName, group)
	})
}
