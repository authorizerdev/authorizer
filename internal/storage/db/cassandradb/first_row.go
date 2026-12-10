package cassandradb

import "github.com/gocql/gocql"

// firstRow returns a scan function that reads the first row q returns,
// following result pages, or reports gocql.ErrNotFound when there is none.
//
// It is for lookups that filter (two or more conditions, ALLOW FILTERING).
// Those queries must not carry LIMIT 1: ScyllaDB applies the limit to the
// secondary-index read BEFORE the filter, so when the first indexed row fails
// the second condition the query returns no rows although a matching one
// exists (reproduced with a user holding session tokens k0..k4: only k0 was
// ever found). Without the limit the filter sees every candidate; this reads
// the first match and stops. Query.Scan is not used because it reads only the
// first page, and a filtering query can return an empty page before the page
// holding the match.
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
