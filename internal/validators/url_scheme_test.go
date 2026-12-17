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

	t.Run("http entry admits http and the https upgrade", func(t *testing.T) {
		allowed := []string{"http://app.example.com"}
		assert.True(t, IsValidOrigin("http://app.example.com", allowed))
		assert.True(t, IsValidRedirectURI("http://app.example.com/cb", allowed, host))
		assert.True(t, IsValidOrigin("https://app.example.com", allowed))
		assert.True(t, IsValidRedirectURI("https://app.example.com/cb", allowed, host))
		assert.False(t, IsValidOrigin("https://evil.example.com", allowed))
	})

	t.Run("default ports", func(t *testing.T) {
		https := []string{"https://app.example.com"}
		assert.True(t, IsValidOrigin("https://app.example.com:443", https))
		assert.True(t, IsValidRedirectURI("https://app.example.com:443/cb", https, host))
		assert.False(t, IsValidOrigin("http://app.example.com:443", https),
			"cleartext is refused under an https entry whatever the port")
		assert.False(t, IsValidOrigin("http://app.example.com:80", https))

		httpsWithPort := []string{"https://app.example.com:443"}
		assert.True(t, IsValidOrigin("https://app.example.com", httpsWithPort))
		assert.False(t, IsValidOrigin("http://app.example.com", httpsWithPort))

		http := []string{"http://app.example.com:80"}
		assert.True(t, IsValidOrigin("http://app.example.com", http))
		assert.True(t, IsValidOrigin("https://app.example.com", http))
		assert.True(t, IsValidOrigin("https://app.example.com:443", http))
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
		assert.True(t, IsValidOrigin("https://localhost:3000", allowed))
		assert.False(t, IsValidOrigin("http://localhost:4000", allowed))
		assert.False(t, IsValidOrigin("https://localhost:4000", allowed))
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

// The scheme rule across both callers. Under an https entry only https is
// admitted (the downgrade is refused); an http entry and a scheme-less entry
// admit http and https on the same host and port, as 2.5.2 did. Default ports
// are normalised on both sides.
func TestAllowListSchemeMatrix(t *testing.T) {
	const host = "https://auth.example.com"
	cases := []struct {
		entry, candidate string
		want             bool
	}{
		// https entry: https only.
		{"https://app.com", "https://app.com", true},
		{"https://app.com", "https://app.com:443", true},
		{"https://app.com", "HTTPS://app.com", true},
		{"https://app.com", "http://app.com", false},
		{"https://app.com", "http://app.com:80", false},
		{"https://app.com", "http://app.com:443", false},
		{"https://app.com", "HTTP://app.com", false},
		{"https://app.com", "https://app.com:8443", false},
		{"https://app.com:443", "http://app.com", false},
		{"https://app.com:8443", "https://app.com:8443", true},
		{"https://app.com:8443", "http://app.com:8443", false},
		{"https://localhost:3000", "http://localhost:3000", false},
		{"https://*.app.com", "https://a.app.com", true},
		{"https://*.app.com", "http://a.app.com", false},
		{"HTTPS://app.com", "https://app.com", true},
		{"HTTPS://app.com", "http://app.com", false},
		{" https://app.com ", "http://app.com", false},
		{"https://app.com/callback", "http://app.com", false},

		// http entry: http, and https on the same host and port.
		{"http://app.com", "http://app.com", true},
		{"http://app.com", "https://app.com", true},
		{"http://app.com", "https://app.com:443", true},
		{"http://app.com", "HTTPS://app.com", true},
		{"http://app.com", "https://app.com:8443", false},
		{"http://app.com", "https://evil.com", false},
		{"http://app.com:80", "https://app.com", true},
		{"http://localhost:3000", "https://localhost:3000", true},
		{"http://localhost:3000", "https://localhost:3001", false},
		{"http://localhost", "https://localhost", true},
		{"http://*.app.com", "https://a.app.com", true},
		{"http://*.app.com", "https://app.com", false},
		{"Http://app.com", "https://app.com", true},

		// No scheme: both.
		{"app.com", "http://app.com", true},
		{"app.com", "https://app.com", true},
		{"*.app.com", "http://a.app.com", true},
		{"*.app.com", "https://a.app.com", true},
		{"app.com:8443", "https://app.com:8443", true},
		{"app.com:8443", "http://app.com:8443", true},
		{"app.com:8443", "https://app.com", false},
	}
	for _, tc := range cases {
		t.Run(tc.entry+" <- "+tc.candidate, func(t *testing.T) {
			allowed := []string{tc.entry}
			assert.Equal(t, tc.want, IsValidOrigin(tc.candidate, allowed), "cors")
			assert.Equal(t, tc.want, IsValidRedirectURI(tc.candidate+"/cb", allowed, host), "redirect")
		})
	}
}
