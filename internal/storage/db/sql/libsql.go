package sql

import "strings"

// libsqlDSN adds a busy timeout to a local-file libSQL URL ("file:...").
//
// The libSQL client opens file URLs with the embedded SQLite driver, which
// fails a write that meets another connection's lock at once with
// SQLITE_BUSY instead of waiting for it. Concurrent requests then fail —
// including the storage layer's first-writer-wins claims, where the loser must
// see the winner's row rather than an error. The sqlite provider sets the same
// pragma. Remote URLs (libsql://, https://, ws://) are returned unchanged, as
// is a URL that already sets busy_timeout.
func libsqlDSN(dbURL string) string {
	if !strings.HasPrefix(dbURL, "file:") || strings.Contains(dbURL, "busy_timeout") {
		return dbURL
	}
	sep := "?"
	if strings.Contains(dbURL, "?") {
		sep = "&"
	}
	return dbURL + sep + "_pragma=busy_timeout(5000)"
}
