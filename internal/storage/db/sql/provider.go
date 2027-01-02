package sql

import (
	stdsql "database/sql"

	libsql "github.com/ekristen/gorm-libsql"
	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver for the pool seam below
	"github.com/rs/zerolog"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"

	"github.com/authorizerdev/authorizer/internal/config"
	"github.com/authorizerdev/authorizer/internal/constants"
	sqlite "github.com/authorizerdev/authorizer/internal/storage/db/sql/sqlitedialect"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// Dependencies struct the sql data store provider
type Dependencies struct {
	Log *zerolog.Logger
}

type provider struct {
	config       *config.Config
	dependencies *Dependencies
	db           *gorm.DB
	// retryTransactions mirrors Options.RetryTransactions; see transaction.
	retryTransactions bool
}

/**
Required to address the impact of the following code block:
const (
	phoneNumberIndexName  = "UQ_phone_number"
	phoneNumberColumnName = "phone_number"
)

type indexInfo struct {
	IndexName  string `json:"index_name"`
	ColumnName string `json:"column_name"`
}
**/

// Provider is the SQL storage provider. It is exported so wire-compatible
// engines that need to override a handful of methods (see
// internal/storage/db/serenedb) can embed it instead of duplicating the whole
// backend.
type Provider = provider

// DB exposes the underlying GORM handle to embedders.
func (p *provider) DB() *gorm.DB { return p.db }

// Models is the full set of tables this provider owns, in migration order.
// Kept in one place so alternative migrators cannot drift from AutoMigrate.
func Models() []any {
	return []any{&schemas.User{}, &schemas.VerificationRequest{}, &schemas.Session{}, &schemas.Env{}, &schemas.Webhook{}, &schemas.WebhookLog{}, &schemas.EmailTemplate{}, &schemas.OTP{}, &schemas.Authenticator{}, &schemas.SessionToken{}, &schemas.MFASession{}, &schemas.OAuthState{}, &schemas.AuditLog{}, &schemas.Client{}, &schemas.TrustedIssuer{}, &schemas.Organization{}, &schemas.OrgMembership{}, &schemas.FederatedIdentity{}, &schemas.ScimEndpoint{}, &schemas.ScimGroup{}, &schemas.WebauthnCredential{}, &schemas.OrgDomain{}, &schemas.SAMLServiceProvider{}, &schemas.SAMLIDPKey{}}
}

// Options customise how the provider is built. They exist for engines that
// speak a supported wire protocol but differ underneath; all are zero for every
// database type this package handles directly, so the default path is
// unchanged.
type Options struct {
	// Migrate replaces GORM AutoMigrate. SereneDB rejects the
	// ALTER COLUMN ... TYPE that AutoMigrate re-issues on every boot, so it
	// supplies its own hand-written, versioned DDL instead.
	Migrate func(*gorm.DB) error
	// WrapPool wraps the connection pool before GORM sees it. SereneDB uses it
	// to retry write conflicts its optimistic MVCC raises. PostgreSQL family
	// only.
	WrapPool func(*stdsql.DB) gorm.ConnPool
	// SkipDefaultTransaction turns off the transaction GORM wraps around every
	// single Create/Update/Delete. Only SereneDB sets it: that implicit
	// transaction routes every write through BeginTx, where a conflict aborts
	// the whole transaction and cannot be retried statement-by-statement. The
	// schemas here carry no GORM associations, so one write is one statement
	// and the wrapper buys nothing to begin with. Explicit Transaction() blocks
	// are unaffected.
	SkipDefaultTransaction bool
	// RetryTransactions replays an explicit transaction from the start when it
	// aborts with a serialization failure (SQLSTATE 40001). Only SereneDB sets
	// it: its optimistic MVCC aborts contended transactions instead of making
	// them wait, and a statement cannot be retried inside an aborted
	// transaction — only the whole block can. Every other backend keeps a
	// single attempt, exactly as before.
	RetryTransactions bool
}

// NewProvider returns a new SQL provider
func NewProvider(
	config *config.Config,
	deps *Dependencies,
) (*Provider, error) {
	return NewProviderWithOptions(config, deps, Options{})
}

// NewProviderWithOptions returns a new SQL provider with the given hooks
// applied. See Options.
func NewProviderWithOptions(
	config *config.Config,
	deps *Dependencies,
	opts Options,
) (*Provider, error) {
	var sqlDB *gorm.DB
	var err error

	ormConfig := &gorm.Config{
		SkipDefaultTransaction: opts.SkipDefaultTransaction,
		NamingStrategy: schema.NamingStrategy{
			TablePrefix: schemas.Prefix,
		},
		AllowGlobalUpdate: false,
		// Use zerolog so GORM diagnostics are structured JSON on the app logger,
		// never plain text on os.Stdout.
		Logger: newZerologGORMLogger(deps.Log),
	}

	dbType := config.DatabaseType
	dbURL := config.DatabaseURL

	switch dbType {
	case constants.DbTypePostgres, constants.DbTypeYugabyte, constants.DbTypeSereneDB:
		if opts.WrapPool != nil {
			var rawDB *stdsql.DB
			if rawDB, err = stdsql.Open("pgx", dbURL); err != nil {
				return nil, err
			}
			if sqlDB, err = gorm.Open(postgres.New(postgres.Config{Conn: opts.WrapPool(rawDB)}), ormConfig); err != nil {
				_ = rawDB.Close()
			}
		} else {
			sqlDB, err = gorm.Open(postgres.Open(dbURL), ormConfig)
		}
	case constants.DbTypeCockroachDB:
		// Postgres wire protocol, but AutoMigrate needs one behaviour changed —
		// see cockroachdb.go.
		sqlDB, err = gorm.Open(newCockroachDialector(dbURL), ormConfig)
	case constants.DbTypeSqlite:
		sqlDB, err = gorm.Open(sqlite.Open(dbURL+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"), ormConfig)
	case constants.DbTypeLibSQL:
		sqlDB, err = gorm.Open(libsql.Open(libsqlDSN(dbURL)), ormConfig)
	case constants.DbTypeMysql, constants.DbTypeMariaDB, constants.DbTypePlanetScaleDB:
		// MySQL wire protocol, but AutoMigrate needs two behaviours changed —
		// see mysql.go.
		sqlDB, err = gorm.Open(newMySQLDialector(dbURL), ormConfig)
	case constants.DbTypeSqlserver:
		// MS SQL wire protocol, but AutoMigrate needs one behaviour changed —
		// see sqlserver.go.
		sqlDB, err = gorm.Open(newSQLServerDialector(dbURL), ormConfig)
	}

	if err != nil {
		return nil, err
	}

	if err := setPoolLimits(sqlDB, dbType, config.DatabaseMaxConnections); err != nil {
		return nil, err
	}

	// Older Authorizer releases (< 2.3.0) declared the email and phone_number
	// columns of authorizer_users and authorizer_otps as UNIQUE. v2 keeps plain
	// (non-unique) indexes and enforces uniqueness in the application layer (see
	// AddUser/UpdateUser), so behaviour is identical across all supported
	// databases and these fields can stay optional (email-only / phone-only
	// signups).
	//
	// On an upgraded SQL database those columns are still unique, so GORM 1.25.x
	// AutoMigrate reconciles them by issuing DROP CONSTRAINT "uni_<table>_<col>"
	// — a fixed name (NamingStrategy.UniqueName) that rarely matches what the old
	// DB actually created (authorizer_users_email_key, idx_authorizer_otps_phone_number,
	// or any custom name) — failing with "constraint does not exist" (Postgres
	// SQLSTATE 42704) and aborting startup. Clear the legacy uniqueness up front,
	// name-agnostically, before AutoMigrate runs.
	migrate := opts.Migrate
	if migrate == nil {
		migrate = func(db *gorm.DB) error {
			clearLegacyColumnUniqueness(db, dbType, deps.Log)
			return db.AutoMigrate(Models()...)
		}
	}

	if err = migrate(sqlDB); err != nil {
		return nil, err
	}
	// After the migration: the table exists, and the legacy-uniqueness cleanup
	// above has run (it leaves these indexes alone).
	_ = ensureIdentifierIndexes(sqlDB, dbType, deps.Log)

	// IMPACT: Request user to manually delete: UQ_phone_number constraint
	// unique constraint on phone number does not work with multiple null values for sqlserver
	// for more information check https://stackoverflow.com/a/767702
	// if dbType == constants.DbTypeSqlserver {
	// 	var indexInfos []indexInfo
	// 	// remove index on phone number if present with different name
	// 	res := sqlDB.Raw("SELECT i.name AS index_name, i.type_desc AS index_algorithm, CASE i.is_unique WHEN 1 THEN 'TRUE' ELSE 'FALSE' END AS is_unique, ac.Name AS column_name FROM sys.tables AS t INNER JOIN sys.indexes AS i ON t.object_id = i.object_id INNER JOIN sys.index_columns AS ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id INNER JOIN sys.all_columns AS ac ON ic.object_id = ac.object_id AND ic.column_id = ac.column_id WHERE t.name = 'authorizer_users' AND SCHEMA_NAME(t.schema_id) = 'dbo';").Scan(&indexInfos)
	// 	if res.Error != nil {
	// 		return nil, res.Error
	// 	}

	// 	for _, val := range indexInfos {
	// 		if val.ColumnName == phoneNumberColumnName && val.IndexName != phoneNumberIndexName {
	// 			// drop index & create new
	// 			if res := sqlDB.Exec(fmt.Sprintf(`ALTER TABLE authorizer_users DROP CONSTRAINT "%s";`, val.IndexName)); res.Error != nil {
	// 				return nil, res.Error
	// 			}

	// 			// create index
	// 			if res := sqlDB.Exec(fmt.Sprintf("CREATE UNIQUE NONCLUSTERED INDEX %s ON authorizer_users(phone_number) WHERE phone_number IS NOT NULL;", phoneNumberIndexName)); res.Error != nil {
	// 				return nil, res.Error
	// 			}
	// 		}
	// 	}
	// }

	return &provider{
		config:            config,
		dependencies:      deps,
		db:                sqlDB,
		retryTransactions: opts.RetryTransactions,
	}, nil
}

// Close closes the underlying SQL connection pool.
func (p *provider) Close() error {
	if p.db == nil {
		return nil
	}
	sqlDB, err := p.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// clearLegacyColumnUniqueness removes any single-column UNIQUE constraint or
// index on the email / phone_number columns of authorizer_users and
// authorizer_otps, regardless of its name. See the call site in NewProvider for
// why this must run before AutoMigrate. Best-effort and non-fatal: fresh
// installs, and catalogs without information_schema (sqlite), simply find
// nothing to drop.
func clearLegacyColumnUniqueness(db *gorm.DB, dbType string, log *zerolog.Logger) {
	// Run through a discarding GORM logger. The information_schema probe below
	// intentionally errors on databases without that catalog (sqlite), and
	// GORM's default logger would print those expected errors to os.Stdout. We
	// already surface anything actionable via the zerolog `log`, so GORM's own
	// logging here is redundant.
	db = db.Session(&gorm.Session{Logger: logger.Discard})

	targets := map[string]bool{"email": true, "phone_number": true}
	tables := []struct {
		model any
		name  string
	}{
		{&schemas.User{}, "authorizer_users"},
		{&schemas.OTP{}, "authorizer_otps"},
	}

	for _, t := range tables {
		// 1) Drop single-column UNIQUE *constraints* by their real names, read
		//    from the same catalog GORM uses (information_schema). This matches
		//    ANY name — ..._key, uni_..., idx_..., or custom — which is what
		//    actually prevents the DROP CONSTRAINT "uni_..." 42704 abort. A
		//    constraint's backing index cannot be removed with DROP INDEX, so it
		//    must go via DropConstraint.
		var rows []struct {
			ConstraintName string `gorm:"column:constraint_name"`
			ColumnName     string `gorm:"column:column_name"`
		}
		const q = `SELECT tc.constraint_name AS constraint_name, kcu.column_name AS column_name
			FROM information_schema.table_constraints tc
			JOIN information_schema.key_column_usage kcu
			  ON tc.constraint_name = kcu.constraint_name
			 AND tc.table_schema = kcu.table_schema
			 AND tc.table_name = kcu.table_name
			WHERE tc.constraint_type = 'UNIQUE' AND tc.table_name = ?`
		if err := db.Raw(q, t.name).Scan(&rows).Error; err != nil {
			// sqlite and other catalogs without information_schema land here; they
			// are not affected by the GORM unique-reconciliation behaviour.
			log.Debug().Err(err).Str("table", t.name).Msg("skip legacy unique-constraint scan")
		} else {
			columnsByConstraint := map[string][]string{}
			for _, r := range rows {
				columnsByConstraint[r.ConstraintName] = append(columnsByConstraint[r.ConstraintName], r.ColumnName)
			}
			for name, cols := range columnsByConstraint {
				if isIdentifierUniqueIndex(name) {
					continue
				}
				if len(cols) == 1 && targets[cols[0]] {
					err := db.Migrator().DropConstraint(t.model, name)
					if err != nil && dbType == constants.DbTypeCockroachDB {
						err = dropUniqueConstraint(db, t.name, name)
					}
					if err != nil {
						log.Debug().Err(err).Str("constraint", name).Msg("failed to drop legacy unique constraint")
					}
				}
			}
		}

		// 2) Drop any standalone single-column UNIQUE *index* (CREATE UNIQUE
		//    INDEX, not a constraint) on the same columns. These do not cause the
		//    abort — GORM reads column-uniqueness from table_constraints only —
		//    but removing them makes the column genuinely non-unique, matching the
		//    v2 application-layer model. GetIndexes already excludes
		//    constraint-backed indexes, so this only sees the standalone form;
		//    AutoMigrate then recreates the plain non-unique search index.
		indexes, err := db.Migrator().GetIndexes(t.model)
		if err != nil {
			log.Debug().Err(err).Str("table", t.name).Msg("skip legacy unique-index scan")
			continue
		}
		for _, idx := range indexes {
			if unique, ok := idx.Unique(); !ok || !unique {
				continue
			}
			if isIdentifierUniqueIndex(idx.Name()) {
				continue // the current release's own (see identifier_indexes.go)
			}
			if cols := idx.Columns(); len(cols) == 1 && targets[cols[0]] {
				if err := db.Migrator().DropIndex(t.model, idx.Name()); err != nil {
					log.Debug().Err(err).Str("index", idx.Name()).Msg("failed to drop legacy unique index")
				}
			}
		}
	}
}
