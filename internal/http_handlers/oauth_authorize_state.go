package http_handlers

import (
	"github.com/authorizerdev/authorizer/internal/codestate"
)

// consumeAuthorizeState resolves the OpenID Connect `/authorize` state
// (stateValue) into everything /authorize recorded for the request. For
// implicit-style requests, which have no code, only Nonce is set.
//
// It is a best-effort bridge used by the social OAuth callback:
// - For standalone social login (`/oauth_login/:provider`) there is no `/authorize` entry, so it returns an empty value.
// - For OIDC authorize flows, it consumes the entry to keep it single-use.
func (h *httpProvider) consumeAuthorizeState(stateValue string) (codestate.Authorize, error) {
	if stateValue == "" {
		return codestate.Authorize{}, nil
	}

	authorizeState, err := h.MemoryStoreProvider.GetAndRemoveState(codestate.AuthorizeStateKey(stateValue))
	if err != nil || authorizeState == "" {
		return codestate.Authorize{}, err
	}

	// One owner for this positional format — see internal/codestate. A blob
	// written by an older build simply decodes with the trailing fields empty.
	return codestate.DecodeAuthorize(authorizeState), nil
}
