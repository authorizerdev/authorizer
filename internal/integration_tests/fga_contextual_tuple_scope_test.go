package integration_tests

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	authorizerv1 "github.com/authorizerdev/authorizer/gen/go/authorizer/v1"
	"github.com/authorizerdev/authorizer/internal/authorization/engine"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/grpcsrv"
	"github.com/authorizerdev/authorizer/internal/parsers"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

const contextualScopeModel = `model
  schema 1.1
type user
type team
  relations
    define member: [user]
type folder
  relations
    define viewer: [user, team#member]
type document
  relations
    define parent: [folder]
    define viewer: [user, team#member] or viewer from parent
`

// writeContextualScopeTuples stores grants the test caller is not part of.
func writeContextualScopeTuples(t *testing.T, eng engine.AuthorizationEngine) {
	t.Helper()
	ctx := context.Background()
	_, err := eng.WriteModel(ctx, contextualScopeModel)
	require.NoError(t, err)
	require.NoError(t, eng.WriteTuples(ctx, []engine.TupleKey{
		{User: "folder:acquisitions", Relation: "parent", Object: "document:merger-plan"},
		{User: "team:board#member", Relation: "viewer", Object: "document:layoffs"},
		{User: "user:alice", Relation: "member", Object: "team:board"},
	}))
}

// TestFGAContextualTuplesCannotRevealStoredTuples: a caller that is not a
// super-admin cannot use contextual tuples to learn stored relationships it
// cannot read (gRPC transport, ordinary user token).
func TestFGAContextualTuplesCannotRevealStoredTuples(t *testing.T) {
	cfg := getTestConfig()
	ts, eng := initFGATestSetup(t, cfg)
	ctx := context.Background()
	writeContextualScopeTuples(t, eng)

	srv, err := grpcsrv.New(":0", &grpcsrv.Dependencies{
		Log: ts.Logger, Config: cfg, ServiceProvider: ts.ServiceProvider, TokenProvider: ts.TokenProvider,
	})
	require.NoError(t, err)
	lis := bufconn.Listen(1 << 20)
	go func() { _ = srv.GRPCServer().Serve(lis) }()
	t.Cleanup(srv.GRPCServer().Stop)
	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	c := authorizerv1.NewAuthorizerServiceClient(conn)

	email := "ctxscope_" + uuid.New().String() + "@authorizer.dev"
	_, err = c.Signup(ctx, &authorizerv1.SignupRequest{Email: email, Password: "Password@123", ConfirmPassword: "Password@123"})
	require.NoError(t, err)
	login, err := c.Login(ctx, &authorizerv1.LoginRequest{Email: email, Password: "Password@123"})
	require.NoError(t, err)
	me := "user:" + login.GetUser().GetId()
	actx := bearerCtx(login.GetAccessToken())

	ask := func(object string, ctxTuple *authorizerv1.FgaTupleInput) (bool, error) {
		in := &authorizerv1.PermissionCheckInput{Relation: "viewer", Object: object}
		if ctxTuple != nil {
			in.ContextualTuples = []*authorizerv1.FgaTupleInput{ctxTuple}
		}
		res, err := c.CheckPermissions(actx, &authorizerv1.CheckPermissionsRequest{Checks: []*authorizerv1.PermissionCheckInput{in}})
		if err != nil {
			return false, err
		}
		return res.GetResults()[0].GetAllowed(), nil
	}
	requireDenied := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
	}

	t.Run("baseline without contextual tuples", func(t *testing.T) {
		got, err := ask("document:merger-plan", nil)
		require.NoError(t, err)
		assert.False(t, got)
		got, err = ask("document:layoffs", nil)
		require.NoError(t, err)
		assert.False(t, got)
	})

	t.Run("a tuple on another object cannot probe a stored parent", func(t *testing.T) {
		in, errIn := ask("document:merger-plan", &authorizerv1.FgaTupleInput{User: me, Relation: "viewer", Object: "folder:acquisitions"})
		out, errOut := ask("document:merger-plan", &authorizerv1.FgaTupleInput{User: me, Relation: "viewer", Object: "folder:marketing"})
		requireDenied(t, errIn)
		requireDenied(t, errOut)
		assert.Equal(t, out, in, "the answer must not depend on stored tuples the caller cannot read")
	})

	t.Run("a tuple on another object cannot probe a stored team grant", func(t *testing.T) {
		board, errBoard := ask("document:layoffs", &authorizerv1.FgaTupleInput{User: me, Relation: "member", Object: "team:board"})
		other, errOther := ask("document:layoffs", &authorizerv1.FgaTupleInput{User: me, Relation: "member", Object: "team:engineering"})
		requireDenied(t, errBoard)
		requireDenied(t, errOther)
		assert.Equal(t, other, board, "the answer must not depend on stored tuples the caller cannot read")
	})

	t.Run("a tuple naming the caller on the checked object still works", func(t *testing.T) {
		got, err := ask("document:layoffs", &authorizerv1.FgaTupleInput{User: me, Relation: "viewer", Object: "document:layoffs"})
		require.NoError(t, err)
		assert.True(t, got)
	})

	t.Run("a tuple naming another user is refused", func(t *testing.T) {
		_, err := ask("document:layoffs", &authorizerv1.FgaTupleInput{User: "user:alice", Relation: "viewer", Object: "document:layoffs"})
		requireDenied(t, err)
	})

	t.Run("a userset tuple is refused", func(t *testing.T) {
		_, err := ask("document:layoffs", &authorizerv1.FgaTupleInput{User: "team:board#member", Relation: "viewer", Object: "document:layoffs"})
		requireDenied(t, err)
	})

	t.Run("a bare id without the user type is refused", func(t *testing.T) {
		_, err := ask("document:layoffs", &authorizerv1.FgaTupleInput{User: login.GetUser().GetId(), Relation: "viewer", Object: "document:layoffs"})
		requireDenied(t, err)
	})

	t.Run("one out-of-scope tuple among in-scope ones refuses the request", func(t *testing.T) {
		in := &authorizerv1.PermissionCheckInput{Relation: "viewer", Object: "document:layoffs",
			ContextualTuples: []*authorizerv1.FgaTupleInput{
				{User: me, Relation: "viewer", Object: "document:layoffs"},
				{User: me, Relation: "member", Object: "team:board"},
			}}
		_, err := c.CheckPermissions(actx, &authorizerv1.CheckPermissionsRequest{Checks: []*authorizerv1.PermissionCheckInput{
			{Relation: "viewer", Object: "document:merger-plan"}, in,
		}})
		requireDenied(t, err)
	})
}

// TestFGAContextualTuplesSuperAdminUnrestricted: the scope rule applies only
// to callers that are not super-admins (GraphQL transport).
func TestFGAContextualTuplesSuperAdminUnrestricted(t *testing.T) {
	cfg := getTestConfig()
	ts, eng := initFGATestSetup(t, cfg)
	_, ctx := createContext(ts)
	writeContextualScopeTuples(t, eng)

	userToken := testAccessToken(t, ts)
	claims, err := ts.TokenProvider.ParseJWTToken(userToken)
	require.NoError(t, err)
	me := "user:" + claims["sub"].(string)

	check := func(user *string, tuple *model.FgaTupleInput) (*model.CheckPermissionsResponse, error) {
		return ts.GraphQLProvider.CheckPermissions(ctx, &model.CheckPermissionsInput{
			User: user,
			Checks: []*model.PermissionCheckInput{{
				Relation: "viewer", Object: "document:layoffs",
				ContextualTuples: []*model.FgaTupleInput{tuple},
			}},
		})
	}

	t.Run("a regular user is refused a tuple on another object", func(t *testing.T) {
		clearCookies(ts)
		ts.GinContext.Request.Header.Set("Authorization", "Bearer "+userToken)
		_, err := check(nil, &model.FgaTupleInput{User: me, Relation: "member", Object: "team:board"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "contextual tuples must name the caller")
	})

	t.Run("a regular user keeps an in-scope tuple", func(t *testing.T) {
		clearCookies(ts)
		ts.GinContext.Request.Header.Set("Authorization", "Bearer "+userToken)
		res, err := check(nil, &model.FgaTupleInput{User: me, Relation: "viewer", Object: "document:layoffs"})
		require.NoError(t, err)
		assert.True(t, res.Results[0].Allowed)
	})

	t.Run("a super-admin may send any contextual tuple", func(t *testing.T) {
		ts.GinContext.Request.Header.Del("Authorization")
		setAdminCookie(t, ts)
		bob := "user:bob"
		res, err := check(&bob, &model.FgaTupleInput{User: bob, Relation: "member", Object: "team:board"})
		require.NoError(t, err)
		assert.True(t, res.Results[0].Allowed, "a super-admin keeps hypothetical tuples that combine with stored ones")

		setAdminCookie(t, ts)
		res, err = check(&bob, &model.FgaTupleInput{User: bob, Relation: "member", Object: "team:engineering"})
		require.NoError(t, err)
		assert.False(t, res.Results[0].Allowed)
	})
}

// TestFGAContextualTuplesScopeOverMCP: the MCP check_permissions tool goes
// through the same service rule.
func TestFGAContextualTuplesScopeOverMCP(t *testing.T) {
	cfg := getTestConfig()
	cfg.AuthorizerURL = "https://auth.example.com"
	cfg.MCPEnabled = true
	ts, eng := initFGATestSetup(t, cfg)
	_, ctx := createContext(ts)
	writeContextualScopeTuples(t, eng)
	parsers.SetTrustedURL(cfg.AuthorizerURL)
	t.Cleanup(func() { parsers.SetTrustedURL("") })

	router := mcpRouter(t, ts, cfg)
	now := int64(1)
	user, err := ts.StorageProvider.AddUser(ctx, &schemas.User{
		Email:           refs.NewStringRef("ctxscope_mcp_" + uuid.NewString() + "@authorizer.dev"),
		EmailVerifiedAt: &now,
		SignupMethods:   constants.AuthRecipeMethodBasicAuth,
		Roles:           "user",
	})
	require.NoError(t, err)
	bearer := mintStatefulAccessToken(t, ts, user, cfg.MCPResource())
	require.Equal(t, http.StatusOK, mcpPost(t, router, bearer, initializeRPC).Code)
	me := "user:" + user.ID

	call := func(t *testing.T, relation, object string) (bool, string) {
		t.Helper()
		w := mcpPost(t, router, bearer, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{`+
			`"name":"check_permissions","arguments":{"checks":[{"relation":"viewer","object":"document:layoffs",`+
			`"contextual_tuples":[{"user":"`+me+`","relation":"`+relation+`","object":"`+object+`"}]}]}}}`)
		require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
		var resp struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.NotEmpty(t, resp.Result.Content)
		return resp.Result.IsError, resp.Result.Content[0].Text
	}

	t.Run("out-of-scope tuple is refused", func(t *testing.T) {
		isErr, text := call(t, "member", "team:board")
		assert.True(t, isErr)
		assert.Contains(t, text, "contextual tuples must name the caller")
	})

	t.Run("in-scope tuple is answered", func(t *testing.T) {
		isErr, text := call(t, "viewer", "document:layoffs")
		assert.False(t, isErr, text)
		assert.Contains(t, text, `"allowed":true`)
	})
}
