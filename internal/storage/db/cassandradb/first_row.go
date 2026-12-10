package cassandradb

import "github.com/gocql/gocql"

// firstRow returns a scan function that reads the first row q returns,
// following result pages, or reports gocql.ErrNotFound when there is none.
//
// Query.Scan reads only the first page. A query that filters (ALLOW
// FILTERING with a condition the index does not cover) can be answered with
// an empty first page followed by more pages — ScyllaDB does this — so
// Query.Scan reported "not found" for a row that exists. Iter.Scan fetches
// the following pages.
func firstRow(q *gocql.Query) func(dest ...interface{}) error {
	return func(dest ...interface{}) error {
		iter := q.Iter()
		found := iter.Scan(dest...)
		if err := iter.Close(); err != nil {
			return err
		}
		if !found {
			return gocql.ErrNotFound
		}
		return nil
	}
}
