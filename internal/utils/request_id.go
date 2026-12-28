package utils

import (
	"regexp"

	"github.com/google/uuid"
)

// RequestIDHeader carries the ID that ties one request's log lines together.
const RequestIDHeader = "X-Request-Id"

var validRequestID = regexp.MustCompile(`^[A-Za-z0-9._:/+=-]{1,128}$`)

// RequestID returns the caller's or proxy's request ID when it is safe to log,
// and a new one otherwise. It is for correlation only and proves nothing.
func RequestID(incoming string) string {
	if validRequestID.MatchString(incoming) {
		return incoming
	}
	return uuid.NewString()
}
