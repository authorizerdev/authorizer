package token

import (
	"context"
	"crypto/sha256"
	"crypto/sha3"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v4"
	"github.com/google/uuid"
	"github.com/robertkrimen/otto"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/cookie"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/internalerr"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/parsers"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/utils"
)

// ErrRefreshTokenReuse signals that a genuine, correctly-signed and
// client-bound refresh token was presented but no live session record backs
// it — i.e. it was already rotated away (or the session was logged out /
// expired) and is now being replayed. OAuth 2.1 §6.1 / RFC 9700 §4.14.2 treat
// this as a compromise signal: the caller MUST revoke the token family. It is
// returned instead of a plain unauthorized so the token endpoint can trigger
// that revocation. A malformed / foreign / wrong-type token yields a plain
// unauthorized (no side effect) — only a genuine reuse trips this.
var ErrRefreshTokenReuse = errors.New("refresh token reuse detected")

// ErrTemporarilyUnavailable reports that a token could not be validated
// because a dependency (the client registry) could not be reached — not that
// the token is invalid. Transports must answer it as "unavailable, retry"
// (HTTP 503 / gRPC UNAVAILABLE), never as unauthenticated: SDKs treat a 401
// as a logged-out session, so a database blip would otherwise sign out every
// user of the affected client. It is never treated as acceptance either.
var ErrTemporarilyUnavailable = errors.New("temporarily unavailable")

// sessionStoreUnavailable is for a session lookup that failed, as opposed to one
// that found nothing. Answering "unauthorized" would sign the caller out.
func sessionStoreUnavailable(err error) error {
	return fmt.Errorf("session cannot be looked up: %w", errors.Join(ErrTemporarilyUnavailable, err))
}

// reservedClaims are security-critical JWT claims that custom scripts must not override.
var reservedClaims = map[string]bool{
	"sub":           true,
	"iss":           true,
	"aud":           true,
	"exp":           true,
	"iat":           true,
	"token_type":    true,
	"roles":         true,
	"allowed_roles": true,
	"scope":         true,
	"nonce":         true,
	"login_method":  true,
	"at_hash":       true,
	"c_hash":        true,
	"auth_time":     true,
	"amr":           true,
	"acr":           true,
	// act (RFC 8693 §4.1) carries the delegation actor chain and MUST NOT be
	// forgeable by CustomAccessTokenScript — a script that could inject `act`
	// into a first-party user token would fabricate a delegation. client_id
	// (RFC 9068) identifies the actor and is likewise reserved.
	"act":       true,
	"client_id": true,
	// family_id binds a refresh token to its rotation lineage for reuse
	// detection (OAuth 2.1 §6.1). A script that could forge it would let a
	// stolen token masquerade as a different family and dodge revocation.
	"family_id": true,
	// sid names the session a delegated token was derived from and is the only
	// thing that makes it revocable (token.DelegationSessionID). A script that
	// could set it would point the check at a session that is still alive and
	// survive the logout that should have ended the delegation.
	"sid": true,
	// resource carries the RFC 8707 resource indicator across refresh so the
	// rotated access token keeps the audience the grant was bound to. A script
	// that could set it would rebind a token to a resource server the user never
	// authorized, which is the audience restriction working in reverse.
	"resource": true,
}

// AuthTokenConfig is the configuration for auth token
type AuthTokenConfig struct {
	LoginMethod string
	Nonce       string
	// OIDCNonce is the nonce value from the original OIDC /authorize
	// request. When set, CreateIDToken uses this for the id_token "nonce"
	// claim instead of Nonce. This separates the OIDC nonce (client-
	// provided, echoed back) from the internal session nonce (Nonce).
	OIDCNonce  string
	Code       string
	AtHash     string
	CodeHash   string
	ExpireTime string
	User       *schemas.User
	HostName   string
	Roles      []string
	Scope      []string
	// ServiceAccountID is set — and User is nil — for machine access tokens
	// issued via the client_credentials grant (RFC 6749 §4.4). When set,
	// CreateAccessToken builds a machine token whose `sub` is this id, whose
	// `scope` comes from Scope, and which carries NO roles/allowed_roles claim
	// (machines have no roles). LoginMethod must be set to
	// constants.AuthRecipeMethodServiceAccount so the token round-trips through
	// ValidateAccessToken on the existing stateful path.
	ServiceAccountID string
	// AuthTime is the Unix timestamp (seconds) at which the user
	// authenticated. OIDC Core §2 defines this as the `auth_time` ID
	// token claim. If zero, CreateIDToken falls back to time.Now() so
	// existing callers continue to work unchanged (backward compat).
	AuthTime int64
	// ClientID is the OAuth client the refresh token is being minted for —
	// the client that authenticated at /oauth/token when the token was
	// issued or last rotated. CreateRefreshToken embeds it as the
	// "client_id" claim so a later refresh_token redemption can be bound
	// to the same client (RFC 6749 §6). Empty is valid (client_credentials
	// / machine paths that never mint a refresh token).
	ClientID string
	// Resource is the RFC 8707 resource indicator the client bound to the
	// authorization request (the target MCP/API server). When non-empty it
	// becomes the ACCESS token's `aud` claim so the token cannot be replayed
	// at a different resource server (audience restriction). It intentionally
	// does NOT change the id_token or refresh_token audience: the id_token
	// audience is the client (OIDC), and the refresh_token audience is the
	// client too (RFC 6749 §6 client binding). Empty preserves existing
	// behavior — aud defaults to the requesting client / bootstrap client_id.
	Resource string
	// RefreshTokenFamilyID is the stable identifier of the refresh-token
	// lineage (family). It is established once at first issuance (a fresh UUID
	// when empty) and carried forward UNCHANGED across every rotation of the
	// same lineage — each rotation still gets a fresh Nonce, but the family_id
	// stays constant. It scopes refresh-token-reuse revocation (OAuth 2.1 §6.1 /
	// RFC 9700 §4.14.2) to the compromised lineage instead of the whole user,
	// so replaying one retired token cannot force-log-out a user's other
	// sessions/login-methods. CreateRefreshToken embeds it as the "family_id"
	// claim. Empty on non-refresh paths (client_credentials / machine tokens).
	RefreshTokenFamilyID string
}

// loginMethodToAMR maps an internal LoginMethod value to the OIDC Core §2
// Authentication Methods Reference array. Returns nil (omit the claim)
// for unknown or empty methods.
func loginMethodToAMR(method string) []string {
	switch strings.ToLower(method) {
	case constants.AuthRecipeMethodBasicAuth, constants.AuthRecipeMethodMobileBasicAuth:
		return []string{"pwd"}
	case constants.AuthRecipeMethodMagicLinkLogin, constants.AuthRecipeMethodMobileOTP:
		return []string{"otp"}
	case constants.AuthRecipeMethodGoogle,
		constants.AuthRecipeMethodGithub,
		constants.AuthRecipeMethodFacebook,
		constants.AuthRecipeMethodLinkedIn,
		constants.AuthRecipeMethodApple,
		constants.AuthRecipeMethodDiscord,
		constants.AuthRecipeMethodTwitter,
		constants.AuthRecipeMethodTwitch,
		constants.AuthRecipeMethodRoblox,
		constants.AuthRecipeMethodMicrosoft:
		return []string{"fed"}
	}
	return nil
}

// JWTToken is a struct to hold JWT token and its expiration time
type JWTToken struct {
	// ID is the token's `jti`. Set only for delegated access tokens.
	ID        string `json:"-"`
	Token     string `json:"token"`
	ExpiresAt int64  `json:"expires_at"`
}

// AuthToken object to hold the finger print, access token, id token and refresh token information
type AuthToken struct {
	FingerPrint string `json:"fingerprint"`
	// Session Token
	FingerPrintHash       string    `json:"fingerprint_hash"`
	SessionTokenExpiresAt int64     `json:"expires_at"`
	RefreshToken          *JWTToken `json:"refresh_token"`
	AccessToken           *JWTToken `json:"access_token"`
	IDToken               *JWTToken `json:"id_token"`
}

// SessionData holds the session claims persisted for a user session.
//
// IssuedAt is stamped fresh on every CreateSessionToken call, including
// silent rollovers of an already-authenticated session. AuthTime is the
// timestamp of the End-User's actual last authentication (OIDC Core §2's
// auth_time) and MUST survive rollovers unchanged — conflating the two
// previously caused auth_time and max_age staleness checks to reset on
// every silent /authorize call, defeating both.
type SessionData struct {
	Subject     string   `json:"sub"`
	Roles       []string `json:"roles"`
	Scope       []string `json:"scope"`
	Nonce       string   `json:"nonce"`
	IssuedAt    int64    `json:"iat"`
	AuthTime    int64    `json:"auth_time"`
	ExpiresAt   int64    `json:"exp"`
	LoginMethod string   `json:"login_method"`
}

// EffectiveAuthTime returns AuthTime, falling back to IssuedAt for session
// cookies minted before AuthTime existed (unmarshal leaves it at the zero
// value with no error).
func (sd *SessionData) EffectiveAuthTime() int64 {
	if sd.AuthTime != 0 {
		return sd.AuthTime
	}
	return sd.IssuedAt
}

// CreateAuthToken creates a new auth token when userlogs in
func (p *provider) CreateAuthToken(gc *gin.Context, cfg *AuthTokenConfig) (*AuthToken, error) {
	_, fingerPrintHash, sessionTokenExpiresAt, err := p.CreateSessionToken(cfg)
	if err != nil {
		return nil, err
	}
	accessToken, accessTokenExpiresAt, err := p.CreateAccessToken(cfg)
	if err != nil {
		return nil, err
	}

	cfg.AtHash = leftMostHalfHash(accessToken, p.config.JWTType)
	codeHashString := ""
	if cfg.Code != "" {
		codeHashString = leftMostHalfHash(cfg.Code, p.config.JWTType)
	}
	cfg.CodeHash = codeHashString
	idToken, idTokenExpiresAt, err := p.CreateIDToken(cfg)
	if err != nil {
		return nil, err
	}

	res := &AuthToken{
		FingerPrint:           cfg.Nonce,
		FingerPrintHash:       fingerPrintHash,
		SessionTokenExpiresAt: sessionTokenExpiresAt,
		AccessToken:           &JWTToken{Token: accessToken, ExpiresAt: accessTokenExpiresAt},
		IDToken:               &JWTToken{Token: idToken, ExpiresAt: idTokenExpiresAt},
	}
	if utils.StringSliceContains(cfg.Scope, "offline_access") {
		refreshToken, refreshTokenExpiresAt, err := p.CreateRefreshToken(cfg)
		if err != nil {
			return nil, err
		}

		res.RefreshToken = &JWTToken{Token: refreshToken, ExpiresAt: refreshTokenExpiresAt}
	}

	return res, nil
}

// userWithEffectiveRoles returns a copy of user whose Roles holds only the
// roles still configured (issue #425), for the user object handed to
// CUSTOM_ACCESS_TOKEN_SCRIPT and merged into the ID token. The stored record
// is not modified.
func (p *provider) userWithEffectiveRoles(user *schemas.User) *schemas.User {
	u := *user
	u.Roles = strings.Join(p.config.EffectiveUserRoles(user.Roles), ",")
	return &u
}

// CreateSessionToken creates a new session token
func (p *provider) CreateSessionToken(cfg *AuthTokenConfig) (*SessionData, string, int64, error) {
	expiresAt := time.Now().Add(24 * time.Hour).Unix()
	authTime := cfg.AuthTime
	if authTime == 0 {
		authTime = time.Now().Unix()
	}
	fingerPrintMap := &SessionData{
		Nonce:       cfg.Nonce,
		Roles:       p.config.WithoutStaleUserRoles(cfg.Roles, cfg.User.Roles),
		Subject:     cfg.User.ID,
		Scope:       cfg.Scope,
		LoginMethod: cfg.LoginMethod,
		IssuedAt:    time.Now().Unix(),
		AuthTime:    authTime,
		ExpiresAt:   expiresAt,
	}
	fingerPrintBytes, _ := json.Marshal(fingerPrintMap)
	fingerPrintHash, err := crypto.EncryptAES(p.config.ClientSecret, string(fingerPrintBytes))
	if err != nil {
		return nil, "", 0, internalerr.Wrap(errorSource, err)
	}

	return fingerPrintMap, fingerPrintHash, expiresAt, nil
}

// audience returns the OIDC "aud" claim value: the OAuth client the token is
// being issued to. cfg.ClientID carries the actual requesting client for the
// /authorize and /oauth/token flows; callers that mint a token for
// Authorizer's own hosted app (GraphQL login/signup, social/SAML/SSO
// callbacks establishing the browser session) leave it unset, and the
// reserved bootstrap client_id remains the audience — unchanged behavior.
func (p *provider) audience(cfg *AuthTokenConfig) string {
	if cfg.ClientID != "" {
		return cfg.ClientID
	}
	return p.config.ClientID
}

// accessTokenAudience returns the "aud" claim for an ACCESS token. When the
// client supplied an RFC 8707 resource indicator it is the audience — the
// token is bound to that resource server and is not replayable elsewhere.
// Otherwise it falls back to audience() (the requesting client), so callers
// that don't use resource indicators are unaffected. Only the access token
// uses this; id_token / refresh_token audiences remain the client.
func (p *provider) accessTokenAudience(cfg *AuthTokenConfig) string {
	if cfg.Resource != "" {
		return cfg.Resource
	}
	return p.audience(cfg)
}

// CreateRefreshToken util to create JWT token
func (p *provider) CreateRefreshToken(cfg *AuthTokenConfig) (string, int64, error) {
	// Lifetime is configurable via --refresh-token-expires-in (seconds).
	// Default 30 days when unset or non-positive.
	expirySeconds := p.config.RefreshTokenExpiresIn
	if expirySeconds <= 0 {
		expirySeconds = 60 * 60 * 24 * 30
	}
	expiryBound := time.Duration(expirySeconds) * time.Second
	expiresAt := time.Now().Add(expiryBound).Unix()
	authTime := cfg.AuthTime
	if authTime == 0 {
		authTime = time.Now().Unix()
	}
	// Refresh-token family (OAuth 2.1 §6.1 / RFC 9700 §4.14.2). Established once
	// at first issuance (fresh UUID when the caller supplies none) and carried
	// forward unchanged by the refresh grant across every rotation, so reuse
	// detection can revoke exactly this lineage instead of the whole user.
	familyID := cfg.RefreshTokenFamilyID
	if familyID == "" {
		familyID = uuid.NewString()
	}
	customClaims := jwt.MapClaims{
		"iss":           cfg.HostName,
		"aud":           p.audience(cfg),
		"sub":           cfg.User.ID,
		"exp":           expiresAt,
		"iat":           time.Now().Unix(),
		"auth_time":     authTime,
		"token_type":    constants.TokenTypeRefreshToken,
		"roles":         p.config.WithoutStaleUserRoles(cfg.Roles, cfg.User.Roles),
		"scope":         cfg.Scope,
		"nonce":         cfg.Nonce,
		"login_method":  cfg.LoginMethod,
		"allowed_roles": p.config.EffectiveUserRoles(cfg.User.Roles),
		"client_id":     cfg.ClientID,
		"family_id":     familyID,
	}

	// RFC 8707 §2.2: a refreshed access token stays bound to the resource the
	// original grant named. The refresh token is the only thing that survives
	// between the authorization request and the rotation, so the binding has to
	// travel on it — the authorization code is long gone by then.
	//
	// Without this the local `resource` in the token endpoint is empty on the
	// refresh grant, accessTokenAudience falls back to the client id, and the
	// rotated access token comes back UNBOUND: usable at Authorizer's own API,
	// which is exactly what the resource restriction existed to prevent. It also
	// broke every resource server silently, since the first token works and only
	// the refreshed one does not.
	//
	// Emitted only when the grant was bound, so tokens from flows that never
	// used a resource indicator keep their existing claim set byte for byte.
	// Reserved (see reservedClaims) so CustomAccessTokenScript cannot rebind a
	// token to a resource server the user never authorized.
	if cfg.Resource != "" {
		customClaims["resource"] = cfg.Resource
	}

	token, err := p.SignJWTToken(customClaims)
	if err != nil {
		return "", 0, err
	}

	return token, expiresAt, nil
}

// CreateAccessToken util to create JWT token, based on
// user information, roles config and CUSTOM_ACCESS_TOKEN_SCRIPT
func (p *provider) CreateAccessToken(cfg *AuthTokenConfig) (string, int64, error) {
	// Machine identity (client_credentials, RFC 6749 §4.4): there is no
	// resource owner, so cfg.User is nil. Building the human token below would
	// nil-deref on cfg.User.ID/Roles — route to the machine builder instead.
	// The human path below is left completely unchanged.
	if cfg.User == nil && cfg.ServiceAccountID != "" {
		return p.createMachineAccessToken(cfg)
	}
	expiryBound, err := utils.ParseDurationInSeconds(cfg.ExpireTime)
	if err != nil {
		expiryBound = time.Minute * 30
	}
	expiresAt := time.Now().Add(expiryBound).Unix()
	customClaims := jwt.MapClaims{
		"iss":           cfg.HostName,
		"aud":           p.accessTokenAudience(cfg),
		"nonce":         cfg.Nonce,
		"sub":           cfg.User.ID,
		"exp":           expiresAt,
		"iat":           time.Now().Unix(),
		"token_type":    constants.TokenTypeAccessToken,
		"scope":         cfg.Scope,
		"roles":         p.config.WithoutStaleUserRoles(cfg.Roles, cfg.User.Roles),
		"login_method":  cfg.LoginMethod,
		"allowed_roles": p.config.EffectiveUserRoles(cfg.User.Roles),
		// RFC 9068 §2.2: the OAuth client the token was issued to. aud cannot
		// carry this once an RFC 8707 resource replaces it, so a resource
		// server accepting tokens from several clients (e.g. MCP clients)
		// could not tell them apart. Reserved from CustomAccessTokenScript.
		"client_id": p.audience(cfg),
	}
	// check for the extra access token script
	if p.config.CustomAccessTokenScript != "" {
		resUser := p.userWithEffectiveRoles(cfg.User).AsAPIUser()
		userBytes, _ := json.Marshal(&resUser)
		var userMap map[string]interface{}
		_ = json.Unmarshal(userBytes, &userMap)
		p.runCustomAccessTokenScript(userBytes, customClaims)
	}
	token, err := p.SignJWTToken(customClaims)
	if err != nil {
		return "", 0, err
	}

	return token, expiresAt, nil
}

// createMachineAccessToken builds the OAuth2 access token JWT for a service
// account (client_credentials, RFC 6749 §4.4). It is the machine counterpart
// to the human path in CreateAccessToken: identical iss/aud/exp/iat/
// token_type/nonce shape, but `sub` is the service account id, `scope` carries
// the granted scopes, and there are NO roles/allowed_roles claims — machines
// have no roles. The CUSTOM_ACCESS_TOKEN_SCRIPT is intentionally not run: its
// contract is customFunction(user, tokenPayload) and there is no user.
// login_method is set (to constants.AuthRecipeMethodServiceAccount by the
// caller) so ValidateAccessToken derives the same memory-store session key the
// token endpoint registered this token under.
func (p *provider) createMachineAccessToken(cfg *AuthTokenConfig) (string, int64, error) {
	expiryBound, err := utils.ParseDurationInSeconds(cfg.ExpireTime)
	if err != nil {
		expiryBound = time.Minute * 30
	}
	expiresAt := time.Now().Add(expiryBound).Unix()
	customClaims := jwt.MapClaims{
		"iss": cfg.HostName,
		// RFC 8707 audience restriction. When the client_credentials request
		// carried a `resource`, that resource becomes the audience so the token
		// is usable ONLY at the named resource server — the same binding the
		// authorization_code and token-exchange paths already apply. Without it
		// every service-account token in a deployment shares one audience, so a
		// token minted for service A is valid at service B and the resource
		// server loses its cheapest rejection. Omitted `resource` keeps the
		// previous global-client_id audience, so existing single-audience
		// deployments are unaffected.
		// cfg.ClientID is deliberately not used for the fallback audience: it
		// names the service account's client (for client_id below), and
		// machine tokens without a resource keep the global client_id aud.
		"aud":          p.machineAccessTokenAudience(cfg),
		"nonce":        cfg.Nonce,
		"sub":          cfg.ServiceAccountID,
		"exp":          expiresAt,
		"iat":          time.Now().Unix(),
		"token_type":   constants.TokenTypeAccessToken,
		"scope":        cfg.Scope,
		"login_method": cfg.LoginMethod,
		// RFC 9068 §2.2: the client that authenticated at /oauth/token.
		"client_id": machineClientID(cfg),
	}
	token, err := p.SignJWTToken(customClaims)
	if err != nil {
		return "", 0, err
	}
	return token, expiresAt, nil
}

// machineClientID is the client_id claim of a machine token: the service
// account's public client_id, else its row id (AddClient defaults an empty
// ClientID to the row id in every backend). It never falls back to the
// deployment's client_id, which would label a service account as the
// first-party app.
func machineClientID(cfg *AuthTokenConfig) string {
	if cfg.ClientID != "" {
		return cfg.ClientID
	}
	return cfg.ServiceAccountID
}

// machineAccessTokenAudience is accessTokenAudience for client_credentials
// tokens: the RFC 8707 resource when given, otherwise the deployment's global
// client_id, regardless of cfg.ClientID.
func (p *provider) machineAccessTokenAudience(cfg *AuthTokenConfig) string {
	if cfg.Resource != "" {
		return cfg.Resource
	}
	return p.config.ClientID
}

// CreateMachineAuthToken issues a stateful OAuth2 access token for a service
// account (client_credentials, RFC 6749 §4.4). It returns ONLY an access token
// — no id_token, no refresh_token, no browser/session token — because machines
// have no OIDC identity and re-authenticate on expiry. The caller MUST register
// the returned token in the memory store exactly as human access tokens are
// (see the /oauth/token handler), or ValidateAccessToken will reject it.
func (p *provider) CreateMachineAuthToken(cfg *AuthTokenConfig) (*JWTToken, error) {
	accessToken, expiresAt, err := p.CreateAccessToken(cfg)
	if err != nil {
		return nil, err
	}
	return &JWTToken{Token: accessToken, ExpiresAt: expiresAt}, nil
}

// GetAccessToken returns the access token from the request (either from header or cookie)
func (p *provider) GetAccessToken(gc *gin.Context) (string, error) {
	// try to check in auth header for cookie
	auth := gc.Request.Header.Get("Authorization")
	if auth == "" {
		return "", fmt.Errorf(`unauthorized`)
	}

	authSplit := strings.Split(auth, " ")
	if len(authSplit) != 2 {
		return "", fmt.Errorf(`unauthorized`)
	}

	if strings.ToLower(authSplit[0]) != "bearer" {
		return "", fmt.Errorf(`not a bearer token`)
	}

	return authSplit[1], nil
}

// Function to validate access token for authorizer apis (profile, update_profile)
func (p *provider) ValidateAccessToken(gc *gin.Context, accessToken string) (map[string]interface{}, error) {
	return p.validateStatefulAccessToken(gc, accessToken, func(aud string) error {
		return p.firstPartyAudienceOK(gc, aud)
	})
}

// ValidateUserInfoAccessToken validates an access token presented at the OIDC
// /userinfo endpoint. It is ValidateAccessToken with a wider audience rule:
// /userinfo is the one first-party endpoint every OIDC client — including one
// that registered itself (RFC 7591) — is entitled to call with the token it
// was issued (OIDC Core §5.3), so a client-bound audience is accepted whichever
// client it names. What the endpoint returns is filtered by the token's own
// scopes. Resource-bound (RFC 8707) audiences are still refused here, exactly
// as at every other first-party endpoint.
func (p *provider) ValidateUserInfoAccessToken(gc *gin.Context, accessToken string) (map[string]interface{}, error) {
	return p.validateStatefulAccessToken(gc, accessToken, p.clientBoundAudienceOK)
}

// firstPartyAudienceOK is the audience rule for Authorizer's OWN account APIs
// (GraphQL, gRPC, REST): profile, update_profile, sessions, MFA and the rest.
//
// A token is accepted when its audience is the deployment's own client_id or a
// client an operator created (interactive or service_account). A token issued
// to a SELF-REGISTERED client (RFC 7591 dynamic registration) is refused, as is
// one whose client cannot be confirmed to exist.
//
// Why: such a client vouched for itself, and the user consented only to the
// scopes it asked for — typically just "openid". Accepting its token here gave
// it the full power of the user's own session, including changing the
// account's email, i.e. a self-registered app could take over any account
// that signed in to it. Third-party apps reach the user's identity through
// /userinfo (ValidateUserInfoAccessToken), which is scope-filtered.
//
// Fails CLOSED when the client no longer exists. Every
// opaque audience other than the deployment's client_id was minted for a row
// in the client registry (clientauth resolves the requesting client there; the
// only non-registry fallback is the deployment's own client_id, handled above,
// and CIMD clients carry a URL audience, refused below), so an absent row means
// the client was deleted, and an audience that cannot be checked must not be
// granted first-party authority. Tokens issued to the deployment's own client —
// every login through the hosted UI or GraphQL — never reach the lookup, and
// neither do client_credentials tokens, whose audience is also that client_id.
//
// A lookup that FAILS (storage error) is not an answer: the token is refused
// with ErrTemporarilyUnavailable, which transports map to 503 / UNAVAILABLE,
// rather than with an auth error that would log the user out.
//
// Lookups are cached per audience for clientKindCacheTTL (see that constant for
// what may go stale), so a client's tokens cost one registry read per instance
// per TTL rather than one per request.
func (p *provider) firstPartyAudienceOK(gc *gin.Context, aud string) error {
	if err := p.clientBoundAudienceOK(aud); err != nil {
		return err
	}
	if aud == p.config.ClientID {
		return nil
	}
	if p.dependencies.StorageProvider == nil {
		return fmt.Errorf(`unauthorized: token audience cannot be verified`)
	}
	entry, cached := p.clientKinds.get(aud)
	if !cached {
		var ctx context.Context = gc
		if gc == nil {
			ctx = context.Background()
		}
		client, err := p.dependencies.StorageProvider.GetClientByClientID(ctx, aud)
		if err != nil {
			p.dependencies.Log.Warn().Err(err).Str("aud", aud).Msg("access token refused for now: could not look up the token's client")
			return fmt.Errorf("token audience cannot be verified: %w", ErrTemporarilyUnavailable)
		}
		// GetClientByClientID reports an absent row as (nil, nil); see AGENTS.md.
		if client != nil {
			entry = clientKindEntry{exists: true, kind: client.Kind}
		}
		p.clientKinds.put(aud, entry.exists, entry.kind)
	}
	if !entry.exists {
		p.dependencies.Log.Debug().Str("aud", aud).Msg("access token rejected: token's client no longer exists")
		return fmt.Errorf(`unauthorized: token audience is not a known client`)
	}
	if constants.IsSelfRegistered(entry.kind) {
		p.dependencies.Log.Debug().Str("aud", aud).Msg("access token rejected: issued to a self-registered client, not valid at first-party APIs")
		return fmt.Errorf(`unauthorized: token audience is a third-party client`)
	}
	return nil
}

// clientBoundAudienceOK rejects resource-bound audiences: the rule shared by
// /userinfo and (as its first step) firstPartyAudienceOK.
//
// RFC 8707 audience restriction. A token minted with a resource indicator
// carries that resource (an absolute URI, e.g. "https://mcp.example.com") as
// its `aud` so it is usable ONLY at that external resource server — which
// validates it locally against the published JWKS, NOT here. (Not via
// /oauth/introspect either: that endpoint only answers for a token whose aud
// is the authenticated caller's own client_id, so a resource-bound token
// always introspects as inactive — see token.DelegatedAccessTokenTTL.)
// Accepting a resource-bound token here would defeat the audience restriction
// the token was issued with, so reject any `aud` that is an absolute URI
// (resource indicator form) other than the configured default audience.
// Legitimate client-bound tokens carry an opaque client_id `aud` (not a URI)
// and are unaffected. Introspection uses ParseJWTToken directly and is
// untouched.
//
// The MCP surface is the deliberate counterpart: it accepts EXACTLY the
// resource-bound audience this rule rejects, and nothing else. See
// ValidateMCPAccessToken.
func (p *provider) clientBoundAudienceOK(aud string) error {
	if aud != "" && aud != p.config.ClientID {
		if u, err := url.Parse(aud); err == nil && u.IsAbs() {
			p.dependencies.Log.Debug().Str("aud", aud).Msg("access token rejected: resource-bound audience not valid at authorizer's own endpoints")
			return fmt.Errorf(`unauthorized: token audience is a resource indicator`)
		}
	}
	return nil
}

// validateStatefulAccessToken is the single decision core behind every
// STATEFUL access-token check: signature and expiry, a live memory-store
// session entry whose stored digest matches the presented token, subject
// liveness, audience, issuer/claims, and token type.
//
// Both human tokens and client_credentials machine tokens flow through here —
// createMachineAccessToken stamps the same `nonce` and `login_method` shape, and
// the token endpoint registers machine tokens in the memory store exactly as
// human ones, so the session lookup below is uniform.
//
// Exactly ONE check varies per surface, and it is the parameter: audienceOK
// decides which `aud` values that surface accepts. This is what makes RFC 8707
// audience binding real — a token is accepted only where its audience says it
// belongs.
//
// Everything else is identical on purpose. A new surface adds an audience policy
// here rather than a second copy of this function, so a fix to the session digest
// comparison, the subject-liveness rule or the claims check cannot land on one
// surface and miss another.
func (p *provider) validateStatefulAccessToken(
	gc *gin.Context,
	accessToken string,
	audienceOK func(aud string) error,
) (map[string]interface{}, error) {
	res := make(map[string]interface{})

	if accessToken == "" {
		return res, fmt.Errorf(`unauthorized`)
	}

	res, err := p.ParseJWTToken(accessToken)
	if err != nil {
		return res, err
	}

	userID, ok := res["sub"].(string)
	if !ok || userID == "" {
		return res, fmt.Errorf(`unauthorized: missing sub claim`)
	}
	nonce, _ := res["nonce"].(string)

	loginMethod, _ := res["login_method"].(string)
	sessionKey := userID
	if loginMethod != "" {
		sessionKey = loginMethod + ":" + userID
	}

	token, err := p.dependencies.MemoryStoreProvider.GetUserSession(sessionKey, constants.TokenTypeAccessToken+"_"+nonce)
	if nonce != "" && err != nil && !memory_store.IsNotFound(err) {
		return res, sessionStoreUnavailable(err)
	}
	if nonce == "" || err != nil {
		p.dependencies.Log.Debug().Err(err).Msgf("invalid access token: %v, key: %s", err, sessionKey+":"+constants.TokenTypeAccessToken+"_"+nonce)
		return res, fmt.Errorf(`unauthorized`)
	}

	// Dual-read: the store now holds a digest, but a session issued before the
	// upgrade still holds the raw token. See crypto.VerifySessionValue.
	if !crypto.VerifySessionValue(accessToken, token) {
		p.dependencies.Log.Debug().Msgf("invalid access token: %s, key: %s", err, sessionKey+":"+constants.TokenTypeAccessToken+"_"+nonce)
		return res, fmt.Errorf(`unauthorized`)
	}

	// Subject liveness. Rejects only a CONFIRMED dead subject — absent, revoked,
	// or a deactivated service account.
	//
	// This used to look the subject up as a USER only and treat "not found" as
	// "not revoked". A client_credentials token's `sub` is a service account's
	// row id, never a user, so that lookup missed every time and reported the
	// caller live: deactivating a service account did nothing to the tokens it
	// had already been issued. An operator revoking a compromised machine
	// identity got a success response and a credential that kept working until
	// it expired.
	//
	// `known` is deliberately honoured rather than ignored. An unreachable
	// database must not become "subject not active" here: this is the shared core
	// for GraphQL, gRPC and REST, so that would 401 every authenticated request
	// at once, and a 401 tells the SDKs the session expired. A storage outage has
	// to surface as a 500 from the handler that actually needs the data, not as a
	// fleet-wide forced logout. See subjectLiveness.
	if live, known := p.subjectLiveness(gc, userID); known && !live {
		return res, fmt.Errorf(`unauthorized: subject is not active`)
	}

	// /userinfo and the generic session-or-access-token resolver present no
	// client credentials — a bearer access token is accepted from whichever
	// client it was issued to, there being no request-time client identity to
	// bind it to. Trust the token's own "aud" (set at issuance, protected by
	// the JWT signature) as the expected value; the checks above already
	// establish the token is a genuine, unexpired, unrevoked Authorizer token.
	aud, _ := res["aud"].(string)
	if err := audienceOK(aud); err != nil {
		return res, err
	}
	hostname := parsers.GetHost(gc)
	if ok, err := p.ValidateJWTClaims(res, &AuthTokenConfig{
		HostName: hostname,
		Nonce:    nonce,
		User:     &schemas.User{ID: userID},
		ClientID: aud,
	}); !ok || err != nil {
		return res, err
	}

	if res["token_type"] != constants.TokenTypeAccessToken {
		return res, fmt.Errorf(`unauthorized: invalid token type`)
	}

	return res, nil
}

// Function to validate refreshToken. expectedClientID is the OAuth client
// presenting the token at the token endpoint (RFC 6749 §6 client binding) —
// it must match the "aud" claim the token was issued with.
func (p *provider) ValidateRefreshToken(gc *gin.Context, refreshToken string, expectedClientID string) (map[string]interface{}, error) {
	res := make(map[string]interface{})

	if refreshToken == "" {
		return res, fmt.Errorf(`unauthorized`)
	}

	res, err := p.ParseJWTToken(refreshToken)
	if err != nil {
		return res, err
	}

	userID, ok := res["sub"].(string)
	if !ok || userID == "" {
		return res, fmt.Errorf(`unauthorized: missing sub claim`)
	}
	nonce, _ := res["nonce"].(string)

	loginMethod, _ := res["login_method"].(string)
	sessionKey := userID
	if loginMethod != "" {
		sessionKey = loginMethod + ":" + userID
	}
	token, err := p.dependencies.MemoryStoreProvider.GetUserSession(sessionKey, constants.TokenTypeRefreshToken+"_"+nonce)
	if nonce != "" && err != nil && !memory_store.IsNotFound(err) {
		// Not reuse either: whether the token is still live is unknown.
		return res, sessionStoreUnavailable(err)
	}
	if nonce == "" || err != nil {
		p.dependencies.Log.Debug().Err(err).Msgf("invalid refresh token: %v, key: %s", err, sessionKey+":"+constants.TokenTypeRefreshToken+"_"+nonce)
		// Reuse detection (OAuth 2.1 §6.1 / RFC 9700 §4.14.2): ParseJWTToken
		// above already verified this token's signature, so it is genuinely
		// one we issued. If it carries a nonce and is a refresh token bound to
		// the presenting client, yet no live session record backs the nonce,
		// it was already rotated away and is being replayed — a compromise
		// signal. Surface it distinctly so the token endpoint revokes the
		// family. Anything else (missing nonce, wrong token_type, or a token
		// bound to a different client) is an ordinary unauthorized with no
		// side effect, so a forged/foreign token cannot force a revocation.
		if nonce != "" {
			tokenType, _ := res["token_type"].(string)
			aud, _ := res["aud"].(string)
			if tokenType == constants.TokenTypeRefreshToken && aud == expectedClientID {
				return res, ErrRefreshTokenReuse
			}
		}
		return res, fmt.Errorf(`unauthorized`)
	}

	if !crypto.VerifySessionValue(refreshToken, token) {
		p.dependencies.Log.Debug().Msgf("invalid refresh token: %s, key: %s", err, sessionKey+":"+constants.TokenTypeRefreshToken+"_"+nonce)
		return res, fmt.Errorf(`unauthorized`)
	}

	hostname := parsers.GetHost(gc)
	if ok, err := p.ValidateJWTClaims(res, &AuthTokenConfig{
		HostName: hostname,
		Nonce:    nonce,
		User:     &schemas.User{ID: userID},
		ClientID: expectedClientID,
	}); !ok || err != nil {
		return res, err
	}

	if res["token_type"] != constants.TokenTypeRefreshToken {
		return res, fmt.Errorf(`unauthorized: invalid token type`)
	}

	return res, nil
}

func (p *provider) ValidateBrowserSession(gc *gin.Context, encryptedSession string) (*SessionData, error) {
	if encryptedSession == "" {
		return nil, fmt.Errorf(`unauthorized`)
	}

	decryptedFingerPrint, err := crypto.DecryptAES(p.config.ClientSecret, encryptedSession)
	if err != nil {
		return nil, err
	}

	var res SessionData
	err = json.Unmarshal([]byte(decryptedFingerPrint), &res)
	if err != nil {
		return nil, err
	}

	sessionStoreKey := res.Subject
	if res.LoginMethod != "" {
		sessionStoreKey = res.LoginMethod + ":" + res.Subject
	}
	token, err := p.dependencies.MemoryStoreProvider.GetUserSession(sessionStoreKey, constants.TokenTypeSessionToken+"_"+res.Nonce)
	if err != nil && !memory_store.IsNotFound(err) {
		return nil, sessionStoreUnavailable(err)
	}
	if token == "" || err != nil {
		p.dependencies.Log.Debug().Err(err).Msgf("invalid session token: %v, key: %s", err, sessionStoreKey+":"+constants.TokenTypeSessionToken+"_"+res.Nonce)
		return nil, fmt.Errorf(`unauthorized`)
	}

	if !crypto.VerifySessionValue(encryptedSession, token) {
		return nil, fmt.Errorf(`unauthorized: invalid nonce`)
	}

	if res.ExpiresAt <= time.Now().Unix() {
		return nil, fmt.Errorf(`unauthorized: token expired`)
	}

	// Same subject-liveness rule the bearer path uses, for the same reason: an
	// account that has been deleted or revoked must stop authenticating on BOTH
	// credential types. Leaving the cookie path on the old user-only, fail-open
	// check meant a deleted user whose session purge failed or raced (DeleteUser
	// does it through asyncutil.Go, best effort) kept browsing with a cookie
	// while the same account's bearer token was correctly rejected.
	//
	// A session subject is always a user, so the client lookup inside
	// subjectLiveness is only ever reached when the user row is confirmed absent
	// — which is precisely the case this now catches.
	if live, known := p.subjectLiveness(gc, res.Subject); known && !live {
		p.dependencies.Log.Debug().Str("user_id", res.Subject).Msg("browser session rejected: subject is not active")
		return nil, fmt.Errorf(`unauthorized: user revoked`)
	}

	return &res, nil
}

// CreateIDToken util to create the OIDC ID token JWT, based on user
// information, roles config and CUSTOM_ACCESS_TOKEN_SCRIPT.
// See the in-function block comment for the at_hash / c_hash / nonce
// emission rules per OIDC Core §3.1.3.6 / §3.2.2.10.
func (p *provider) CreateIDToken(cfg *AuthTokenConfig) (string, int64, error) {
	expiryBound, err := utils.ParseDurationInSeconds(cfg.ExpireTime)
	if err != nil {
		expiryBound = time.Minute * 30
	}
	expiresAt := time.Now().Add(expiryBound).Unix()
	resUser := p.userWithEffectiveRoles(cfg.User).AsAPIUser()
	userBytes, _ := json.Marshal(&resUser)
	var userMap map[string]interface{}
	_ = json.Unmarshal(userBytes, &userMap)

	customClaims := jwt.MapClaims{
		"iss":                 cfg.HostName,
		"aud":                 p.audience(cfg),
		"sub":                 cfg.User.ID,
		"exp":                 expiresAt,
		"iat":                 time.Now().Unix(),
		"token_type":          constants.TokenTypeIdentityToken,
		"allowed_roles":       p.config.EffectiveUserRoles(cfg.User.Roles),
		"login_method":        cfg.LoginMethod,
		p.config.JWTRoleClaim: p.config.WithoutStaleUserRoles(cfg.Roles, cfg.User.Roles),
	}
	// OIDC Core §3.1.3.6 / §3.2.2.10:
	//   at_hash REQUIRED whenever the response includes an access_token
	//           in the same flow. CreateAuthToken always issues an
	//           access_token, so cfg.AtHash is always populated.
	//   c_hash  REQUIRED only in hybrid flows that return both code
	//           and id_token. Set by the /authorize hybrid dispatch
	//           when cfg.Code is populated.
	//   nonce   MUST be echoed whenever the auth request supplied one,
	//           regardless of flow.
	if cfg.AtHash != "" {
		customClaims["at_hash"] = cfg.AtHash
	}
	if cfg.CodeHash != "" {
		customClaims["c_hash"] = cfg.CodeHash
	}
	// OIDC Core §3.1.3.3: the nonce claim MUST echo the value from the
	// original authorize request. OIDCNonce carries that value when the
	// token is issued via the token endpoint (code flow). For implicit
	// flows the caller sets Nonce directly.
	idTokenNonce := cfg.OIDCNonce
	if idTokenNonce == "" {
		idTokenNonce = cfg.Nonce
	}
	if idTokenNonce != "" {
		customClaims["nonce"] = idTokenNonce
	}
	// OIDC Core §2: auth_time — Unix seconds. Default to now if caller
	// did not supply a session-level auth timestamp (backward compat).
	authTime := cfg.AuthTime
	if authTime == 0 {
		authTime = time.Now().Unix()
	}
	customClaims["auth_time"] = authTime

	// OIDC Core §2: amr — Authentication Methods Reference array. Omit
	// the claim for unknown login methods rather than emit an empty array.
	if amr := loginMethodToAMR(cfg.LoginMethod); len(amr) > 0 {
		customClaims["amr"] = amr
	}

	// OIDC Core §2: acr — Authentication Context Class Reference.
	// Hardcoded "0" (no-op baseline per OIDC Core §2). MFA-aware ACR
	// alongside acr_values request support is a future enhancement;
	// for now returning "0" is safer than omitting the claim for
	// clients that require its presence.
	customClaims["acr"] = "0"
	for k, v := range userMap {
		if k != "roles" {
			customClaims[k] = v
		}
	}
	// check for the extra access token script
	if p.config.CustomAccessTokenScript != "" {
		p.runCustomAccessTokenScript(userBytes, customClaims)
	}
	// OIDC Core §2: azp is the client the ID token was issued to; aud is a
	// single client here, so azp always equals it. Set after the script so a
	// script cannot make them disagree. azp is deliberately not in
	// reservedClaims: a script could set it before this claim existed, and
	// its value is still kept in access tokens.
	customClaims["azp"] = p.audience(cfg)

	token, err := p.SignJWTToken(customClaims)
	if err != nil {
		return "", 0, err
	}

	return token, expiresAt, nil
}

// GetIDToken returns the id token from the request header
func (p *provider) GetIDToken(gc *gin.Context) (string, error) {
	// try to check in auth header for cookie
	auth := gc.Request.Header.Get("Authorization")
	if auth == "" {
		return "", fmt.Errorf(`unauthorized`)
	}

	authSplit := strings.Split(auth, " ")
	if len(authSplit) != 2 {
		return "", fmt.Errorf(`unauthorized`)
	}

	if strings.ToLower(authSplit[0]) != "bearer" {
		return "", fmt.Errorf(`not a bearer token`)
	}

	return authSplit[1], nil
}

// SessionOrAccessTokenData is a struct to hold session or access token data
type SessionOrAccessTokenData struct {
	UserID      string
	LoginMethod string
	Nonce       string
	// ActorID is the IMMEDIATE actor of an RFC 8693 delegated token — the
	// agent's registered client_id, taken from the `act.sub` claim. Empty for
	// every first-party token, which is what distinguishes "a user did this"
	// from "an agent did this for a user".
	//
	// Only the immediate actor is surfaced. Prior actors nested deeper in the
	// chain are informational and MUST NOT influence an access-control
	// decision: they were asserted by an upstream party, not verified here.
	// They remain available in the raw token for audit reconstruction.
	ActorID string
	// Scope is the token's `scope` claim.
	//
	// Carried because for a DELEGATED token it is a privilege boundary: the
	// token endpoint attenuates it to subject ∩ agent-ceiling, and
	// internal/delegatedscope enforces it per operation. Without it here the
	// attenuation is computed, returned to the caller, and then ignored.
	Scope []string
	// TokenID is the token's `jti`, for audit records. Every delegated token
	// has one.
	TokenID string
}

// ImmediateActor extracts the `act.sub` of an RFC 8693 delegated token.
//
// Returns "" when the token carries no `act`, i.e. it is not delegated. The
// claim is read from a JWT this server signed and has already validated, so it
// is not client-controlled input.
func ImmediateActor(claims map[string]interface{}) string {
	act, ok := claims["act"].(map[string]interface{})
	if !ok {
		return ""
	}
	sub, _ := act["sub"].(string)
	return strings.TrimSpace(sub)
}

// GetUserIDFromSessionOrAccessToken returns the user id from the session or access token
func (p *provider) GetUserIDFromSessionOrAccessToken(gc *gin.Context) (*SessionOrAccessTokenData, error) {
	// First try to get the user id from the session
	isSession := true
	token, err := cookie.GetSession(gc)
	if err != nil || token == "" {
		p.dependencies.Log.Debug().Err(err).Msg("Failed to get session token")
		isSession = false
		token, err = p.GetAccessToken(gc)
		if err != nil || token == "" {
			p.dependencies.Log.Debug().Err(err).Msg("Failed to get access token")
			return nil, fmt.Errorf(`unauthorized`)
		}
	}
	if isSession {
		claims, err := p.ValidateBrowserSession(gc, token)
		if errors.Is(err, ErrTemporarilyUnavailable) {
			return nil, err
		}
		if err != nil {
			p.dependencies.Log.Debug().Err(err).Msg("Failed to validate session token")
			return nil, fmt.Errorf(`unauthorized`)
		}
		return &SessionOrAccessTokenData{
			UserID:      claims.Subject,
			LoginMethod: claims.LoginMethod,
			Nonce:       claims.Nonce,
		}, nil
	}
	// If not session, then validate the access token
	claims, err := p.ValidateAccessToken(gc, token)
	if errors.Is(err, ErrTemporarilyUnavailable) {
		// Not a verdict on the token: surfaced as-is so the transport answers
		// 503 / UNAVAILABLE instead of logging the caller out.
		return nil, err
	}
	if err != nil {
		// An RFC 8693 delegated token is stateless and therefore always fails
		// the stateful check above (no nonce, no session entry). Fall back to
		// the delegated validator, which enforces every other check plus a
		// strict audience match. See ValidateDelegatedAccessToken.
		//
		// Ordered as a fallback, not a branch: a first-party token is validated
		// exactly as before and never touches the weaker path.
		//
		// Scoped deliberately to THIS function. The OIDC /userinfo handler
		// uses ValidateUserInfoAccessToken and does not take this fallback,
		// so its behaviour stays spec-conformant.
		delegatedClaims, dErr := p.ValidateDelegatedAccessToken(gc, token)
		if errors.Is(dErr, ErrTemporarilyUnavailable) {
			return nil, dErr
		}
		if dErr != nil {
			p.dependencies.Log.Debug().Err(err).Msg("Failed to validate access token")
			return nil, fmt.Errorf(`unauthorized`)
		}
		claims = delegatedClaims
	}
	userID, ok := claims["sub"].(string)
	if !ok || userID == "" {
		return nil, fmt.Errorf(`unauthorized: missing sub claim`)
	}
	loginMethod, _ := claims["login_method"].(string)
	nonce, _ := claims["nonce"].(string)
	tokenID, _ := claims["jti"].(string)
	return &SessionOrAccessTokenData{
		UserID:      userID,
		LoginMethod: loginMethod,
		Nonce:       nonce,
		ActorID:     ImmediateActor(claims),
		Scope:       claimToScopeSlice(claims["scope"]),
		TokenID:     tokenID,
	}, nil
}

// ClaimScopes returns the `scope` claim of already-parsed claims as a slice.
//
// Exported so a caller that has only the raw JWT — the GraphQL scope gate,
// which deliberately avoids any storage read — can reach the same
// normalisation the session path uses, rather than reimplementing it and
// drifting on the string-vs-array form.
func ClaimScopes(claims map[string]interface{}) []string {
	if claims == nil {
		return nil
	}
	return claimToScopeSlice(claims["scope"])
}

// claimToScopeSlice normalises a `scope` claim to a slice. Tokens minted here
// carry a JSON array, but a string form ("openid email profile") is the OAuth
// wire convention and appears in tokens from other issuers, so accept both
// rather than silently yield an empty scope — which, being fail-closed, would
// deny every delegated call for a non-obvious reason.
func claimToScopeSlice(v interface{}) []string {
	switch t := v.(type) {
	case []string:
		return t
	case string:
		return strings.Fields(t)
	case []interface{}:
		out := make([]string, 0, len(t))
		for _, e := range t {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

const scriptTimeout = 5 * time.Second
const scriptTimeoutMsg = "script execution timeout: exceeded 5 seconds"

// runCustomAccessTokenScript executes the custom access token script in an Otto JS VM
// with a 5-second execution timeout to prevent CPU exhaustion from infinite loops.
func (p *provider) runCustomAccessTokenScript(userBytes []byte, customClaims jwt.MapClaims) {
	vm := otto.New()
	vm.Interrupt = make(chan func(), 1)

	// Start a goroutine that will interrupt the VM after the timeout
	done := make(chan struct{})
	go func() {
		select {
		case <-time.After(scriptTimeout):
			vm.Interrupt <- func() {
				panic(scriptTimeoutMsg)
			}
		case <-done:
			// Script finished before timeout; goroutine exits cleanly
			return
		}
	}()

	defer func() {
		close(done)
		if caught := recover(); caught != nil {
			if msg, ok := caught.(string); ok && msg == scriptTimeoutMsg {
				p.dependencies.Log.Error().Msg("custom access token script timed out after 5 seconds")
			} else {
				panic(caught)
			}
		}
	}()

	claimBytes, _ := json.Marshal(customClaims)
	_, _ = vm.Run(fmt.Sprintf(`
		var user = %s;
		var tokenPayload = %s;
		var customFunction = %s;
		var functionRes = JSON.stringify(customFunction(user, tokenPayload));
	`, string(userBytes), string(claimBytes), p.config.CustomAccessTokenScript))

	val, err := vm.Get("functionRes")
	if err != nil {
		p.dependencies.Log.Debug().Err(err).Msg("error getting custom access token script")
	} else {
		extraPayload := make(map[string]interface{})
		err = json.Unmarshal([]byte(fmt.Sprintf("%v", val)), &extraPayload)
		if err != nil {
			p.dependencies.Log.Debug().Err(err).Msg("error converting accessTokenScript response to map")
		} else {
			for k, v := range extraPayload {
				if !reservedClaims[k] {
					customClaims[k] = v
				}
			}
		}
	}
}

// leftMostHalfHash computes the OIDC `at_hash` / `c_hash` value for a token or
// authorization code: hash it, take the left-most half of the digest,
// base64url-encode without padding.
//
// The digest MUST match the ID token's signing algorithm. OIDC Core §3.1.3.6
// (at_hash) and §3.3.2.11 (c_hash) both say "the hash algorithm used is the
// hash algorithm used in the `alg` Header Parameter … For instance, if the
// `alg` is RS256, hash the `access_token` value with SHA-256, then take the
// left-most 128 bits."
//
// This was hard-coded to SHA-256 regardless of alg, so an instance signing
// RS384/RS512/ES384/ES512 emitted a digest no spec-conformant relying party can
// reproduce. Such an RP either fails the token-substitution check outright or
// gives up and skips it — and skipping it is the whole point of the claim: it
// is what binds the access token and the code to THIS id_token.
func leftMostHalfHash(value, jwtType string) string {
	var digest []byte
	switch {
	case crypto.IsMLDSA(jwtType):
		// OpenID Connect Token Hash Algorithm Implementer's Guide 1.0:
		// ML-DSA-44/65/87 use SHAKE256 with a 512-bit output.
		digest = sha3.SumSHAKE256([]byte(value), 64)
	case strings.HasSuffix(jwtType, "384"):
		sum := sha512.Sum384([]byte(value))
		digest = sum[:]
	case strings.HasSuffix(jwtType, "512"):
		sum := sha512.Sum512([]byte(value))
		digest = sum[:]
	default:
		// Every remaining supported alg (HS256/RS256/ES256) pairs with SHA-256.
		sum := sha256.Sum256([]byte(value))
		digest = sum[:]
	}
	return base64.RawURLEncoding.EncodeToString(digest[:len(digest)/2])
}
