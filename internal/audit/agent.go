package audit

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	"github.com/rs/zerolog"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/metrics"
)

// AgentAction describes one API call made with an RFC 8693 delegated token: an
// agent acting for a user.
type AgentAction struct {
	// AgentID is the agent's client_id (`act.sub`).
	AgentID string
	// UserID is the user the agent acted for (`sub`).
	UserID string
	// TokenID is the token's `jti`. The token.issued event of the exchange
	// carries the same value, so an action can be traced to its token.
	TokenID string
	Scope   []string
	// Operation is the API operation's name (delegatedscope.OperationName).
	Operation string
	// Delegatable is false when no delegated token may call Operation. Such
	// names are kept out of the metric label.
	Delegatable bool
	// ReadOnly marks a query, whose row RecordAgentAction can be told to skip.
	ReadOnly bool
	// Outcome is one of the metrics.AgentOutcome* constants.
	Outcome   string
	Protocol  string
	IPAddress string
	UserAgent string
	// Details is what the operation reported about itself; see WithAgentDetails.
	Details *AgentDetails
}

// refused reports whether the scope gate stopped the call.
func (a AgentAction) refused() bool {
	return a.Outcome == metrics.AgentOutcomeNotDelegatable || a.Outcome == metrics.AgentOutcomeScopeMissing
}

// RecordAgentAction writes an agent's API call to all three signals: a metric,
// a log line and an audit row.
//
// auditReads=false skips the row for a successful read-only call. A refusal, an
// error, a mutation and a denied permission check are always written.
//
// p and log may be nil.
func RecordAgentAction(p Provider, log *zerolog.Logger, a AgentAction, auditReads bool) {
	label := a.Operation
	if !a.Delegatable {
		label = metrics.AgentOperationOther
	}
	metrics.RecordAgentAction(label, a.Protocol, a.Outcome)

	if log != nil {
		evt := log.Info()
		if a.refused() {
			evt = log.Warn()
		}
		evt.Str("agent_id", a.AgentID).
			Str("on_behalf_of", a.UserID).
			Str("token_id", a.TokenID).
			Str("operation", a.Operation).
			Str("outcome", a.Outcome).
			Str("protocol", a.Protocol).
			Msg("agent action")
	}

	details, denied := a.Details.snapshot()
	if p == nil || (!auditReads && a.ReadOnly && !denied && a.Outcome == metrics.AgentOutcomeSuccess) {
		return
	}

	meta := map[string]any{
		"on_behalf_of": a.UserID,
		"operation":    a.Operation,
		"outcome":      a.Outcome,
		"scope":        strings.Join(a.Scope, " "),
	}
	if a.TokenID != "" {
		meta["token_id"] = a.TokenID
	}
	if len(details) > 0 {
		meta["details"] = details
	}
	metadata, _ := json.Marshal(meta)

	action := constants.AuditAgentActionEvent
	if a.refused() {
		action = constants.AuditAgentActionDeniedEvent
	}
	p.LogEvent(Event{
		Action:    action,
		ActorID:   a.AgentID,
		ActorType: constants.AuditActorTypeAgent,
		// The user is the resource, so filtering on resource_id lists
		// everything agents did for that user.
		ResourceType: constants.AuditResourceTypeUser,
		ResourceID:   a.UserID,
		IPAddress:    a.IPAddress,
		UserAgent:    a.UserAgent,
		Protocol:     a.Protocol,
		Metadata:     string(metadata),
	})
}

type agentDetailsKey struct{}

// AgentDetails collects what an operation reports about itself while it runs,
// for the agent.action row written once it returns. Safe for concurrent use.
type AgentDetails struct {
	mu     sync.Mutex
	values map[string]any
	denied bool
}

func (d *AgentDetails) snapshot() (map[string]any, bool) {
	if d == nil {
		return nil, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]any, len(d.values))
	for k, v := range d.values {
		out[k] = v
	}
	return out, d.denied
}

// WithAgentDetails returns a context whose operations can call AddAgentDetail,
// and the collector to pass to RecordAgentAction.
func WithAgentDetails(ctx context.Context) (context.Context, *AgentDetails) {
	d := &AgentDetails{values: map[string]any{}}
	return context.WithValue(ctx, agentDetailsKey{}, d), d
}

// AddAgentDetail adds key to the audit row of the agent call running in ctx.
// denied marks the call as having answered "no", which is always recorded.
// It does nothing when the caller is not an agent.
func AddAgentDetail(ctx context.Context, key string, value any, denied bool) {
	d, ok := ctx.Value(agentDetailsKey{}).(*AgentDetails)
	if !ok {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.values[key] = value
	d.denied = d.denied || denied
}
