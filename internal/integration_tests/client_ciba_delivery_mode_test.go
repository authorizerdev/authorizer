package integration_tests

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	authorizerv1 "github.com/authorizerdev/authorizer/gen/go/authorizer/v1"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// TestClientBackchannelDeliveryMode covers the per-client CIBA opt-in on the
// admin client API: it is off by default, "poll" turns it on (stored as the
// CIBA grant in grant_types), "" turns it off, an omitted value leaves it as
// it was, and any other value is refused.
func TestClientBackchannelDeliveryMode(t *testing.T) {
	cfg := getTestConfig()
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)
	setAdminCookie(t, ts)

	create := func(t *testing.T, mode *string) *model.Client {
		t.Helper()
		res, err := ts.GraphQLProvider.CreateClient(ctx, &model.CreateClientRequest{
			Name:                         "ciba-" + uuid.NewString(),
			AllowedScopes:                []string{"openid"},
			BackchannelTokenDeliveryMode: mode,
		})
		require.NoError(t, err)
		return res.Client
	}

	t.Run("off by default", func(t *testing.T) {
		c := create(t, nil)
		assert.Nil(t, c.BackchannelTokenDeliveryMode)
		stored, err := ts.StorageProvider.GetClientByID(ctx, c.ID)
		require.NoError(t, err)
		assert.Empty(t, stored.GrantTypes)
	})

	t.Run("poll on create, then unchanged, then off", func(t *testing.T) {
		c := create(t, refs.NewStringRef("poll"))
		require.NotNil(t, c.BackchannelTokenDeliveryMode)
		assert.Equal(t, "poll", *c.BackchannelTokenDeliveryMode)
		stored, err := ts.StorageProvider.GetClientByID(ctx, c.ID)
		require.NoError(t, err)
		assert.Equal(t, constants.GrantTypeCIBA, stored.GrantTypes)

		// Omitted: unchanged.
		updated, err := ts.GraphQLProvider.UpdateClient(ctx, &model.UpdateClientRequest{
			ID: c.ID, Name: refs.NewStringRef("renamed"),
		})
		require.NoError(t, err)
		require.NotNil(t, updated.BackchannelTokenDeliveryMode)
		assert.Equal(t, "poll", *updated.BackchannelTokenDeliveryMode)

		// "": off.
		updated, err = ts.GraphQLProvider.UpdateClient(ctx, &model.UpdateClientRequest{
			ID: c.ID, BackchannelTokenDeliveryMode: refs.NewStringRef(""),
		})
		require.NoError(t, err)
		assert.Nil(t, updated.BackchannelTokenDeliveryMode)
		stored, err = ts.StorageProvider.GetClientByID(ctx, c.ID)
		require.NoError(t, err)
		assert.Empty(t, stored.GrantTypes)
	})

	t.Run("other grant types are kept", func(t *testing.T) {
		c := create(t, nil)
		stored, err := ts.StorageProvider.GetClientByID(ctx, c.ID)
		require.NoError(t, err)
		stored.GrantTypes = constants.GrantTypeClientCredentials
		_, err = ts.StorageProvider.UpdateClient(ctx, stored)
		require.NoError(t, err)

		_, err = ts.GraphQLProvider.UpdateClient(ctx, &model.UpdateClientRequest{
			ID: c.ID, BackchannelTokenDeliveryMode: refs.NewStringRef("poll"),
		})
		require.NoError(t, err)
		stored, err = ts.StorageProvider.GetClientByID(ctx, c.ID)
		require.NoError(t, err)
		assert.Equal(t, constants.GrantTypeClientCredentials+","+constants.GrantTypeCIBA, stored.GrantTypes)

		_, err = ts.GraphQLProvider.UpdateClient(ctx, &model.UpdateClientRequest{
			ID: c.ID, BackchannelTokenDeliveryMode: refs.NewStringRef(""),
		})
		require.NoError(t, err)
		stored, err = ts.StorageProvider.GetClientByID(ctx, c.ID)
		require.NoError(t, err)
		assert.Equal(t, constants.GrantTypeClientCredentials, stored.GrantTypes)
	})

	t.Run("CIBA needs openid in allowed_scopes", func(t *testing.T) {
		_, err := ts.GraphQLProvider.CreateClient(ctx, &model.CreateClientRequest{
			Name:                         "ciba-" + uuid.NewString(),
			AllowedScopes:                []string{"payments:write"},
			BackchannelTokenDeliveryMode: refs.NewStringRef("poll"),
		})
		require.Error(t, err)

		c := create(t, refs.NewStringRef("poll"))
		_, err = ts.GraphQLProvider.UpdateClient(ctx, &model.UpdateClientRequest{
			ID: c.ID, AllowedScopes: []string{"payments:write"},
		})
		require.Error(t, err, "removing openid from a CIBA client is refused")
	})

	t.Run("only service accounts can use CIBA", func(t *testing.T) {
		dyn, err := ts.StorageProvider.AddClient(ctx, &schemas.Client{
			Name: "dyn-" + uuid.NewString(), Kind: constants.ClientKindDynamic,
			AllowedScopes: "openid", IsActive: true,
		})
		require.NoError(t, err)
		_, err = ts.GraphQLProvider.UpdateClient(ctx, &model.UpdateClientRequest{
			ID: dyn.ID, BackchannelTokenDeliveryMode: refs.NewStringRef("poll"),
		})
		require.Error(t, err)
	})

	t.Run("unsupported modes are refused", func(t *testing.T) {
		for _, mode := range []string{"ping", "push", "POLL", "poll,ping"} {
			_, err := ts.GraphQLProvider.CreateClient(ctx, &model.CreateClientRequest{
				Name:                         "ciba-" + uuid.NewString(),
				AllowedScopes:                []string{"openid"},
				BackchannelTokenDeliveryMode: refs.NewStringRef(mode),
			})
			require.Error(t, err, mode)
		}
		c := create(t, nil)
		_, err := ts.GraphQLProvider.UpdateClient(ctx, &model.UpdateClientRequest{
			ID: c.ID, BackchannelTokenDeliveryMode: refs.NewStringRef("push"),
		})
		require.Error(t, err)
	})
}

// TestClientBackchannelDeliveryModeGRPC covers the same field over gRPC.
func TestClientBackchannelDeliveryModeGRPC(t *testing.T) {
	client, ts := newAdminClientWithSetup(t)
	ctx := adminCtx(ts.Config.AdminSecret)
	poll := "poll"

	created, err := client.CreateClient(ctx, &authorizerv1.CreateClientRequest{
		Name:                         "ciba-" + uuid.NewString(),
		AllowedScopes:                []string{"openid"},
		BackchannelTokenDeliveryMode: &poll,
	})
	require.NoError(t, err)
	assert.Equal(t, "poll", created.Client.GetBackchannelTokenDeliveryMode())

	got, err := client.GetClient(ctx, &authorizerv1.GetClientRequest{Id: created.Client.Id})
	require.NoError(t, err)
	assert.Equal(t, "poll", got.Client.GetBackchannelTokenDeliveryMode())

	off := ""
	updated, err := client.UpdateClient(ctx, &authorizerv1.UpdateClientRequest{
		Id: created.Client.Id, BackchannelTokenDeliveryMode: &off,
	})
	require.NoError(t, err)
	assert.Empty(t, updated.Client.GetBackchannelTokenDeliveryMode())

	bad := "ping"
	_, err = client.UpdateClient(ctx, &authorizerv1.UpdateClientRequest{
		Id: created.Client.Id, BackchannelTokenDeliveryMode: &bad,
	})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}
