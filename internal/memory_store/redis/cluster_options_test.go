package redis

import (
	"crypto/tls"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestClusterOptionsKeepTLSAndCredentials: these used to be dropped, so a
// rediss:// cluster was reached in plaintext and without a password.
func TestClusterOptionsKeepTLSAndCredentials(t *testing.T) {
	opt, err := clusterOptions([]string{"rediss://user:p%40ss@a.example:6379", "b.example:6379"})
	require.NoError(t, err)
	require.Equal(t, []string{"a.example:6379", "b.example:6379"}, opt.Addrs)
	require.Equal(t, "user", opt.Username)
	require.Equal(t, "p@ss", opt.Password)
	require.NotNil(t, opt.TLSConfig, "rediss:// must use TLS")
	require.False(t, opt.TLSConfig.InsecureSkipVerify)
	require.GreaterOrEqual(t, opt.TLSConfig.MinVersion, uint16(tls.VersionTLS12))
	require.Empty(t, opt.TLSConfig.ServerName, "node b must not be verified as node a")

	opt, err = clusterOptions([]string{"redis://a.example:6379", "b.example:6379"})
	require.NoError(t, err)
	require.Nil(t, opt.TLSConfig)
	require.Empty(t, opt.Username)
	require.Empty(t, opt.Password)
}

// TestClusterOptionsRecoverFromADeadNode: waiting 60 seconds for a dead node kept
// requests failing for a minute after its replica had taken over.
func TestClusterOptionsRecoverFromADeadNode(t *testing.T) {
	opt, err := clusterOptions([]string{"redis://a.example:6379", "b.example:6379"})
	require.NoError(t, err)
	require.LessOrEqual(t, opt.DialTimeout*time.Duration(opt.DialerRetries), 5*time.Second)
	require.Positive(t, opt.DialerRetries, "0 means the client's default of 5")
	require.Positive(t, opt.ClusterStateReloadInterval, "0 means the client's default of 60s")
	require.LessOrEqual(t, opt.ClusterStateReloadInterval, 10*time.Second)
}
