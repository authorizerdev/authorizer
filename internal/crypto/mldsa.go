package crypto

import (
	"crypto/mldsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
)

// ML-DSA (FIPS 204) JWT signing per RFC 9964: the JOSE algorithms ML-DSA-44,
// ML-DSA-65 and ML-DSA-87, pure ML-DSA with an empty context string, and
// public keys published as JWKs of key type "AKP".

// mldsaSeedOnlyHint says how to produce a key Go can read. OpenSSL writes the
// seed and the expanded key by default; Go reads only the 32-byte seed.
const mldsaSeedOnlyHint = "write the private key in seed-only form: openssl genpkey -algorithm ML-DSA-65 -provparam ml-dsa.output_formats=seed-only -out private.pem (or convert one: openssl pkey -in old.pem -provparam ml-dsa.output_formats=seed-only -out private.pem)"

// MLDSAParameters returns the ML-DSA parameter set for a JOSE alg.
func MLDSAParameters(alg string) (mldsa.Parameters, bool) {
	switch alg {
	case "ML-DSA-44":
		return mldsa.MLDSA44(), true
	case "ML-DSA-65":
		return mldsa.MLDSA65(), true
	case "ML-DSA-87":
		return mldsa.MLDSA87(), true
	default:
		return mldsa.Parameters{}, false
	}
}

// IsMLDSA reports whether alg is one of the RFC 9964 ML-DSA algorithms.
func IsMLDSA(alg string) bool {
	_, ok := MLDSAParameters(alg)
	return ok
}

// NewMLDSAKey generates an ML-DSA key pair for alg, as a seed-only PKCS#8
// private key PEM and a PKIX public key PEM (the forms OpenSSL also reads).
func NewMLDSAKey(alg string) (privateKeyPEM, publicKeyPEM string, err error) {
	params, ok := MLDSAParameters(alg)
	if !ok {
		return "", "", fmt.Errorf("not an ML-DSA algorithm: %q", alg)
	}
	sk, err := mldsa.GenerateKey(params)
	if err != nil {
		return "", "", err
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(sk)
	if err != nil {
		return "", "", err
	}
	pubDER, err := x509.MarshalPKIXPublicKey(sk.PublicKey())
	if err != nil {
		return "", "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})), nil
}

// ParseMLDSAPrivateKeyFromPemStr parses a PKCS#8 ("PRIVATE KEY") ML-DSA key
// and checks it is for alg.
func ParseMLDSAPrivateKeyFromPemStr(alg, privPEM string) (*mldsa.PrivateKey, error) {
	params, ok := MLDSAParameters(alg)
	if !ok {
		return nil, fmt.Errorf("not an ML-DSA algorithm: %q", alg)
	}
	block, _ := pem.Decode([]byte(privPEM))
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New("ML-DSA private key must be a PEM \"PRIVATE KEY\" (PKCS#8) block")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		if strings.Contains(err.Error(), "ML-DSA") || strings.Contains(err.Error(), "seed") {
			return nil, fmt.Errorf("cannot read ML-DSA private key (%v): %s", err, mldsaSeedOnlyHint)
		}
		return nil, err
	}
	sk, ok := key.(*mldsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("private key is %T, not an ML-DSA key", key)
	}
	if got := sk.PublicKey().Parameters(); got != params {
		return nil, fmt.Errorf("private key is %s, but the algorithm is %s", got, alg)
	}
	return sk, nil
}

// ParseMLDSAPublicKeyFromPemStr parses a PKIX ("PUBLIC KEY") ML-DSA key and
// checks it is for alg.
func ParseMLDSAPublicKeyFromPemStr(alg, pubPEM string) (*mldsa.PublicKey, error) {
	params, ok := MLDSAParameters(alg)
	if !ok {
		return nil, fmt.Errorf("not an ML-DSA algorithm: %q", alg)
	}
	block, _ := pem.Decode([]byte(pubPEM))
	if block == nil || block.Type != "PUBLIC KEY" {
		return nil, errors.New("ML-DSA public key must be a PEM \"PUBLIC KEY\" (PKIX) block")
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	pk, ok := key.(*mldsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("public key is %T, not an ML-DSA key", key)
	}
	if got := pk.Parameters(); got != params {
		return nil, fmt.Errorf("public key is %s, but the algorithm is %s", got, alg)
	}
	return pk, nil
}

// mldsaPublicJWK is an RFC 9964 public JWK. Field order does not matter for
// publishing; the thumbprint is computed separately over the required
// members in lexicographic order.
type mldsaPublicJWK struct {
	Kty string `json:"kty"`
	Alg string `json:"alg"`
	Pub string `json:"pub"`
	Use string `json:"use,omitempty"`
	Kid string `json:"kid,omitempty"`
}

// mldsaThumbprint is the RFC 7638 thumbprint of an AKP key: SHA-256 over
// {"alg","kty","pub"} (RFC 9964 §6), base64url.
func mldsaThumbprint(pk *mldsa.PublicKey) string {
	// json.Marshal of a struct keeps declaration order; alg, kty, pub is the
	// lexicographic order RFC 7638 requires, with no whitespace.
	b, _ := json.Marshal(struct {
		Alg string `json:"alg"`
		Kty string `json:"kty"`
		Pub string `json:"pub"`
	}{pk.Parameters().String(), "AKP", base64.RawURLEncoding.EncodeToString(pk.Bytes())})
	sum := sha256.Sum256(b)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// mldsaPubJWK renders the public JWK for pk.
func mldsaPubJWK(alg, keyID string, pk *mldsa.PublicKey) (string, error) {
	if pk.Parameters().String() != alg {
		return "", fmt.Errorf("public key is %s, but the algorithm is %s", pk.Parameters(), alg)
	}
	b, err := json.Marshal(mldsaPublicJWK{
		Kty: "AKP",
		Alg: alg,
		Pub: base64.RawURLEncoding.EncodeToString(pk.Bytes()),
		Use: "sig",
		Kid: keyID,
	})
	return string(b), err
}
