package integration_tests

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	authorizerv1 "github.com/authorizerdev/authorizer/gen/go/authorizer/v1"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// flakyClientLookup fails the token layer's client-registry reads on demand
// and counts them.
type flakyClientLookup struct {
	storage.Provider
	down    atomic.Bool
	lookups atomic.Int64
}

func (s *flakyClientLookup) GetClientByClientID(ctx context.Context, clientID string) (*schemas.Client, error) {
	s.lookups.Add(1)
	if s.down.Load() {
		return nil, errors.New("simulated: database unreachable")
	}
	return s.Provider.GetClientByClientID(ctx, clientID)
}

func withFlakyClientLookup(t *testing.T, setup func() *testSetup) (*testSetup, *flakyClientLookup) {
	t.Helper()
	var flaky *flakyClientLookup
	ts := withTokenStorage(t, func(sp storage.Provider) storage.Provider {
		flaky = &flakyClientLookup{Provider: sp}
		return flaky
	}, setup)
	require.NotNil(t, flaky)
	return ts, flaky
}

// gqlProfile posts a profile query and returns the first error's
// extensions.code ("" on success).
func gqlProfile(t *testing.T, ts *testSetup, access string) string {
	t.Helper()
	w := sendTestRequest(t, setupTestRouter(ts), http.MethodPost, "/graphql", `{"query":"{ profile { id } }"}`, map[string]string{
		"Content-Type":     "application/json",
		"Authorization":    "Bearer " + access,
		"Origin":           "http://localhost:3000",
		"X-Authorizer-URL": testAuthorizerHost(ts),
	})
	var out struct {
		Data   map[string]any `json:"data"`
		Errors []struct {
			Message    string         `json:"message"`
			Extensions map[string]any `json:"extensions"`
		} `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out), w.Body.String())
	if len(out.Errors) == 0 {
		require.NotNil(t, out.Data["profile"], w.Body.String())
		return ""
	}
	code, _ := out.Errors[0].Extensions["code"].(string)
	return code
}

// A client-registry outage while validating an admin-created client's token is
// reported as unavailable on every transport, never as unauthenticated (which
// SDKs treat as a logout) and never as success.
func TestFirstPartyAudienceOutageIsUnavailable(t *testing.T) {
	t.Run("graphql", func(t *testing.T) {
		ts, flaky := withFlakyClientLookup(t, func() *testSetup { return initTestSetup(t, getTestConfig()) })
		_, ctx := createContext(ts)
		user := signUpUser(t, ts, ctx)
		host := testAuthorizerHost(ts)

		cached := addTestClient(t, ts, constants.ClientKindInteractive, true)
		cachedToken := mintClientAccessToken(t, ts, user, host, cached.ClientID, "")
		require.Equal(t, "", gqlProfile(t, ts, cachedToken))
		require.Equal(t, int64(1), flaky.lookups.Load())
		require.Equal(t, "", gqlProfile(t, ts, cachedToken))
		assert.Equal(t, int64(1), flaky.lookups.Load(), "a repeat request is answered from the cache")

		uncached := addTestClient(t, ts, constants.ClientKindInteractive, true)
		uncachedToken := mintClientAccessToken(t, ts, user, host, uncached.ClientID, "")
		deploymentToken := mintClientAccessToken(t, ts, user, host, "", "")
		dynamic := addTestClient(t, ts, constants.ClientKindDynamic, true)
		dynamicToken := mintClientAccessToken(t, ts, user, host, dynamic.ClientID, "")

		flaky.down.Store(true)
		assert.Equal(t, "UNAVAILABLE", gqlProfile(t, ts, uncachedToken))
		assert.Equal(t, "UNAVAILABLE", gqlProfile(t, ts, dynamicToken), "an unverifiable audience is never accepted")
		assert.Equal(t, "", gqlProfile(t, ts, cachedToken), "a cached client rides out the outage")
		before := flaky.lookups.Load()
		assert.Equal(t, "", gqlProfile(t, ts, deploymentToken))
		assert.Equal(t, before, flaky.lookups.Load(), "the deployment client is never looked up")

		flaky.down.Store(false)
		assert.Equal(t, "", gqlProfile(t, ts, uncachedToken), "the outage is not remembered")
		assert.Equal(t, "UNAUTHENTICATED", gqlProfile(t, ts, dynamicToken), "a self-registered client is still refused")
	})

	t.Run("grpc", func(t *testing.T) {
		var conn *grpc.ClientConn
		ts, flaky := withFlakyClientLookup(t, func() *testSetup {
			c, s := bootGRPCBufconn(t)
			conn = c
			return s
		})
		c := authorizerv1.NewAuthorizerServiceClient(conn)
		_, ctx := createContext(ts)
		user := signUpUser(t, ts, ctx)
		host := grpcIssuer(t, c)
		client := addTestClient(t, ts, constants.ClientKindInteractive, true)

		flaky.down.Store(true)
		_, err := c.Profile(bearerCtx(mintClientAccessToken(t, ts, user, host, client.ClientID, "")), &authorizerv1.ProfileRequest{})
		require.Error(t, err)
		assert.Equal(t, codes.Unavailable, status.Code(err))
		_, err = c.Profile(bearerCtx(mintClientAccessToken(t, ts, user, host, "", "")), &authorizerv1.ProfileRequest{})
		assert.NoError(t, err, "the deployment client is unaffected by the outage")

		flaky.down.Store(false)
		_, err = c.Profile(bearerCtx(mintClientAccessToken(t, ts, user, host, client.ClientID, "")), &authorizerv1.ProfileRequest{})
		assert.NoError(t, err)
		dynamic := addTestClient(t, ts, constants.ClientKindDynamic, true)
		_, err = c.Profile(bearerCtx(mintClientAccessToken(t, ts, user, host, dynamic.ClientID, "")), &authorizerv1.ProfileRequest{})
		assert.Equal(t, codes.Unauthenticated, status.Code(err))
	})

	t.Run("rest", func(t *testing.T) {
		var base string
		ts, flaky := withFlakyClientLookup(t, func() *testSetup {
			b, s := bootRESTGatewayWithSetup(t)
			base = b
			return s
		})
		_, ctx := createContext(ts)
		user := signUpUser(t, ts, ctx)
		host := restIssuer(t, base)
		get := func(access string) int {
			req, _ := http.NewRequest(http.MethodGet, base+"/v1/profile", nil)
			req.Header.Set("Authorization", "Bearer "+access)
			res, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			_ = res.Body.Close()
			return res.StatusCode
		}
		client := addTestClient(t, ts, constants.ClientKindInteractive, true)

		flaky.down.Store(true)
		assert.Equal(t, http.StatusServiceUnavailable, get(mintClientAccessToken(t, ts, user, host, client.ClientID, "")))
		assert.Equal(t, http.StatusOK, get(mintClientAccessToken(t, ts, user, host, "", "")))

		flaky.down.Store(false)
		assert.Equal(t, http.StatusOK, get(mintClientAccessToken(t, ts, user, host, client.ClientID, "")))
		dynamic := addTestClient(t, ts, constants.ClientKindDynamic, true)
		assert.Equal(t, http.StatusUnauthorized, get(mintClientAccessToken(t, ts, user, host, dynamic.ClientID, "")))
	})
}
