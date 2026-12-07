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
		if k == nil || k.N == nil {
			return ""
		}
		if bits := k.N.BitLen(); bits < 3072 {
			return fmt.Sprintf("RSA-%d", bits)
		}
	case *ecdsa.PublicKey:
		if k == nil || k.Curve == nil {
			return ""
		}
		if p := k.Curve.Params(); p.BitSize < 384 {
			return p.Name
		}
	}
	return ""
}

// TruncateForLog shortens an untrusted header value (such as a JWS kid) for a
// log line, so a peer cannot write arbitrarily long values into the log.
func TruncateForLog(s string) string {
	const max = 64
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
