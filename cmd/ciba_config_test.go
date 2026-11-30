package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/authorizerdev/authorizer/internal/config"
)

func validCIBAConfig(url string) *config.Config {
	return &config.Config{
		EnableCIBA: true, AuthorizerURL: url,
		CIBARequestTTL: 300, CIBAPollInterval: 5,
		CIBAMaxRequestsPerUser: 3, CIBAMaxRequestsPerUserTotal: 10, CIBAStepUpMaxAge: 300,
	}
}

func TestValidateCIBAConfig(t *testing.T) {
	assert.NoError(t, validateCIBAConfig(&config.Config{EnableCIBA: false, AuthorizerURL: "http://auth.example.com"}),
		"off never fails")
	for _, u := range []string{"https://auth.example.com", "http://localhost:8080", "http://127.0.0.1:8080", "http://[::1]:8080"} {
		assert.NoError(t, validateCIBAConfig(validCIBAConfig(u)), u)
	}
	for _, u := range []string{"http://auth.example.com", "", "auth.example.com"} {
		assert.Error(t, validateCIBAConfig(validCIBAConfig(u)), "CIBA §7 requires TLS: %q", u)
	}
	t.Run("non-atomic memory stores need Redis", func(t *testing.T) {
		for _, db := range []string{"dynamodb", "cassandradb", "scylladb"} {
			c := validCIBAConfig("https://auth.example.com")
			c.DatabaseType = db
			assert.Error(t, validateCIBAConfig(c), db)
			c.RedisURL = "redis://localhost:6379"
			assert.NoError(t, validateCIBAConfig(c), db+" with redis")
		}
		c := validCIBAConfig("https://auth.example.com")
		c.DatabaseType = "postgres"
		assert.NoError(t, validateCIBAConfig(c))
	})
	for name, mutate := range map[string]func(*config.Config){
		"ttl too long":      func(c *config.Config) { c.CIBARequestTTL = 601 },
		"ttl zero":          func(c *config.Config) { c.CIBARequestTTL = 0 },
		"interval zero":     func(c *config.Config) { c.CIBAPollInterval = 0 },
		"interval one":      func(c *config.Config) { c.CIBAPollInterval = 1 },
		"cap zero":          func(c *config.Config) { c.CIBAMaxRequestsPerUser = 0 },
		"step-up zero":      func(c *config.Config) { c.CIBAStepUpMaxAge = 0 },
		"empty detail type": func(c *config.Config) { c.CIBAAuthorizationDetailsTypes = []string{" "} },
	} {
		c := validCIBAConfig("https://auth.example.com")
		mutate(c)
		assert.Error(t, validateCIBAConfig(c), name)
	}
}

func TestCIBAStartupWarnings(t *testing.T) {
	assert.Empty(t, cibaStartupWarnings(&config.Config{EnableCIBA: false}))

	c := validCIBAConfig("https://auth.example.com")
	c.IsEmailServiceEnabled = true
	c.EnableBasicAuthentication = true
	c.AllowedOrigins = []string{"*"}
	assert.Empty(t, cibaStartupWarnings(c))

	c.AllowedOrigins = []string{"https://app.example.com"}
	c.IsEmailServiceEnabled = false
	c.EnableBasicAuthentication = false
	c.EnableMagicLinkLogin = true
	w := strings.Join(cibaStartupWarnings(c), "\n")
	assert.Contains(t, w, "SMTP")
	assert.Contains(t, w, "magic link")
	assert.Contains(t, w, "--allowed-origins")
}
