package http_handlers

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSSOMFARedirectURL(t *testing.T) {
	const gate = "mfa_gate=verify&mfa_methods=totp&mfa_required=1"

	t.Run("hosted login UI carries the app's redirect_uri and state", func(t *testing.T) {
		got := ssoMFARedirectURL(true, "https://auth.example.com/", "https://app.example.com/cb?x=1", "st&ate", gate)
		u, err := url.Parse(got)
		require.NoError(t, err)
		assert.Equal(t, "https://auth.example.com/app", u.Scheme+"://"+u.Host+u.Path)
		q := u.Query()
		assert.Equal(t, "1", q.Get("mfa_required"))
		assert.Equal(t, "verify", q.Get("mfa_gate"))
		assert.Equal(t, "totp", q.Get("mfa_methods"))
		assert.Equal(t, "https://app.example.com/cb?x=1", q.Get("redirect_uri"))
		assert.Equal(t, "st&ate", q.Get("state"))
	})

	t.Run("no app state (IdP-initiated) adds none", func(t *testing.T) {
		u, err := url.Parse(ssoMFARedirectURL(true, "https://auth.example.com", "https://app.example.com/cb", "", gate))
		require.NoError(t, err)
		_, has := u.Query()["state"]
		assert.False(t, has)
	})

	t.Run("login page disabled: gate parameters on the app's redirect_uri", func(t *testing.T) {
		assert.Equal(t, "https://app.example.com/cb?"+gate, ssoMFARedirectURL(false, "https://auth.example.com", "https://app.example.com/cb", "s", gate))
		assert.Equal(t, "https://app.example.com/cb?x=1&"+gate, ssoMFARedirectURL(false, "https://auth.example.com", "https://app.example.com/cb?x=1", "s", gate))
	})
}
