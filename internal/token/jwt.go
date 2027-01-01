package token

import (
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v4"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/internalerr"
	"github.com/authorizerdev/authorizer/internal/refs"
)

// errorSource is the internalerr source recorded for token-provider faults.
const errorSource = "token"

// SignJWTToken common util to sing jwt token
func (p *provider) SignJWTToken(jwtclaims jwt.MapClaims) (string, error) {
	return p.signJWTToken(jwtclaims, "")
}

// signJWTToken signs the claims, optionally stamping the JWT header `typ`
// (RFC 9068: an OAuth2 access token uses "at+jwt"). An empty typ leaves the
// default "JWT" header, preserving the behavior of every existing caller.
//
// Every failure here is a server-side fault (misconfigured algorithm, an
// unparseable signing key, a signer error) — never something the caller did —
// so it is marked internal and masked by the transports.
func (p *provider) signJWTToken(jwtclaims jwt.MapClaims, typ string) (string, error) {
	signed, err := p.signJWTTokenRaw(jwtclaims, typ)
	return signed, internalerr.Wrap(errorSource, err)
}

func (p *provider) signJWTTokenRaw(jwtclaims jwt.MapClaims, typ string) (string, error) {
	signingMethod := jwt.GetSigningMethod(p.config.JWTType)
	if signingMethod == nil {
		return "", errors.New("unsupported signing method")
	}
	t := jwt.New(signingMethod)
	if t == nil {
		return "", errors.New("unsupported signing method")
	}
	t.Claims = jwtclaims
	if typ != "" {
		t.Header["typ"] = typ
	}

	switch signingMethod {
	case jwt.SigningMethodHS256, jwt.SigningMethodHS384, jwt.SigningMethodHS512:
		return t.SignedString([]byte(p.config.JWTSecret))
	case jwt.SigningMethodRS256, jwt.SigningMethodRS384, jwt.SigningMethodRS512:
		key, err := cachedKey(&p.keys, "rsa-private", p.config.JWTPrivateKey, crypto.ParseRsaPrivateKeyFromPemStr)
		if err != nil {
			return "", err
		}
		if err := setKeyID(t, &key.PublicKey); err != nil {
			return "", err
		}
		return t.SignedString(key)
	case jwt.SigningMethodES256, jwt.SigningMethodES384, jwt.SigningMethodES512:
		key, err := cachedKey(&p.keys, "ecdsa-private", p.config.JWTPrivateKey, crypto.ParseEcdsaPrivateKeyFromPemStr)
		if err != nil {
			return "", err
		}
		if err := setKeyID(t, &key.PublicKey); err != nil {
			return "", err
		}
		return t.SignedString(key)
	case signingMethodMLDSA44, signingMethodMLDSA65, signingMethodMLDSA87:
		key, err := crypto.ParseMLDSAPrivateKeyFromPemStr(p.config.JWTType, p.config.JWTPrivateKey)
		if err != nil {
			return "", err
		}
		if err := setKeyID(t, key.PublicKey()); err != nil {
			return "", err
		}
		return t.SignedString(key)
	default:
		return "", errors.New("unsupported signing method")
	}
}

// parseJWTWithKey is a helper shared by primary and secondary key
// verification. Returns the parsed claims or an error. No exp/iat
// normalization is performed; the caller handles that exactly once.
func (p *provider) parseJWTWithKey(token, algo, secret, publicKey string) (jwt.MapClaims, error) {
	return p.parseJWTWithKeyUsing(jwt.NewParser(), token, algo, secret, publicKey)
}

// parseJWTWithKeyUsing is parseJWTWithKey with a caller-chosen parser, so an
// expired-token-tolerant verification (ParseIDTokenHint) shares the exact
// signature and algorithm checks.
func (p *provider) parseJWTWithKeyUsing(parser *jwt.Parser, token, algo, secret, publicKey string) (jwt.MapClaims, error) {
	signingMethod := jwt.GetSigningMethod(algo)
	if signingMethod == nil {
		return nil, errors.New("unsupported signing method")
	}

	var claims jwt.MapClaims
	var err error
	switch signingMethod {
	case jwt.SigningMethodHS256, jwt.SigningMethodHS384, jwt.SigningMethodHS512:
		_, err = parser.ParseWithClaims(token, &claims, func(t *jwt.Token) (interface{}, error) {
			if t.Method.Alg() != signingMethod.Alg() {
				return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
			}
			// An empty HMAC key is known to everyone, so a token "verified"
			// with it proves nothing. golang-jwt v4 accepts one; refuse it here.
			if secret == "" {
				return nil, errors.New("no HMAC secret configured for this key")
			}
			return []byte(secret), nil
		})
	case jwt.SigningMethodRS256, jwt.SigningMethodRS384, jwt.SigningMethodRS512:
		_, err = parser.ParseWithClaims(token, &claims, func(t *jwt.Token) (interface{}, error) {
			if t.Method.Alg() != signingMethod.Alg() {
				return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
			}
			key, err := cachedKey(&p.keys, "rsa-public", publicKey, crypto.ParseRsaPublicKeyFromPemStr)
			if err != nil {
				return nil, err
			}
			return key, nil
		})
	case jwt.SigningMethodES256, jwt.SigningMethodES384, jwt.SigningMethodES512:
		_, err = parser.ParseWithClaims(token, &claims, func(t *jwt.Token) (interface{}, error) {
			if t.Method.Alg() != signingMethod.Alg() {
				return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
			}
			key, err := cachedKey(&p.keys, "ecdsa-public", publicKey, crypto.ParseEcdsaPublicKeyFromPemStr)
			if err != nil {
				return nil, err
			}
			return key, nil
		})
	case signingMethodMLDSA44, signingMethodMLDSA65, signingMethodMLDSA87:
		_, err = parser.ParseWithClaims(token, &claims, func(t *jwt.Token) (interface{}, error) {
			if t.Method.Alg() != signingMethod.Alg() {
				return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
			}
			key, err := crypto.ParseMLDSAPublicKeyFromPemStr(algo, publicKey)
			if err != nil {
				return nil, err
			}
			return key, nil
		})
	default:
		err = errors.New("unsupported signing method")
	}
	return claims, err
}

// ParseIDTokenHint verifies an id_token_hint that may have expired.
//
// CIBA Core 1.0 §14: "an OP should, for some reasonable period, accept
// id_token_hints with an expiration time that has passed." The signature is
// still verified with the same keys as ParseJWTToken (primary, then
// secondary); only the time-based claim checks are skipped, and exp is then
// required to be at most maxExpired in the past. Callers check iss and aud.
func (p *provider) ParseIDTokenHint(token string, maxExpired time.Duration) (jwt.MapClaims, error) {
	parser := jwt.NewParser(jwt.WithoutClaimsValidation())
	claims, err := p.parseJWTWithKeyUsing(parser, token, p.config.JWTType, p.config.JWTSecret, p.config.JWTPublicKey)
	if err != nil && p.config.JWTSecondaryType != "" {
		if c, sErr := p.parseJWTWithKeyUsing(parser, token, p.config.JWTSecondaryType, p.config.JWTSecondarySecret, p.config.JWTSecondaryPublicKey); sErr == nil {
			claims, err = c, nil
		}
	}
	if err != nil {
		return nil, err
	}
	if tt, _ := claims["token_type"].(string); tt != constants.TokenTypeIdentityToken {
		return nil, errors.New("not an id token")
	}
	exp, ok := claims["exp"].(float64)
	if !ok {
		return nil, errors.New("missing or invalid exp claim")
	}
	if time.Since(time.Unix(int64(exp), 0)) > maxExpired {
		return nil, errors.New("id_token_hint expired too long ago")
	}
	return claims, nil
}

// ParseJWTToken common util to parse jwt token. On signature failure
// with the primary key, retries with the optional secondary key if one
// is configured — this supports manual key rotation. The signing key
// for NEW tokens is always the primary; the secondary is only used for
// verification so outstanding tokens issued with the previous key keep
// working during a rotation window.
func (p *provider) ParseJWTToken(token string) (jwt.MapClaims, error) {
	claims, err := p.parseJWTWithKey(token, p.config.JWTType, p.config.JWTSecret, p.config.JWTPublicKey)
	if err != nil && p.config.JWTSecondaryType != "" {
		// Retry with the secondary key. Any non-nil error from the
		// primary path triggers the fallback — signature-invalid,
		// alg-mismatch, or parse error. If the secondary also fails,
		// return its error (the caller only cares that verification
		// failed, not which key failed).
		if secondaryClaims, secondaryErr := p.parseJWTWithKey(token, p.config.JWTSecondaryType, p.config.JWTSecondarySecret, p.config.JWTSecondaryPublicKey); secondaryErr == nil {
			claims = secondaryClaims
			err = nil
		}
	}
	if err != nil {
		return claims, err
	}

	// claim parses exp & iat into float64, but we expect int64.
	// Use safe type assertions to avoid panics on malformed tokens.
	expVal, ok := claims["exp"]
	if !ok {
		return claims, errors.New("missing exp claim")
	}
	expFloat, ok := expVal.(float64)
	if !ok {
		return claims, errors.New("invalid exp claim")
	}

	iatVal, ok := claims["iat"]
	if !ok {
		return claims, errors.New("missing iat claim")
	}
	iatFloat, ok := iatVal.(float64)
	if !ok {
		return claims, errors.New("invalid iat claim")
	}

	claims["exp"] = int64(expFloat)
	claims["iat"] = int64(iatFloat)

	return claims, nil
}

// ValidateJWTClaims common util to validate claims
func (p *provider) ValidateJWTClaims(claims jwt.MapClaims, authTokenConfig *AuthTokenConfig) (bool, error) {
	if claims["aud"] != p.audience(authTokenConfig) {
		return false, errors.New("invalid audience")
	}

	if claims["nonce"] != authTokenConfig.Nonce {
		return false, errors.New("invalid nonce")
	}

	if claims["iss"] != authTokenConfig.HostName {
		return false, fmt.Errorf("invalid issuer iss[%s] != hostname[%s]", claims["iss"], authTokenConfig.HostName)
	}

	if claims["sub"] != authTokenConfig.User.ID && claims["sub"] != refs.StringValue(authTokenConfig.User.Email) {
		return false, errors.New("invalid subject")
	}

	return true, nil
}

// ValidateJWTTokenWithoutNonce common util to validate claims without nonce
func (p *provider) ValidateJWTTokenWithoutNonce(claims jwt.MapClaims, authTokenConfig *AuthTokenConfig) (bool, error) {
	if claims["aud"] != p.audience(authTokenConfig) {
		return false, errors.New("invalid audience")
	}

	if claims["iss"] != authTokenConfig.HostName {
		return false, fmt.Errorf("invalid issuer iss[%s] != hostname[%s]", claims["iss"], authTokenConfig.HostName)
	}

	if claims["sub"] != authTokenConfig.User.ID {
		return false, errors.New("invalid subject")
	}
	return true, nil
}

// setKeyID stamps the `kid` header that names the signing key in
// /.well-known/jwks.json. JWKS consumers that select the verification key by
// kid — SurrealDB's DEFINE ACCESS ... WITH JWT URL among them — reject a token
// without one. The kid is derived from the signing key's own public half
// (crypto.KeyID), so it matches the JWKS entry by construction and survives a
// primary/secondary rotation. HMAC tokens get none: their key is never
// published.
func setKeyID(t *jwt.Token, publicKey any) error {
	kid, err := crypto.KeyID(publicKey)
	if err != nil {
		return err
	}
	t.Header["kid"] = kid
	return nil
}
