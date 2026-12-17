package surrealdb

import (
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm/schema"

	"github.com/authorizerdev/authorizer/internal/storage/db/sql"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// These tests need no database: they run in `make test`.

type ddlIndex struct {
	table  string
	cols   []string
	unique bool
}

var (
	reDefineTable = regexp.MustCompile(`^DEFINE TABLE IF NOT EXISTS (\w+) SCHEMALESS$`)
	reDefineIndex = regexp.MustCompile(`^DEFINE INDEX IF NOT EXISTS (\w+) ON (\w+) FIELDS ([\w, ]+?)( UNIQUE)?$`)
	reRemoveTable = regexp.MustCompile(`^REMOVE TABLE IF EXISTS (\w+)$`)
	reRemoveIndex = regexp.MustCompile(`^REMOVE INDEX IF EXISTS (\w+) ON (\w+)$`)
)

// surrealTableName is the table this provider actually reads and writes for a
// SQL model's table. The provider addresses tables by schemas.Collections, and
// for one model that name differs from GORM's: comparing the schema against
// GORM's name alone is how a SurrealDB table the code never used — and a
// missing one it did — passed this test.
var surrealTableName = map[string]string{
	"authorizer_saml_id_p_keys": "authorizer_saml_idp_keys",
}

// notAddressed are SQL tables no SurrealDB provider method reads or writes, so
// there is no Collections name to compare against.
var notAddressed = map[string]string{
	"authorizer_envs": "Env is not part of storage.Provider",
}

func surrealTable(gormTable string) string {
	if n, ok := surrealTableName[gormTable]; ok {
		return n
	}
	return gormTable
}

// collectionNames is every table name the providers address via
// schemas.Collections.
func collectionNames() map[string]bool {
	out := map[string]bool{}
	v := reflect.ValueOf(schemas.Collections)
	for i := 0; i < v.NumField(); i++ {
		out[v.Field(i).String()] = true
	}
	return out
}

// parseSchema replays the migrations' DDL. It understands exactly the
// statement shapes schema.go uses and fails on anything else, so a new shape
// has to be taught here before it can ship.
func parseSchema(t *testing.T, list []migration) (map[string]bool, map[string]ddlIndex) {
	t.Helper()
	tables := map[string]bool{}
	indexes := map[string]ddlIndex{}
	for _, m := range list {
		for _, stmt := range m.statements {
			stmt = strings.Join(strings.Fields(stmt), " ")
			switch {
			case reDefineTable.MatchString(stmt):
				tables[reDefineTable.FindStringSubmatch(stmt)[1]] = true
			case reRemoveTable.MatchString(stmt):
				name := reRemoveTable.FindStringSubmatch(stmt)[1]
				delete(tables, name)
				for idx, d := range indexes {
					if d.table == name {
						delete(indexes, idx)
					}
				}
			case reRemoveIndex.MatchString(stmt):
				g := reRemoveIndex.FindStringSubmatch(stmt)
				if d, ok := indexes[g[1]]; ok && d.table == g[2] {
					delete(indexes, g[1])
				}
			case reDefineIndex.MatchString(stmt):
				g := reDefineIndex.FindStringSubmatch(stmt)
				require.NotContains(t, indexes, g[1], "index %s defined twice", g[1])
				var cols []string
				for _, c := range strings.Split(g[3], ",") {
					cols = append(cols, strings.TrimSpace(c))
				}
				indexes[g[1]] = ddlIndex{table: g[2], cols: cols, unique: g[4] != ""}
			default:
				t.Fatalf("migration %d: statement shape not understood by the parity test (extend parseSchema): %s", m.version, stmt)
			}
		}
	}
	return tables, indexes
}

// TestSchemaMatchesSQLIndexes keeps SurrealDB's indexes identical to the SQL
// models' GORM index tags — same names, columns, order and uniqueness — so
// lookups and uniqueness behave the same on every backend. Adding an index or
// a model on the SQL side fails this until schema.go has a migration for it.
func TestSchemaMatchesSQLIndexes(t *testing.T) {
	tables, got := parseSchema(t, migrations)

	want := map[string]ddlIndex{}
	wantTables := map[string]bool{}
	collections := collectionNames()
	for _, model := range sql.Models() {
		s, err := schema.Parse(model, &sync.Map{}, schema.NamingStrategy{TablePrefix: schemas.Prefix})
		require.NoError(t, err)
		table := surrealTable(s.Table)
		_, skip := notAddressed[s.Table]
		assert.True(t, skip || collections[table],
			"SQL table %s maps to SurrealDB table %s, which is not a schemas.Collections name the provider uses; "+
				"add the mapping to surrealTableName", s.Table, table)
		wantTables[table] = true
		for _, idx := range s.ParseIndexes() {
			var cols []string
			for _, f := range idx.Fields {
				cols = append(cols, f.DBName)
			}
			want[idx.Name] = ddlIndex{table: table, cols: cols, unique: idx.Class == "UNIQUE"}
		}
		for _, f := range s.Fields {
			if f.Unique && !f.PrimaryKey {
				want[schema.NamingStrategy{}.UniqueName(s.Table, f.DBName)] = ddlIndex{table: table, cols: []string{f.DBName}, unique: true}
			}
		}
	}

	assert.Equal(t, wantTables, tables, "schema.go must define exactly the SQL models' tables")
	for name, w := range want {
		g, ok := got[name]
		if assert.True(t, ok, "index %s on %s is missing from schema.go", name, w.table) {
			assert.Equal(t, w, g, "index %s", name)
		}
	}
	for name := range got {
		assert.Contains(t, want, name, "schema.go defines index %s, which no SQL model declares", name)
	}
}

func TestValidateMigrations(t *testing.T) {
	require.NoError(t, validateMigrations(migrations))
	assert.Error(t, validateMigrations([]migration{{version: 2, name: "gap", statements: []string{"x"}}}))
	assert.Error(t, validateMigrations([]migration{{version: 1, name: "a", statements: []string{"x"}}, {version: 1, name: "dup", statements: []string{"x"}}}))
	assert.Error(t, validateMigrations([]migration{{version: 1, name: "empty"}}))
	assert.True(t, slices.IsSortedFunc(migrations, func(a, b migration) int { return a.version - b.version }))
}
