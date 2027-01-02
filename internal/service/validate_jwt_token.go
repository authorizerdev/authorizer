package service

import (
	"context"
	"strings"

	"github.com/golang-jwt/jwt/v4"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/token"
	"github.com/authorizerdev/authorizer/internal/utils"
)

// ValidateJwtToken validates a JWT without rotating it. Used at the API
// level (backend) — accepts access_token, id_token, or refresh_token.
// Transport-agnostic port of graphqlProvider.ValidateJWTToken.
func (p *provider) ValidateJwtToken(ctx context.Context, meta RequestMetadata, params *model.ValidateJWTTokenRequest) (*model.ValidateJWTTokenResponse, *ResponseSideEffects, error) {
	log := p.Log.With().Str("func", "ValidateJwtToken").Logger()

	tokenType := params.TokenType
	if tokenType != constants.TokenTypeAccessToken && tokenType != constants.TokenTypeRefreshToken && tokenType != constants.TokenTypeIdentityToken {
		log.Debug().Str("token_type", tokenType).Msg("Invalid token type")
		return nil, nil, InvalidArgument("invalid token type")
	}

	var claimRoles []string
	var claims jwt.MapClaims
	userID := ""
	nonce := ""

	claims, err := p.TokenProvider.ParseJWTToken(params.Token)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to parse jwt token")
		return nil, nil, err
	}

	// The requested type must equal the token's OWN signed token_type claim.
	// This endpoint is introspection: a caller asking "is this a valid
	// access_token" is asking a specific question, and answering IsValid:true
	// for a refresh_token or an id_token tells a resource server the wrong
	// thing (RFC 9700 §2.3 — an id_token is not an access token).
	//
	// Every sibling validator already does this — ValidateAccessToken,
	// ValidateRefreshToken, ValidateDelegatedAccessToken, and the token-exchange
	// subject check. This function is a second, weaker implementation that
	// dropped it, so all six cross-type combinations validated successfully.
	//
	// The failure is deliberately indistinguishable from any other invalid
	// token: this RPC is `public`, so a distinct "wrong token type" error would
	// tell an unauthenticated caller holding an unknown token what kind it is.
	if claimType, _ := claims["token_type"].(string); claimType != tokenType {
		log.Debug().Str("requested", tokenType).Str("claim", claimType).Msg("Token type does not match the token's claim")
		return nil, nil, Unauthenticated("invalid token")
	}

	sub, ok := claims["sub"].(string)
	if !ok || sub == "" {
		log.Debug().Msg("Invalid subject in token")
		return nil, nil, Unauthenticated("invalid token")
	}
	userID = sub
	// The PRESENTED token's own login_method. It classifies the subject for the
	// required_relations gate below, so a machine token is answered as
	// service_account:<client_id> rather than user:<surrogate-id>.
	subjectLoginMethod, _ := claims["login_method"].(string)

	if tokenType == constants.TokenTypeAccessToken || tokenType == constants.TokenTypeRefreshToken {
		nonceVal, ok := claims["nonce"].(string)
		if !ok || nonceVal == "" {
			log.Debug().Msg("Invalid nonce in token")
			return nil, nil, Unauthenticated("invalid token")
		}
		nonce = nonceVal
		loginMethod := claims["login_method"]
		sessionKey := userID
		if lm, ok := loginMethod.(string); ok && lm != "" {
			sessionKey = lm + ":" + userID
		}
		tok, err := p.MemoryStoreProvider.GetUserSession(sessionKey, tokenType+"_"+nonceVal)
		if err != nil && !memory_store.IsNotFound(err) {
			log.Error().Err(err).Msg("Failed to get token from session store")
			return nil, nil, Unavailable("temporarily unavailable, please retry")
		}
		if err != nil || tok == "" {
			log.Debug().Err(err).Msg("Failed to get token from session store")
			return nil, nil, Unauthenticated("invalid token")
		}
		// Compare the stored VALUE, not merely the entry's existence. The
		// fetched value used to be discarded, and because CreateAuthToken
		// stamps one nonce on all three tokens of a login, an entry always
		// existed under "<requestedType>_<nonce>" whatever token was presented
		// — which is what made the type confusion above reachable instead of
		// self-correcting. Dual-read digest/raw, exactly as ValidateAccessToken
		// does for the same store entry.
		if !crypto.VerifySessionValue(params.Token, tok) {
			log.Debug().Msg("Presented token does not match the stored session value")
			return nil, nil, Unauthenticated("invalid token")
		}
	}

	// This API validates an arbitrary bearer token without knowing which
	// OAuth client is asking, so it can't assert a specific expected
	// audience the way the /oauth/token and /userinfo endpoints do. Trust the
	// token's own "aud" claim as the expected value — a no-op audience check
	// that still requires the claim be present and well-formed; the token's
	// signature (already verified by ParseJWTToken) is what actually
	// guarantees the claim wasn't forged.
	aud, _ := claims["aud"].(string)
	hostname := meta.HostURL
	if nonce != "" {
		if ok, err := p.TokenProvider.ValidateJWTClaims(claims, &token.AuthTokenConfig{
			HostName: hostname,
			Nonce:    nonce,
			User:     &schemas.User{ID: userID},
			ClientID: aud,
		}); !ok || err != nil {
			log.Debug().Err(err).Msg("Failed to validate jwt claims")
			return nil, nil, Unauthenticated("invalid claims")
		}
	} else {
		if ok, err := p.TokenProvider.ValidateJWTTokenWithoutNonce(claims, &token.AuthTokenConfig{
			HostName: hostname,
			User:     &schemas.User{ID: userID},
			ClientID: aud,
		}); !ok || err != nil {
			log.Debug().Err(err).Msg("Failed to validate jwt claims")
			return nil, nil, Unauthenticated("invalid claims")
		}
	}

	// Read roles from the configured claim key (used for id_token), falling
	// back to the hardcoded "roles" claim that CreateAccessToken emits.
	claimRolesInterface := claims[p.Config.JWTRoleClaim]
	roleSlice := utils.ConvertInterfaceToSlice(claimRolesInterface)
	if len(roleSlice) == 0 {
		roleSlice = utils.ConvertInterfaceToSlice(claims["roles"])
	}
	for _, v := range roleSlice {
		roleStr, ok := v.(string)
		if !ok || roleStr == "" {
			log.Debug().Msg("Invalid role claim value")
			return nil, nil, Unauthenticated("invalid claims")
		}
		claimRoles = append(claimRoles, roleStr)
	}

	if len(params.Roles) > 0 {
		// A token minted before a role was removed from --roles still lists
		// it; drop roles that came from the user record and are no longer
		// configured (#425). The token's own signed allowed_roles claim is
		// the user record's roles at mint time (reserved, so a custom script
		// cannot alter it), which makes this check DB-free on a hot path for
		// resource servers. A token without allowed_roles (a machine token)
		// has no record-sourced roles to drop.
		var mintedUserRoles []string
		for _, v := range utils.ConvertInterfaceToSlice(claims["allowed_roles"]) {
			if s, ok := v.(string); ok {
				mintedUserRoles = append(mintedUserRoles, s)
			}
		}
		claimRoles = p.Config.WithoutStaleUserRoles(claimRoles, strings.Join(mintedUserRoles, ","))
		for _, v := range params.Roles {
			if !utils.StringSliceContains(claimRoles, v) {
				log.Debug().Str("role", v).Msg("Role not found in claims")
				return nil, nil, Unauthenticated("unauthorized")
			}
		}
	}
	// Fine-grained authorization gate (AND semantics, fail-closed).
	if len(params.RequiredRelations) > 0 {
		if err := p.enforceRequiredRelations(ctx, meta, log, userID, subjectLoginMethod, params.RequiredRelations); err != nil {
			log.Debug().Err(err).Msg("Required relations not satisfied")
			return nil, nil, err
		}
	}
	return &model.ValidateJWTTokenResponse{
		IsValid: true,
		Claims:  claims,
	}, nil, nil
}
