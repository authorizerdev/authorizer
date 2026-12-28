package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestVouchedSignupMethods(t *testing.T) {
	for in, want := range map[string]string{
		"":           "",
		"basic_auth": "",
		// Near-misses must not survive on a substring.
		"basic_auth,magic_link_login":                     "magic_link_login",
		"mobile_basic_auth,mobile_otp,magic_link_login":   "magic_link_login",
		"microsoft,github,basic_auth":                     "",
		"sso,basic_auth,magic_link_login":                 "sso,magic_link_login",
		"some_future_method,magic_link_login_v2,webauthn": "",
	} {
		require.Equal(t, want, vouchedSignupMethods(in), in)
	}
}
