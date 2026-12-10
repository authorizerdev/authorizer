package validators

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// An allowlist entry that names https must not admit the cleartext http origin
// on the same host, for either caller: IsValidRedirectURI (redirect_uri,
// magic-link, forgot-password, logout, social/SAML/SSO app redirects) and
// IsValidOrigin (credentialed CORS and the CSRF origin check).
func TestSchemeBearingEntryAdmitsOnlyItsScheme(t *testing.T) {
	allowed := []string{"https://app.example.com"}
	const host = "https://auth.example.com"

	assert.False(t, IsValidRedirectURI("http://app.example.com/callback", allowed, host),
		"an https allow-list entry must not admit an http redirect_uri")
	assert.False(t, IsValidOrigin("http://app.example.com", allowed),
		"an https allow-list entry must not admit an http Origin")

	// The legitimate https origin keeps working.
	assert.True(t, IsValidRedirectURI("https://app.example.com/callback", allowed, host))
	assert.True(t, IsValidOrigin("https://app.example.com", allowed))
}

func TestSchemeBearingEntryEdgeCases(t *testing.T) {
	const host = "https://auth.example.com"

	t.Run("http entry admits only http", func(t *testing.T) {
		allowed := []string{"http://app.example.com"}
		assert.True(t, IsValidOrigin("http://app.example.com", allowed))
		assert.True(t, IsValidRedirectURI("http://app.example.com/cb", allowed, host))
		assert.False(t, IsValidOrigin("https://app.example.com", allowed))
		assert.False(t, IsValidRedirectURI("https://app.example.com/cb", allowed, host))
	})

	t.Run("default port is the same origin only for its own scheme", func(t *testing.T) {
		https := []string{"https://app.example.com"}
		assert.True(t, IsValidOrigin("https://app.example.com:443", https))
		assert.True(t, IsValidRedirectURI("https://app.example.com:443/cb", https, host))
		assert.False(t, IsValidOrigin("http://app.example.com:443", https),
			"cleartext on port 443 is not the https origin")
		assert.False(t, IsValidOrigin("https://app.example.com:80", https),
			"https on port 80 is not the default https origin")

		httpsWithPort := []string{"https://app.example.com:443"}
		assert.True(t, IsValidOrigin("https://app.example.com", httpsWithPort))
		assert.False(t, IsValidOrigin("http://app.example.com", httpsWithPort))

		http := []string{"http://app.example.com:80"}
		assert.True(t, IsValidOrigin("http://app.example.com", http))
		assert.False(t, IsValidOrigin("https://app.example.com", http))
	})

	t.Run("scheme comparison is case-insensitive", func(t *testing.T) {
		upperEntry := []string{"HTTPS://app.example.com"}
		assert.True(t, IsValidOrigin("https://app.example.com", upperEntry))
		assert.False(t, IsValidOrigin("http://app.example.com", upperEntry))

		allowed := []string{"https://app.example.com"}
		assert.True(t, IsValidRedirectURI("HTTPS://app.example.com/cb", allowed, host))
		assert.False(t, IsValidRedirectURI("HTTP://app.example.com/cb", allowed, host))
	})

	t.Run("wildcard subdomain entry with a scheme", func(t *testing.T) {
		allowed := []string{"https://*.example.com"}
		assert.True(t, IsValidOrigin("https://api.example.com", allowed))
		assert.True(t, IsValidRedirectURI("https://api.example.com/cb", allowed, host))
		assert.False(t, IsValidOrigin("http://api.example.com", allowed))
		assert.False(t, IsValidRedirectURI("http://api.example.com/cb", allowed, host))
		assert.False(t, IsValidOrigin("https://example.com", allowed), "bare domain is not a subdomain")
		assert.False(t, IsValidOrigin("https://evil-example.com", allowed))
	})

	t.Run("wildcard subdomain entry with a scheme and port", func(t *testing.T) {
		allowed := []string{"https://*.example.com:8443"}
		assert.True(t, IsValidOrigin("https://api.example.com:8443", allowed))
		assert.False(t, IsValidOrigin("http://api.example.com:8443", allowed))
		assert.False(t, IsValidOrigin("https://api.example.com", allowed))
	})

	t.Run("scheme-less entries keep admitting both schemes", func(t *testing.T) {
		for _, allowed := range [][]string{{"app.example.com"}, {"*.example.com"}} {
			candidate := "app.example.com"
			if allowed[0] == "*.example.com" {
				candidate = "api.example.com"
			}
			assert.True(t, IsValidOrigin("https://"+candidate, allowed), "%v", allowed)
			assert.True(t, IsValidOrigin("http://"+candidate, allowed), "%v", allowed)
			assert.True(t, IsValidRedirectURI("http://"+candidate+"/cb", allowed, host), "%v", allowed)
			assert.True(t, IsValidRedirectURI("https://"+candidate+"/cb", allowed, host), "%v", allowed)
		}
	})

	t.Run("localhost dev entry", func(t *testing.T) {
		allowed := []string{"http://localhost:3000"}
		assert.True(t, IsValidOrigin("http://localhost:3000", allowed))
		assert.True(t, IsValidRedirectURI("http://localhost:3000/cb", allowed, host))
		assert.False(t, IsValidOrigin("https://localhost:3000", allowed))
		assert.False(t, IsValidOrigin("http://localhost:4000", allowed))
	})

	t.Run("bare wildcard is unchanged", func(t *testing.T) {
		// CORS: allow-all, any scheme.
		assert.True(t, IsValidOrigin("http://app.example.com", []string{"*"}))
		assert.True(t, IsValidOrigin("https://app.example.com", []string{"*"}))
		// Redirects: the server's own host only.
		assert.True(t, IsValidRedirectURI("https://auth.example.com/cb", []string{"*"}, host))
		assert.False(t, IsValidRedirectURI("https://app.example.com/cb", []string{"*"}, host))
	})

	t.Run("candidate without a scheme does not match a scheme-bearing entry", func(t *testing.T) {
		assert.False(t, originMatches("https://app.example.com", "app.example.com"))
		assert.False(t, IsValidOrigin("null", []string{"https://app.example.com"}))
	})
}
