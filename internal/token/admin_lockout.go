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
// Only a WRONG secret consumes budget. A correct secret never adds to the
// counter, so any number of concurrent correct calls from one source — an
// automation client sending the admin header on every request — can never
// refuse each other, on any store. (An earlier version reserved a slot for
// every attempt before comparing and gave it back on success; on the
// database-backed store the give-back was a delete-then-insert that raced the
// reservations, so a burst of correct calls could leave the counter spent and
// lock the operator out for the whole window.)
//
// Two store operations decide every attempt, in the same order whatever the
// candidate:
//
//  1. A plain read before the comparison. A bucket that is already spent is
//     refused right there, for a correct secret too, without touching the
//     counter: hammering a locked bucket must not keep pushing its expiry out,
//     so the lockout ends adminSecretLockoutWindowSeconds after the last
//     attempt that was actually counted.
//  2. After the comparison, the DECISION: one atomic IncrementCacheBy, adding
//     1 for a wrong secret and 0 for a correct one. A wrong secret is refused
//     as locked when the new value exceeds adminSecretMaxFailedAttempts, so
//     however many wrong guesses are in flight at once, at most
//     adminSecretMaxFailedAttempts are ever answered "wrong". A correct secret
//     is refused as locked when the value has reached the budget. Both
//     candidates make the same store call on the same key, so a refusal does
//     the same work — and takes the same time — whichever it refused.
//
// The second step is what keeps the budget meaningful under concurrency. The
// question that matters is not how many guesses were compared but how many
// could have been ANSWERED "correct". Every guess, right or wrong, is decided
// by its own step-2 call, made one store round trip after its step-1 read, so
// the store orders the decisions by arrival and not by correctness.
// A correct guess is therefore accepted only when fewer than
// adminSecretMaxFailedAttempts wrong guesses were counted before it — the same
// budget as sequential guessing. Deciding a correct guess on the step-1 read
// alone would not hold: in a burst every step-1 read sees the counter before
// any increment lands, so the correct one in a batch of any size would be
// accepted.
//
// A correct secret clears a non-zero bucket, as before, so an operator who
// fat-fingered it a few times starts fresh. A zero bucket is not rewritten:
// that keeps the steady-state header path to two reads.
//
// Returns (valid, locked). A refused correct secret and a refused wrong one
// are indistinguishable (false, true), so the lockout cannot itself be used to
// confirm a guess.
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
//   - a correct secret from a source that shares a bucket with a guesser (one
//     NAT address, one IPv6 /64) is refused while that bucket is spent, exactly
//     as in every earlier release: accepting it would answer the guesser's
//     question for them.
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

	store := p.dependencies.MemoryStoreProvider
	lockKey := adminSecretLockoutPrefix + adminSecretLockoutBucket(clientIP)

	// Fail open on a store fault, in every call below: an outage must not lock
	// every operator out of their own admin console. Same stance as the
	// login/OTP paths. The comparison still runs; only the throttle is lost.

	// Step 1: an already-spent bucket is refused without counting.
	if attempts := p.adminSecretAttempts(lockKey); attempts >= adminSecretMaxFailedAttempts {
		return p.adminSecretLocked(attempts, clientIP)
	}

	valid = subtle.ConstantTimeCompare([]byte(candidate), []byte(p.config.AdminSecret)) == 1

	// Step 2: one atomic store operation decides, and it is the SAME operation
	// for both candidates — a wrong secret adds 1, a correct one adds 0 — so a
	// refusal costs the same store work, and takes the same time, whichever
	// candidate it refused. (Reading the counter for a correct secret and
	// incrementing it for a wrong one gave them different latencies once the
	// bucket was spent, and latency then answered every guess in flight.)
	var delta int64 = 1
	if valid {
		delta = 0
	}
	attempts, err := store.IncrementCacheBy(lockKey, delta, adminSecretLockoutWindowSeconds)
	if err != nil {
		p.dependencies.Log.Debug().Err(err).Msg("Failed to update admin-secret failed-attempt counter")
		attempts = 0
	}
	// Failures counted BEFORE this attempt: a wrong secret is refused when it
	// would be failure number max+1, a correct one when max failures are in.
	if attempts-delta >= adminSecretMaxFailedAttempts {
		return p.adminSecretLocked(attempts, clientIP)
	}
	if !valid {
		return false, false
	}
	if attempts > 0 {
		// Clear the budget. An exact-key write, not DeleteCacheByPrefix: a
		// prefix delete would also clear a neighbouring bucket ("…:1.2.3.4" is a
		// prefix of "…:1.2.3.45").
		if err := store.SetCache(lockKey, "0", adminSecretLockoutWindowSeconds); err != nil {
			p.dependencies.Log.Debug().Err(err).Msg("Failed to reset admin-secret failed-attempt counter")
		}
	}
	return true, false
}

// adminSecretAttempts reads a bucket's failed-attempt count. A store fault or
// an unparsable value reads as zero: fail open, see VerifyAdminSecret.
func (p *provider) adminSecretAttempts(lockKey string) int64 {
	spent, err := p.dependencies.MemoryStoreProvider.GetCache(lockKey)
	if err != nil {
		p.dependencies.Log.Debug().Err(err).Msg("Failed to read admin-secret failed-attempt counter")
		return 0
	}
	attempts, _ := strconv.ParseInt(spent, 10, 64)
	return attempts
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
