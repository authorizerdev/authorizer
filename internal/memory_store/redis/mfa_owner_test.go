package redis

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestMFAOwnerKeyIsInvisibleToOlderReleases: they find an MFA session's owner
// with the glob "mfa_session_*:<key>" and fail on a second match.
func TestMFAOwnerKeyIsInvisibleToOlderReleases(t *testing.T) {
	require.False(t, strings.HasPrefix(mfaOwnerPrefix, mfaSessionPrefix))
}
