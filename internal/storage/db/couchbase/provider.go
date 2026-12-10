package couchbase

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/couchbase/gocb/v2"
	"github.com/rs/zerolog"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// Dependencies struct the couchbase data store provider
type Dependencies struct {
	Log *zerolog.Logger
}

const (
	defaultBucketName = "authorizer"
	defaultScope      = "_default"
)

type provider struct {
	config       *config.Config
	dependencies *Dependencies

	cluster   *gocb.Cluster
	db        *gocb.Scope
	scopeName string
}

// NewProvider returns a new Couchbase provider
func NewProvider(config *config.Config, deps *Dependencies) (*provider, error) {
	bucketName := config.CouchBaseBucket
	ramQuota := config.CouchBaseRamQuota
	scopeName := config.CouchBaseScope
	dbURL := config.DatabaseURL
	userName := config.DatabaseUsername
	password := config.DatabasePassword
	waitTimeout := 30 * time.Second
	if config.CouchBaseWaitTimeout > 0 {
		waitTimeout = time.Duration(config.CouchBaseWaitTimeout) * time.Second
	}
	opts := gocb.ClusterOptions{
		Username: userName,
		Password: password,
	}
	if bucketName == "" {
		bucketName = defaultBucketName
	}
	if scopeName == "" {
		scopeName = defaultScope
	}
	cluster, err := gocb.Connect(dbURL, opts)
	if err != nil {
		return nil, err
	}
	// Wait until the cluster (including Query service) is ready
	clusterWaitOpts := &gocb.WaitUntilReadyOptions{
		ServiceTypes: []gocb.ServiceType{
			gocb.ServiceTypeQuery,
		},
	}
	err = cluster.WaitUntilReady(waitTimeout, clusterWaitOpts)
	if err != nil {
		return nil, err
	}
	// To create the bucket and scope if not exist
	bucket, err := createBucketAndScope(cluster, bucketName, scopeName, ramQuota, waitTimeout)
	if err != nil {
		return nil, err
	}
	scope := bucket.Scope(scopeName)
	scopeIdentifier := fmt.Sprintf("%s.%s", bucketName, scopeName)
	v := reflect.ValueOf(schemas.Collections)
	indexQueryTimeout := 30 * time.Second
	if waitTimeout > indexQueryTimeout {
		indexQueryTimeout = waitTimeout / 4
	}

	for i := 0; i < v.NumField(); i++ {
		collectionName := v.Field(i)
		user := gocb.CollectionSpec{
			Name:      collectionName.String(),
			ScopeName: scopeName,
		}
		collectionOpts := gocb.CreateCollectionOptions{
			Context: context.TODO(),
		}
		err = bucket.Collections().CreateCollection(user, &collectionOpts)
		if err != nil && !errors.Is(err, gocb.ErrCollectionExists) {
			return nil, err
		}
	}

	for i := 0; i < v.NumField(); i++ {
		collectionName := v.Field(i).String()
		indexQuery := fmt.Sprintf("CREATE PRIMARY INDEX ON %s.%s", scopeIdentifier, collectionName)
		if err := execIndexQuery(scope, indexQuery, indexQueryTimeout); err != nil {
			return nil, err
		}
	}

	indices := getIndex(scopeIdentifier)
	for i := 0; i < v.NumField(); i++ {
		field := v.Field(i)
		for _, indexQuery := range indices[field.String()] {
			if err := execIndexQuery(scope, indexQuery, indexQueryTimeout); err != nil {
				return nil, fmt.Errorf("couchbase secondary index: %s: %w", indexQuery, err)
			}
		}
	}
	return &provider{
		config:       config,
		dependencies: deps,
		cluster:      cluster,
		db:           scope,
		scopeName:    scopeIdentifier,
	}, nil
}

// Close shuts down the Couchbase cluster connection.
func (p *provider) Close() error {
	if p.cluster == nil {
		return nil
	}
	return p.cluster.Close(&gocb.ClusterCloseOptions{})
}

func isIndexExistsErr(msg string) bool {
	return strings.Contains(msg, "already exists") ||
		strings.Contains(msg, "The index #primary already exists") ||
		(strings.Contains(msg, "Index") && strings.Contains(msg, "already"))
}

func isTransientQueryErr(err error) bool {
	if err == nil {
		return false
	}
	// errors.Is on the shared parent, not a substring match on the message.
	// gocbcore defines ErrAmbiguousTimeout as "ambiguous timeout" and
	// ErrUnambiguousTimeout as "unambiguous timeout", both wrapping ErrTimeout.
	// A substring test for "unambiguous timeout" therefore MISSES the ambiguous
	// one — and a CREATE INDEX that outruns the client is precisely the
	// ambiguous case, because the server may well have accepted it. Missing it
	// meant no retry, and a non-retried index error aborts provider
	// construction, i.e. the server does not start.
	if errors.Is(err, gocb.ErrTimeout) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "eof") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "not_ready") ||
		strings.Contains(msg, "collection_not_found") ||
		strings.Contains(msg, "indexnotfound") ||
		strings.Contains(msg, "servicenotavailable") ||
		strings.Contains(msg, "unambiguous timeout") ||
		strings.Contains(msg, "temporary failure")
}

// execIndexQuery runs a CREATE INDEX statement with retries for transient query-service errors.
//
// The per-attempt timeout is bounded to a third of the overall budget, and is
// passed explicitly rather than left to gocb's default. gocb's default
// QueryTimeout is 75s while this budget defaults to 30s, so a single attempt
// could outrun the whole deadline and return past it — the retry that would
// then see "already exists" never ran, and the resulting error aborts provider
// construction (the caller does `return nil, err`), so the server fails to
// boot.
//
// That is not hypothetical on upgrade: Couchbase CREATE INDEX without
// defer_build is synchronous, and a newly added index on a collection that
// already holds months of audit rows builds over all of them. Timing out the
// attempt is harmless — the index definition is registered server-side and the
// build continues — so the next attempt returns "already exists" and startup
// proceeds while the backfill finishes in the background. That matches the
// async DDL behaviour the Cassandra provider already relies on.
func execIndexQuery(scope *gocb.Scope, query string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	perAttempt := timeout / 3
	if perAttempt <= 0 {
		perAttempt = timeout
	}
	delay := 500 * time.Millisecond
	for {
		_, err := scope.Query(query, &gocb.QueryOptions{Timeout: perAttempt})
		if err == nil {
			return nil
		}
		if isIndexExistsErr(err.Error()) {
			return nil
		}
		if time.Now().After(deadline) || !isTransientQueryErr(err) {
			return err
		}
		time.Sleep(delay)
		if delay < 3*time.Second {
			delay += 500 * time.Millisecond
		}
	}
}

func createBucketAndScope(cluster *gocb.Cluster, bucketName string, scopeName string, ramQuota string, waitTimeout time.Duration) (*gocb.Bucket, error) {
	if ramQuota == "" {
		ramQuota = "1000"
	}
	bucketRAMQuota, err := strconv.ParseInt(ramQuota, 10, 64)
	if err != nil {
		return nil, err
	}
	settings := gocb.BucketSettings{
		Name:            bucketName,
		RAMQuotaMB:      uint64(bucketRAMQuota),
		BucketType:      gocb.CouchbaseBucketType,
		EvictionPolicy:  gocb.EvictionPolicyTypeValueOnly,
		FlushEnabled:    true,
		CompressionMode: gocb.CompressionModeActive,
	}
	shouldCreateBucket := false
	// check if bucket exists
	_, err = cluster.Buckets().GetBucket(bucketName, nil)
	if err != nil {
		// bucket not found
		shouldCreateBucket = true
	}
	if shouldCreateBucket {
		err = cluster.Buckets().CreateBucket(gocb.CreateBucketSettings{
			BucketSettings:         settings,
			ConflictResolutionType: gocb.ConflictResolutionTypeSequenceNumber,
		}, nil)
		if err != nil {
			return nil, err
		}
	}
	bucket := cluster.Bucket(bucketName)
	// Wait until bucket (including KV and Query services) is ready
	bucketWaitOpts := &gocb.WaitUntilReadyOptions{
		ServiceTypes: []gocb.ServiceType{
			gocb.ServiceTypeKeyValue,
			gocb.ServiceTypeQuery,
		},
	}
	err = bucket.WaitUntilReady(waitTimeout, bucketWaitOpts)
	if err != nil {
		return nil, err
	}
	if scopeName != defaultScope {
		err = bucket.Collections().CreateScope(scopeName, nil)
		if err != nil && !errors.Is(err, gocb.ErrScopeExists) {
			return nil, err
		}
	}
	return bucket, nil
}

func getIndex(scopeName string) map[string][]string {
	indices := make(map[string][]string)

	// User Index
	userIndex1 := fmt.Sprintf("CREATE INDEX userEmailIndex ON %s.%s(email)", scopeName, schemas.Collections.User)
	userIndex2 := fmt.Sprintf("CREATE INDEX userPhoneIndex ON %s.%s(phone_number)", scopeName, schemas.Collections.User)
	// Backs GetUserByExternalID on every SCIM/SSO lookup so it does not
	// full-scan the collection.
	userIndex3 := fmt.Sprintf("CREATE INDEX userExternalIDIndex ON %s.%s(external_id)", scopeName, schemas.Collections.User)
	indices[schemas.Collections.User] = []string{userIndex1, userIndex2, userIndex3}

	// VerificationRequest
	verificationIndex1 := fmt.Sprintf("CREATE INDEX verificationRequestTokenIndex ON %s.%s(token)", scopeName, schemas.Collections.VerificationRequest)
	verificationIndex2 := fmt.Sprintf("CREATE INDEX verificationRequestEmailAndIdentifierIndex ON %s.%s(email,identifier)", scopeName, schemas.Collections.VerificationRequest)
	indices[schemas.Collections.VerificationRequest] = []string{verificationIndex1, verificationIndex2}

	// Session index
	sessionIndex1 := fmt.Sprintf("CREATE INDEX SessionUserIdIndex ON %s.%s(user_id)", scopeName, schemas.Collections.Session)
	indices[schemas.Collections.Session] = []string{sessionIndex1}

	// Webhook index
	webhookIndex1 := fmt.Sprintf("CREATE INDEX webhookEventNameIndex ON %s.%s(event_name)", scopeName, schemas.Collections.Webhook)
	indices[schemas.Collections.Webhook] = []string{webhookIndex1}

	// WebhookLog index
	webhookLogIndex1 := fmt.Sprintf("CREATE INDEX webhookLogIdIndex ON %s.%s(webhook_id)", scopeName, schemas.Collections.WebhookLog)
	indices[schemas.Collections.WebhookLog] = []string{webhookLogIndex1}

	// EmailTemplate index
	emailTempIndex1 := fmt.Sprintf("CREATE INDEX EmailTemplateEventNameIndex ON %s.%s(event_name)", scopeName, schemas.Collections.EmailTemplate)
	indices[schemas.Collections.EmailTemplate] = []string{emailTempIndex1}

	// OTP index
	otpIndex1 := fmt.Sprintf("CREATE INDEX OTPEmailIndex ON %s.%s(email)", scopeName, schemas.Collections.OTP)
	indices[schemas.Collections.OTP] = []string{otpIndex1}

	// OTP index
	otpIndex2 := fmt.Sprintf("CREATE INDEX OTPPhoneNumberIndex ON %s.%s(phone_number)", scopeName, schemas.Collections.OTP)
	indices[schemas.Collections.OTP] = []string{otpIndex1, otpIndex2}

	// SessionToken indexes
	sessionTokenIndex1 := fmt.Sprintf("CREATE INDEX SessionTokenUserIdKeyIndex ON %s.%s(user_id, key_name)", scopeName, schemas.Collections.SessionToken)
	sessionTokenIndex2 := fmt.Sprintf("CREATE INDEX SessionTokenExpiresAtIndex ON %s.%s(expires_at)", scopeName, schemas.Collections.SessionToken)
	indices[schemas.Collections.SessionToken] = []string{sessionTokenIndex1, sessionTokenIndex2}

	// MFASession indexes
	mfaSessionIndex1 := fmt.Sprintf("CREATE INDEX MFASessionUserIdKeyIndex ON %s.%s(user_id, key_name)", scopeName, schemas.Collections.MFASession)
	mfaSessionIndex2 := fmt.Sprintf("CREATE INDEX MFASessionExpiresAtIndex ON %s.%s(expires_at)", scopeName, schemas.Collections.MFASession)
	indices[schemas.Collections.MFASession] = []string{mfaSessionIndex1, mfaSessionIndex2}

	// OAuthState index
	oauthStateIndex1 := fmt.Sprintf("CREATE INDEX OAuthStateKeyIndex ON %s.%s(state_key)", scopeName, schemas.Collections.OAuthState)
	indices[schemas.Collections.OAuthState] = []string{oauthStateIndex1}

	// AuditLog indexes
	auditLogIndex1 := fmt.Sprintf("CREATE INDEX AuditLogActorIdIndex ON %s.%s(actor_id)", scopeName, schemas.Collections.AuditLog)
	auditLogIndex2 := fmt.Sprintf("CREATE INDEX AuditLogActionIndex ON %s.%s(action)", scopeName, schemas.Collections.AuditLog)
	auditLogIndex3 := fmt.Sprintf("CREATE INDEX AuditLogCreatedAtIndex ON %s.%s(created_at)", scopeName, schemas.Collections.AuditLog)
	// resource_type / resource_id are filterable via ListAuditLogs. Without these
	// the predicates still return correct rows, but N1QL falls back to the
	// CREATE PRIMARY INDEX scan of the fastest-growing collection in the scope,
	// while Cassandra serves the same filter from an index — the "O(1) in one
	// backend, full scan in another" parity bug AGENTS.md calls out.
	auditLogIndex4 := fmt.Sprintf("CREATE INDEX AuditLogResourceTypeIndex ON %s.%s(resource_type)", scopeName, schemas.Collections.AuditLog)
	auditLogIndex5 := fmt.Sprintf("CREATE INDEX AuditLogResourceIdIndex ON %s.%s(resource_id)", scopeName, schemas.Collections.AuditLog)
	indices[schemas.Collections.AuditLog] = []string{auditLogIndex1, auditLogIndex2, auditLogIndex3, auditLogIndex4, auditLogIndex5}

	// TrustedIssuer indexes
	trustedIssuerIndex1 := fmt.Sprintf("CREATE INDEX TrustedIssuerIssuerURLIndex ON %s.%s(issuer_url)", scopeName, schemas.Collections.TrustedIssuer)
	trustedIssuerIndex2 := fmt.Sprintf("CREATE INDEX TrustedIssuerClientIdIndex ON %s.%s(client_id)", scopeName, schemas.Collections.TrustedIssuer)
	indices[schemas.Collections.TrustedIssuer] = []string{trustedIssuerIndex1, trustedIssuerIndex2}

	// SAMLServiceProvider indexes
	samlServiceProviderIndex1 := fmt.Sprintf("CREATE INDEX SAMLServiceProviderOrgIdEntityIdIndex ON %s.%s(org_id, entity_id)", scopeName, schemas.Collections.SAMLServiceProvider)
	indices[schemas.Collections.SAMLServiceProvider] = []string{samlServiceProviderIndex1}

	// SAMLIDPKey indexes
	samlIDPKeyIndex1 := fmt.Sprintf("CREATE INDEX SAMLIDPKeyOrgIdIndex ON %s.%s(org_id)", scopeName, schemas.Collections.SAMLIDPKey)
	indices[schemas.Collections.SAMLIDPKey] = []string{samlIDPKeyIndex1}

	// WebauthnCredential indexes
	webauthnCredentialIndex1 := fmt.Sprintf("CREATE INDEX WebauthnCredentialCredentialIdIndex ON %s.%s(credential_id)", scopeName, schemas.Collections.WebauthnCredential)
	webauthnCredentialIndex2 := fmt.Sprintf("CREATE INDEX WebauthnCredentialUserIdIndex ON %s.%s(user_id)", scopeName, schemas.Collections.WebauthnCredential)
	indices[schemas.Collections.WebauthnCredential] = []string{webauthnCredentialIndex1, webauthnCredentialIndex2}

	// Client indexes
	clientIndex1 := fmt.Sprintf("CREATE INDEX ClientClientIdIndex ON %s.%s(client_id)", scopeName, schemas.Collections.Client)
	clientIndex2 := fmt.Sprintf("CREATE INDEX ClientOrgIdIndex ON %s.%s(org_id)", scopeName, schemas.Collections.Client)
	indices[schemas.Collections.Client] = []string{clientIndex1, clientIndex2}

	// Organization index
	organizationIndex1 := fmt.Sprintf("CREATE INDEX OrganizationNameIndex ON %s.%s(name)", scopeName, schemas.Collections.Organization)
	indices[schemas.Collections.Organization] = []string{organizationIndex1}

	// OrgMembership indexes
	orgMembershipIndex1 := fmt.Sprintf("CREATE INDEX OrgMembershipOrgIdIndex ON %s.%s(org_id)", scopeName, schemas.Collections.OrgMembership)
	orgMembershipIndex2 := fmt.Sprintf("CREATE INDEX OrgMembershipUserIdIndex ON %s.%s(user_id)", scopeName, schemas.Collections.OrgMembership)
	indices[schemas.Collections.OrgMembership] = []string{orgMembershipIndex1, orgMembershipIndex2}

	// FederatedIdentity indexes
	federatedIdentityIndex1 := fmt.Sprintf("CREATE INDEX FederatedIdentityOrgIssuerSubjectIndex ON %s.%s(org_id, issuer, subject)", scopeName, schemas.Collections.FederatedIdentity)
	federatedIdentityIndex2 := fmt.Sprintf("CREATE INDEX FederatedIdentityUserIDIndex ON %s.%s(user_id)", scopeName, schemas.Collections.FederatedIdentity)
	indices[schemas.Collections.FederatedIdentity] = []string{federatedIdentityIndex1, federatedIdentityIndex2}
	// ScimEndpoint index
	scimEndpointIndex1 := fmt.Sprintf("CREATE INDEX ScimEndpointOrgIdIndex ON %s.%s(org_id)", scopeName, schemas.Collections.ScimEndpoint)
	indices[schemas.Collections.ScimEndpoint] = []string{scimEndpointIndex1}

	// ScimGroup index (org_id + display_name lookup).
	scimGroupIndex1 := fmt.Sprintf("CREATE INDEX ScimGroupOrgIdDisplayNameIndex ON %s.%s(org_id, display_name)", scopeName, schemas.Collections.ScimGroup)
	indices[schemas.Collections.ScimGroup] = []string{scimGroupIndex1}

	// OrgDomain index (uniqueness is enforced by the document key = domain;
	// org_id is indexed for listing).
	orgDomainIndex1 := fmt.Sprintf("CREATE INDEX OrgDomainOrgIdIndex ON %s.%s(org_id)", scopeName, schemas.Collections.OrgDomain)
	indices[schemas.Collections.OrgDomain] = []string{orgDomainIndex1}

	return indices
}
