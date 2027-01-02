package integration_tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/token"
)

// A service account can introspect and revoke the client_credentials token it
// was issued. Another service account can do neither.
func TestServiceAccountIntrospectsAndRevokesOwnToken(t *testing.T) {
	ts := initTestSetup(t, getTestConfig())
	router := gin.New()
	router.POST("/oauth/revoke", ts.HttpProvider.RevokeRefreshTokenHandler())

	const secret = "service-account-secret"
	hash, err := bcrypt.GenerateFromPassword([]byte(secret), bcrypt.MinCost)
	require.NoError(t, err)
	addServiceAccount := func() *schemas.Client {
		client, err := ts.StorageProvider.AddClient(context.Background(), &schemas.Client{
			ID:                      uuid.New().String(),
			ClientID:                "sa-" + uuid.New().String(),
			Kind:                    constants.ClientKindServiceAccount,
			Name:                    "service-account-token-test",
			ClientSecret:            string(hash),
			AllowedScopes:           "openid",
			GrantTypes:              constants.GrantTypeClientCredentials,
			TokenEndpointAuthMethod: constants.TokenEndpointAuthMethodClientSecretBasic,
			IsActive:                true,
			CreatedAt:               time.Now().Unix(),
			UpdatedAt:               time.Now().Unix(),
		})
		require.NoError(t, err)
		return client
	}
	owner, other := addServiceAccount(), addServiceAccount()

	mint := func(resource string) string {
		nonce := uuid.New().String()
		machineToken, err := ts.TokenProvider.CreateMachineAuthToken(&token.AuthTokenConfig{
			ServiceAccountID: owner.ID,
			ClientID:         owner.ClientID,
			Scope:            []string{"openid"},
			Resource:         resource,
			Nonce:            nonce,
			LoginMethod:      constants.AuthRecipeMethodServiceAccount,
			HostName:         "http://localhost",
		})
		require.NoError(t, err)
		require.NoError(t, ts.MemoryStoreProvider.SetUserSession(
			constants.AuthRecipeMethodServiceAccount+":"+owner.ID,
			constants.TokenTypeAccessToken+"_"+nonce,
			machineToken.Token,
			machineToken.ExpiresAt,
		))
		return machineToken.Token
	}
	active := func(client *schemas.Client, accessToken string) bool {
		w := postIntrospect(t, ts, "token="+accessToken, client.ClientID, secret)
		require.Equal(t, http.StatusOK, w.Code)
		var body map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		return body["active"] == true
	}
	revoke := func(client *schemas.Client, accessToken string) {
		form := url.Values{"token": {accessToken}, "client_id": {client.ClientID}}
		req := httptest.NewRequest(http.MethodPost, "http://localhost/oauth/revoke", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
	}

	accessToken, second := mint(""), mint("")
	assert.True(t, active(owner, accessToken), "the owner's live token is active")
	assert.False(t, active(other, accessToken), "another client learns nothing")

	revoke(other, accessToken)
	assert.True(t, accessTokenStillValidates(t, ts, accessToken), "another client cannot revoke it")
	revoke(owner, accessToken)
	assert.False(t, accessTokenStillValidates(t, ts, accessToken), "the owner's revocation ends it")
	assert.True(t, accessTokenStillValidates(t, ts, second), "and leaves the account's other tokens alone")
	assert.False(t, active(owner, accessToken))

	revoked := actionRows(t, ts, constants.AuditTokenRevokedEvent)
	require.Len(t, revoked, 1)
	assert.Equal(t, owner.ID, revoked[0].ActorID)
	assert.Equal(t, constants.AuditActorTypeServiceAccount, revoked[0].ActorType)

	assert.False(t, active(owner, mint("https://api.example.com")), "a resource-bound token stays inactive here")
}
