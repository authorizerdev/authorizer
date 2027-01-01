package mongodb

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/mongo/readpref"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// Dependencies struct the mongodb data store provider
type Dependencies struct {
	Log *zerolog.Logger
}

type provider struct {
	config       *config.Config
	dependencies *Dependencies
	db           *mongo.Database
}

// NewProvider to initialize mongodb connection
func NewProvider(config *config.Config, deps *Dependencies) (*provider, error) {
	dbURL := config.DatabaseURL
	mongodbOptions := options.Client().ApplyURI(dbURL)
	maxWait := time.Duration(5 * time.Second)
	mongodbOptions.ConnectTimeout = &maxWait
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	mongoClient, err := mongo.Connect(ctx, mongodbOptions)
	if err != nil {
		return nil, err
	}

	err = mongoClient.Ping(ctx, readpref.Primary())
	if err != nil {
		return nil, err
	}

	dbName := config.DatabaseName
	if dbName == "" {
		return nil, fmt.Errorf("database name is required for mongodb")
	}
	mongodb := mongoClient.Database(dbName, options.Database())

	_ = mongodb.CreateCollection(ctx, schemas.Collections.User, options.CreateCollection())
	userCollection := mongodb.Collection(schemas.Collections.User, options.Collection())
	// Email and phone_number unique indexes are created in SEPARATE calls, not a
	// single CreateMany batch. CreateMany is all-or-nothing: the phone_number
	// spec previously combined sparse + partialFilterExpression (MongoDB rejects
	// that with CannotCreateIndex), which silently failed the whole batch — and
	// with the error discarded (`_, _ =`) it took the email unique index down
	// with it. Net effect: email uniqueness was never enforced at the DB level,
	// only by an application-layer check-then-insert (a TOCTOU race).
	//
	// Both indexes use partialFilterExpression, NOT sparse. Email/PhoneNumber are
	// *string with no bson `omitempty`, so an unset value is stored as BSON null
	// (the field is present). A unique+sparse index still indexes present-null
	// values, so a second null would collide — e.g. a second phone-only user
	// (email null) or an email-only user (phone null). The `$type:"string"`
	// partial filter indexes only real string values, leaving nulls unconstrained
	// while still enforcing uniqueness across actual emails/phone numbers. The
	// added `$gt: ""` excludes the empty string too — partialFilterExpression
	// doesn't support $ne, but "" is the lexicographic minimum for BSON strings,
	// so $gt:"" matches every non-empty string while still filtering "" out.
	if err := createNonEmptyUniqueIndex(ctx, userCollection, "email", options.Index()); err != nil {
		// Do not fail startup: an upgraded self-hosted deployment may already hold
		// duplicate emails (possible only because this index was silently never
		// created before this fix). Warn clearly instead of crash-looping.
		if deps != nil && deps.Log != nil {
			deps.Log.Warn().Err(err).Msg("failed to create unique index on authorizer_users(email) - duplicate email values likely exist; email uniqueness is enforced at the application layer only until you dedupe and restart")
		}
	}
	// The index above compares emails byte-for-byte. This one makes them
	// unique case-insensitively (collation strength 2), so the database itself
	// refuses a second account for one address in another case — including
	// one written by an instance still on an older release during a rolling
	// upgrade, which bypasses the storage layer's identity guard. Same partial
	// filter: absent and empty emails stay unconstrained.
	if err := createEmailCIIndex(ctx, userCollection); err != nil {
		if deps != nil && deps.Log != nil {
			deps.Log.Warn().Err(err).Msg("failed to create case-insensitive unique index on authorizer_users(email) - two accounts likely store one address in different letter case; uniqueness is enforced at the application layer only until you resolve them and restart")
		}
	}
	if err := createNonEmptyUniqueIndex(ctx, userCollection, "phone_number", options.Index()); err != nil {
		if deps != nil && deps.Log != nil {
			deps.Log.Warn().Err(err).Msg("failed to create unique index on authorizer_users(phone_number) - duplicate phone_number values likely exist; uniqueness is enforced at the application layer only until you dedupe and restart")
		}
	}
	// external_id index is created in its own call, NOT merged into the batch
	// above: MongoDB's createIndexes command is all-or-nothing, and that batch can
	// fail as a whole on some specs, which would silently take this index down
	// with it. Non-unique because external_id is empty for non-provisioned users
	// and namespaced "<orgID>:<externalID>". Backs GetUserByExternalID on every
	// SCIM/SSO lookup so it does not full-scan the collection.
	_, _ = userCollection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.M{"external_id": 1},
		Options: options.Index().SetSparse(true),
	}, options.CreateIndexes())
	_ = mongodb.CreateCollection(ctx, schemas.Collections.VerificationRequest, options.CreateCollection())
	verificationRequestCollection := mongodb.Collection(schemas.Collections.VerificationRequest, options.Collection())
	if _, err := verificationRequestCollection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			// Compound index keys MUST use the ordered bson.D — the driver
			// rejects a multi-key bson.M ("multi-key map passed in for ordered
			// parameter keys"), so this unique constraint was silently never
			// created; same bug already found and fixed for the authenticator
			// index below.
			Keys:    bson.D{{Key: "email", Value: 1}, {Key: "identifier", Value: 1}},
			Options: options.Index().SetUnique(true).SetSparse(true),
		},
	}, options.CreateIndexes()); err != nil {
		// Unlike the rest of this file's index creation, this one is worth a
		// loud warning rather than a silent discard: a database that already
		// accumulated duplicate (email, identifier) rows from the bson.M bug
		// this replaces will fail this unique-index build and stay
		// unprotected until an operator dedupes and retries - swallowing the
		// error would hide that a fresh install still needs attention.
		if deps != nil && deps.Log != nil {
			deps.Log.Warn().Err(err).Msg("failed to create unique index on verification_requests(email, identifier) - if this database has pre-existing duplicates, dedupe them and restart")
		}
	}
	_, _ = verificationRequestCollection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys:    bson.M{"token": 1},
			Options: options.Index().SetSparse(true),
		},
	}, options.CreateIndexes())

	_ = mongodb.CreateCollection(ctx, schemas.Collections.Session, options.CreateCollection())
	sessionCollection := mongodb.Collection(schemas.Collections.Session, options.Collection())
	_, _ = sessionCollection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys:    bson.M{"user_id": 1},
			Options: options.Index().SetSparse(true),
		},
	}, options.CreateIndexes())

	_ = mongodb.CreateCollection(ctx, schemas.Collections.Env, options.CreateCollection())

	_ = mongodb.CreateCollection(ctx, schemas.Collections.Webhook, options.CreateCollection())
	webhookCollection := mongodb.Collection(schemas.Collections.Webhook, options.Collection())
	_, _ = webhookCollection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys:    bson.M{"event_name": 1},
			Options: options.Index().SetUnique(true).SetSparse(true),
		},
	}, options.CreateIndexes())

	_ = mongodb.CreateCollection(ctx, schemas.Collections.WebhookLog, options.CreateCollection())
	webhookLogCollection := mongodb.Collection(schemas.Collections.WebhookLog, options.Collection())
	_, _ = webhookLogCollection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys:    bson.M{"webhook_id": 1},
			Options: options.Index().SetSparse(true),
		},
	}, options.CreateIndexes())

	_ = mongodb.CreateCollection(ctx, schemas.Collections.EmailTemplate, options.CreateCollection())
	emailTemplateCollection := mongodb.Collection(schemas.Collections.EmailTemplate, options.Collection())
	_, _ = emailTemplateCollection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys:    bson.M{"event_name": 1},
			Options: options.Index().SetUnique(true).SetSparse(true),
		},
	}, options.CreateIndexes())

	_ = mongodb.CreateCollection(ctx, schemas.Collections.OTP, options.CreateCollection())
	otpCollection := mongodb.Collection(schemas.Collections.OTP, options.Collection())
	// An email OTP stores phone_number "" and an SMS OTP stores email "", so
	// uniqueness must ignore empty values. Earlier releases used sparse
	// indexes, which skip only MISSING fields: every email OTP collided on
	// phone_number "", so one user's pending OTP blocked every other user's.
	for _, field := range []string{"email", "phone_number"} {
		if err := ensureNonEmptyUniqueIndex(ctx, otpCollection, field); err != nil {
			deps.Log.Warn().Err(err).Str("field", field).Msg("failed to ensure unique index on authorizer_otps; uniqueness is enforced at the application layer only")
		}
	}

	_ = mongodb.CreateCollection(ctx, schemas.Collections.Authenticators, options.CreateCollection())
	authenticatorsCollection := mongodb.Collection(schemas.Collections.Authenticators, options.Collection())
	_, _ = authenticatorsCollection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			// Unique per (user_id, method) — prevents the check-then-insert race
			// in AddAuthenticator from creating duplicate MFA enrollments.
			// Also serves user_id-prefix lookups, so no separate user_id index.
			// Compound index keys MUST use the ordered bson.D — the driver rejects
			// a multi-key bson.M ("multi-key map passed in for ordered parameter keys").
			Keys:    bson.D{{Key: "user_id", Value: 1}, {Key: "method", Value: 1}},
			Options: options.Index().SetUnique(true).SetSparse(true),
		},
	}, options.CreateIndexes())

	// SessionToken collection and indexes
	_ = mongodb.CreateCollection(ctx, schemas.Collections.SessionToken, options.CreateCollection())
	sessionTokenCollection := mongodb.Collection(schemas.Collections.SessionToken, options.Collection())
	_, _ = sessionTokenCollection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			// bson.D, not bson.M - see the verification-request index comment above.
			Keys:    bson.D{{Key: "user_id", Value: 1}, {Key: "key_name", Value: 1}},
			Options: options.Index().SetSparse(true),
		},
		{
			Keys:    bson.M{"expires_at": 1},
			Options: options.Index().SetSparse(true),
		},
	}, options.CreateIndexes())

	// MFASession collection and indexes
	_ = mongodb.CreateCollection(ctx, schemas.Collections.MFASession, options.CreateCollection())
	mfaSessionCollection := mongodb.Collection(schemas.Collections.MFASession, options.Collection())
	_, _ = mfaSessionCollection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			// bson.D, not bson.M - see the verification-request index comment above.
			Keys:    bson.D{{Key: "user_id", Value: 1}, {Key: "key_name", Value: 1}},
			Options: options.Index().SetSparse(true),
		},
		{
			Keys:    bson.M{"expires_at": 1},
			Options: options.Index().SetSparse(true),
		},
	}, options.CreateIndexes())

	// OAuthState collection and indexes
	_ = mongodb.CreateCollection(ctx, schemas.Collections.OAuthState, options.CreateCollection())
	oauthStateCollection := mongodb.Collection(schemas.Collections.OAuthState, options.Collection())
	_, _ = oauthStateCollection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys:    bson.M{"state_key": 1},
			Options: options.Index().SetUnique(true).SetSparse(true),
		},
	}, options.CreateIndexes())

	// AuditLog collection and indexes
	_ = mongodb.CreateCollection(ctx, schemas.Collections.AuditLog, options.CreateCollection())
	auditLogCollection := mongodb.Collection(schemas.Collections.AuditLog, options.Collection())
	_, _ = auditLogCollection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys:    bson.M{"actor_id": 1},
			Options: options.Index().SetSparse(true),
		},
		{
			Keys:    bson.M{"action": 1},
			Options: options.Index().SetSparse(true),
		},
		{
			Keys:    bson.M{"timestamp": -1},
			Options: options.Index().SetSparse(true),
		},
	}, options.CreateIndexes())

	// Client collection and indexes
	_ = mongodb.CreateCollection(ctx, schemas.Collections.Client, options.CreateCollection())
	clientCollection := mongodb.Collection(schemas.Collections.Client, options.Collection())
	_, _ = clientCollection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys:    bson.M{"client_id": 1},
			Options: options.Index().SetUnique(true).SetSparse(true),
		},
		{
			Keys:    bson.M{"org_id": 1},
			Options: options.Index().SetSparse(true),
		},
	}, options.CreateIndexes())

	// TrustedIssuer collection and indexes
	_ = mongodb.CreateCollection(ctx, schemas.Collections.TrustedIssuer, options.CreateCollection())
	trustedIssuerCollection := mongodb.Collection(schemas.Collections.TrustedIssuer, options.Collection())
	_, _ = trustedIssuerCollection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys:    bson.M{"issuer_url": 1},
			Options: options.Index().SetUnique(true).SetSparse(true),
		},
		{
			Keys:    bson.M{"client_id": 1},
			Options: options.Index().SetSparse(true),
		},
	}, options.CreateIndexes())

	// WebauthnCredential collection and indexes
	_ = mongodb.CreateCollection(ctx, schemas.Collections.WebauthnCredential, options.CreateCollection())
	webauthnCredentialCollection := mongodb.Collection(schemas.Collections.WebauthnCredential, options.Collection())
	_, _ = webauthnCredentialCollection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys:    bson.M{"credential_id": 1},
			Options: options.Index().SetUnique(true).SetSparse(true),
		},
		{
			Keys:    bson.M{"user_id": 1},
			Options: options.Index().SetSparse(true),
		},
	}, options.CreateIndexes())

	// Organization collection and indexes
	_ = mongodb.CreateCollection(ctx, schemas.Collections.Organization, options.CreateCollection())
	organizationCollection := mongodb.Collection(schemas.Collections.Organization, options.Collection())
	_, _ = organizationCollection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys:    bson.M{"name": 1},
			Options: options.Index().SetUnique(true).SetSparse(true),
		},
	}, options.CreateIndexes())

	// OrgMembership collection and indexes
	_ = mongodb.CreateCollection(ctx, schemas.Collections.OrgMembership, options.CreateCollection())
	orgMembershipCollection := mongodb.Collection(schemas.Collections.OrgMembership, options.Collection())
	_, _ = orgMembershipCollection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys:    bson.D{{Key: "org_id", Value: 1}, {Key: "user_id", Value: 1}},
			Options: options.Index().SetUnique(true),
		},
		{
			Keys:    bson.M{"user_id": 1},
			Options: options.Index().SetSparse(true),
		},
	}, options.CreateIndexes())

	// FederatedIdentity collection and indexes
	_ = mongodb.CreateCollection(ctx, schemas.Collections.FederatedIdentity, options.CreateCollection())
	federatedIdentityCollection := mongodb.Collection(schemas.Collections.FederatedIdentity, options.Collection())
	_, _ = federatedIdentityCollection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys:    bson.D{{Key: "org_id", Value: 1}, {Key: "issuer", Value: 1}, {Key: "subject", Value: 1}},
			Options: options.Index().SetUnique(true),
		},
		{
			Keys:    bson.M{"user_id": 1},
			Options: options.Index().SetSparse(true),
		},
	}, options.CreateIndexes())

	// ScimEndpoint collection and indexes
	_ = mongodb.CreateCollection(ctx, schemas.Collections.ScimEndpoint, options.CreateCollection())
	scimEndpointCollection := mongodb.Collection(schemas.Collections.ScimEndpoint, options.Collection())
	_, _ = scimEndpointCollection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys:    bson.M{"org_id": 1},
			Options: options.Index().SetUnique(true),
		},
	}, options.CreateIndexes())

	// ScimGroup collection and indexes. org_id + display_name is the create dedup
	// and displayName-eq filter lookup; not unique (service enforces uniqueness).
	_ = mongodb.CreateCollection(ctx, schemas.Collections.ScimGroup, options.CreateCollection())
	scimGroupCollection := mongodb.Collection(schemas.Collections.ScimGroup, options.Collection())
	_, _ = scimGroupCollection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys: bson.D{{Key: "org_id", Value: 1}, {Key: "display_name", Value: 1}},
		},
	}, options.CreateIndexes())

	// OrgDomain collection and indexes. Uniqueness is enforced by _id being the
	// normalized domain (no unique index needed); org_id is indexed for listing.
	_ = mongodb.CreateCollection(ctx, schemas.Collections.OrgDomain, options.CreateCollection())
	orgDomainCollection := mongodb.Collection(schemas.Collections.OrgDomain, options.Collection())
	_, _ = orgDomainCollection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys: bson.M{"org_id": 1},
		},
	}, options.CreateIndexes())

	// SAMLServiceProvider collection and indexes
	_ = mongodb.CreateCollection(ctx, schemas.Collections.SAMLServiceProvider, options.CreateCollection())
	samlServiceProviderCollection := mongodb.Collection(schemas.Collections.SAMLServiceProvider, options.Collection())
	_, _ = samlServiceProviderCollection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys: bson.M{"org_id": 1},
		},
		{
			Keys:    bson.D{{Key: "org_id", Value: 1}, {Key: "entity_id", Value: 1}},
			Options: options.Index().SetUnique(true),
		},
	}, options.CreateIndexes())

	// SAMLIDPKey collection and indexes
	_ = mongodb.CreateCollection(ctx, schemas.Collections.SAMLIDPKey, options.CreateCollection())
	samlIDPKeyCollection := mongodb.Collection(schemas.Collections.SAMLIDPKey, options.Collection())
	_, _ = samlIDPKeyCollection.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys: bson.M{"org_id": 1},
		},
	}, options.CreateIndexes())

	return &provider{
		config:       config,
		dependencies: deps,
		db:           mongodb,
	}, nil
}

// Close disconnects the MongoDB client.
func (p *provider) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return p.db.Client().Disconnect(ctx)
}

// ensureNonEmptyUniqueIndex makes field unique across the documents where it
// is a non-empty string, under the index name "<field>_1". A same-named index
// without that partial filter (the sparse index of earlier releases) is
// dropped and replaced: creating an index whose name exists with different
// options fails. The filter is "$gt: """ alone: comparison operators match
// only the operand's own BSON type, so it admits exactly non-empty strings,
// and an equality lookup on a non-empty value can still use the index.
func ensureNonEmptyUniqueIndex(ctx context.Context, coll *mongo.Collection, field string) error {
	name := field + "_1"
	filter := bson.M{field: bson.M{"$gt": ""}}
	cursor, err := coll.Indexes().List(ctx)
	if err != nil {
		return err
	}
	var specs []bson.M
	if err := cursor.All(ctx, &specs); err != nil {
		return err
	}
	for _, spec := range specs {
		if spec["name"] != name {
			continue
		}
		if _, ok := spec["partialFilterExpression"]; ok {
			return nil
		}
		// Another instance starting at the same time may already have dropped
		// it; the create below settles the end state either way.
		_, _ = coll.Indexes().DropOne(ctx, name)
		break
	}
	_, err = coll.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: field, Value: 1}},
		Options: options.Index().SetName(name).SetUnique(true).SetPartialFilterExpression(filter),
	})
	return err
}

// emailCIIndexName names the case-insensitive unique index on
// authorizer_users.email.
const emailCIIndexName = "email_ci_unique"

func createEmailCIIndex(ctx context.Context, users *mongo.Collection) error {
	return createNonEmptyUniqueIndex(ctx, users, "email", options.Index().SetName(emailCIIndexName).
		SetCollation(&options.Collation{Locale: "en", Strength: 2}))
}

// createNonEmptyUniqueIndex makes field unique among its non-empty strings,
// unless that index exists.
//
// MongoDB compares the filter of an existing index with its conditions in order.
// Releases up to 2.5.4 sent them in the random order of a Go map, so an existing
// index may have either, and a restart reported a conflict about every other time.
// The other order is therefore tried as well. That cannot add a second index: a
// conflict means that one with this name exists.
func createNonEmptyUniqueIndex(ctx context.Context, coll *mongo.Collection, field string, opts *options.IndexOptions) error {
	isString, notEmpty := bson.E{Key: "$type", Value: "string"}, bson.E{Key: "$gt", Value: ""}
	var conflict error
	for _, filter := range []bson.D{{isString, notEmpty}, {notEmpty, isString}} {
		_, err := coll.Indexes().CreateOne(ctx, mongo.IndexModel{
			Keys:    bson.D{{Key: field, Value: 1}},
			Options: opts.SetUnique(true).SetPartialFilterExpression(bson.D{{Key: field, Value: filter}}),
		})
		var cmdErr mongo.CommandError
		if !errors.As(err, &cmdErr) || cmdErr.Name != "IndexOptionsConflict" {
			return err
		}
		if conflict == nil {
			conflict = err
		}
	}
	return conflict
}

// EnsureIdentifierIndexes creates the case-insensitive unique email index if
// it does not exist (NewProvider already tries at startup).
func (p *provider) EnsureIdentifierIndexes(ctx context.Context) error {
	return createEmailCIIndex(ctx, p.db.Collection(schemas.Collections.User))
}

// DropIdentifierIndexes removes the case-insensitive unique email index. Tests
// use it to recreate a database written by an older release, which never had
// it.
func (p *provider) DropIdentifierIndexes(ctx context.Context) error {
	_, err := p.db.Collection(schemas.Collections.User).Indexes().DropOne(ctx, emailCIIndexName)
	var cmdErr mongo.CommandError
	if errors.As(err, &cmdErr) && cmdErr.Name == "IndexNotFound" {
		return nil
	}
	return err
}
