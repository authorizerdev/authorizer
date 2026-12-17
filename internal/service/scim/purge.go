package scim

import (
	"context"
	"fmt"
	"strings"

	"github.com/rs/zerolog"

	"github.com/authorizerdev/authorizer/internal/authorization/engine"
)

// purgeOrgFgaTuplesForUser is the SCIM deprovision entry point to
// PurgeOrgFgaTuplesForUser.
func (p *provider) purgeOrgFgaTuplesForUser(ctx context.Context, orgID, userID string) error {
	return PurgeOrgFgaTuplesForUser(ctx, p.AuthzEngine, p.Log, orgID, userID)
}

// PurgeOrgFgaTuplesForUser deletes every FGA tuple that names this user inside
// this ONE organization, and nothing outside it. A nil engine is a no-op.
//
// It is what actually ends a departed member's access to the org, and every
// path that ends a membership must call it: SCIM deprovisioning and the admin
// _remove_org_member. Deprovisioning used to work by stamping the global
// user.RevokedTimestamp, and that single flag is what check_permissions,
// list_permissions and required_relations were relying on. Now that the marker
// is deliberately withheld for a user who is still active in another
// organization, the grants themselves have to go, or the removal is cosmetic:
// the membership row says gone/inactive while the tuples keep answering
// "allowed".
//
// Tenant scoping is by the object's org prefix, the same boundary groupObject
// builds: an org-scoped object id is always "<type>:<orgID>/<rest>", so
// requiring that prefix cannot reach another org's objects. A tuple whose object
// carries no org prefix is global and is left alone — it was not this org's
// grant to give and is not this org's to take.
func PurgeOrgFgaTuplesForUser(ctx context.Context, eng engine.AuthorizationEngine, log *zerolog.Logger, orgID, userID string) error {
	if eng == nil {
		return nil
	}
	orgID = strings.TrimSpace(orgID)
	userID = strings.TrimSpace(userID)
	if orgID == "" || userID == "" {
		return nil
	}
	subject := userSubject(userID)
	// "group:<org>/", "role:<org>/", … — match on the part after the type.
	orgScope := orgID + "/"

	// Only this user's tuples (engine.UserTuples), never the whole store. The
	// user may appear on either side: as the subject of a grant, or as the
	// object of one pointing at the account. Leaving either behind is a live
	// grant to a dead membership.
	tuples, err := engine.UserTuples(ctx, eng, subject)
	if err != nil {
		return err
	}
	var stale []engine.TupleKey
	for _, t := range tuples {
		other := t.Object
		if t.Object == subject {
			other = t.User
		}
		if objectOrgScope(other) == orgScope {
			stale = append(stale, t)
		}
	}
	if len(stale) == 0 {
		return nil
	}
	// In batches: one user can hold more grants in an org than one OpenFGA
	// write accepts, and a single call would then never succeed.
	if err := engine.DeleteTuplesInBatches(ctx, eng, stale); err != nil {
		return fmt.Errorf("delete %d tuples: %w", len(stale), err)
	}
	if log != nil {
		log.Debug().Str("func", "scim.PurgeOrgFgaTuplesForUser").Str("org_id", orgID).
			Str("user_id", userID).Int("deleted", len(stale)).Msg("purged org fga tuples")
	}
	return nil
}

// PurgeOrgFgaTuples deletes every FGA tuple scoped to one organization: those
// on its objects ("<type>:<orgID>/…") and those granted to its usersets
// ("group:<orgID>/<id>#member" on any object, including global ones). A nil
// engine is a no-op. DeleteOrganization calls it before deleting the org:
// leaving them kept every member of the org's groups holding what those
// groups were granted.
//
// It reads the whole store. OpenFGA's Read takes an object type only together
// with a user, and nothing narrower than "every tuple" can find the tuples of
// one org's id prefix. Deleting an organization is a rare super-admin action,
// so the cost is accepted here, and here only.
func PurgeOrgFgaTuples(ctx context.Context, eng engine.AuthorizationEngine, log *zerolog.Logger, orgID string) error {
	orgID = strings.TrimSpace(orgID)
	if eng == nil || orgID == "" {
		return nil
	}
	orgScope := orgID + "/"
	var stale []engine.TupleKey
	token := ""
	for {
		page, err := eng.ReadTuples(ctx, engine.ReadTuplesFilter{PageSize: 100, ContinuationToken: token})
		if err != nil {
			return fmt.Errorf("read tuples: %w", err)
		}
		for _, t := range page.Tuples {
			if objectOrgScope(t.Object) == orgScope || objectOrgScope(t.User) == orgScope {
				stale = append(stale, t)
			}
		}
		if page.ContinuationToken == "" {
			break
		}
		token = page.ContinuationToken
	}
	if len(stale) == 0 {
		return nil
	}
	if err := engine.DeleteTuplesInBatches(ctx, eng, stale); err != nil {
		return fmt.Errorf("delete %d tuples: %w", len(stale), err)
	}
	if log != nil {
		log.Debug().Str("func", "scim.PurgeOrgFgaTuples").Str("org_id", orgID).Int("deleted", len(stale)).Msg("purged the organization's fga tuples")
	}
	return nil
}
