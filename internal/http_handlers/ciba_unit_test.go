package http_handlers

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

func TestValidBindingMessage(t *testing.T) {
	assert.True(t, validBindingMessage("Pay $40 to Acme Corp"))
	assert.True(t, validBindingMessage(strings.Repeat("é", 64)), "64 characters, not bytes")
	assert.False(t, validBindingMessage(""))
	assert.False(t, validBindingMessage(strings.Repeat("a", 65)))
	for _, bad := range []string{"a\u202eb", "a\u200bb", "a\nb", "a\x00b", "\xff", "a\u2028b", "a\u2029b"} {
		assert.False(t, validBindingMessage(bad), "%q", bad)
	}
}

func TestParseAuthorizationDetails(t *testing.T) {
	allowed := []string{"payment_initiation"}
	ok := []string{
		`[{"type":"payment_initiation"}]`,
		`[{"type":"payment_initiation","actions":["initiate"],"locations":["https://api.example.com"],"identifier":"inv-1","amount":40.5,"urgent":true}]`,
	}
	for _, raw := range ok {
		_, err := parseAuthorizationDetails(raw, allowed)
		assert.NoError(t, err, raw)
	}
	bad := []string{
		`[]`,
		`{}`,
		`[{"type":"other"}]`,
		`[{"amount":1}]`,
		`[{"type":"payment_initiation","actions":"initiate"}]`,
		`[{"type":"payment_initiation","identifier":["a"]}]`,
		`[{"type":"payment_initiation","nested":{"a":1}}]`,
		`[{"type":"payment_initiation","list":[1,2]}]`,
		`[{"type":"payment_initiation","note":"a\u202eb"}]`,
		`[{"type":"payment_initiation"}] trailing`,
		`[` + strings.Repeat(`{"type":"payment_initiation"},`, 5) + `{"type":"payment_initiation"}]`,
		`[{"type":"payment_initiation","x":"` + strings.Repeat("a", 5000) + `"}]`,
	}
	for _, raw := range bad {
		_, err := parseAuthorizationDetails(raw, allowed)
		assert.Error(t, err, raw)
	}
	_, err := parseAuthorizationDetails(`[{"type":"payment_initiation"}]`, nil)
	assert.Error(t, err, "no configured types refuses everything")
}

func TestDisplayAuthorizationDetails(t *testing.T) {
	d, err := parseAuthorizationDetails(`[{"type":"payment_initiation","creditor":"Acme","actions":["a","b"]}]`, []string{"payment_initiation"})
	require.NoError(t, err)
	assert.Equal(t, []cibaDetailRow{
		{Key: "type", Value: "payment_initiation"},
		{Key: "actions", Value: "a, b"},
		{Key: "creditor", Value: "Acme"},
	}, displayAuthorizationDetails(d))
}

func TestIsUnderAuthorizerURL(t *testing.T) {
	base := "https://auth.example.com"
	for _, r := range []string{"https://auth.example.com", "https://auth.example.com/", "https://auth.example.com/mcp", "https://AUTH.example.com/x",
		// Scheme, port and a trailing dot do not make it a different server.
		"https://auth.example.com:443/graphql", "https://auth.example.com./graphql", "http://auth.example.com/graphql", "http://auth.example.com:80/x"} {
		assert.True(t, isUnderAuthorizerURL(r, base), r)
	}
	// A different explicit port is a different server.
	for _, r := range []string{"https://api.example.com", "https://auth.example.com.evil.example/", "https://auth.example.com:8443/"} {
		assert.False(t, isUnderAuthorizerURL(r, base), r)
	}
	// Local development: an API next to Authorizer on localhost.
	assert.False(t, isUnderAuthorizerURL("http://localhost:4002/payments", "http://localhost:8080"))
	assert.True(t, isUnderAuthorizerURL("http://localhost:8080/graphql", "http://localhost:8080"))
	assert.True(t, isUnderAuthorizerURL("http://LOCALHOST.:8080/x", "http://localhost:8080"))
	pathBase := "https://example.com/auth"
	assert.True(t, isUnderAuthorizerURL("https://example.com/auth/mcp", pathBase))
	assert.False(t, isUnderAuthorizerURL("https://example.com/authz", pathBase))
	assert.False(t, isUnderAuthorizerURL("https://example.com/api", pathBase))
}

func TestSameOrigin(t *testing.T) {
	assert.True(t, sameOrigin("https://auth.example.com", "https://auth.example.com"))
	assert.False(t, sameOrigin("", "https://auth.example.com"))
	assert.False(t, sameOrigin("null", "https://auth.example.com"))
	assert.False(t, sameOrigin("https://evil.example", "https://auth.example.com"))
	assert.False(t, sameOrigin("http://auth.example.com", "https://auth.example.com"))
}

func TestCIBAIDTokenUser(t *testing.T) {
	verified := int64(1)
	u := &schemas.User{ID: "u1", Email: refs.NewStringRef("a@b.c"), EmailVerifiedAt: &verified,
		GivenName: refs.NewStringRef("Ada"), PhoneNumber: refs.NewStringRef("+1"), Roles: "user"}
	none := cibaIDTokenUser(u, []string{"openid"})
	assert.Nil(t, none.Email)
	assert.Nil(t, none.GivenName)
	assert.Nil(t, none.PhoneNumber)
	assert.Equal(t, "u1", none.ID)
	withEmail := cibaIDTokenUser(u, []string{"openid", "email"})
	assert.Equal(t, "a@b.c", *withEmail.Email)
	assert.Nil(t, withEmail.GivenName)
	withProfile := cibaIDTokenUser(u, []string{"openid", "profile"})
	assert.Equal(t, "Ada", *withProfile.GivenName)
	assert.Nil(t, withProfile.Email)
}
