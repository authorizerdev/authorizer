package cmd

import (
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
)

// TestAuditLogRetentionFlagDefaults pins the defaults asked for in issue #539:
// one year of audit history (PCI DSS v4.0 10.5.1), cleaned once a day.
func TestAuditLogRetentionFlagDefaults(t *testing.T) {
	for name, want := range map[string]string{
		"audit-log-retention-period": "8760h0m0s",
		"audit-log-cleanup-interval": "24h0m0s",
	} {
		f := RootCmd.PersistentFlags().Lookup(name)
		require.NotNil(t, f, "the --%s flag must exist", name)
		assert.Equal(t, want, f.DefValue, "--%s default", name)
	}
}

// TestAuditLogRetentionFlagsParseDurations pins that both flags take Go
// duration strings, as documented (8760h, 2160h, 720h, 0).
func TestAuditLogRetentionFlagsParseDurations(t *testing.T) {
	var cfg config.Config
	fs := (&cobra.Command{}).Flags()
	fs.DurationVar(&cfg.AuditLogRetentionPeriod, "audit-log-retention-period", defaultAuditLogRetentionPeriod, "")
	fs.DurationVar(&cfg.AuditLogCleanupInterval, "audit-log-cleanup-interval", defaultAuditLogCleanupInterval, "")

	require.NoError(t, fs.Parse([]string{"--audit-log-retention-period=2160h", "--audit-log-cleanup-interval=6h"}))
	assert.Equal(t, 90*24*time.Hour, cfg.AuditLogRetentionPeriod)
	assert.Equal(t, 6*time.Hour, cfg.AuditLogCleanupInterval)

	require.NoError(t, fs.Parse([]string{"--audit-log-retention-period=0"}))
	assert.Zero(t, cfg.AuditLogRetentionPeriod)

	assert.Error(t, fs.Parse([]string{"--audit-log-retention-period=90d"}), "days are not a Go duration unit")
}

// TestValidateAuditLogRetention pins that settings which cannot mean what the
// operator asked for stop the process at boot.
func TestValidateAuditLogRetention(t *testing.T) {
	for _, tc := range []struct {
		name                string
		retention, interval time.Duration
		ok                  bool
	}{
		{"defaults", defaultAuditLogRetentionPeriod, defaultAuditLogCleanupInterval, true},
		{"disabled", 0, defaultAuditLogCleanupInterval, true},
		{"disabled with no interval", 0, 0, true},
		{"90 days every hour", 90 * 24 * time.Hour, time.Hour, true},

		// A negative period would read as "keep forever", the opposite of a
		// typo like -720h meant as 720h.
		{"negative retention", -720 * time.Hour, defaultAuditLogCleanupInterval, false},
		{"zero interval with retention on", defaultAuditLogRetentionPeriod, 0, false},
		{"negative interval with retention on", defaultAuditLogRetentionPeriod, -time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateAuditLogRetention(&config.Config{
				AuditLogRetentionPeriod: tc.retention,
				AuditLogCleanupInterval: tc.interval,
			})
			if tc.ok {
				require.NoError(t, err)
				return
			}
			assert.Error(t, err)
		})
	}
}
