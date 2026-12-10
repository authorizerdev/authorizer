package integration_tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	authorizerv1 "github.com/authorizerdev/authorizer/gen/go/authorizer/v1"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/gateway"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/grpcsrv"
	"github.com/authorizerdev/authorizer/internal/parsers"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/token"
)

// A token issued to a self-registered (RFC 7591) client, for scope=openid only,
// must not carry the user's full first-party authority: it is refused by
// update_profile and profile, while /userinfo — which every OIDC client is
// entitled to call — still answers it, filtered to the granted scopes.
func TestSelfRegisteredClientTokenIsRefusedAtFirstPartyAPI(t *testing.T) {
	cfg := getTestConfig()
	cfg.EnableDynamicClientRegistration = true
	ts := initTestSetup(t, cfg)

	router := dcrRouter(ts)
	router.GET("/userinfo", ts.HttpProvider.UserInfoHandler())
	srv := httptest.NewServer(router)
	defer srv.Close()
	redirectURI := "http://127.0.0.1:5599/callback"

	code, body := registerClient(t, router,
		`{"client_name":"Some Third Party","redirect_uris":["`+redirectURI+`"],"token_endpoint_auth_method":"none"}`)
	require.Equal(t, http.StatusCreated, code, "%v", body)
	clientID, _ := body["client_id"].(string)

	_, sessionToken := mcpSession(t, ts, []string{"openid"})
	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	base, _ := url.Parse(srv.URL)
	jar.SetCookies(base, []*http.Cookie{{Name: constants.AppCookieName + "_session", Value: sessionToken}})

	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", "openid")
	q.Set("state", "st")
	q.Set("response_mode", "query")
	q.Set("code_challenge", s256Challenge(dcrVerifier))
	q.Set("code_challenge_method", "S256")

	resp, err := hc.Get(srv.URL + "/authorize?" + q.Encode())
	require.NoError(t, err)
	m := regexp.MustCompile(`name="consent_id" value="([^"]+)"`).FindStringSubmatch(readAll(t, resp))
	_ = resp.Body.Close()
	require.Len(t, m, 2)
	approved, err := hc.PostForm(srv.URL+"/authorize/consent", url.Values{"consent_id": {m[1]}, "action": {"approve"}})
	require.NoError(t, err)
	_ = approved.Body.Close()
	resumed, err := hc.Get(srv.URL + approved.Header.Get("Location"))
	require.NoError(t, err)
	_ = resumed.Body.Close()
	loc, _ := url.Parse(resumed.Header.Get("Location"))
	authCode := loc.Query().Get("code")
	require.NotEmpty(t, authCode)

	tr, err := http.Post(srv.URL+"/oauth/token", "application/x-www-form-urlencoded", strings.NewReader(url.Values{
		"grant_type": {"authorization_code"}, "code": {authCode}, "redirect_uri": {redirectURI},
		"client_id": {clientID}, "code_verifier": {dcrVerifier},
	}.Encode()))
	require.NoError(t, err)
	var tok map[string]any
	require.NoError(t, json.Unmarshal([]byte(readAll(t, tr)), &tok))
	_ = tr.Body.Close()
	access, _ := tok["access_token"].(string)
	require.NotEmpty(t, access, "%v", tok)
	claims, err := ts.TokenProvider.ParseJWTToken(access)
	require.NoError(t, err)
	require.Equal(t, clientID, claims["aud"])
	userID, _ := claims["sub"].(string)

	t.Run("userinfo still answers the client, scope-filtered", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/userinfo", nil)
		req.Header.Set("Authorization", "Bearer "+access)
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = res.Body.Close() }()
		require.Equal(t, http.StatusOK, res.StatusCode)
		var info map[string]any
		require.NoError(t, json.NewDecoder(res.Body).Decode(&info))
		assert.Equal(t, userID, info["sub"])
		assert.NotContains(t, info, "email", "openid alone grants no email claim")
	})

	_, ctx := createContext(ts)
	clearCookies(ts)
	ts.GinContext.Request.Header.Set("Authorization", "Bearer "+access)
	// Same issuer host as the server that minted the token.
	ts.GinContext.Request.Host = base.Host
	ts.GinContext.Request.URL.Host = base.Host

	_, vErr := ts.TokenProvider.ValidateAccessToken(ts.GinContext, access)
	assert.Error(t, vErr, "first-party validation must refuse a self-registered client's token")

	_, pErr := ts.GraphQLProvider.Profile(ctx)
	assert.Error(t, pErr, "profile must refuse a self-registered client's token")

	newEmail := "thirdparty-" + uuid.NewString() + "@example.test"
	_, upErr := ts.GraphQLProvider.UpdateProfile(ctx, &model.UpdateProfileRequest{Email: &newEmail})
	assert.Error(t, upErr, "update_profile must refuse a self-registered client's token")

	u, err := ts.StorageProvider.GetUserByID(ctx, userID)
	require.NoError(t, err)
	assert.NotEqual(t, newEmail, *u.Email, "the user's email must be unchanged")

	// The token itself is still live: the refusal is the audience rule, not a
	// side effect of the session having been revoked.
	_, uiErr := ts.TokenProvider.ValidateUserInfoAccessToken(ts.GinContext, access)
	assert.NoError(t, uiErr)
}

// mintClientAccessToken issues and registers (exactly as /oauth/token does) a
// stateful access token for user, addressed to clientID or, when resource is
// set, to that RFC 8707 resource.
func mintClientAccessToken(t *testing.T, ts *testSetup, user *schemas.User, host, clientID, resource string) string {
	t.Helper()
	nonce := uuid.NewString()
	at, exp, err := ts.TokenProvider.CreateAccessToken(&token.AuthTokenConfig{
		User:        user,
		Roles:       ts.Config.DefaultRoles,
		Scope:       []string{"openid"},
		LoginMethod: constants.AuthRecipeMethodBasicAuth,
		Nonce:       nonce,
		HostName:    host,
		ClientID:    clientID,
		Resource:    resource,
	})
	require.NoError(t, err)
	require.NoError(t, ts.MemoryStoreProvider.SetUserSession(
		constants.AuthRecipeMethodBasicAuth+":"+user.ID,
		constants.TokenTypeAccessToken+"_"+nonce,
		crypto.HashSessionValue(at), exp))
	return at
}

func addTestClient(t *testing.T, ts *testSetup, kind string, active bool) *schemas.Client {
	t.Helper()
	c, err := ts.StorageProvider.AddClient(context.Background(), &schemas.Client{
		ClientID:                "aud-" + kind + "-" + uuid.NewString(),
		Kind:                    kind,
		Name:                    "aud test " + kind + " " + uuid.NewString(),
		TokenEndpointAuthMethod: constants.TokenEndpointAuthMethodNone,
		IsActive:                active,
	})
	require.NoError(t, err)
	return c
}

func signUpUser(t *testing.T, ts *testSetup, ctx context.Context) *schemas.User {
	t.Helper()
	email := "aud_" + uuid.NewString() + "@authorizer.dev"
	password := "Password@123"
	_, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{
		Email: &email, Password: password, ConfirmPassword: password,
	})
	require.NoError(t, err)
	user, err := ts.StorageProvider.GetUserByEmail(ctx, email)
	require.NoError(t, err)
	return user
}

// Every branch of the first-party audience rule, against both
// ValidateAccessToken (GraphQL / gRPC / REST) and ValidateUserInfoAccessToken.
func TestFirstPartyAudienceRule(t *testing.T) {
	cfg := getTestConfig()
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)
	host := parsers.GetHost(ts.GinContext)
	user := signUpUser(t, ts, ctx)

	interactive := addTestClient(t, ts, constants.ClientKindInteractive, true)
	inactiveInteractive := addTestClient(t, ts, constants.ClientKindInteractive, false)
	dynamic := addTestClient(t, ts, constants.ClientKindDynamic, true)
	inactiveDynamic := addTestClient(t, ts, constants.ClientKindDynamic, false)
	deletedDynamic := addTestClient(t, ts, constants.ClientKindDynamic, true)
	deletedInteractive := addTestClient(t, ts, constants.ClientKindInteractive, true)

	cases := []struct {
		name          string
		clientID      string
		resource      string
		firstPartyOK  bool
		userInfoOK    bool
		deleteAfter   *schemas.Client
		profileViaGQL bool
	}{
		{name: "deployment client", clientID: "", firstPartyOK: true, userInfoOK: true, profileViaGQL: true},
		{name: "admin-created interactive client", clientID: interactive.ClientID, firstPartyOK: true, userInfoOK: true, profileViaGQL: true},
		// Unchanged: the rule is about who vouched for the client, not its
		// current active flag.
		{name: "deactivated admin-created interactive client", clientID: inactiveInteractive.ClientID, firstPartyOK: true, userInfoOK: true},
		{name: "self-registered client", clientID: dynamic.ClientID, firstPartyOK: false, userInfoOK: true, profileViaGQL: true},
		{name: "deactivated self-registered client", clientID: inactiveDynamic.ClientID, firstPartyOK: false, userInfoOK: true},
		{name: "deleted self-registered client", clientID: deletedDynamic.ClientID, deleteAfter: deletedDynamic, firstPartyOK: false, userInfoOK: true},
		{name: "deleted admin-created client", clientID: deletedInteractive.ClientID, deleteAfter: deletedInteractive, firstPartyOK: false, userInfoOK: true},
		{name: "never-registered opaque client", clientID: "no-such-client-" + uuid.NewString(), firstPartyOK: false, userInfoOK: true},
		{name: "metadata-document (URL) client", clientID: "https://app.example.com/client.json", firstPartyOK: false, userInfoOK: false},
		{name: "resource-bound token", clientID: interactive.ClientID, resource: "https://api.example.com", firstPartyOK: false, userInfoOK: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			access := mintClientAccessToken(t, ts, user, host, tc.clientID, tc.resource)
			if tc.deleteAfter != nil {
				require.NoError(t, ts.StorageProvider.DeleteClient(context.Background(), tc.deleteAfter))
			}
			_, ctx := createContext(ts)
			clearCookies(ts)
			ts.GinContext.Request.Header.Set("Authorization", "Bearer "+access)

			_, err := ts.TokenProvider.ValidateAccessToken(ts.GinContext, access)
			if tc.firstPartyOK {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
			_, err = ts.TokenProvider.ValidateUserInfoAccessToken(ts.GinContext, access)
			if tc.userInfoOK {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
			if tc.profileViaGQL {
				_, err = ts.GraphQLProvider.Profile(ctx)
				if tc.firstPartyOK {
					assert.NoError(t, err)
				} else {
					assert.Error(t, err)
				}
			}
		})
	}

	t.Run("service account token from client_credentials", func(t *testing.T) {
		router := gin.New()
		router.POST("/oauth/token", ts.HttpProvider.TokenHandler())
		clientID, secret := createTestClient(t, ts, ccClientScope, true)
		form := url.Values{}
		form.Set("grant_type", constants.GrantTypeClientCredentials)
		w := postClientCredentials(router, form, []string{clientID, secret})
		require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
		access, _ := decodeJSON(t, w)["access_token"].(string)
		require.NotEmpty(t, access)

		createContext(ts)
		clearCookies(ts)
		// The issuer postClientCredentials minted under.
		ts.GinContext.Request.Header.Set("X-Authorizer-URL", ccTestAuthorizerURL)
		_, err := ts.TokenProvider.ValidateAccessToken(ts.GinContext, access)
		assert.NoError(t, err, "a machine token's audience is the deployment client and is unaffected")
	})
}

// bootRESTGatewayWithSetup is bootRESTGateway, also returning the test setup.
func bootRESTGatewayWithSetup(t *testing.T) (string, *testSetup) {
	t.Helper()
	cfg := getTestConfig()
	cfg.ClientID = "test-client"
	s := initTestSetup(t, cfg)
	grpcSrv, err := grpcsrv.New(":0", &grpcsrv.Dependencies{
		Log:             s.Logger,
		Config:          cfg,
		ServiceProvider: s.ServiceProvider,
		TokenProvider:   s.TokenProvider,
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	gw, cleanup, err := gateway.Handler(ctx, grpcSrv.GRPCServer())
	require.NoError(t, err)
	t.Cleanup(cleanup)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Any("/v1/*path", gin.WrapH(gw))
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv.URL, s
}

// The same rule holds on the gRPC and REST transports, which share
// ValidateAccessToken through the auth interceptor.
func TestSelfRegisteredClientTokenIsRefusedOverGRPCAndREST(t *testing.T) {
	t.Run("grpc", func(t *testing.T) {
		conn, ts := bootGRPCBufconn(t)
		c := authorizerv1.NewAuthorizerServiceClient(conn)
		// The issuer the gRPC transport derives, taken from a token it minted.
		loginCtx := surfaceAuthCtx(t, c)
		_, err := c.Profile(loginCtx, &authorizerv1.ProfileRequest{})
		require.NoError(t, err, "a deployment-client token works over gRPC")

		_, ctx := createContext(ts)
		user := signUpUser(t, ts, ctx)
		host := grpcIssuer(t, c)

		dynamic := addTestClient(t, ts, constants.ClientKindDynamic, true)
		_, err = c.Profile(bearerCtx(mintClientAccessToken(t, ts, user, host, dynamic.ClientID, "")), &authorizerv1.ProfileRequest{})
		require.Error(t, err)
		assert.Equal(t, codes.Unauthenticated, status.Code(err))

		newEmail := "thirdparty-" + uuid.NewString() + "@example.test"
		_, err = c.UpdateProfile(bearerCtx(mintClientAccessToken(t, ts, user, host, dynamic.ClientID, "")), &authorizerv1.UpdateProfileRequest{Email: newEmail})
		require.Error(t, err)
		assert.Equal(t, codes.Unauthenticated, status.Code(err))
		u, err := ts.StorageProvider.GetUserByID(ctx, user.ID)
		require.NoError(t, err)
		assert.NotEqual(t, newEmail, *u.Email)

		interactive := addTestClient(t, ts, constants.ClientKindInteractive, true)
		_, err = c.Profile(bearerCtx(mintClientAccessToken(t, ts, user, host, interactive.ClientID, "")), &authorizerv1.ProfileRequest{})
		assert.NoError(t, err, "an admin-created client's token keeps working over gRPC")
	})

	t.Run("rest", func(t *testing.T) {
		base, ts := bootRESTGatewayWithSetup(t)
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
		dynamic := addTestClient(t, ts, constants.ClientKindDynamic, true)
		assert.Equal(t, http.StatusUnauthorized, get(mintClientAccessToken(t, ts, user, host, dynamic.ClientID, "")))
		interactive := addTestClient(t, ts, constants.ClientKindInteractive, true)
		assert.Equal(t, http.StatusOK, get(mintClientAccessToken(t, ts, user, host, interactive.ClientID, "")))
		assert.Equal(t, http.StatusOK, get(mintClientAccessToken(t, ts, user, host, "", "")))
	})
}

// grpcIssuer returns the issuer the gRPC transport stamps on tokens, read from
// a token it minted, so test-minted tokens pass the issuer check there.
func grpcIssuer(t *testing.T, c authorizerv1.AuthorizerServiceClient) string {
	t.Helper()
	email := "iss_" + uuid.NewString() + "@authorizer.dev"
	password := "Password@123"
	_, err := c.Signup(context.Background(), &authorizerv1.SignupRequest{Email: email, Password: password, ConfirmPassword: password})
	require.NoError(t, err)
	res, err := c.Login(context.Background(), &authorizerv1.LoginRequest{Email: email, Password: password})
	require.NoError(t, err)
	iss, _ := decodeJWTPayloadUnverified(t, res.GetAccessToken())["iss"].(string)
	require.NotEmpty(t, iss)
	return iss
}

// restIssuer is grpcIssuer for the REST gateway.
func restIssuer(t *testing.T, base string) string {
	t.Helper()
	email := "iss_" + uuid.NewString() + "@authorizer.dev"
	password := "Password@123"
	body := `{"email":"` + email + `","password":"` + password + `","confirm_password":"` + password + `"}`
	res, err := http.Post(base+"/v1/signup", "application/json", strings.NewReader(body))
	require.NoError(t, err)
	_ = res.Body.Close()
	res, err = http.Post(base+"/v1/login", "application/json",
		strings.NewReader(`{"email":"`+email+`","password":"`+password+`"}`))
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	require.Equal(t, http.StatusOK, res.StatusCode)
	var out map[string]any
	require.NoError(t, json.NewDecoder(res.Body).Decode(&out))
	access, _ := out["access_token"].(string)
	require.NotEmpty(t, access, "%v", out)
	iss, _ := decodeJWTPayloadUnverified(t, access)["iss"].(string)
	require.NotEmpty(t, iss)
	return iss
}
