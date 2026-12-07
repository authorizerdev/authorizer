package token

import (
	"crypto/mldsa"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/golang-jwt/jwt/v4"
)

// signingMethodMLDSA is a golang-jwt signing method for the RFC 9964 JOSE
// algorithms ML-DSA-44, ML-DSA-65 and ML-DSA-87: pure ML-DSA (FIPS 204) over
// the JWS signing input with an empty context string, the signature being the
// raw FIPS 204 encoding.
type signingMethodMLDSA struct {
	params mldsa.Parameters
}

var (
	signingMethodMLDSA44 = &signingMethodMLDSA{mldsa.MLDSA44()}
	signingMethodMLDSA65 = &signingMethodMLDSA{mldsa.MLDSA65()}
	signingMethodMLDSA87 = &signingMethodMLDSA{mldsa.MLDSA87()}
)

func init() {
	for _, m := range []*signingMethodMLDSA{signingMethodMLDSA44, signingMethodMLDSA65, signingMethodMLDSA87} {
		jwt.RegisterSigningMethod(m.Alg(), func() jwt.SigningMethod { return m })
	}
}

var errMLDSAKeyType = errors.New("key is not an ML-DSA key for this algorithm")

// Alg is the JOSE alg, e.g. "ML-DSA-65".
func (m *signingMethodMLDSA) Alg() string { return m.params.String() }

// Verify checks sig (base64url) over signingString with an *mldsa.PublicKey
// of this method's parameter set (RFC 9964 §7.4: the key must match the alg).
func (m *signingMethodMLDSA) Verify(signingString, sig string, key interface{}) error {
	pk, ok := key.(*mldsa.PublicKey)
	if !ok || pk == nil || pk.Parameters() != m.params {
		return errMLDSAKeyType
	}
	raw, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil {
		return err
	}
	if len(raw) != m.params.SignatureSize() {
		return jwt.ErrSignatureInvalid
	}
	if err := mldsa.Verify(pk, []byte(signingString), raw, nil); err != nil {
		return jwt.ErrSignatureInvalid
	}
	return nil
}

// Sign signs signingString with an *mldsa.PrivateKey of this method's
// parameter set, using hedged (randomized) signing, and returns the
// base64url signature.
func (m *signingMethodMLDSA) Sign(signingString string, key interface{}) (string, error) {
	sk, ok := key.(*mldsa.PrivateKey)
	if !ok || sk == nil {
		return "", errMLDSAKeyType
	}
	if got := sk.PublicKey().Parameters(); got != m.params {
		return "", fmt.Errorf("signing key is %s, but the algorithm is %s", got, m.params)
	}
	sig, err := sk.Sign(rand.Reader, []byte(signingString), nil)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(sig), nil
}
