package authctx

import "context"

type callerCaptureKey struct{}

// CallerCapture receives the principal that auth attaches further down the
// interceptor chain, so an outer interceptor (logging) can report who called.
type CallerCapture struct {
	// Principal is nil until, and unless, a caller is authenticated.
	Principal *Principal
}

// WithCallerCapture returns a context whose WithPrincipal calls also fill the
// returned capture. Read it only after the handler has returned.
func WithCallerCapture(ctx context.Context) (context.Context, *CallerCapture) {
	c := &CallerCapture{}
	return context.WithValue(ctx, callerCaptureKey{}, c), c
}
