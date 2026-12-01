package http_handlers

import (
	"github.com/gin-gonic/gin"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/parsers"
)

// supportedScopes is the scope list this deployment honours, advertised by BOTH
// discovery documents: OIDC/RFC 8414 authorization server metadata and RFC 9728
// protected resource metadata.
//
// One list, because a client picks the scopes it requests from whichever
// document it read. A protected-resource document that omitted `offline_access`
// while the authorization server advertised it would send MCP clients into a
// flow that returns no refresh token, and the agent's session would die at
// access-token expiry with a 401 that looks like a broken integration.
//
// "phone" is advertised because phone_number/phone_number_verified are real,
// populated claims (see claims_supported). "address" is deliberately omitted —
// the User schema has no address fields, so claiming it would be false
// advertising.
var supportedScopes = []string{"openid", "email", "profile", "phone", "offline_access"}

// OpenIDConfigurationHandler handler for open-id configurations
// Implements OpenID Connect Discovery 1.0
func (h *httpProvider) OpenIDConfigurationHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		issuer := parsers.GetHost(c)
		jwtType := h.Config.JWTType

		// OIDC Discovery 1.0: id_token_signing_alg_values_supported MUST include RS256
		signingAlgs := []string{jwtType}
		if jwtType != "RS256" {
			signingAlgs = append(signingAlgs, "RS256")
		}

		// Hybrid flow response_types per OIDC Core §3.3.
		responseTypes := []string{
			"code", "token", "id_token",
			"code id_token", "code token", "code id_token token",
			"id_token token",
		}

		// grant_types_supported stays consistent with response_types_supported:
		// "implicit" corresponds to response_type=token / id_token / id_token token.
		// "client_credentials" is the machine/service-account grant (RFC 6749 §4.4)
		// served by the token endpoint via the client registry.
		grantTypes := []string{"authorization_code", "refresh_token", "client_credentials", "implicit", "urn:ietf:params:oauth:grant-type:token-exchange"}

		// Back-channel logout is advertised only when the operator has
		// configured a backchannel_logout_uri — avoids lying to RPs.
		backchannelSupported := h.Config.BackchannelLogoutURI != ""

		// OAuth 2.1 strict mode drops PKCE "plain" (S256 only). RFC 7636 §4.2
		// otherwise requires advertising both.
		codeChallengeMethods := []string{"S256", "plain"}
		if h.Config.OAuth21Strict {
			codeChallengeMethods = []string{"S256"}
		}

		resp := gin.H{
			// REQUIRED fields (OIDC Discovery §3)
			"issuer":                                issuer,
			"authorization_endpoint":                issuer + "/authorize",
			"jwks_uri":                              issuer + "/.well-known/jwks.json",
			"response_types_supported":              responseTypes,
			"subject_types_supported":               []string{"public"},
			"id_token_signing_alg_values_supported": signingAlgs,

			// RECOMMENDED fields
			"token_endpoint":           issuer + "/oauth/token",
			"userinfo_endpoint":        issuer + "/userinfo",
			"scopes_supported":         supportedScopes,
			"claims_supported":         []string{"aud", "azp", "exp", "iss", "iat", "sub", "given_name", "family_name", "middle_name", "nickname", "preferred_username", "picture", "email", "email_verified", "roles", "role", "gender", "birthdate", "phone_number", "phone_number_verified", "nonce", "updated_at", "created_at", "auth_time", "amr", "acr", "at_hash", "c_hash"},
			"response_modes_supported": []string{"query", "fragment", "form_post", "web_message"},
			"grant_types_supported":    grantTypes,
			// "none" is supported for public clients that use PKCE (RFC 7636)
			// instead of client_secret. The token endpoint requires either
			// code_verifier (PKCE) or client_secret — "none" without PKCE is
			// rejected with invalid_request. "private_key_jwt" advertises the
			// RFC 7523 client_assertion (JWT-bearer) workload-identity path.
			"token_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post", "none", "private_key_jwt"},
			"code_challenge_methods_supported":      codeChallengeMethods,
			// RFC 8707 resource indicators are honored on the authorization_code
			// flow (resource query param → access token aud) and token-exchange.
			"resource_indicators_supported": true,
			// Advertised only when enabled. Anthropic documents Claude selecting
			// CIMD when this is true AND "none" appears in
			// token_endpoint_auth_methods_supported (it authenticates as a public
			// client); both hold here when the flag is on.
			"client_id_metadata_document_supported": h.Config.EnableClientIDMetadataDocument,
			// `registration_endpoint` (RFC 7591) is advertised ONLY when the
			// feature is switched on, and it ships off by default. Everything
			// below is why it is opt-in rather than absent, and why it is opt-in
			// rather than on.
			//
			// The MCP authorization spec (2025-11-25) demotes DCR: authorization
			// servers **SHOULD** support Client ID Metadata Documents and **MAY**
			// support DCR, which it keeps "for backwards compatibility with
			// earlier versions of the MCP authorization spec". CIMD is the
			// recommended path and remains this server's preferred one.
			// https://modelcontextprotocol.io/specification/2025-11-25/basic/authorization
			//
			// This endpoint exists anyway because the spec's client priority
			// order — pre-registered → CIMD → DCR → prompt the user — is only as
			// good as client support for step 2, and shipping clients are still
			// on step 3. Claude Code reads this document, finds
			// `client_id_metadata_document_supported` true, and still refuses
			// with "Incompatible auth server: does not support dynamic client
			// registration" because its released version predates CIMD. Without
			// `registration_endpoint` those clients cannot connect at all.
			//
			// That same priority order is what makes advertising it safe: a
			// CIMD-capable client picks CIMD first and never reaches DCR, so
			// enabling this cannot downgrade a client that could have done
			// better.
			//
			// It stays OFF by default because it is an open, unauthenticated
			// write endpoint. Auth0 ships DCR Enterprise-only and disabled,
			// requiring tenant ACLs or a reverse proxy, citing resource
			// depletion, security probing, unvetted clients and audit gaps —
			// then recommends CIMD for production.
			// https://auth0.com/ai/docs/mcp/guides/registering-your-mcp-client-application/dynamic-client-registration
			// Keycloak disables anonymous registration by default and gates it
			// behind registration policies; Ory Hydra hides it behind
			// `oidc.dynamic_client_registration.enabled`. Anthropic's connector
			// guidance notes DCR clients re-register on every connection, so rows
			// accumulate — which is what maxRegisteredClients bounds.
			// https://claude.com/docs/connectors/building/authentication
			//
			// Both self-registration capabilities are advertised only when
			// actually enabled: advertising one that is off would make a client
			// select it and then fail, which is worse than omitting it and
			// letting the client fall back.
			"revocation_endpoint":                           issuer + "/oauth/revoke",
			"revocation_endpoint_auth_methods_supported":    []string{"client_secret_basic", "client_secret_post"},
			"introspection_endpoint":                        issuer + "/oauth/introspect",
			"introspection_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post"},
			"end_session_endpoint":                          issuer + "/logout",
			"backchannel_logout_supported":                  backchannelSupported,
			"backchannel_logout_session_supported":          backchannelSupported,
			"claims_parameter_supported":                    false,
			"request_parameter_supported":                   false,
			"request_uri_parameter_supported":               false,
		}

		// Added rather than set to "" when disabled: a client that sees the key
		// at all will POST to it, so an empty or absent-but-present value is
		// worse than no key. RFC 8414 §2 treats an omitted metadata field as
		// "not supported".
		if h.Config.EnableDynamicClientRegistration {
			resp["registration_endpoint"] = issuer + "/oauth/register"
		}

		// OpenID CIBA Core 1.0 §4, poll mode only. user_code is not supported.
		if h.Config.EnableCIBA {
			resp["backchannel_authentication_endpoint"] = issuer + "/oauth/bc-authorize"
			resp["backchannel_token_delivery_modes_supported"] = []string{constants.BackchannelTokenDeliveryModePoll}
			resp["backchannel_user_code_parameter_supported"] = false
			resp["grant_types_supported"] = append(grantTypes, constants.GrantTypeCIBA)
			// RFC 9396 §10: the authorization details types this server accepts.
			if len(h.Config.CIBAAuthorizationDetailsTypes) > 0 {
				resp["authorization_details_types_supported"] = h.Config.CIBAAuthorizationDetailsTypes
			}
		}

		// Discovery metadata changes infrequently; allow caching.
		c.Header("Cache-Control", "public, max-age=300")
		c.JSON(200, resp)
	}
}
