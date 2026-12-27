package service

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/token"
)

// TestApplyDelegationActor pins the audit rewrite that keeps an agent's actions
// distinguishable from its user's.
//
// RFC 8693 §1.1 draws the line this implements: delegation is "A representing
// B" with A keeping its own identity, as opposed to impersonation where A is
// indistinguishable from B. If the audit trail cannot tell them apart, an agent
// doing something damaging reads as the human doing it — and that cannot be
// fixed after the fact, because the information was never written.
func TestApplyDelegationActor(t *testing.T) {
	base := func() audit.Event {
		return audit.Event{
			Action:     constants.AuditLogoutEvent,
			ActorID:    "user-123",
			ActorType:  constants.AuditActorTypeUser,
			ActorEmail: "alice@example.com",
		}
	}

	t.Run("an ordinary caller is untouched", func(t *testing.T) {
		got := applyDelegationActor(&token.SessionOrAccessTokenData{}, base())
		assert.Equal(t, base(), got,
			"a non-delegated call must produce byte-for-byte the event it always did")
	})

	t.Run("whitespace-only actor is not a delegation", func(t *testing.T) {
		assert.Equal(t, base(), applyDelegationActor(&token.SessionOrAccessTokenData{ActorID: "   "}, base()))
	})

	t.Run("the agent becomes the actor and the user is preserved", func(t *testing.T) {
		got := applyDelegationActor(&token.SessionOrAccessTokenData{ActorID: "agent-client-id", TokenID: "jti-1"}, base())

		assert.Equal(t, "agent-client-id", got.ActorID, "the AGENT did this")
		assert.Equal(t, constants.AuditActorTypeAgent, got.ActorType)
		assert.Empty(t, got.ActorEmail,
			"an agent has no mailbox, and leaving the user's address here is exactly the "+
				"confusion being removed")
		assert.JSONEq(t, `{"on_behalf_of":"user-123","on_behalf_of_email":"alice@example.com","token_id":"jti-1"}`,
			got.Metadata, "…for WHOM must survive, and which token was used")
		assert.Equal(t, constants.AuditLogoutEvent, got.Action, "nothing else is rewritten")
	})

	t.Run("existing metadata is appended to, never replaced", func(t *testing.T) {
		e := base()
		e.Metadata = `{"reason":"user_initiated"}`
		got := applyDelegationActor(&token.SessionOrAccessTokenData{ActorID: "agent-client-id", TokenID: "jti-1"}, e)

		assert.JSONEq(t, `{"reason":"user_initiated","on_behalf_of":"user-123","on_behalf_of_email":"alice@example.com","token_id":"jti-1"}`, got.Metadata)

		e.Metadata = "plain text"
		got = applyDelegationActor(&token.SessionOrAccessTokenData{ActorID: "agent-client-id"}, e)
		assert.JSONEq(t, `{"metadata":"plain text","on_behalf_of":"user-123","on_behalf_of_email":"alice@example.com"}`, got.Metadata)
	})

	t.Run("an event with no email omits the email key", func(t *testing.T) {
		e := base()
		e.ActorEmail = ""
		got := applyDelegationActor(&token.SessionOrAccessTokenData{ActorID: "agent-client-id", TokenID: "jti-1"}, e)

		assert.JSONEq(t, `{"on_behalf_of":"user-123","token_id":"jti-1"}`, got.Metadata)
	})
}
