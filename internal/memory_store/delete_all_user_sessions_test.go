package memory_store

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
)

// TestDeleteAllUserSessionsEndsPendingMFA: a sign-in that passed the password
// step and waits for its second factor is as much a product of the old
// credential as a finished session, so revoking a user must end it too, in
// every store, and must not touch anybody else's.
func TestDeleteAllUserSessionsEndsPendingMFA(t *testing.T) {
	for _, storeType := range memoryStoreTypesForTest() {
		t.Run(storeType, func(t *testing.T) {
			p, err := newTestMemoryStore(t, storeType)
			require.NoError(t, err)
			target, other := uuid.NewString(), uuid.NewString()
			exp := time.Now().Add(time.Minute).Unix()
			const sessionKey = constants.TokenTypeSessionToken + "_nonce"

			purposes := []string{
				constants.MFASessionPurposeVerified,
				constants.MFASessionPurposeChallenge,
				constants.MFASessionPurposePasswordReset,
			}
			// The MFA session ids are unique per user, as in production.
			for _, u := range []string{target, other} {
				require.NoError(t, p.SetUserSession(constants.AuthRecipeMethodBasicAuth+":"+u, sessionKey, "hash", exp))
				for _, purpose := range purposes {
					require.NoError(t, p.SetMfaSession(u, u+"-"+purpose, purpose, exp))
				}
			}

			require.NoError(t, p.DeleteAllUserSessions(target))

			_, err = p.GetUserSession(constants.AuthRecipeMethodBasicAuth+":"+target, sessionKey)
			require.Error(t, err)
			for _, purpose := range purposes {
				_, err = p.GetMfaSession(target, target+"-"+purpose)
				require.Error(t, err, "a pending %s MFA session outlived the revocation", purpose)
				_, _, err = p.GetMfaSessionOwner(target + "-" + purpose)
				require.Error(t, err, "a pending %s MFA session still resolves its owner", purpose)
			}

			got, err := p.GetUserSession(constants.AuthRecipeMethodBasicAuth+":"+other, sessionKey)
			require.NoError(t, err, "another user's session must survive")
			require.Equal(t, "hash", got)
			for _, purpose := range purposes {
				got, err = p.GetMfaSession(other, other+"-"+purpose)
				require.NoError(t, err, "another user's pending MFA session must survive")
				require.Equal(t, purpose, got)
			}

			// Nothing left to delete is not a failure.
			require.NoError(t, p.DeleteAllUserSessions(target))
		})
	}
}
