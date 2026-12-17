package sql

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/rs/zerolog"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/authorizerdev/authorizer/internal/constants"
)

// Database-enforced identifier uniqueness for authorizer_users.
//
// The storage layer's identity guard already gives every address and number
// to exactly one account. These indexes make the database refuse a second one
// too, which also covers writes the guard never sees: instances still on an
// older release during a rolling upgrade, and any future code path that
// bypasses it.
//
//   - Email is unique case-insensitively: lower(email), or the column itself
//     under the case-insensitive default collations of MySQL, MariaDB and SQL
//     Server.
//   - The phone number is unique as stored.
//   - Both skip NULL and the empty string, so email-only and phone-only
//     accounts stay possible.
//
// They are created best effort. A database that already holds two accounts
// for one address (written by an older release) cannot build the index: the
// server logs a warning and keeps starting, with uniqueness enforced by the
// application only until the duplicates are resolved and it restarts.
const (
	emailUniqueIndexName = "uq_authorizer_users_email_ci"
	phoneUniqueIndexName = "uq_authorizer_users_phone"
	usersTable           = "authorizer_users"
)

// isIdentifierUniqueIndex reports whether name is one of the indexes above,
// which clearLegacyColumnUniqueness must leave in place.
func isIdentifierUniqueIndex(name string) bool {
	return name == emailUniqueIndexName || name == phoneUniqueIndexName ||
		strings.HasPrefix(name, emailUniqueIndexName) || strings.HasPrefix(name, phoneUniqueIndexName)
}

type identifierIndex struct {
	name   string
	column string
	// ci: the email index, compared case-insensitively.
	ci bool
}

var identifierIndexes = []identifierIndex{
	{name: emailUniqueIndexName, column: "email", ci: true},
	{name: phoneUniqueIndexName, column: "phone_number"},
}

// ErrIdentifierIndexesUnsupported reports a database these indexes are not
// built on; the identity guard alone enforces uniqueness there.
var ErrIdentifierIndexesUnsupported = errors.New("identifier unique indexes are not supported on this database")

// identifierIndexesSupported reports whether dbType gets the indexes. SereneDB
// accepts a partial unique index but also indexes the rows its WHERE clause
// excludes, so two accounts without an email (stored as "") would collide.
func identifierIndexesSupported(dbType string) bool {
	return dbType != constants.DbTypeSereneDB
}

// EnsureIdentifierIndexes creates the unique identifier indexes that do not
// exist yet. It returns the errors of those it could not create, or
// ErrIdentifierIndexesUnsupported.
func (p *provider) EnsureIdentifierIndexes(ctx context.Context) error {
	return ensureIdentifierIndexes(p.db.WithContext(ctx), p.config.DatabaseType, nil)
}

func ensureIdentifierIndexes(db *gorm.DB, dbType string, log *zerolog.Logger) error {
	if !identifierIndexesSupported(dbType) {
		return ErrIdentifierIndexesUnsupported
	}
	// Probes below fail on purpose on some engines; keep GORM from printing them.
	db = db.Session(&gorm.Session{Logger: logger.Discard})
	var errs []error
	for _, ix := range identifierIndexes {
		if err := ensureIdentifierIndex(db, dbType, ix); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", ix.name, err))
			if log != nil {
				log.Warn().Err(err).Str("index", ix.name).Str("column", ix.column).
					Msg("could not create the unique index on authorizer_users; two accounts likely share this value already. Uniqueness is enforced by the application only until the duplicates are resolved and the server restarts")
			}
		}
	}
	return errors.Join(errs...)
}

func ensureIdentifierIndex(db *gorm.DB, dbType string, ix identifierIndex) error {
	switch dbType {
	case constants.DbTypeMysql, constants.DbTypeMariaDB, constants.DbTypePlanetScaleDB:
		return ensureMySQLIdentifierIndex(db, ix)
	case constants.DbTypeSqlserver:
		// The default collation is case-insensitive, so the column itself is
		// the case-insensitive key. A filtered index skips NULL and "".
		return db.Exec(fmt.Sprintf(
			`IF NOT EXISTS (SELECT 1 FROM sys.indexes WHERE name = '%[1]s' AND object_id = OBJECT_ID('%[2]s'))
			CREATE UNIQUE INDEX %[1]s ON %[2]s(%[3]s) WHERE %[3]s IS NOT NULL AND %[3]s <> ''`,
			ix.name, usersTable, ix.column)).Error
	default:
		// PostgreSQL and its wire-compatible engines, SQLite and libSQL: a
		// partial index, on lower(email) for the email.
		key := ix.column
		if ix.ci {
			key = "lower(" + ix.column + ")"
		}
		err := db.Exec(fmt.Sprintf(
			`CREATE UNIQUE INDEX IF NOT EXISTS %s ON %s (%s) WHERE %s IS NOT NULL AND %s <> ''`,
			ix.name, usersTable, key, ix.column, ix.column)).Error
		if err != nil && db.Migrator().HasIndex(usersTable, ix.name) {
			return nil // another instance created it at the same moment
		}
		return err
	}
}

// ensureMySQLIdentifierIndex indexes NULLIF(column, ”), so the empty string
// counts as absent; the column's (case-insensitive by default) collation makes
// the email key case-insensitive. MySQL 8.0.13+ takes the expression as a
// functional key part. MariaDB has no functional indexes, so it indexes an
// invisible virtual column computing the same expression.
func ensureMySQLIdentifierIndex(db *gorm.DB, ix identifierIndex) error {
	if mysqlIndexExists(db, ix.name) {
		return nil
	}
	functional := fmt.Sprintf("CREATE UNIQUE INDEX %s ON %s ((NULLIF(%s, '')))", ix.name, usersTable, ix.column)
	err := db.Exec(functional).Error
	if err == nil || mysqlIndexExists(db, ix.name) {
		return nil
	}
	if !isMariaDB(db) {
		return err
	}
	var colType string
	if e := db.Raw(`SELECT COLUMN_TYPE FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND COLUMN_NAME = ?`, usersTable, ix.column).Scan(&colType).Error; e != nil || colType == "" {
		return fmt.Errorf("read type of %s.%s: %w", usersTable, ix.column, e)
	}
	keyCol := ix.name + "_key"
	if e := db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN IF NOT EXISTS %s %s AS (NULLIF(%s, '')) VIRTUAL INVISIBLE",
		usersTable, keyCol, colType, ix.column)).Error; e != nil {
		return e
	}
	return db.Exec(fmt.Sprintf("CREATE UNIQUE INDEX IF NOT EXISTS %s ON %s (%s)", ix.name, usersTable, keyCol)).Error
}

func mysqlIndexExists(db *gorm.DB, name string) bool {
	var n int64
	err := db.Raw(`SELECT COUNT(*) FROM information_schema.STATISTICS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND INDEX_NAME = ?`, usersTable, name).Scan(&n).Error
	return err == nil && n > 0
}

func isMariaDB(db *gorm.DB) bool {
	var v string
	return db.Raw("SELECT VERSION()").Scan(&v).Error == nil && strings.Contains(strings.ToLower(v), "mariadb")
}

// DropIdentifierIndexes removes the indexes EnsureIdentifierIndexes creates.
// Tests use it to recreate a database written by an older release, which
// never had them.
func (p *provider) DropIdentifierIndexes(ctx context.Context) error {
	db := p.db.WithContext(ctx).Session(&gorm.Session{Logger: logger.Discard})
	var errs []error
	for _, ix := range identifierIndexes {
		var err error
		switch p.config.DatabaseType {
		case constants.DbTypeMysql, constants.DbTypeMariaDB, constants.DbTypePlanetScaleDB:
			if mysqlIndexExists(db, ix.name) {
				err = db.Exec(fmt.Sprintf("DROP INDEX %s ON %s", ix.name, usersTable)).Error
			}
			if err == nil && isMariaDB(db) {
				err = db.Exec(fmt.Sprintf("ALTER TABLE %s DROP COLUMN IF EXISTS %s", usersTable, ix.name+"_key")).Error
			}
		case constants.DbTypeSqlserver:
			err = db.Exec(fmt.Sprintf(`IF EXISTS (SELECT 1 FROM sys.indexes WHERE name = '%[1]s' AND object_id = OBJECT_ID('%[2]s'))
				DROP INDEX %[1]s ON %[2]s`, ix.name, usersTable)).Error
		default:
			err = db.Exec("DROP INDEX IF EXISTS " + ix.name).Error
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", ix.name, err))
		}
	}
	return errors.Join(errs...)
}
