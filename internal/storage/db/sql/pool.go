package sql

import (
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/authorizerdev/authorizer/internal/constants"
)

const (
	// poolIdleTime is how long an unused connection is kept, so that a quiet
	// server gives its connections back.
	poolIdleTime = 5 * time.Minute
	// poolLifetime bounds how long a busy one is, so that connections move on
	// after a failover or when a database proxy is added.
	poolLifetime = 30 * time.Minute
)

// setPoolLimits caps the connections to a database server at limit and keeps
// that many open for reuse. database/sql keeps only two by default, so under
// load nearly every query would connect again. 0 leaves those defaults.
func setPoolLimits(db *gorm.DB, dbType string, limit int) error {
	// SQLite and libSQL are not connection-limited servers, and manage locking
	// per connection.
	if limit == 0 || dbType == constants.DbTypeSqlite || dbType == constants.DbTypeLibSQL {
		return nil
	}
	if limit < 0 {
		return fmt.Errorf("--database-max-connections=%d must not be negative (0 means no limit)", limit)
	}
	pool, err := db.DB()
	if err != nil {
		return err
	}
	pool.SetMaxOpenConns(limit)
	pool.SetMaxIdleConns(limit)
	pool.SetConnMaxIdleTime(poolIdleTime)
	pool.SetConnMaxLifetime(poolLifetime)
	return nil
}
