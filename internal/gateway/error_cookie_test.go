package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// TestErrorHandlerKeepsCookies: a sign-out that is finished later fails, yet the
// browser must still be told to forget its cookie.
func TestErrorHandlerKeepsCookies(t *testing.T) {
	ctx := runtime.NewServerMetadataContext(context.Background(),
		runtime.ServerMetadata{HeaderMD: metadata.Pairs("Set-Cookie", "a=; Max-Age=0", "other", "x")})
	w := httptest.NewRecorder()
	errorHandler(ctx, nil, nil, w, nil, status.Error(codes.Unavailable, "later"))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.Equal(t, []string{"a=; Max-Age=0"}, w.Header().Values("Set-Cookie"))
	require.Empty(t, w.Header().Values("Other"))
}
