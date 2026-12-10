package token

import (
	"crypto/subtle"
	"net/netip"
	"strconv"
	"strings"

	"github.com/authorizerdev/authorizer/internal/metrics"
)

const (
	// adminSecretMaxFailedAttempts / adminSecretLockoutWindowSeconds throttle
	// online guessing of the admin secret.
	//
	// The admin secret is the single highest-privilege credential in the system,
	// and until now the only thing standing between an attacker and unlimited
	// guesses was the shared 30rps request limiter — the same budget ordinary
	// traffic gets. The budget here is deliberately much tighter and much
	// longer-lived than the login lockout: nobody legitimately mistypes an
	// admin secret dozens of times, and unlike a user account there is no
	// self-service recovery an attacker could grief by tripping it.
	adminSecretMaxFailedAttempts    = 10
	adminSecretLockoutWindowSeconds = int64(15 * 60)
	// adminSecretLockoutPrefix namespaces the counter. Keyed by client IP:
	// there is only one admin secret, so a per-principal key would be a single
	// global counter that any attacker could use to lock out every operator.
	adminSecretLockoutPrefix = "admin_secret_failed_attempts:"
	// adminSecretLockoutUnknownIP is the bucket for callers whose address we
	// could not determine. It is deliberately a NAMED bucket rather than the
	// empty string: keying on "" silently merges every unidentifiable caller
	// into one counter, which is how a pure-gRPC deployment (no forwarded
	// headers, no peer address) turns 10 wrong guesses into an outage for every
	// admin client at once. Callers should ensure this is never needed —
	// transport.MetaFromGRPC falls back to the gRPC peer address for exactly
	// that reason — but if it is, the shared bucket must at least be visible in
	// the key rather than looking like a real client.
	adminSecretLockoutUnknownIP = "unknown"
)

// VerifyAdminSecret is the single gate for every admin-secret comparison —
// AdminLogin's cookie-establishing check and the x-authorizer-admin-secret
// header path both route through it, so neither can be brute-forced while the
// other is throttled.
//
// Every attempt reserves a slot BEFORE the comparison, and a correct secret
// gives the budget back. IncrementCache is atomic and returns the new count, so
// a caller whose reservation lands past adminSecretMaxFailedAttempts is refused
// without the secret ever being compared. The counter used to be read, the
// secret compared, and the counter incremented only afterwards: parallel guesses
// all read the same pre-increment count and were all compared, so the budget was
// really "10 plus whatever the attacker could keep in flight" — measured in the
// hundreds per window against a store with a network round trip.
//
// A correct secret clears the bucket, exactly as before, so in steady state only
// failures accumulate. The cost of reserving first is that correct-secret
// requests briefly hold a slot too: a source with more than
// adminSecretMaxFailedAttempts header-authenticated admin calls in flight at the
// same instant can see the overflow refused. It self-heals as soon as any of
// those in-flight calls completes, because the completing call clears the
// bucket. The alternative — comparing first and deciding afterwards — answers
// "was this guess right?" for every guess in flight, which is exactly what the
// budget exists to ration.
//
// A caller that is ALREADY over budget is refused on a plain read, without
// reserving: hammering a locked bucket must not keep pushing its expiry out, so
// the lockout still ends adminSecretLockoutWindowSeconds after the last attempt
// that was actually counted.
//
// Returns (valid, locked). A locked caller never reaches the comparison at all,
// so the lockout cannot itself be used as a timing oracle for the secret.
//
// What this does NOT protect against, stated plainly so it is not mistaken for a
// boundary:
//
//   - a distributed guesser gets adminSecretMaxFailedAttempts per source
//     regardless. Deliberately NOT addressed with an aggregate/global ceiling:
//     a single non-spoofable counter shared by every caller is a denial-of-
//     service lever pointed at the operators, since any attacker could trip it
//     and lock every admin out of their own console. The per-source bucket is
//     the right granularity; entropy is the control for the distributed case.
//
// IPv6 sources are bucketed by their /64, not the full address. A /64 is the
// smallest prefix routinely delegated to one subscriber, so the interface
// identifier is the client's to choose: keyed on the full address, rotating it
// gave a fresh budget per guess. IPv4 (and IPv4-mapped IPv6) keeps its
// per-address bucket. See adminSecretLockoutBucket.
//
// What clientIP IS, since this used to be the hole: utils.GetIP resolves it
// from the connection peer, honouring X-Forwarded-For / X-Real-Ip ONLY when
// that peer is in the operator-configured --trusted-proxies set, and returning
// a bare address with the port stripped. Before that fix (GHSA-93hc-xq3w-xw87)
// a guesser rotated a forged header — or simply opened a new connection, since
// the ephemeral port was part of the key — and never filled a bucket.
// internal/server.NewRouter configures utils.SetTrustedProxies and gin's
// SetTrustedProxies from the same value on adjacent lines; keep them that way.
//
// It is defence in depth that makes naive online guessing expensive, not a
// substitute for a high-entropy AdminSecret. The entropy is the control.
func (p *provider) VerifyAdminSecret(clientIP, candidate string) (valid bool, locked bool) {
	// An unconfigured secret must never authenticate anything, empty candidate
	// included.
	if p.config.AdminSecret == "" || candidate == "" {
		return false, false
	}

	// The throttle is defence in depth around the comparison, never a
	// precondition for it. A provider built without a memory store (unit tests,
	// and any future wiring that omits it) must still authenticate correctly
	// rather than nil-panic in a request path — an unrecovered panic here would
	// take down the whole process, turning a missing dependency into an outage.
	if p.dependencies == nil || p.dependencies.MemoryStoreProvider == nil {
		return subtle.ConstantTimeCompare([]byte(candidate), []byte(p.config.AdminSecret)) == 1, false
	}

	lockKey := adminSecretLockoutPrefix + adminSecretLockoutBucket(clientIP)

	// Fail open on a store fault, in both calls below: an outage must not lock
	// every operator out of their own admin console. Same stance as the
	// login/OTP paths. The comparison still runs; only the throttle is lost.
	if spent, err := p.dependencies.MemoryStoreProvider.GetCache(lockKey); err != nil {
		p.dependencies.Log.Debug().Err(err).Msg("Failed to read admin-secret failed-attempt counter")
	} else if attempts, _ := strconv.ParseInt(spent, 10, 64); attempts >= adminSecretMaxFailedAttempts {
		return p.adminSecretLocked(attempts, clientIP)
	}

	// Reserve this attempt's slot before comparing. The returned count is this
	// caller's own position in the window, decided atomically by the store.
	if attempts, err := p.dependencies.MemoryStoreProvider.IncrementCache(lockKey, adminSecretLockoutWindowSeconds); err != nil {
		p.dependencies.Log.Debug().Err(err).Msg("Failed to increment admin-secret failed-attempt counter")
	} else if attempts > adminSecretMaxFailedAttempts {
		return p.adminSecretLocked(attempts, clientIP)
	}

	if subtle.ConstantTimeCompare([]byte(candidate), []byte(p.config.AdminSecret)) != 1 {
		// The reserved slot stays spent: this was a failed attempt.
		return false, false
	}

	// Correct secret: clear the budget (including this call's own reservation) so
	// a legitimate operator who fat-fingered it a few times starts fresh. An
	// exact-key write, not DeleteCacheByPrefix: a prefix delete would also clear
	// a neighbouring bucket ("…:1.2.3.4" is a prefix of "…:1.2.3.45"), and on
	// Redis it is a SCAN, which widens the window in which concurrent correct
	// calls from one source still hold reserved slots.
	if err := p.dependencies.MemoryStoreProvider.SetCache(lockKey, "0", adminSecretLockoutWindowSeconds); err != nil {
		p.dependencies.Log.Debug().Err(err).Msg("Failed to reset admin-secret failed-attempt counter")
	}
	return true, false
}

// adminSecretLocked records and reports a refused, over-budget attempt.
func (p *provider) adminSecretLocked(attempts int64, clientIP string) (valid bool, locked bool) {
	metrics.RecordSecurityEvent("admin_secret_locked", "admin_auth")
	p.dependencies.Log.Warn().Int64("attempts", attempts).Str("ip", clientIP).Msg("Admin secret verification locked: too many failed attempts")
	return false, true
}

// adminSecretLockoutBucket maps a client address to its lockout bucket.
//
//   - "" is the named adminSecretLockoutUnknownIP bucket.
//   - IPv4, and IPv4-mapped IPv6 (::ffff:a.b.c.d), is the bare IPv4 address, so
//     one host has one bucket however the listener reports it.
//   - Any other IPv6 address is its /64 prefix ("2001:db8:1:2::/64"), zone
//     dropped.
//   - Anything that does not parse as an address is used verbatim, as before.
func adminSecretLockoutBucket(clientIP string) string {
	clientIP = strings.TrimSpace(clientIP)
	if clientIP == "" {
		return adminSecretLockoutUnknownIP
	}
	addr, err := netip.ParseAddr(clientIP)
	if err != nil {
		return clientIP
	}
	addr = addr.WithZone("").Unmap()
	if addr.Is4() {
		return addr.String()
	}
	return netip.PrefixFrom(addr, 64).Masked().String()
}
