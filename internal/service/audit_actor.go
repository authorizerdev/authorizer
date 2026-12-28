package service

import (
	"encoding/json"
	"strings"

	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/token"
)

// applyDelegationActor rewrites an audit event so that, when the caller is an
// AI agent acting on behalf of a user, the AGENT is recorded as the actor and
// the user it acted for is preserved alongside.
//
// Without this an agent's action is indistinguishable from the user performing
// it themselves: same actor id, same actor type, no trace that anything
// automated was involved. An agent doing something damaging would read as the
// human doing it, silently — a compliance and incident-response problem, and
// one that cannot be fixed after the fact because the information was never
// written.
//
// RFC 8693 §1.1 draws exactly this line: delegation is "A representing B" where
// A keeps its own identity, as opposed to impersonation where A "is
// indistinguishable from B". The audit trail has to be able to tell them apart.
//
// Shape of the rewrite:
//
//	ActorID      -> the agent's client_id (from the token's `act.sub`)
//	ActorType    -> constants.AuditActorTypeAgent
//	ActorEmail   -> cleared; an agent has no mailbox, and leaving the user's
//	                address there is precisely the confusion being removed
//	Metadata     -> gains "on_behalf_of" (the user's id), "on_behalf_of_email"
//	                when the event carried one, and "token_id", so "who did
//	                this, and for whom" both survive
//
// A caller with no ActorID — ordinary, non-delegated — gets the event back
// unchanged.
//
// caller must come from callerTokenData, which knows the actor on every
// transport. authctx.Principal exists only on gRPC.
func applyDelegationActor(caller *token.SessionOrAccessTokenData, event audit.Event) audit.Event {
	actorID := strings.TrimSpace(caller.ActorID)
	if actorID == "" {
		return event
	}

	meta := map[string]any{}
	if event.Metadata != "" && json.Unmarshal([]byte(event.Metadata), &meta) != nil {
		// Call sites also write bare strings; keep those under the key
		// audit.metadataWithProtocol uses for them.
		meta = map[string]any{"metadata": event.Metadata}
	}
	meta["on_behalf_of"] = event.ActorID
	if event.ActorEmail != "" {
		meta["on_behalf_of_email"] = event.ActorEmail
	}
	if caller.TokenID != "" {
		meta["token_id"] = caller.TokenID
	}
	metadata, _ := json.Marshal(meta)

	event.ActorID = actorID
	event.ActorType = constants.AuditActorTypeAgent
	event.ActorEmail = ""
	event.Metadata = string(metadata)
	return event
}
