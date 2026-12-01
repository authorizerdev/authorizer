package mcp

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
)

// TestStampAuth: with no Authorization header nothing is stamped. There is no
// process-wide fallback credential (the stdio transport that had one was
// removed in 2.5.0).
func TestStampAuth(t *testing.T) {
	s := &Server{}
	for _, h := range []http.Header{nil, {}} {
		_, ok := metadata.FromOutgoingContext(s.stampAuth(context.Background(), h))
		assert.False(t, ok)
	}
}

// TestStampAuthPerRequest pins the property that makes one HTTP MCP server able
// to serve many callers: identity comes from the request, not the process.
//
// It also pins what must NOT cross. transport.MetaFromGRPC reconstructs cookies
// and x-authorizer-url from gRPC metadata, so forwarding headers wholesale would
// hand the auth path of an audience-bound surface a browser session cookie or a
// caller-chosen host. The interceptor refuses those anyway, but the bridge must
// not offer them.
func TestStampAuthPerRequest(t *testing.T) {
	t.Run("the request's Authorization is forwarded", func(t *testing.T) {
		s := &Server{}
		h := http.Header{}
		h.Set("Authorization", "Bearer caller-token")

		md, ok := metadata.FromOutgoingContext(s.stampAuth(context.Background(), h))
		require.True(t, ok)
		assert.Equal(t, []string{"Bearer caller-token"}, md.Get("authorization"),
			"an HTTP caller must be attributed to themselves")
		assert.Empty(t, md.Get("x-authorizer-url"),
			"--url is mandatory for HTTP MCP, so a host hint is at best redundant and at worst caller-controlled")
	})

	t.Run("cookies and other headers never cross", func(t *testing.T) {
		s := &Server{}
		h := http.Header{}
		h.Set("Authorization", "Bearer caller-token")
		h.Set("Cookie", "authorizer_session=abc")
		h.Set("X-Authorizer-URL", "https://evil.example.com")
		h.Set("X-Authorizer-Admin-Secret", "hunter2")

		md, ok := metadata.FromOutgoingContext(s.stampAuth(context.Background(), h))
		require.True(t, ok)
		assert.Equal(t, []string{"Bearer caller-token"}, md.Get("authorization"))
		assert.Empty(t, md.Get("cookie"))
		assert.Empty(t, md.Get("x-authorizer-url"))
		assert.Empty(t, md.Get("x-authorizer-admin-secret"))
		assert.Len(t, md, 1, "exactly one header crosses the bridge")
	})
}
