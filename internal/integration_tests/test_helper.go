package integration_tests

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/authenticators"
	"github.com/authorizerdev/authorizer/internal/authenticators/webauthn"
	"github.com/authorizerdev/authorizer/internal/clientmetadata"
	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/email"
	"github.com/authorizerdev/authorizer/internal/events"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/graphql"
	"github.com/authorizerdev/authorizer/internal/http_handlers"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/oauth"
	"github.com/authorizerdev/authorizer/internal/rate_limit"
	"github.com/authorizerdev/authorizer/internal/service"
	"github.com/authorizerdev/authorizer/internal/sms"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/token"
	"github.com/authorizerdev/authorizer/internal/utils"
)

// testSetup represents the test setup
type testSetup struct {
	GraphQLProvider graphql.Provider
	HttpProvider    http_handlers.Provider
	// ClientMetadataProvider is exposed so a CIMD test can point the resolver at
	// an httptest TLS server; nil unless the config enabled the feature.
	ClientMetadataProvider *clientmetadata.Provider
	HttpServer             *httptest.Server
	Config                 *config.Config
	Logger                 *zerolog.Logger
	GinContext             *gin.Context
	// Used for specific tests where we need to access the storage
	StorageProvider       storage.Provider
	MemoryStoreProvider   memory_store.Provider
	AuthenticatorProvider authenticators.Provider
	WebAuthnProvider      webauthn.Provider
	TokenProvider         token.Provider
	// ServiceProvider is the transport-agnostic service layer, exposed so the
	// gRPC/REST transport tests can mount the same fully-wired service the
	// GraphQL path uses.
	ServiceProvider service.Provider
	AuditProvider   audit.Provider
	// DNSResolver is the programmable stub wired into the service layer for
	// domain-verification tests, so no real DNS is ever queried.
	DNSResolver *mockDNSResolver
	// SentEmails records every email the service layer sends, so a test can
	// follow the exact link a user would click instead of rebuilding it.
	SentEmails *emailRecorder
}

// sentEmail is one call to EmailProvider.SendEmail.
type sentEmail struct {
	To    []string
	Event string
	Data  map[string]interface{}
}

// emailRecorder wraps the real email provider and records each send before
// delegating, so existing behaviour is unchanged.
type emailRecorder struct {
	inner email.Provider
	mu    sync.Mutex
	sent  []sentEmail
}

func (r *emailRecorder) SendEmail(to []string, event string, data map[string]interface{}) error {
	r.mu.Lock()
	r.sent = append(r.sent, sentEmail{To: to, Event: event, Data: data})
	r.mu.Unlock()
	return r.inner.SendEmail(to, event, data)
}

// waitForVerificationURL returns the verification_url of the most recent
// email of the given event sent to addr. Sends are fire-and-forget
// (asyncutil.Go), so it polls briefly.
func (r *emailRecorder) waitForVerificationURL(t *testing.T, addr, event string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		for i := len(r.sent) - 1; i >= 0; i-- {
			m := r.sent[i]
			if m.Event == event && len(m.To) == 1 && m.To[0] == addr {
				u, _ := m.Data["verification_url"].(string)
				r.mu.Unlock()
				return u
			}
		}
		r.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no %q email sent to %s", event, addr)
	return ""
}

// mockDNSResolver is a programmable TXT resolver for domain-verification tests.
// It satisfies service.DNSResolver; tests set the TXT records a lookup returns.
type mockDNSResolver struct {
	mu      sync.Mutex
	records map[string][]string
}

func newMockDNSResolver() *mockDNSResolver {
	return &mockDNSResolver{records: map[string][]string{}}
}

// Set programs the TXT records returned for an exact lookup name.
func (m *mockDNSResolver) Set(name string, txt []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records[name] = txt
}

// LookupTXT returns the programmed records, or a NXDOMAIN-like error if unset.
func (m *mockDNSResolver) LookupTXT(_ context.Context, name string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.records[name]; ok {
		return r, nil
	}
	return nil, fmt.Errorf("no such host: %s", name)
}

func createContext(s *testSetup) (*http.Request, context.Context) {
	req, err := http.NewRequest(
		http.MethodPost,
		testAuthorizerHost(s)+"/graphql",
		nil,
	)
	if err != nil {
		panic("integration_tests.createContext: " + err.Error())
	}

	ctx := utils.ContextWithGin(req.Context(), s.GinContext)
	s.GinContext.Request = req
	return req, ctx
}

// testAccessToken signs up a user via GraphQL and returns a bearer access token.
func testAccessToken(t *testing.T, ts *testSetup) string {
	t.Helper()
	_, ctx := createContext(ts)
	email := "test_" + uuid.New().String() + "@authorizer.dev"
	password := "Password@123"
	res, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{
		Email:           &email,
		Password:        password,
		ConfirmPassword: password,
	})
	require.NoError(t, err)
	require.NotNil(t, res.AccessToken)
	require.NotEmpty(t, *res.AccessToken)
	return *res.AccessToken
}

// testAuthorizerHost returns the host URL tokens minted via testAccessToken use as iss.
func testAuthorizerHost(ts *testSetup) string {
	// "localhost", not the listener's literal 127.0.0.1. It resolves to the same
	// loopback address, so requests still reach the test server, but a WebAuthn
	// relying-party id MUST be a domain: go-webauthn v0.18.2 validates this and
	// refuses an IP, which is what browsers have always enforced.
	//
	// createContext builds its request from this same helper on purpose. The two
	// must agree: token `iss` and audience checks compare against the host the
	// request was actually made to, so a helper that said "localhost" while the
	// requests said "127.0.0.1" fails every audience test.
	addr := ts.HttpServer.Listener.Addr().String()
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "http://" + addr
	}
	return "http://localhost:" + port
}

// restAccessToken signs up a user via the REST gateway and returns a bearer token.
func restAccessToken(t *testing.T, baseURL string) string {
	t.Helper()
	email := "rest_" + uuid.New().String() + "@authorizer.dev"
	password := "Password@123"
	body := fmt.Sprintf(`{"email":%q,"password":%q,"confirm_password":%q}`, email, password, password)
	resp, err := http.Post(baseURL+"/v1/signup", "application/json", strings.NewReader(body))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var signup struct {
		AccessToken string `json:"access_token"`
	}
	require.NoError(t, json.Unmarshal(raw, &signup))
	require.NotEmpty(t, signup.AccessToken)
	return signup.AccessToken
}

// testUseDBMemoryStore makes initTestSetup use the database-backed memory
// store instead of the in-memory one. Set it only through withDBMemoryStore.
var testUseDBMemoryStore bool

// withDBMemoryStore runs setup with the database memory store selected.
func withDBMemoryStore(t *testing.T, setup func() *testSetup) *testSetup {
	t.Helper()
	testUseDBMemoryStore = true
	defer func() { testUseDBMemoryStore = false }()
	return setup()
}

// testTokenStorage, when set, wraps the storage provider handed to the token
// provider only, so a test can make the token layer's reads fail while the
// rest of the server keeps working. Set it only through withTokenStorage.
var testTokenStorage func(storage.Provider) storage.Provider

// withTokenStorage runs setup with the token provider's storage wrapped.
func withTokenStorage(t *testing.T, wrap func(storage.Provider) storage.Provider, setup func() *testSetup) *testSetup {
	t.Helper()
	testTokenStorage = wrap
	defer func() { testTokenStorage = nil }()
	return setup()
}

// testMemoryStore, when set, wraps the memory store handed to every provider.
// Set it only through withMemoryStore.
var testMemoryStore func(memory_store.Provider) memory_store.Provider

// withMemoryStore runs setup with every provider's memory store wrapped.
func withMemoryStore(t *testing.T, wrap func(memory_store.Provider) memory_store.Provider, setup func() *testSetup) *testSetup {
	t.Helper()
	testMemoryStore = wrap
	defer func() { testMemoryStore = nil }()
	return setup()
}

// testServiceDeps, when set, may replace any dependency handed to the service
// layer, so a test can make one of its calls fail or act in the middle of one
// while its own ts.* providers stay untouched. Set it only through
// withServiceDeps.
var testServiceDeps func(*service.Dependencies)

// withServiceDeps runs setup with the service layer's dependencies edited.
func withServiceDeps(t *testing.T, edit func(*service.Dependencies), setup func() *testSetup) *testSetup {
	t.Helper()
	testServiceDeps = edit
	defer func() { testServiceDeps = nil }()
	return setup()
}

// getTestConfig returns config for integration tests using SQLite.
// Integration tests validate business logic, not storage compatibility.
func getTestConfig() *config.Config {
	return getTestConfigForDB(constants.DbTypeSqlite, "test.db")
}

// getTestConfigForDB returns a test config for a specific database type and URL
func getTestConfigForDB(dbType, dbURL string) *config.Config {
	cfg := &config.Config{
		Env:                            constants.TestEnv,
		SkipTestEndpointSSRFValidation: true,
		DatabaseType:                   dbType,
		DatabaseURL:                    dbURL,
		JWTSecret:                      "test-secret",
		// Mirrors the EncryptionKey -> JWTSecret fallback Config.Finalize()
		// applies at startup. Set explicitly rather than by calling Finalize()
		// here, which would also derive the MFA flags and change the config
		// shape every other test in this package was written against.
		EncryptionKey:    "test-secret",
		ClientID:         "test-client-id",
		ClientSecret:     "test-client-secret",
		AllowedOrigins:   []string{"http://localhost:3000"},
		JWTType:          "HS256",
		AdminSecret:      "test-admin-secret",
		TwilioAPISecret:  "test-twilio-api-secret",
		TwilioAPIKey:     "test-twilio-api-key",
		TwilioAccountSID: "test-twilio-account-sid",
		TwilioSender:     "test-twilio-sender",
		DefaultRoles:     []string{"user"},
		Roles: []string{
			"user", "admin", "viewer", "editor",
			"accountant", "auditor",
			"blocked-role", "other-role",
		},
		EnableSignup:                    true,
		EnableBasicAuthentication:       true,
		EnableMobileBasicAuthentication: true,
		EnableLoginPage:                 true,
		EnableStrongPassword:            true,
		IsSMSServiceEnabled:             true,
	}

	// MongoDB, ArangoDB, Cassandra/Scylla require DatabaseName (keyspace / DB name); see storage New().
	if dbType == constants.DbTypeMongoDB || dbType == constants.DbTypeArangoDB ||
		dbType == constants.DbTypeScyllaDB || dbType == constants.DbTypeCassandraDB {
		cfg.DatabaseName = "authorizer_test"
	}

	// Set Couchbase-specific config
	if dbType == constants.DbTypeCouchbaseDB {
		cfg.DatabaseUsername = "Administrator"
		cfg.DatabasePassword = "password"
		cfg.CouchBaseBucket = "authorizer_test"
	}

	// DynamoDB Local (and AWS) expect a region for signing; avoid picking up real AWS keys in tests.
	if dbType == constants.DbTypeDynamoDB {
		cfg.AWSRegion = "us-east-1"
	}

	return cfg
}

// initTestSetup initializes the test setup
func initTestSetup(t *testing.T, cfg *config.Config) *testSetup {
	// Initialize logger
	logger := zerolog.New(zerolog.NewTestWriter(t)).With().Timestamp().Logger()

	if cfg.DatabaseType == constants.DbTypeDynamoDB {
		// Match storage tests: use static creds from config instead of ambient AWS_* env.
		_ = os.Unsetenv("AWS_ACCESS_KEY_ID")
		_ = os.Unsetenv("AWS_SECRET_ACCESS_KEY")
	}

	if cfg.DatabaseType == constants.DbTypeSqlite || cfg.DatabaseType == constants.DbTypeLibSQL {
		// Not t.TempDir(): its RemoveAll fails the test if the dir is non-empty.
		// The SQLite DB uses WAL, and the fire-and-forget goroutines from
		// LogEvent/AddSession (see the storage-close cleanup below) can create a
		// -wal/-shm sidecar file mid-teardown — a benign race that would
		// otherwise fail an already-passed test. Manage the dir ourselves and
		// remove it best-effort. Registered here so it runs AFTER the storage
		// Close cleanup (t.Cleanup is LIFO; the closer is registered later).
		dbDir, mkErr := os.MkdirTemp("", "authorizer-it-*")
		require.NoError(t, mkErr)
		t.Cleanup(func() {
			for i := 0; i < 3; i++ {
				if err := os.RemoveAll(dbDir); err == nil {
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
		})
		cfg.DatabaseURL = filepath.Join(dbDir, "authorizer_integration.db")
	}

	// Initialize storage provider first as it's required by other providers
	storageProvider, err := storage.New(cfg, &storage.Dependencies{
		Log: &logger,
	})
	require.NoError(t, err)

	// Initialize other providers. The in-memory store by default; a test that
	// sets testUseDBMemoryStore gets the database store, which is what a
	// deployment without --redis-url runs.
	memoryStoreDeps := &memory_store.Dependencies{Log: &logger}
	if testUseDBMemoryStore {
		memoryStoreDeps.StorageProvider = storageProvider
	}
	memoryStoreProvider, err := memory_store.New(cfg, memoryStoreDeps)
	require.NoError(t, err)
	if testMemoryStore != nil {
		memoryStoreProvider = testMemoryStore(memoryStoreProvider)
	}

	authProvider, err := authenticators.New(cfg, &authenticators.Dependencies{
		Log:                 &logger,
		StorageProvider:     storageProvider,
		MemoryStoreProvider: memoryStoreProvider,
	})
	require.NoError(t, err)

	realEmailProvider, err := email.New(cfg, &email.Dependencies{
		Log:             &logger,
		StorageProvider: storageProvider,
	})
	require.NoError(t, err)
	emailProvider := &emailRecorder{inner: realEmailProvider}

	eventsProvider, err := events.New(cfg, &events.Dependencies{
		Log:             &logger,
		StorageProvider: storageProvider,
	})
	require.NoError(t, err)

	webAuthnProvider, err := webauthn.NewProvider(&webauthn.Dependencies{
		Log:                 &logger,
		StorageProvider:     storageProvider,
		MemoryStoreProvider: memoryStoreProvider,
	})
	require.NoError(t, err)

	smsProvider, err := sms.New(cfg, &sms.Dependencies{
		Log: &logger,
	})
	require.NoError(t, err)

	// Initialize audit provider
	auditProvider := audit.New(&audit.Dependencies{
		Log:             &logger,
		StorageProvider: storageProvider,
	})

	tokenStorage := storage.Provider(storageProvider)
	if testTokenStorage != nil {
		tokenStorage = testTokenStorage(storageProvider)
	}
	tokenProvider, err := token.New(cfg, &token.Dependencies{
		Log:                 &logger,
		MemoryStoreProvider: memoryStoreProvider,
		StorageProvider:     tokenStorage,
		AuditProvider:       auditProvider,
	})
	require.NoError(t, err)

	rateLimitProvider, err := rate_limit.New(cfg, &rate_limit.Dependencies{
		Log: &logger,
	})
	require.NoError(t, err)

	oauthProvider, err := oauth.New(cfg, &oauth.Dependencies{
		Log: &logger,
	})
	require.NoError(t, err)

	// Programmable DNS stub for domain-verification tests — never hits real DNS.
	dnsResolver := newMockDNSResolver()

	// Transport-agnostic service layer for migrated public ops.
	serviceDeps := &service.Dependencies{
		Log:                   &logger,
		AuditProvider:         auditProvider,
		AuthenticatorProvider: authProvider,
		EmailProvider:         emailProvider,
		EventsProvider:        eventsProvider,
		MemoryStoreProvider:   memoryStoreProvider,
		SMSProvider:           smsProvider,
		StorageProvider:       storageProvider,
		TokenProvider:         tokenProvider,
		WebAuthnProvider:      webAuthnProvider,
		DNSResolver:           dnsResolver,
	}
	if testServiceDeps != nil {
		testServiceDeps(serviceDeps)
	}
	serviceProvider, err := service.New(cfg, serviceDeps)
	require.NoError(t, err)

	// Create dependencies struct
	gqlDeps := &graphql.Dependencies{
		Log:                   &logger,
		AuditProvider:         auditProvider,
		AuthenticatorProvider: authProvider,
		EmailProvider:         emailProvider,
		EventsProvider:        eventsProvider,
		MemoryStoreProvider:   memoryStoreProvider,
		SMSProvider:           smsProvider,
		StorageProvider:       storageProvider,
		TokenProvider:         tokenProvider,
		ServiceProvider:       serviceProvider,
	}

	// Create dependencies struct
	httpDeps := &http_handlers.Dependencies{
		Log: &logger,
		// Built exactly as cmd/root.go does: nil unless the flag is on, so a
		// test that does not opt in sees the feature switched off, and one that
		// does gets the same wiring production has.
		ClientMetadataProvider: newTestClientMetadataProvider(cfg, &logger),

		AuditProvider:         auditProvider,
		AuthenticatorProvider: authProvider,
		EmailProvider:         emailProvider,
		EventsProvider:        eventsProvider,
		MemoryStoreProvider:   memoryStoreProvider,
		SMSProvider:           smsProvider,
		StorageProvider:       storageProvider,
		TokenProvider:         tokenProvider,
		RateLimitProvider:     rateLimitProvider,
		OAuthProvider:         oauthProvider,
		ServiceProvider:       serviceProvider,
	}

	// Create GraphQL provider
	gqlProvider, err := graphql.New(cfg, gqlDeps)
	require.NoError(t, err)

	// Create HTTP provider
	httpProvider, err := http_handlers.New(cfg, httpDeps)
	require.NoError(t, err)

	w := httptest.NewRecorder()
	ctx, r := gin.CreateTestContext(w)
	r.Use(httpProvider.CORSMiddleware())
	r.Use(httpProvider.ContextMiddleware())
	r.Use(httpProvider.LoggerMiddleware())

	r.POST("/graphql", httpProvider.GraphqlHandler())
	r.GET("/verify_email", httpProvider.VerifyEmailHandler())

	server := httptest.NewServer(r)

	t.Cleanup(func() {
		server.Close()
		if storageProvider != nil {
			// Fire-and-forget goroutines from RegisterEvent / LogEvent / AddSession
			// (started by Login, SignUp, VerifyOTP, etc.) may still be holding pool
			// connections when cleanup runs. The driver can surface that as a Close
			// error even though the test logic itself succeeded — log it instead of
			// failing the parent test on cleanup noise.
			if err := storageProvider.Close(); err != nil {
				t.Logf("close storage provider: %v", err)
			}
		}
	})

	return &testSetup{
		AuditProvider:          auditProvider,
		GraphQLProvider:        gqlProvider,
		HttpProvider:           httpProvider,
		ClientMetadataProvider: httpDeps.ClientMetadataProvider,
		HttpServer:             server,
		Config:                 cfg,
		Logger:                 &logger,
		GinContext:             ctx,
		StorageProvider:        storageProvider,
		MemoryStoreProvider:    memoryStoreProvider,
		AuthenticatorProvider:  authProvider,
		WebAuthnProvider:       webAuthnProvider,
		TokenProvider:          tokenProvider,
		ServiceProvider:        serviceProvider,
		DNSResolver:            dnsResolver,
		SentEmails:             emailProvider,
	}
}

// latestAppSessionCookie returns the most recent value of the
// AppCookieName+"_session" cookie that has been written to the gin response
// writer in this test. Session() and Login() both rotate the cookie and the
// async rollover transiently leaves stale session_token entries in memory —
// reading the writer is the only race-free way for tests to follow the
// rotation, since http.Request cookies are not auto-updated from responses.
func latestAppSessionCookie(s *testSetup) string {
	prefix := constants.AppCookieName + "_session="
	latest := ""
	for _, h := range s.GinContext.Writer.Header().Values("Set-Cookie") {
		// A Set-Cookie value is "name=value; attr=...; attr=...". Only the
		// first segment is the name/value pair. The "_session_domain" cookie
		// uses a different name so HasPrefix on "_session=" is sufficient
		// to disambiguate.
		first := h
		if i := strings.IndexByte(h, ';'); i >= 0 {
			first = h[:i]
		}
		first = strings.TrimSpace(first)
		if strings.HasPrefix(first, prefix) {
			latest = strings.TrimPrefix(first, prefix)
		}
	}
	return latest
}

// latestMfaSessionCookie returns the most recent value of the
// MfaCookieName+"_session" cookie written to the gin response writer in this
// test — same rationale as latestAppSessionCookie: a token-withheld MFA
// offer (e.g. Login) sets this cookie only on the response, and
// http.Request cookies are not auto-updated from responses in this
// in-process test setup, so a caller that needs to act on that session (e.g.
// skip_mfa_setup) must copy it onto the next request by hand.
func latestMfaSessionCookie(s *testSetup) string {
	prefix := constants.MfaCookieName + "_session="
	latest := ""
	for _, h := range s.GinContext.Writer.Header().Values("Set-Cookie") {
		first := h
		if i := strings.IndexByte(h, ';'); i >= 0 {
			first = h[:i]
		}
		first = strings.TrimSpace(first)
		if strings.HasPrefix(first, prefix) {
			latest = strings.TrimPrefix(first, prefix)
		}
	}
	return latest
}

// newAdminSessionToken mints a real server-side admin session and returns the
// opaque handle to put in the admin cookie.
//
// Tests used to write newAdminSessionToken(ts) into the cookie
// directly, because that IS what the cookie carried: a bcrypt of the admin
// secret, re-derivable by anyone holding the secret and validated by comparing
// against it. The admin cookie is now an opaque handle backed by a memory-store
// entry, so that it can expire and be revoked — a captured cookie previously
// worked forever and logout could not invalidate it.
//
// Signature deliberately mirrors the old crypto.EncryptPassword call so every
// call site keeps its `h, err := ...` shape.
func newAdminSessionToken(ts *testSetup) (string, error) {
	return ts.TokenProvider.NewAdminSession()
}

// newTestClientMetadataProvider mirrors cmd/root.go: nil unless the flag is on,
// so a test that does not opt in sees the feature switched off.
func newTestClientMetadataProvider(cfg *config.Config, logger *zerolog.Logger) *clientmetadata.Provider {
	if !cfg.EnableClientIDMetadataDocument {
		return nil
	}
	return clientmetadata.New(logger, cfg.ClientIDMetadataAllowedDomains, cfg.Env == constants.E2EEnv)
}
