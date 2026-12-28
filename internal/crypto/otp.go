package crypto

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"strings"
)

// HashOTP returns the hex-encoded HMAC-SHA256 of the OTP value under the
// supplied server key. OTPs are short-lived (minutes) so we do not need a
// reversible primitive — only the verifier needs to be able to recompute
// the digest from a candidate value. This means an offline DB dump no
// longer reveals usable OTPs.
func HashOTP(otp, key string) string {
	h := hmac.New(sha256.New, []byte(key))
	h.Write([]byte(otp))
	return hex.EncodeToString(h.Sum(nil))
}

// HashOTPFor is HashOTP with the method the OTP is delivered by stored in
// front ("sms_otp:<digest>"), for a row more than one contact can look up. It
// travels in the same column so that the code and its channel always change
// together.
func HashOTPFor(method, otp, key string) string {
	return method + ":" + HashOTP(otp, key)
}

// OTPMethod returns the delivery method stored by HashOTPFor, or "" for a bare
// HashOTP digest.
func OTPMethod(stored string) string {
	method, _, ok := strings.Cut(stored, ":")
	if !ok {
		return ""
	}
	return method
}

// VerifyOTPHash compares a candidate plaintext OTP against a stored HMAC
// digest (from HashOTP or HashOTPFor) in constant time.
func VerifyOTPHash(candidate, stored, key string) bool {
	if _, digest, ok := strings.Cut(stored, ":"); ok {
		stored = digest
	}
	expected := HashOTP(candidate, key)
	return subtle.ConstantTimeCompare([]byte(expected), []byte(stored)) == 1
}
