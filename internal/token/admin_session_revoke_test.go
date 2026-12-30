package token

import (
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/memory_store/storetest"
)

// TestRevokeAdminSessionEndsOnlyThatSession: admin logout must kill the session
// server-side, in every store, and leave other admins signed in.
func TestRevokeAdminSessionEndsOnlyThatSession(t *testing.T) {
	storetest.Each(t, func(t *testing.T, _ string, store memory_store.Provider) {
		log := zerolog.Nop()
		p := &provider{
			config:       &config.Config{},
			dependencies: &Dependencies{Log: &log, MemoryStoreProvider: store},
		}
		revoked, err := p.NewAdminSession()
		require.NoError(t, err)
		other, err := p.NewAdminSession()
		require.NoError(t, err)

		require.NoError(t, p.RevokeAdminSession(revoked))
		require.Error(t, p.ValidateAdminSession(revoked))
		require.NoError(t, p.ValidateAdminSession(other))

		// An empty handle names no session, so it must not end every one.
		require.NoError(t, p.RevokeAdminSession(""))
		require.NoError(t, p.ValidateAdminSession(other))
	})
}
