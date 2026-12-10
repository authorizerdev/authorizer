package schemas

import "strings"

// NormalizeEmail returns the canonical stored form of an email address:
// surrounding whitespace removed and lower-cased. One mailbox must map to one
// account, and in practice every mail provider treats the address
// case-insensitively, so "Foo@Example.com" and "foo@example.com" are the same
// identity. The storage layer applies this on every user, OTP and
// verification-request write and lookup (see storage.New).
func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// EmailNeedsNormalization reports whether a stored email is set but not in
// its NormalizeEmail form — a row written before emails were normalised.
func EmailNeedsNormalization(email *string) bool {
	return email != nil && *email != "" && *email != NormalizeEmail(*email)
}
