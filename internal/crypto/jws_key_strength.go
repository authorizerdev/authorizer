package crypto

import (
	"crypto/ecdsa"
	"crypto/rsa"
	"fmt"
)

// WeakJWSKey names a JWS verification key that is below current guidance, or
// returns "" when it is not: RSA under 3072 bits, or an elliptic curve under
// 384 bits (P-256). NSA's CNSA suite asks for RSA-3072 or P-384. Such keys are
// still accepted; callers use this to warn and count.
func WeakJWSKey(key interface{}) string {
	switch k := key.(type) {
	case *rsa.PublicKey:
		if bits := k.N.BitLen(); bits < 3072 {
			return fmt.Sprintf("RSA-%d", bits)
		}
	case *ecdsa.PublicKey:
		if p := k.Curve.Params(); p.BitSize < 384 {
			return p.Name
		}
	}
	return ""
}
