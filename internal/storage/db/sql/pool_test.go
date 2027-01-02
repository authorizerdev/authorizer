package sql

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/authorizerdev/authorizer/internal/constants"
	sqlite "github.com/authorizerdev/authorizer/internal/storage/db/sql/sqlitedialect"
)

func TestSetPoolLimits(t *testing.T) {
	for _, tc := range []struct {
		name, dbType string
		limit, want  int
	}{
		{"postgres", constants.DbTypePostgres, 25, 25},
		{"mysql", constants.DbTypeMysql, 10, 10},
		{"no limit", constants.DbTypePostgres, 0, 0},
		{"sqlite is left alone", constants.DbTypeSqlite, 25, 0},
		{"libsql is left alone", constants.DbTypeLibSQL, 25, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Any open handle will do; dbType alone decides what is applied.
			db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "pool.db")), &gorm.Config{})
			require.NoError(t, err)
			pool, err := db.DB()
			require.NoError(t, err)
			defer func() { _ = pool.Close() }()
			require.NoError(t, setPoolLimits(db, tc.dbType, tc.limit))
			require.Equal(t, tc.want, pool.Stats().MaxOpenConnections)
		})
	}
	require.Error(t, setPoolLimits(nil, constants.DbTypePostgres, -1))
}
