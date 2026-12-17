package scim

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
)

// writeAudit collects what a SCIM write did, for the single audit event the
// public method records when it returns. action stays "" for a no-op (an
// idempotent replay that wrote nothing), which records no event — the same rule
// the webhooks follow.
type writeAudit struct {
	action     string
	resourceID string
	changed    []string
}

func (a *writeAudit) set(action, resourceID string) {
	a.action = action
	a.resourceID = resourceID
}

// recordUserWrite records one audit event for a SCIM user operation: the
// success action collected in a, or failedAction when err is non-nil.
func (p *provider) recordUserWrite(ctx context.Context, orgID, op, userID, failedAction string, a *writeAudit, err error) {
	p.recordWrite(ctx, orgID, op, constants.AuditResourceTypeUser, userID, failedAction, a, err)
}

// recordGroupWrite is recordUserWrite for SCIM group operations.
func (p *provider) recordGroupWrite(ctx context.Context, orgID, op, groupID, failedAction string, a *writeAudit, err error) {
	// A server without the FGA engine refuses every group op the same way; that
	// is configuration, not an operation worth a row per call.
	if errors.Is(err, ErrGroupsUnavailable) {
		return
	}
	p.recordWrite(ctx, orgID, op, constants.AuditResourceTypeScimGroup, groupID, failedAction, a, err)
}

func (p *provider) recordWrite(ctx context.Context, orgID, op, resourceType, resourceID, failedAction string, a *writeAudit, err error) {
	action := a.action
	if err != nil {
		action = failedAction
	} else if action == "" {
		return
	}
	if a.resourceID != "" {
		resourceID = a.resourceID
	}
	md := map[string]any{"org_id": orgID, "operation": op}
	if len(a.changed) > 0 {
		md["changed"] = a.changed
	}
	if err != nil {
		md["error"] = err.Error()
	}
	raw, _ := json.Marshal(md)
	// Synchronous, on a context that outlives the request, so the row is not
	// lost to a client disconnect. The write itself has already happened, so a
	// failed audit is logged rather than reported to the IdP as a failed op.
	if aErr := p.logAuditSync(context.WithoutCancel(ctx), audit.Event{
		ActorType:    constants.AuditActorTypeScim,
		ActorID:      orgID,
		Action:       action,
		ResourceType: resourceType,
		ResourceID:   resourceID,
		Metadata:     string(raw),
	}); aErr != nil {
		p.Log.Warn().Err(aErr).Str("action", action).Str("org_id", orgID).Msg("failed to record scim audit event")
	}
}
