package codestate

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCodeRoundTrip pins the field order. Every slot is positional, so a
// renumbering would silently move a redirect_uri into the resource check (or a
// client id into nothing at all) rather than fail to compile.
func TestCodeRoundTrip(t *testing.T) {
	t.Parallel()
	in := Code{
		Challenge:   "abc123::S256",
		Session:     "session-fingerprint",
		Nonce:       "nonce-value",
		RedirectURI: "https://app.example.com/cb?x=1&y=2",
		Resource:    "https://api.example.com/v1",
		ClientID:    "client-a",
	}
	got := DecodeCode(EncodeCode(in))
	assert.Equal(t, in, got)
}

// TestCodeDelimiterInValues is the reason every free-text field is escaped: a
// redirect_uri containing the delimiter would otherwise shift every field after
// it, so a crafted redirect could push an attacker-chosen client id into the
// slot the token endpoint compares against.
func TestCodeDelimiterInValues(t *testing.T) {
	t.Parallel()
	in := Code{
		Challenge:   "c",
		Session:     "s",
		Nonce:       "n",
		RedirectURI: "https://evil.example.com/cb?a=@@b",
		Resource:    "https://api.example.com/@@x",
		ClientID:    "client-a",
	}
	got := DecodeCode(EncodeCode(in))
	assert.Equal(t, in.RedirectURI, got.RedirectURI)
	assert.Equal(t, in.Resource, got.Resource)
	assert.Equal(t, "client-a", got.ClientID, "a delimiter in an earlier field must not shift the client id")
}

// TestDecodeCodeLegacyBlobs is the upgrade guarantee: authorization codes minted
// by an older build are still in the store when a new binary starts, and must
// stay redeemable. Missing trailing fields decode empty, and an empty ClientID
// means the token endpoint skips the binding check rather than rejecting.
func TestDecodeCodeLegacyBlobs(t *testing.T) {
	t.Parallel()

	t.Run("four segments (pre-resource, pre-client-id)", func(t *testing.T) {
		t.Parallel()
		got := DecodeCode("chal::S256@@sess@@nonce@@https%3A%2F%2Fapp.example.com%2Fcb")
		assert.Equal(t, "chal::S256", got.Challenge)
		assert.Equal(t, "sess", got.Session)
		assert.Equal(t, "nonce", got.Nonce)
		assert.Equal(t, "https://app.example.com/cb", got.RedirectURI)
		assert.Empty(t, got.Resource)
		assert.Empty(t, got.ClientID, "an old code carries no client binding, so the check must be skipped")
	})

	t.Run("five segments (pre-client-id)", func(t *testing.T) {
		t.Parallel()
		got := DecodeCode("@@sess@@nonce@@https%3A%2F%2Fapp.example.com%2Fcb@@https%3A%2F%2Fapi.example.com")
		assert.Empty(t, got.Challenge, "no PKCE is a valid state")
		assert.Equal(t, "https://api.example.com", got.Resource)
		assert.Empty(t, got.ClientID)
	})
}

func TestAuthorizeRoundTrip(t *testing.T) {
	t.Parallel()
	in := Authorize{
		Code:           "the-code",
		Challenge:      "chal::S256",
		Nonce:          "nonce",
		RedirectURI:    "https://app.example.com/cb",
		Resource:       "https://api.example.com",
		ClientID:       "client-a",
		BrowserBinding: "sha256:abc",
	}
	assert.Equal(t, in, DecodeAuthorize(EncodeAuthorize(in)))
}

// TestDecodeAuthorizeBareNonce covers the no-code-flow form, which /authorize
// writes as a naked nonce with no delimiter at all.
func TestDecodeAuthorizeBareNonce(t *testing.T) {
	t.Parallel()
	require.False(t, HasCode("just-a-nonce"))
	got := DecodeAuthorize("just-a-nonce")
	assert.Equal(t, "just-a-nonce", got.Nonce)
	assert.Empty(t, got.Code)
	assert.Empty(t, got.ClientID)
}

func TestDecodeAuthorizeLegacyBlob(t *testing.T) {
	t.Parallel()
	// Five segments: an in-flight /authorize detour started before the upgrade.
	got := DecodeAuthorize("code@@chal@@nonce@@https%3A%2F%2Fapp.example.com%2Fcb@@")
	assert.True(t, HasCode("code@@chal@@nonce@@x@@"))
	assert.Equal(t, "code", got.Code)
	assert.Equal(t, "https://app.example.com/cb", got.RedirectURI)
	assert.Empty(t, got.ClientID)
	assert.Empty(t, got.BrowserBinding, "a pre-binding blob carries no binding")
}

// awkward holds values that collide with the format's own characters, plus
// ordinary ones that must be left alone.
var awkward = []string{
	"", "nonce", "a@b", "@", "@@", "@@@", "n@@http%3A%2F%2Fx%2Fcb@@@@client", "100%", "%", "%40", "%2540", "%zz",
	"a+b c", "a+b/c==", "nönçé-日本語-🔑", "\x00\xff", "&=?#",
}

// TestRoundTripEveryField pins that no field can shift another one, whichever
// field the delimiter is in.
func TestRoundTripEveryField(t *testing.T) {
	t.Parallel()
	for _, v := range awkward {
		c := Code{Challenge: v, Session: v, Nonce: v, RedirectURI: v, Resource: v, ClientID: v}
		assert.Equal(t, c, DecodeCode(EncodeCode(c)), "%q", v)
		a := Authorize{Code: v, Challenge: v, Nonce: v, RedirectURI: v, Resource: v, ClientID: v, BrowserBinding: v}
		assert.Equal(t, a, DecodeAuthorize(EncodeAuthorize(a)), "%q", v)
		assert.True(t, HasCode(EncodeAuthorize(a)))
	}
}

// TestEncodeNonceNeverLooksLikeACode pins that the bare-nonce form cannot be
// read as a blob with a code, client and browser binding of the caller's choice.
func TestEncodeNonceNeverLooksLikeACode(t *testing.T) {
	t.Parallel()
	for _, v := range awkward {
		raw := EncodeNonce(v)
		assert.False(t, HasCode(raw), "%q", v)
		assert.Equal(t, Authorize{Nonce: v}, DecodeAuthorize(raw), "%q", v)
	}
}

// TestOrdinaryValuesKeepTheirStoredForm pins rolling-deploy interoperability:
// what a new replica writes for an ordinary request is byte-identical to what an
// older one writes, and values an older one wrote raw still decode.
func TestOrdinaryValuesKeepTheirStoredForm(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "ch_-~.::S256@@AbC+/=@@n-1+2@@https%3A%2F%2Fa.example%2Fcb@@@@client-a", EncodeCode(Code{
		Challenge: "ch_-~.::S256", Session: "AbC+/=", Nonce: "n-1+2", RedirectURI: "https://a.example/cb", ClientID: "client-a",
	}))
	assert.Equal(t, "n-1+2/=", EncodeNonce("n-1+2/="))

	assert.Equal(t, "a@b 100%", DecodeCode("c@@s@@a@b 100%@@@@@@").Nonce, "a raw value from an older build")
	assert.Equal(t, "100%", DecodeAuthorize("100%").Nonce)
}

func FuzzRoundTrip(f *testing.F) {
	for _, v := range awkward {
		f.Add(v, "challenge::S256", "client-a")
		f.Add("nonce", v, v)
	}
	f.Fuzz(func(t *testing.T, nonce, challenge, clientID string) {
		c := Code{Challenge: challenge, Session: "s", Nonce: nonce, RedirectURI: "r", Resource: challenge, ClientID: clientID}
		if got := DecodeCode(EncodeCode(c)); got != c {
			t.Fatalf("code: got %+v, want %+v", got, c)
		}
		a := Authorize{Code: "code", Challenge: challenge, Nonce: nonce, ClientID: clientID, BrowserBinding: "b"}
		if got := DecodeAuthorize(EncodeAuthorize(a)); got != a {
			t.Fatalf("authorize: got %+v, want %+v", got, a)
		}
		if raw := EncodeNonce(nonce); HasCode(raw) || DecodeAuthorize(raw) != (Authorize{Nonce: nonce}) {
			t.Fatalf("bare nonce %q stored as %q", nonce, raw)
		}
	})
}

// TestAuthorizeStateKeyIsItsOwnNamespace pins that no caller-chosen state names
// an entry of another kind, and that the key fits the state_key column whatever
// the length of state.
func TestAuthorizeStateKeyIsItsOwnNamespace(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"", "sso_flow:x", "cimd_consent_granted:u:c:h", strings.Repeat("s", 4000)} {
		key := AuthorizeStateKey(state)
		assert.True(t, strings.HasPrefix(key, "authorize_state:"), key)
		assert.LessOrEqual(t, len(key), 255)
		assert.False(t, IsCode(key), "the token endpoint must not read authorize states")
	}
	assert.NotEqual(t, AuthorizeStateKey("a"), AuthorizeStateKey("b"))

	assert.True(t, IsCode("0b0f7c1e-6f0e-4a55-9f3e-0b8d2f0b7a11"))
	assert.False(t, IsCode(""))
	assert.False(t, IsCode("cimd_consent:0b0f7c1e"))
}
