package config

import (
	"fmt"
	"strings"
	"time"

	"github.com/authorizerdev/authorizer/internal/constants"
)

// Config defines the configuration for the authorizer instance
type Config struct {
	// Env is the environment of the authorizer instance
	Env string
	// SkipTestEndpointSSRFValidation relaxes SSRF checks for the admin TestEndpoint GraphQL
	// mutation (e.g. to hit localhost in tests). Must remain false in production; integration
	// tests enable it together with Env=test.
	SkipTestEndpointSSRFValidation bool
	// OrganizationLogo is the logo of the organization
	OrganizationLogo string
	// OrganizationName is the name of the organization
	OrganizationName string
	// AdminSecret is the secret for the admin
	AdminSecret string
	// AllowedOrigins is the list of origins this server is willing to send a
	// user (and their tokens) BACK to, and which browser origins may call it
	// cross-site. It gates redirect_uri on /authorize, password-reset and
	// magic-link redirects, and CORS.
	//
	// Not to be confused with AuthorizerURL, which they are routinely mixed up
	// with. The two answer different questions and neither substitutes for the
	// other:
	//
	//	--url             what THIS server calls itself. One value, required.
	//	                  Used for the links it emails, its `iss` claim and its
	//	                  OIDC discovery document. Inbound identity.
	//	--allowed-origins where it may send users and tokens. A list, wildcards
	//	                  allowed. Outbound destinations.
	//
	// Typically --url is the Authorizer deployment (https://auth.example.com)
	// and --allowed-origins are the applications (https://app.example.com).
	// They usually differ; adding your app here does NOT satisfy --url, and
	// setting --url does NOT let you omit this.
	//
	// One real interaction: when this list is empty or exactly ["*"],
	// IsValidRedirectURI does not accept arbitrary destinations — it restricts
	// redirects to the server's OWN host, which is derived from AuthorizerURL.
	// So --url also decides where the wildcard default is allowed to redirect.
	AllowedOrigins []string

	// RedirectURIs is an optional allow-list of EXACT redirect URIs for this
	// deployment's own client (the one named by --client-id). When it is set,
	// that client is held to an exact match — the same rule RFC 6749 §3.1.2.3
	// and OIDC Core §3.1.2.1 state, and the one already applied to clients that
	// registered through RFC 7591 or a metadata document.
	//
	// When it is empty, redirect_uri falls back to AllowedOrigins, which
	// compares ORIGINS: every path under an allowed origin is accepted. That is
	// the historical behaviour and stays the default, because tightening it
	// silently would refuse the callback of every deployment that never listed
	// its URIs. Setting this flag opts a deployment into the stricter rule.
	//
	// It applies to EVERY flow that carries this client_id, not just one app, so
	// the list must name every redirect URI the deployment's apps actually use.
	RedirectURIs []string

	// EnableLoginPage is the flag to enable login page
	EnableLoginPage bool
	// EnableOrgDiscovery gates the public home-realm-discovery endpoint
	// (GET /api/v1/org-discovery) AND the /app email-first SSO routing step.
	// OPT-IN, off by default: most deployments are single-tenant with no
	// enterprise SSO, so the login page must stay unchanged until a
	// multi-tenant operator turns this on. Surfaced on Meta so the SPA knows.
	EnableOrgDiscovery bool
	// EnablePlayground is the flag to enable playground
	EnablePlayground bool
	// EnableGraphQLIntrospection is the flag to enable GraphQL introspection
	EnableGraphQLIntrospection bool
	// EnableHSTS opts in to the Strict-Transport-Security response header.
	// Off by default because operators not behind TLS would lock themselves
	// out for a year. Enable in production behind TLS.
	EnableHSTS bool
	// DisableCSP turns off the default Content-Security-Policy header.
	// Off by default — CSP is on by default. Provided as an escape hatch
	// for dashboards that load assets in ways the default policy blocks.
	DisableCSP bool
	// GraphQLMaxComplexity caps the total complexity score of a single GraphQL
	// operation. Operations exceeding this limit are rejected before execution.
	GraphQLMaxComplexity int
	// GraphQLMaxDepth caps the maximum nesting depth of a GraphQL selection set.
	GraphQLMaxDepth int
	// GraphQLMaxAliases caps the total number of aliased fields per operation.
	// Defends against alias-amplification denial-of-service attacks.
	GraphQLMaxAliases int
	// GraphQLMaxBodyBytes caps the size of the request body accepted by the
	// GraphQL endpoint to prevent oversized-payload denial of service.
	GraphQLMaxBodyBytes int64

	// gRPC server configuration
	// GRPCPort is the port the gRPC server listens on.
	GRPCPort int
	// EnableGRPCReflection toggles the gRPC server-reflection service.
	// Default: on (matches the playground). Disable in locked-down prod.
	EnableGRPCReflection bool
	// GRPCTLSCert / GRPCTLSKey set the TLS material (PEM files) for the gRPC
	// listener. Both set: the listener serves TLS only. Exactly one set: the
	// server refuses to start. Neither set: the listener serves cleartext and
	// logs a startup warning unless GRPCInsecure acknowledges it. The in-process
	// REST gateway and MCP bridge never use the network, so TLS does not apply
	// to them.
	GRPCTLSCert string
	GRPCTLSKey  string

	// EnableClientIDMetadataDocument accepts HTTPS-URL client_ids that resolve to
	// a Client ID Metadata Document (CIMD), letting a client with no prior
	// relationship to this server authenticate. It is what makes the OAuth path
	// to /mcp usable by clients that will not otherwise register.
	//
	// Off by default because it changes the authorization endpoint's trust model
	// for EVERY client, not just MCP: identity becomes self-asserted, which is
	// why enabling it also turns on a consent screen for those clients.
	EnableClientIDMetadataDocument bool
	// ClientIDMetadataAllowedDomains optionally restricts which hosts may serve a
	// metadata document (the spec's domain trust policy). Empty accepts any HTTPS
	// host, which is what a public MCP server wants; an allow-list is for
	// locked-down deployments.
	ClientIDMetadataAllowedDomains []string

	// EnableDynamicClientRegistration serves the RFC 7591 registration endpoint
	// at POST /oauth/register and advertises `registration_endpoint`.
	//
	// Off by default, and it should stay off wherever CIMD suffices. The MCP
	// authorization spec (2025-11-25) has authorization servers SHOULD support
	// Client ID Metadata Documents and MAY support DCR, which it keeps "for
	// backwards compatibility with earlier versions". This flag exists because
	// clients in the field have not caught up: they look for
	// `registration_endpoint` and give up when it is absent, even where
	// `client_id_metadata_document_supported` is advertised.
	//
	// Turning it on opens an UNAUTHENTICATED write endpoint — RFC 7591 §5 permits
	// exactly that ("SHOULD allow registration requests with no authorization")
	// but pairs it with rate limiting and with warning the user about
	// dynamically registered clients. Both hold here: the endpoint sits behind
	// the global per-IP limiter, the registry has a hard ceiling, and a
	// self-registered client always goes through the consent screen.
	//
	// Enabling it does NOT downgrade CIMD-capable clients: the spec's client
	// priority order is pre-registered → CIMD → DCR, so DCR only catches clients
	// that cannot do CIMD.
	EnableDynamicClientRegistration bool

	// MCPEnabled serves Authorizer's MCP tool surface over HTTP at POST /mcp on
	// the main listener, as an OAuth 2.1 resource server. Off by default: it is a
	// new internet-facing authenticated surface, and an auth server should not
	// grow one silently.
	//
	// Requires AuthorizerURL. Startup refuses the combination without it —
	// see MCPResource for why.
	MCPEnabled bool

	// EnableCIBA serves OpenID CIBA Core 1.0 in poll mode: the backchannel
	// authentication endpoint, the approval page and the CIBA grant. Off by
	// default. Each client must also opt in (backchannel_token_delivery_mode).
	EnableCIBA bool
	// CIBARequestTTL is a CIBA request's lifetime in seconds (expires_in).
	CIBARequestTTL int64
	// CIBAPollInterval is the minimum seconds between token polls (interval).
	CIBAPollInterval int64
	// CIBAMaxRequestsPerUser caps requests one client may make for one user per
	// CIBARequestTTL window.
	CIBAMaxRequestsPerUser int64
	// CIBAMaxRequestsPerUserTotal caps requests all clients together may make
	// for one user per CIBARequestTTL window.
	CIBAMaxRequestsPerUserTotal int64
	// CIBAStepUpMaxAge is how recently, in seconds, the approving session must
	// have signed in.
	CIBAStepUpMaxAge int64
	// CIBAAuthorizationDetailsTypes lists the RFC 9396 authorization_details
	// types accepted on CIBA requests. Empty refuses all of them.
	CIBAAuthorizationDetailsTypes []string
	// GRPCInsecure acknowledges a cleartext gRPC listener (no TLS material set)
	// and silences the startup warning. For local dev, or when TLS terminates
	// in front of the listener; production should otherwise set TLS material.
	// Ignored when TLS material is set.
	GRPCInsecure bool

	// Database Configurations
	// DatabaseType is the type of database to use
	DatabaseType string
	// DatabaseURL is the URL of the database
	DatabaseURL string
	// DatabaseName is the name of the database
	DatabaseName string
	// DatabaseUsername is the username for the database
	DatabaseUsername string
	// DatabasePassword is the password for the database
	DatabasePassword string
	// SurrealDBNamespace is the SurrealDB namespace holding DatabaseName
	// (SurrealDB has both levels; every other backend has one).
	SurrealDBNamespace string
	// DatabaseHost is the host for the database
	DatabaseHost string
	// DatabasePort is the port for the database
	DatabasePort int
	// DatabaseCert is the certificate for the database
	DatabaseCert string
	// DatabaseCACert is the CA certificate for the database
	DatabaseCACert string
	// DatabaseCertKey is the certificate key for the database
	DatabaseCertKey string
	// DatabaseMaxConnections is the most connections this server opens to a SQL
	// database, and how many it keeps open for reuse. 0 means no limit, with two
	// kept open. SQLite, libSQL and the NoSQL databases ignore it.
	DatabaseMaxConnections int

	// PasswordHash is the algorithm for new password hashes: bcrypt (also if
	// empty) or argon2id. Existing hashes of either kind keep working.
	PasswordHash string

	// CouchBase flags
	// CouchBaseBucket is the bucket for the database
	// Used only for CouchBase database
	CouchBaseBucket string
	// CouchBaseRamQuota is the RAM quota for the database
	// Used only for CouchBase database
	CouchBaseRamQuota string
	// CouchBaseScope is the scope for the database
	// Used only for CouchBase database
	CouchBaseScope string
	// CouchBaseWaitTimeout is the timeout in seconds for Couchbase WaitUntilReady operations
	// Used only for CouchBase database
	CouchBaseWaitTimeout int

	// AWS flags
	// AWSRegion is the region for the database
	// Used only for AWS database
	AWSRegion string
	// AWSAccessKeyID is the access key ID for the database
	// Used only for AWS database
	AWSAccessKeyID string
	// AWSSecretAccessKey is the secret access key for the database
	// Used only for AWS database
	AWSSecretAccessKey string

	// Email Configurations
	// SMTPHost is the host for the SMTP server
	SMTPHost string
	// SMTPPort is the port for the SMTP server
	SMTPPort int
	// SMTPUsername is the username for the SMTP server
	SMTPUsername string
	// SMTPPassword is the password for the SMTP server
	SMTPPassword string
	// SMTPSenderEmail is the sender email for the SMTP server
	SMTPSenderEmail string
	// SMTPSenderName is the sender name for the SMTP server
	SMTPSenderName string
	// SMTPLocalName is the local name for the SMTP server
	SMTPLocalName string
	// SkipTLSVerification is the flag to skip TLS verification
	SMTPSkipTLSVerification bool

	// Memory Store Configurations
	// RedisURL is the URL of the redis server
	RedisURL string

	// Auth Configurations
	// DefaultRoles is the default roles for the user
	// It is a comma separated string
	// TODO: check derived keys
	DefaultRoles []string
	// Roles is the list of all the roles of the user
	// It is a comma separated string
	Roles []string
	// ProtectedRoles is the list of all the protected roles
	// For this roles, sign-up is disabled
	// It is a comma separated string
	ProtectedRoles []string
	// EnableStrongPassword is the flag to enable strong password
	EnableStrongPassword bool
	// EnableTOTPLogin boolean to enable TOTP login. Derived from DisableTOTPLogin.
	EnableTOTPLogin bool
	// EnableBasicAuthentication boolean to enable basic authentication
	EnableBasicAuthentication bool
	// EnableMagicLinkLogin boolean to enable magic link login
	EnableMagicLinkLogin bool
	// EnableEmailVerification boolean to enable email verification
	EnableEmailVerification bool
	// EnableMobileBasicAuthentication boolean to enable mobile basic authentication
	EnableMobileBasicAuthentication bool
	// EnablePhoneVerification boolean to enable phone verification
	EnablePhoneVerification bool
	// EnableMFA is derived (see Finalize): true when at least one MFA method is
	// usable. Not set from a flag.
	EnableMFA bool
	// EnableEmailOTP boolean to enable email OTP. Derived from DisableEmailOTP.
	EnableEmailOTP bool
	// EnableSMSOTP boolean to enable SMS OTP. Derived from DisableSMSOTP.
	EnableSMSOTP bool
	// EnableWebauthnMFA is derived from DisableWebauthnMFA — whether a
	// registered WebAuthn/passkey credential counts as an MFA factor. This is
	// the ONLY WebAuthn-MFA flag; "webauthn" and "passkey" are the same
	// credential type in this codebase (see spec), not two separate factors.
	EnableWebauthnMFA bool
	// DisableTOTPLogin opts out of TOTP MFA (enabled by default).
	DisableTOTPLogin bool
	// DisableEmailOTP opts out of email OTP MFA (enabled by default when the
	// email service is configured).
	DisableEmailOTP bool
	// DisableSMSOTP opts out of SMS OTP MFA (enabled by default when the SMS
	// service is configured).
	DisableSMSOTP bool
	// DisableWebauthnMFA opts out of WebAuthn/passkey as an MFA factor
	// (enabled by default). Does not affect WebAuthn/passkey as a PRIMARY
	// login method (the passkey button on the login screen) — that is a
	// separate, pre-existing feature, untouched by this flag.
	DisableWebauthnMFA bool
	// DisableMFA is a one-way global kill switch: when set, Finalize forces
	// EnableMFA and EnforceMFA off regardless of the per-method flags. It can
	// only ever turn MFA off, so unlike the removed --enable-mfa it cannot
	// contradict the per-method flags. Does not affect WebAuthn/passkey as a
	// PRIMARY login method — only its role as an MFA factor.
	DisableMFA bool
	// EnableSignup boolean to enable signup
	EnableSignup bool
	// IsEmailServiceEnabled is derived from SMTP configurations
	IsEmailServiceEnabled bool
	// IsSMSServiceEnabled is derived from Twilio configurations
	IsSMSServiceEnabled bool
	// EnforceMFA is the flag to enforce MFA
	EnforceMFA bool

	// URLs
	// AuthorizerURL is the operator-configured canonical/trusted base URL of
	// this Authorizer instance (e.g. https://auth.example.com). When set, it is
	// the ONLY source used to derive the server's own host — verification /
	// reset / magic-link email URLs, the JWT `iss` claim, and the OIDC
	// discovery/JWKS document URLs — and ALL request headers
	// (X-Authorizer-URL, X-Forwarded-Host, Host) are ignored for that purpose.
	//
	// REQUIRED. Startup refuses an empty or unusable value
	// (cmd.validateAuthorizerURL). It was optional up to 2.4.0-rc.19, and
	// leaving it empty fell back to header-based derivation — which is the
	// host-header-injection account-takeover class (CWE-640): an attacker sends
	// a forgot-password request with their own Host and the victim receives a
	// genuine reset link pointing at the attacker's domain.
	//
	// The header-derived fallback in parsers.GetHostFromRequest still exists for
	// library embedders and tests, so it must stay correct — but no configuration
	// of the shipped binary can reach it.
	AuthorizerURL string
	// ResetPasswordURL is the URL for reset password
	ResetPasswordURL string

	// JWT Configurations
	// JWTType is the type of JWT to use
	JWTType string
	// JWTSecret is the secret for the JWT
	JWTSecret string
	// EncryptionKey is the symmetric key used to encrypt secrets AT REST that
	// the server must be able to read back — today the per-user TOTP seeds.
	//
	// Kept SEPARATE from JWTSecret because the two have different lifecycles.
	// JWTSecret is a signing key and is expected to be rotatable: rotating it
	// should invalidate outstanding tokens, which is cheap (users log in
	// again). If the same value also encrypts TOTP seeds, that rotation
	// silently makes every enrolled authenticator undecryptable and locks
	// every MFA user out of their account. Separating them also means one
	// leaked value does not compromise both signing and stored secrets.
	//
	// Defaults to JWTSecret when unset (see Finalize) so existing installs keep
	// decrypting seeds written by earlier releases. Set it explicitly, to a
	// value distinct from JWTSecret, before rotating JWTSecret.
	EncryptionKey string
	// JWTPublicKey is the public key for the JWT
	JWTPublicKey string
	// JWTPrivateKey is the private key for the JWT
	JWTPrivateKey string
	// JWTSecondaryType is the algorithm of an optional secondary JWT
	// key used for manual key rotation. When set along with the other
	// JWT secondary fields, the JWKS endpoint will publish both keys
	// and token validation will accept tokens signed with either key.
	// New tokens are always signed with the primary key (JWTType).
	// Leave empty to disable multi-key mode (default).
	JWTSecondaryType string
	// JWTSecondarySecret is the secret for the secondary JWT key.
	// Used only when JWTSecondaryType is an HMAC algorithm. HMAC keys
	// are never exposed via the JWKS endpoint.
	JWTSecondarySecret string
	// JWTSecondaryPublicKey is the public key for the secondary JWT
	// key. Used when JWTSecondaryType is RSA or ECDSA.
	JWTSecondaryPublicKey string
	// JWTSecondaryPrivateKey is the private key for the secondary JWT
	// key. Currently unused at the signing stage (the primary key is
	// always used to sign); kept for symmetry and for future
	// primary/secondary swap automation.
	JWTSecondaryPrivateKey string
	// JWTRoleClaim is the role claim for the JWT
	JWTRoleClaim string
	// RefreshTokenExpiresIn is the refresh token lifetime in seconds.
	// Defaults to 30 days (2592000 seconds) when zero or unset.
	RefreshTokenExpiresIn int64
	// CustomAccessTokenScript is the custom access token script
	CustomAccessTokenScript string

	// OAuth Configurations
	// ClientID is the client ID for the authorizer
	ClientID string
	// ClientSecret is the secret for the authorizer
	ClientSecret string
	// Default Authorize response mode
	DefaultAuthorizeResponseMode string
	// Default Authorize response type
	DefaultAuthorizeResponseType string
	// OAuth21Strict opts into OAuth 2.1 breaking restrictions (default false).
	// When true the authorization endpoint rejects the implicit/hybrid-with-token
	// response types (response_type=token and id_token token) and the PKCE
	// "plain" code_challenge_method (S256 required). Off keeps all current
	// behavior unchanged.
	OAuth21Strict bool

	// Twilio Configurations
	// TwilioAPISecret is the API secret for Twilio
	TwilioAPISecret string
	// TwilioAPIKey is the API key for Twilio
	TwilioAPIKey string
	// TwilioSender is the sender for Twilio
	TwilioSender string
	// TwilioAccountSID is the account SID for Twilio
	TwilioAccountSID string
	// OAuth providers that authorizer supports
	// GoogleClientID is the client ID for Google OAuth
	GoogleClientID string
	// GoogleClientSecret is the client secret for Google OAuth
	GoogleClientSecret string
	// Scopes is the list of scopes for Google OAuth
	GoogleScopes []string

	// GithubClientID is the client ID for Github OAuth
	GithubClientID string
	// GithubClientSecret is the client secret for Github OAuth
	GithubClientSecret string
	// GithubScopes is the list of scopes for Github OAuth
	GithubScopes []string

	// FacebookClientID is the client ID for Facebook OAuth
	FacebookClientID string
	// FacebookClientSecret is the client secret for Facebook OAuth
	FacebookClientSecret string
	// FacebookScopes is the list of scopes for Facebook OAuth
	FacebookScopes []string

	// LinkedinClientID is the client ID for Linkedin OAuth
	LinkedinClientID string
	// LinkedinClientSecret is the client secret for Linkedin OAuth
	LinkedinClientSecret string
	// LinkedinScopes is the list of scopes for Linkedin OAuth
	LinkedinScopes []string

	// TwitterClientID is the client ID for Twitter OAuth
	TwitterClientID string
	// TwitterClientSecret is the client secret for Twitter OAuth
	TwitterClientSecret string
	// TwitterScopes is the list of scopes for Twitter OAuth
	TwitterScopes []string

	// MicrosoftClientID is the client ID for Microsoft OAuth
	MicrosoftClientID string
	// MicrosoftClientSecret is the client secret for Microsoft OAuth
	MicrosoftClientSecret string
	// MicrosoftTenantID is the tenant ID for Microsoft OAuth
	MicrosoftTenantID string
	// FgaAllowUnconstrainedAgents restores the pre-2.4.0 behaviour for delegated
	// FGA checks when the authorization model has no `type agent`: authorize as
	// the delegating user alone rather than denying. That discards the agent
	// half of perms(agent) ∩ perms(user), which is the Confused Deputy defense,
	// so it is off by default. See delegationSubjects.
	FgaAllowUnconstrainedAgents bool

	// OAuthAllowUnverifiedProviderEmail is a temporary compatibility escape
	// hatch for deployments upgrading from 2.3.x whose social provider does not
	// attest email addresses (in practice: Microsoft Entra on a multi-tenant
	// alias without xms_edov). It does NOT disable the check — an unattested
	// address still may not cross into an account owned by another credential.
	// See allowUnverifiedProviderEmail and docs/email-verification-contract.md.
	OAuthAllowUnverifiedProviderEmail bool

	// MicrosoftAllowedTenants restricts which Entra tenants may sign in when
	// MicrosoftTenantID is a multi-tenant alias ("common", "organizations",
	// "consumers"). Empty means no restriction — in that mode the tenant is
	// untrusted and the email it asserts will not link to an existing account.
	// See validateMicrosoftTenant.
	MicrosoftAllowedTenants []string
	// MicrosoftScopes is the list of scopes for Microsoft OAuth
	MicrosoftScopes []string

	// AppleClientID is the client ID for Apple OAuth
	AppleClientID string
	// AppleClientSecret is the client secret for Apple OAuth
	AppleClientSecret string
	// AppleScopes is the list of scopes for Apple OAuth
	AppleScopes []string

	// DiscordClientID is the client ID for Discord OAuth
	DiscordClientID string
	// DiscordClientSecret is the client secret for Discord OAuth
	DiscordClientSecret string
	// DiscordScopes is the list of scopes for Discord OAuth
	DiscordScopes []string

	// TwitchClientID is the client ID for Twitch OAuth
	TwitchClientID string
	// TwitchClientSecret is the client secret for Twitch OAuth
	TwitchClientSecret string
	// TwitchScopes is the list of scopes for Twitch OAuth
	TwitchScopes []string

	// RobloxClientID is the client ID for Roblox OAuth
	RobloxClientID string
	// RobloxClientSecret is the client secret for Roblox OAuth
	RobloxClientSecret string
	// RobloxScopes is the list of scopes for Roblox OAuth
	RobloxScopes []string

	// IsAppCookieSecure is the flag to set secure(http only) cookie
	AppCookieSecure bool
	// AppCookieSameSite controls the SameSite attribute for session cookies.
	// Valid values: "none" (default), "lax", "strict".
	// "none" preserves backward compatibility for cross-domain SDK setups
	// (requires AppCookieSecure=true). Use "lax" or "strict" for same-origin deployments.
	AppCookieSameSite string
	// IsAdminCookieSecure is the flag to set secure(http only) cookie
	AdminCookieSecure bool
	// DisableAdminHeaderAuth is the flag to disable admin authentication via header
	DisableAdminHeaderAuth bool
	// Rate Limiting
	// RateLimitRPS is the maximum requests per second per IP
	RateLimitRPS int
	// RateLimitBurst is the maximum burst size per IP
	RateLimitBurst int
	// RateLimitFailClosed rejects requests when the rate limit backend errors (default: fail-open).
	RateLimitFailClosed bool
	// TrustedProxies is the list of CIDRs allowed to set X-Forwarded-For
	// and similar proxy headers. Empty (the default) means no proxies are
	// trusted and gin will use RemoteAddr directly. Operators behind a
	// reverse proxy MUST set this explicitly or rate limiting and audit
	// logs will key on the proxy IP, not the real client IP.
	TrustedProxies []string

	// BackchannelLogoutURI is the URL to which the server POSTs a
	// signed logout_token when a user logs out successfully. When
	// empty (default), back-channel logout notifications are disabled.
	// See OIDC Back-Channel Logout 1.0 §2.5 for the protocol.
	BackchannelLogoutURI string

	// AuditLogRetentionPeriod is how long audit log entries are kept. Older
	// entries are deleted by a background cleanup that runs at startup and
	// then every AuditLogCleanupInterval. Zero keeps them forever.
	AuditLogRetentionPeriod time.Duration
	// AuditLogCleanupInterval is how often the audit log cleanup runs.
	AuditLogCleanupInterval time.Duration
	// AuditAgentReads writes an audit entry for successful read-only calls made
	// with a delegated token. Other agent calls are always written.
	AuditAgentReads bool

	// OpenFGA / Fine-Grained Authorization engine. Authorizer embeds OpenFGA
	// in-process — it IS the engine. By default FGA reuses the main database
	// when it is OpenFGA-compatible (sqlite/postgres/mysql/mariadb); see
	// FGAStoreConfig. Fields below override that. When neither the main DB is
	// compatible nor FGAStore is set, the engine is not constructed and the
	// fga_* resolvers fail closed ("fine-grained authorization is not enabled").

	// FGAStore overrides the OpenFGA datastore kind: "sqlite", "postgres",
	// "mysql", or "memory" (dev/tests). Empty = reuse the main database when it
	// is SQL-compatible; required only for unsupported main DBs (mongodb,
	// dynamodb, …) or to use a dedicated FGA store.
	FGAStore string
	// FGAStoreURL is the connection URI for an overridden FGAStore: a file: URI
	// for sqlite, or a DSN for postgres/mysql. Ignored when FGA reuses the main
	// database or for the memory store.
	FGAStoreURL string
}

// Finalize derives runtime config from raw flag values. It must run after flags
// are parsed and before any provider is built (wired via the root command's
// PersistentPreRun so every subcommand, including `mcp`, is consistent). It is
// idempotent.
func (c *Config) Finalize() {
	// At-rest encryption falls back to the JWT secret when the operator has not
	// set a dedicated key. Required for backwards compatibility: seeds written
	// by releases before --encryption-key existed were encrypted with
	// JWTSecret, and changing the key without a re-encryption pass would make
	// every enrolled TOTP authenticator undecryptable.
	//
	// The fallback can still land on "" — JWTSecret is only required for HMAC
	// JWT types, so an RS*/ES* install legitimately leaves it empty. An empty
	// key is NOT allowed to reach the cipher (see ValidateEncryptionKey): HKDF
	// over empty keying material yields a fixed, publicly computable AES key,
	// which would leave TOTP seeds effectively unencrypted.
	if strings.TrimSpace(c.EncryptionKey) == "" {
		c.EncryptionKey = c.JWTSecret
	}

	// Provider availability is derived from credentials being present.
	c.IsEmailServiceEnabled = strings.TrimSpace(c.SMTPHost) != "" &&
		c.SMTPPort > 0 &&
		strings.TrimSpace(c.SMTPSenderEmail) != ""
	c.IsSMSServiceEnabled = (strings.TrimSpace(c.TwilioAPIKey) != "" &&
		strings.TrimSpace(c.TwilioAPISecret) != "" &&
		strings.TrimSpace(c.TwilioAccountSID) != "" &&
		strings.TrimSpace(c.TwilioSender) != "") ||
		c.Env == constants.E2EEnv

	// MFA methods are on by default; operators opt out via --disable-*.
	c.EnableTOTPLogin = !c.DisableTOTPLogin
	c.EnableEmailOTP = !c.DisableEmailOTP
	c.EnableSMSOTP = !c.DisableSMSOTP
	c.EnableWebauthnMFA = !c.DisableWebauthnMFA

	// MFA is available when at least one method is usable. Email/SMS OTP need
	// their provider configured; TOTP has no external dependency. Deriving this
	// (rather than a standalone --enable-mfa flag) prevents the state where MFA
	// is "enabled" while every method is unavailable.
	c.EnableMFA = c.EnableTOTPLogin ||
		c.EnableWebauthnMFA ||
		(c.EnableEmailOTP && c.IsEmailServiceEnabled) ||
		(c.EnableSMSOTP && c.IsSMSServiceEnabled)

	// One-way global kill switch. Wins over everything: no MFA challenge is
	// possible and enforcement is neutralized so signup cannot flag users for
	// an MFA they can never complete. Does not affect WebAuthn/passkey as a
	// primary login method — only its role as an MFA factor.
	if c.DisableMFA {
		c.EnableMFA = false
		c.EnforceMFA = false
	}
}

// ValidateEncryptionKey fails startup when secrets would be written at rest
// under an empty key. Call AFTER Finalize, which resolves the JWTSecret
// fallback and the derived MFA flags this check reads.
//
// Why this is fatal rather than a warning: deriveAESKey runs HKDF-SHA256 over
// the key with no salt and a fixed info string, so an empty key produces a
// DETERMINISTIC AES-256 key that anyone can recompute from this open-source
// code. TOTP seeds encrypted under it are not protected at all, and the
// failure is silent — encryption "succeeds" and the rows carry the enc:v1:
// marker, so nothing looks wrong.
//
// This only triggers where a real gap exists: JWTSecret is mandatory for the
// HMAC JWT types, so an HS* install always has a usable fallback. An RS*/ES*
// install legitimately has no JWTSecret and MUST set --encryption-key.
//
// Deliberately UNCONDITIONAL rather than scoped to TOTP being enabled. This key
// protects two different things, and only one of them is TOTP:
//
//   - TOTP seeds, encrypted with AES-GCM (authenticators/totp).
//   - OTP digests, HMAC'd for email/SMS OTP, signup verification and
//     PASSWORD RESET (service/forgot_password, reset_password, verify_otp).
//
// Password-reset OTPs are written whether or not TOTP is enabled, so a
// TOTP-scoped check would leave the reset flow hashing under an empty key. An
// empty HMAC key makes a stored digest trivially reversible — the attacker
// knows the key and the OTP space is only 10^6 — so a database dump yields
// every outstanding reset code and with it account takeover.
//
// The check costs an HS* install nothing: JWTSecret is mandatory there, so the
// fallback always resolves. Only RS*/ES* installs, which legitimately have no
// JWTSecret, must set --encryption-key explicitly.
func (c *Config) ValidateEncryptionKey() error {
	if strings.TrimSpace(c.EncryptionKey) == "" {
		return fmt.Errorf(
			"--encryption-key is required: no encryption key is set and --jwt-secret is " +
				"empty (normal for RSA/ECDSA JWT types), so there is nothing to fall back to. " +
				"This key protects TOTP secrets and the OTP digests used by email/SMS " +
				"verification and password reset; an empty key makes stored OTPs trivially " +
				"reversible and TOTP secrets recoverable with a publicly computable constant. " +
				"Set --encryption-key to a strong random value")
	}
	return nil
}

// ValidAppCookieSameSiteValues are the accepted --app-cookie-same-site values.
var ValidAppCookieSameSiteValues = []string{"lax", "strict", "none"}

// ValidateAppCookieSameSite rejects an unrecognised --app-cookie-same-site.
//
// cookie.ParseSameSite falls back to Lax for anything it does not recognise,
// which is a safe default but a silent one. An operator who sets `strict` and
// mistypes it gets Lax — a real security downgrade from what they asked for,
// with nothing anywhere to say so. In the other direction a mistyped `none`
// silently withholds the session cookie from cross-site apps, which presents as
// "login randomly doesn't stick" with the cause three layers away.
//
// A typo in a startup flag should stop the process, not quietly pick a policy
// the operator did not choose.
func (c *Config) ValidateAppCookieSameSite() error {
	value := strings.ToLower(strings.TrimSpace(c.AppCookieSameSite))
	if value == "" {
		// Unset is fine: the flag default applies.
		return nil
	}
	for _, valid := range ValidAppCookieSameSiteValues {
		if value == valid {
			return nil
		}
	}
	return fmt.Errorf(
		"invalid --app-cookie-same-site %q: must be one of %s. ParseSameSite would silently fall back to lax, downgrading a requested strict policy without telling you",
		c.AppCookieSameSite, strings.Join(ValidAppCookieSameSiteValues, ", "))
}
