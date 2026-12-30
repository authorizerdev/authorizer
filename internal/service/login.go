package service

import (
	"strings"
	"time"

	"context"
	"encoding/json"
	"errors"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	"github.com/authorizerdev/authorizer/internal/asyncutil"
	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/codestate"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/cookie"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/memory_store"
	"github.com/authorizerdev/authorizer/internal/metrics"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/token"
	"github.com/authorizerdev/authorizer/internal/utils"
	"github.com/authorizerdev/authorizer/internal/validators"
)

// loginGenericErrMsg is the single error returned for any authentication
// failure. All distinct failure causes (user not found, wrong password, email
// not verified, wrong auth method, account revoked) collapse to this message to
// prevent user enumeration. The real reason is recorded in the debug log for
// ops visibility.
const loginGenericErrMsg = "invalid credentials"

// mfaLockedErrMsg is returned when the user locked their own account's MFA
// (lock_mfa). The login UI matches on this text.
const mfaLockedErrMsg = "your account's multi-factor authentication is locked; contact your administrator to regain access"

const (
	// loginMaxFailedAttempts / loginLockoutWindowSeconds bound how many wrong
	// passwords a single account will accept before the password compare stops
	// running at all. The global per-IP rate limiter does not help here: an
	// attacker guessing one victim's password rotates source IPs (an IPv6 /64,
	// a botnet, open proxies) and faces no per-account cap at all. Values match
	// the TOTP/OTP lockout (verify_otp.go) so a user sees one consistent policy
	// across every credential.
	//
	// The trade-off this makes, stated plainly rather than wished away: ANY
	// per-account lockout is a denial of service against that account, and this
	// one is keyed on user id but reachable by anyone who knows the email. Six
	// wrong guesses lock the account, and because IncrementCache refreshes the
	// TTL on every attempt the window slides — an attacker spending one request
	// every few minutes keeps a victim locked out indefinitely. The window is
	// kept short so a real user recovers quickly on their own, and it is the
	// same policy verify_otp.go applies, so a user sees one consistent rule
	// across every credential. Removing the DoS entirely needs something this
	// lockout is not (progressive delay, or throttling the source rather than
	// the account); until then, blocking the password brute force is judged the
	// better of the two exposures.
	loginMaxFailedAttempts    = 5
	loginLockoutWindowSeconds = 15 * 60
	// loginLockoutCachePrefix namespaces the per-user counter, keyed by user
	// id (never by email) so the counter itself cannot be used to probe which
	// addresses are registered.
	loginLockoutCachePrefix = "login_failed_attempts:"
)

// mfaScopeKey namespaces the requested scope carried across an MFA
// interruption, keyed by the MFA session id so it expires with it.
func mfaScopeKey(mfaSession string) string {
	return "mfa_scope:" + mfaSession
}

// consumeMFAScope returns the scope stashed by setMFASession and clears it, so
// a captured cookie cannot replay the scope after the session is spent. A
// missing or unreadable entry yields nil, and the caller falls back to the
// default scope — losing scope must never block a legitimate login.
func (p *provider) consumeMFAScope(mfaSession string) []string {
	scope := p.loadMFAScope(mfaSession)
	if scope != nil {
		_ = p.MemoryStoreProvider.DeleteCache(mfaScopeKey(mfaSession))
	}
	return scope
}

// loadMFAScope is consumeMFAScope without clearing the entry, for callers
// that hand the scope on to a new session rather than spend it.
func (p *provider) loadMFAScope(mfaSession string) []string {
	if mfaSession == "" {
		return nil
	}
	blob, err := p.MemoryStoreProvider.GetCache(mfaScopeKey(mfaSession))
	if err != nil || blob == "" {
		return nil
	}
	var scope []string
	if err := json.Unmarshal([]byte(blob), &scope); err != nil {
		return nil
	}
	return scope
}

// mfaRolesKey namespaces the roles carried across an MFA interruption, keyed
// by the MFA session id so it expires with it. Kept separate from
// mfaScopeKey so neither stored format changes.
func mfaRolesKey(mfaSession string) string {
	return "mfa_roles:" + mfaSession
}

// loadMFARoles returns the roles REQUEST carried with mfaSession by
// setMFASession, without clearing it. carried is false when the flow that
// armed the session carried nothing (signup, magic link, OAuth, resend_otp…);
// issuance then keeps the user's stored roles, as before. When carried, an
// empty request means "none requested" and resolves to the default roles.
//
// The value is the raw request, resolved against the user only at completion
// (resolveCarriedRoles) — after the code is proven — so login's
// unverified-contact OTP branches can carry it without revealing whether it
// is valid, and a role revoked during the MFA window is re-checked.
//
// A store read error is returned, not treated as "nothing carried": that
// fallback is every role on the user, so it must never stand in for a
// failure. (The DB-backed memory store cannot tell a failed read from a miss
// — see memory_store/db GetCache — so on that backend a read fault still
// looks like "nothing carried"; closing that needs the cross-provider
// miss/error contract tracked there.)
func (p *provider) loadMFARoles(mfaSession string) (requested []string, carried bool, err error) {
	if mfaSession == "" {
		return nil, false, nil
	}
	blob, err := p.MemoryStoreProvider.GetCache(mfaRolesKey(mfaSession))
	if err != nil {
		return nil, false, err
	}
	if blob == "" {
		return nil, false, nil
	}
	if err := json.Unmarshal([]byte(blob), &requested); err != nil {
		return nil, false, err
	}
	if requested == nil {
		requested = []string{}
	}
	return requested, true, nil
}

// resolveCarriedRoles turns a request loaded by loadMFARoles into the roles to
// issue, exactly as login resolves them. nil means none were carried (keep the
// user's stored roles). A request the user no longer satisfies is rejected —
// only ever reported after the second factor is proven.
func (p *provider) resolveCarriedRoles(user *schemas.User, requested []string, carried bool) ([]string, error) {
	if !carried {
		return nil, nil
	}
	roles, ok := p.resolveLoginRoles(user, requested)
	if !ok {
		return nil, InvalidArgument(`invalid roles`)
	}
	return roles, nil
}

// carriedMFARoles is loadMFARoles + resolveCarriedRoles for completion
// endpoints that have already proven the second factor when they call it.
func (p *provider) carriedMFARoles(mfaSession string, user *schemas.User) ([]string, error) {
	requested, carried, err := p.loadMFARoles(mfaSession)
	if err != nil {
		return nil, err
	}
	roles, err := p.resolveCarriedRoles(user, requested, carried)
	if err != nil {
		return nil, err
	}
	return p.withMFAGrantedRoles(mfaSession, user, roles)
}

// dropMFARoles clears the roles carried with mfaSession so a captured cookie
// cannot replay them once the session is spent.
func (p *provider) dropMFARoles(mfaSession string) {
	if mfaSession == "" {
		return
	}
	for _, key := range []string{
		mfaRolesKey(mfaSession),
		mfaGrantedRolesKey(mfaSession),
		mfaSSOLoginKey(mfaSession),
	} {
		_ = p.MemoryStoreProvider.DeleteCache(key)
	}
}

// resolveLoginRoles returns the roles a password login issues: the requested
// roles when every one of them is held by user, or the configured default
// roles when none were requested. ok is false when a requested role is not
// held by user.
func (p *provider) resolveLoginRoles(user *schemas.User, requested []string) (roles []string, ok bool) {
	if len(requested) == 0 {
		return p.Config.DefaultRoles, true
	}
	// Only roles still configured count: a role removed from --roles stays on
	// the stored record but must no longer be grantable (#425).
	if !validators.IsValidRoles(requested, p.Config.EffectiveUserRoles(user.Roles)) {
		return nil, false
	}
	return requested, true
}

// setMFASession arms a short-lived MFA session (memory-store entry + cookie)
// proving the caller already completed a first authentication factor for
// userID. verify_otp and the scoped webauthn_login_options/_verify flow both
// require this session before they'll act. Shared by Login's TOTP branch and
// WebauthnLoginVerify's EnforceMFA gate.
//
// roles, when non-nil, is login's roles REQUEST (empty = none requested),
// resolved against the user at completion — see loadMFARoles. nil carries
// nothing. The optional scope is the caller's requested OAuth scope. Both are
// carried across the interruption so the deferred token issuance mints
// exactly what the uninterrupted flow would have.
func (p *provider) setMFASession(meta RequestMetadata, side *ResponseSideEffects, userID string, expiresAt int64, roles []string, scope ...string) error {
	// Every caller of this helper (login, webauthn-verify, oauth callback) has
	// already confirmed a first factor for userID, so the session is Verified —
	// the only purpose skip_mfa_setup/lock_mfa will act on.
	return p.setMFASessionWithPurpose(meta, side, userID, constants.MFASessionPurposeVerified, expiresAt, roles, scope...)
}

// setMFASessionWithPurpose is setMFASession with an explicit purpose. Login's
// email/phone verification branches arm a Challenge session, since the account
// has not proved its contact yet: redeemable only by verify_otp with the OTP
// that was just sent, never by an endpoint that requires a completed first
// factor (skip_mfa_setup, lock_mfa, *_mfa_setup, webauthn registration).
func (p *provider) setMFASessionWithPurpose(meta RequestMetadata, side *ResponseSideEffects, userID, purpose string, expiresAt int64, roles []string, scope ...string) error {
	mfaSession, err := p.armMFASession(meta, side, userID, purpose, expiresAt, roles, scope...)
	if err != nil {
		return err
	}
	return p.endMFASessionIfRevoked(side, userID, mfaSession, loginGenericErrMsg)
}

// watchMFASession watches for revocations while mfaSession is exchanged for
// tokens or for another MFA session. issueAuthResponse and rearmMFASession end
// what they store if one starts.
func (p *provider) watchMFASession(side *ResponseSideEffects, userID, mfaSession string) error {
	watch, err := memory_store.WatchMfaSession(p.MemoryStoreProvider, userID, mfaSession)
	if errors.Is(err, memory_store.ErrRevoked) {
		return Unauthenticated(`invalid session`)
	}
	side.revocations = watch
	return err
}

// endMFASessionIfRevoked deletes the MFA session just armed, and fails with
// message, if the user's sessions were revoked since side's watch started.
func (p *provider) endMFASessionIfRevoked(side *ResponseSideEffects, userID, mfaSession, message string) error {
	if side.revocations == nil {
		return nil
	}
	revoked, err := side.revocations.Revoked()
	if err == nil && !revoked {
		return nil
	}
	_ = p.MemoryStoreProvider.DeleteMfaSession(userID, mfaSession)
	if err != nil {
		return err
	}
	return Unauthenticated(message)
}

// mfaSessionMinTTL is the shortest life of a session waiting for a code.
const mfaSessionMinTTL = 5 * time.Minute

// mfaSessionExpiry is when an MFA session, and everything carried with it,
// expires. The session outlives the code it was armed for, which has its own
// expiry, so that resend_otp can continue it once that code has expired.
func mfaSessionExpiry(codeExpiresAt int64) int64 {
	return max(codeExpiresAt, time.Now().Add(mfaSessionMinTTL).Unix())
}

// armMFASession is setMFASessionWithPurpose returning the new session id, for
// callers that carry more state keyed by it (see carryMFAGrantedRoles).
func (p *provider) armMFASession(meta RequestMetadata, side *ResponseSideEffects, userID, purpose string, expiresAt int64, roles []string, scope ...string) (string, error) {
	expiresAt = mfaSessionExpiry(expiresAt)
	mfaSession := uuid.NewString()
	if err := p.MemoryStoreProvider.SetMfaSession(userID, mfaSession, purpose, expiresAt); err != nil {
		return "", err
	}
	// Carry the caller's requested scope across the MFA interruption.
	//
	// The token is issued later, by skip_mfa_setup / verify_otp / webauthn —
	// none of which receive the original request. Without this the issuance
	// path fell back to a hardcoded ["openid","email","profile"], silently
	// dropping every other scope the caller asked for. Delegation flows lost
	// exactly the scopes they exist to attenuate.
	//
	// Deliberately NOT re-supplied by the client at completion: those
	// endpoints are unauthenticated, so accepting a scope there would let a
	// caller self-grant privileges they never requested at login. It is
	// carried, never re-asked.
	//
	// Held in the cache rather than on the MFA session row: the row has no
	// scope column and adding one means a migration across all six storage
	// backends, for state that is transient and already expires with the
	// session. Same pattern as the pending-TOTP-secret and OTP-lockout keys.
	ttl := expiresAt - time.Now().Unix()
	if len(scope) > 0 && ttl > 0 {
		if blob, err := json.Marshal(scope); err == nil {
			if err := p.MemoryStoreProvider.SetCache(mfaScopeKey(mfaSession), string(blob), ttl); err != nil {
				// Non-fatal: losing the scope degrades to the default set
				// rather than blocking a legitimate login.
				p.Log.Debug().Err(err).Msg("failed to persist mfa session scope")
			}
		}
	}
	// Carry the roles the same way, for the same reasons (issue #301): the
	// completion endpoints never see login's `roles` input, so issuance fell
	// back to every role on the user and an MFA login got a different role
	// set than the identical non-MFA login. Only the request login received is
	// stored, and it is re-validated against the user at completion; no
	// completion endpoint accepts roles from the client.
	//
	// Unlike scope, a failed write is fatal: the fallback (every role on the
	// user) is broader than what was requested, so degrading silently would
	// widen the token instead of narrowing it.
	if roles != nil && ttl > 0 {
		blob, err := json.Marshal(roles)
		if err != nil {
			return "", err
		}
		if err := p.MemoryStoreProvider.SetCache(mfaRolesKey(mfaSession), string(blob), ttl); err != nil {
			return "", err
		}
	}
	for _, c := range cookie.BuildMfaSessionCookies(meta.HostURL, mfaSession, p.Config.AppCookieSecure, expiresAt) {
		side.AddCookie(c)
	}
	return mfaSession, nil
}

// loginPerformDummyPasswordCheck runs a decoy bcrypt comparison whose result is
// intentionally discarded. Call it on the user-not-found / no-password branches
// so the request does the same bcrypt work as a real authentication attempt;
// without it, "no such user" answers measurably faster than "wrong password".
func loginPerformDummyPasswordCheck(password string) {
	performDecoyPasswordCheck(password)
}

// totpEnrollment is a freshly generated (unverified) TOTP enrollment
// payload, shared by both the mfaGateBlockEnroll (forced) and
// mfaGateOfferAll (optional) paths of the TOTP MFA branch below.
type totpEnrollment struct {
	ScannerImage  string
	Secret        string
	RecoveryCodes []*string
}

// generateTOTPEnrollment generates a new TOTP secret/QR/recovery-codes for
// userID. Extracted so the TOTP MFA branch doesn't duplicate this call across
// its "block until enrolled" and "offer setup" cases.
func (p *provider) generateTOTPEnrollment(ctx context.Context, userID string) (*totpEnrollment, error) {
	authConfig, err := p.AuthenticatorProvider.Generate(ctx, userID)
	if err != nil {
		return nil, err
	}
	recoveryCodes := []*string{}
	for _, code := range authConfig.RecoveryCodes {
		recoveryCodes = append(recoveryCodes, refs.NewStringRef(code))
	}
	return &totpEnrollment{
		ScannerImage:  authConfig.ScannerImage,
		Secret:        authConfig.Secret,
		RecoveryCodes: recoveryCodes,
	}, nil
}

// Login authenticates a user with email or phone number (not both).
// Transport-agnostic port of graphqlProvider.Login.
//
// Permissions: none.
func (p *provider) Login(ctx context.Context, meta RequestMetadata, params *model.LoginRequest) (*model.AuthResponse, *ResponseSideEffects, error) {
	log := p.Log.With().Str("func", "Login").Logger()
	side := &ResponseSideEffects{}

	isBasicAuthEnabled := p.Config.EnableBasicAuthentication
	isMobileBasicAuthEnabled := p.Config.EnableMobileBasicAuthentication
	email := refs.StringValue(params.Email)
	phoneNumber := refs.StringValue(params.PhoneNumber)
	if email == "" && phoneNumber == "" {
		log.Debug().Msg("Email or phone number is required")
		return nil, nil, InvalidArgument(`email or phone number is required`)
	}
	log = log.With().Str("email", email).Str("phone_number", phoneNumber).Logger()
	isEmailLogin := email != ""
	isMobileLogin := phoneNumber != ""
	if !isBasicAuthEnabled && isEmailLogin {
		log.Debug().Msg("Basic authentication is disabled")
		return nil, nil, FailedPrecondition(`basic authentication is disabled for this instance`)
	}
	if !isMobileBasicAuthEnabled && isMobileLogin {
		log.Debug().Msg("Mobile basic authentication is disabled")
		return nil, nil, FailedPrecondition(`mobile basic authentication is disabled for this instance`)
	}
	var user *schemas.User
	var err error
	if isEmailLogin {
		user, err = p.StorageProvider.GetUserByEmail(ctx, email)
		if err == nil {
			log.Debug().Str("email", email).Msg("User found by email")
			// Carry on with the address the account stores (an account an
			// older release stored in mixed case keeps that form): pending
			// verification requests and OTP emails use it.
			email = refs.StringValue(user.Email)
		}
	} else {
		user, err = p.StorageProvider.GetUserByPhoneNumber(ctx, phoneNumber)
		if err == nil {
			log.Debug().Str("phone_number", phoneNumber).Msg("User found by phone number")
		}
	}
	if err != nil {
		log.Debug().Err(err).Str("reason", "user_not_found").Msg("login failed")
		metrics.RecordAuthEvent(metrics.EventLogin, metrics.StatusFailure)
		// Equalise response timing with the real bcrypt path so an attacker
		// cannot distinguish "no such user" from "wrong password" by latency.
		loginPerformDummyPasswordCheck(params.Password)
		return nil, nil, Unauthenticated(loginGenericErrMsg)
	}
	// A password change revokes sessions after storing the new hash. Watching
	// from before the compare ends a login that passed with the old one.
	// A failure here is reported only once the password is proved: before that
	// it would tell this account apart from an unknown one.
	watch, watchErr := memory_store.WatchRevocations(p.MemoryStoreProvider, user.ID)
	side.revocations = watch
	if watchErr == nil && watch.Recent() {
		// The record above may predate the change.
		var current *schemas.User
		if current, watchErr = p.StorageProvider.GetUserByID(ctx, user.ID); watchErr == nil {
			user = current
		}
	}
	if user.RevokedTimestamp != nil {
		log.Debug().Str("reason", "account_revoked").Msg("login failed")
		metrics.RecordAuthEvent(metrics.EventLogin, metrics.StatusFailure)
		metrics.RecordSecurityEvent("account_revoked", "login_attempt")
		p.auditLoginFailed(meta, user, passwordLoginMethod(isEmailLogin), auditReasonAccountRevoked)
		loginPerformDummyPasswordCheck(params.Password)
		return nil, nil, Unauthenticated(loginGenericErrMsg)
	}
	isEmailServiceEnabled := p.Config.IsEmailServiceEnabled
	isSMSServiceEnabled := p.Config.IsSMSServiceEnabled
	// The roles request carried by every MFA branch below (issue #301). It is
	// the raw request, resolved by the completion endpoint once the code is
	// proven (see loadMFARoles), so the unverified-contact OTP branches never
	// report "invalid roles" — or behave differently for valid vs invalid
	// roles — to a caller who has not yet proven they own the account's
	// email/phone. Non-nil even when empty, so "none requested" is carried
	// too and resolves to the default roles, as a non-MFA login does.
	rolesRequest := params.Roles
	if rolesRequest == nil {
		rolesRequest = []string{}
	}
	if isEmailLogin {
		if !strings.Contains(user.SignupMethods, constants.AuthRecipeMethodBasicAuth) {
			log.Debug().Str("reason", "wrong_signup_method").Msg("login failed")
			loginPerformDummyPasswordCheck(params.Password)
			return nil, nil, Unauthenticated(loginGenericErrMsg)
		}
	} else {
		if !strings.Contains(user.SignupMethods, constants.AuthRecipeMethodMobileBasicAuth) {
			log.Debug().Str("reason", "wrong_signup_method_phone").Msg("login failed")
			loginPerformDummyPasswordCheck(params.Password)
			return nil, nil, Unauthenticated(loginGenericErrMsg)
		}
	}
	// Per-account lockout: atomically reserve this attempt's slot BEFORE the
	// password compare, then check whether it exceeded the budget. Deliberately
	// increment-then-check, exactly as verify_otp.go documents: IncrementCache
	// hands out strictly increasing unique counts under concurrency, so at most
	// loginMaxFailedAttempts requests can ever reach the compare in a window no
	// matter how many arrive at once. Check-then-increment would let arbitrarily
	// many parallel requests read the same pre-increment count and all pass,
	// parallelizing the brute force this exists to stop.
	loginLockKey := loginLockoutCachePrefix + user.ID
	if attempts, incErr := p.MemoryStoreProvider.IncrementCache(loginLockKey, loginLockoutWindowSeconds); incErr != nil {
		// A memory-store fault must not be counted as a user failure or lock a
		// legitimate user out during an outage — same fail-open stance as the
		// OTP path.
		log.Debug().Err(incErr).Msg("Failed to increment login failed-attempt counter")
	} else if attempts > loginMaxFailedAttempts {
		metrics.RecordSecurityEvent("login_locked", "login")
		// Not the request logger: it carries the raw email and phone number.
		p.Log.Warn().Str("func", "Login").Str("user_id", user.ID).Int64("attempts", attempts).Str("ip", meta.IPAddress).Msg("Login locked: too many failed attempts")
		p.auditLockout(meta, user, constants.AuditLoginLockedEvent, "password", attempts, loginMaxFailedAttempts)
		return nil, nil, TooManyRequests(`too many failed attempts, please try again later`)
	}
	if user.Password == nil {
		// A basic_auth user with no stored hash (e.g. a pre-fix Couchbase
		// record that never persisted one) must fail the same way as a
		// wrong password, not nil-pointer-dereference.
		loginPerformDummyPasswordCheck(params.Password)
		err = bcrypt.ErrMismatchedHashAndPassword
	} else {
		err = compareHashAndPassword([]byte(*user.Password), []byte(params.Password))
		padPasswordCheck([]byte(*user.Password), params.Password)
	}
	if err != nil {
		log.Debug().Str("reason", "bad_password").Msg("login failed")
		metrics.RecordAuthEvent(metrics.EventLogin, metrics.StatusFailure)
		metrics.RecordSecurityEvent("invalid_credentials", "bad_password")
		p.auditLoginFailed(meta, user, passwordLoginMethod(isEmailLogin), auditReasonBadPassword)
		return nil, nil, Unauthenticated(loginGenericErrMsg)
	}
	if watchErr != nil {
		log.Debug().Err(watchErr).Msg("Failed to check for session revocations")
		return nil, nil, watchErr
	}
	// The password is proved: clear the counter so a legitimate user who
	// mistyped a few times starts fresh. Any MFA factor below carries its own
	// independent lockout.
	if cErr := p.MemoryStoreProvider.DeleteCache(loginLockKey); cErr != nil {
		log.Debug().Err(cErr).Msg("Failed to reset login failed-attempt counter")
	}
	// The contact must be proved before the login goes on. Only now, with the
	// password checked: a code sent for a wrong password would let whoever
	// receives it sign in, and verify the contact, on an account whose password
	// somebody else chose.
	if isEmailLogin {
		if user.EmailVerifiedAt == nil {
			// Check if email service is enabled
			// Send email verification via otp
			if !isEmailServiceEnabled {
				log.Debug().Str("reason", "email_not_verified_no_email_service").Msg("login failed")
				return nil, nil, Unauthenticated(loginGenericErrMsg)
			} else {
				if vreq, err := p.StorageProvider.GetVerificationRequestByEmail(ctx, email, constants.VerificationTypeBasicAuthSignup); err == nil && vreq != nil {
					// if verification request exists and not expired then return
					// if verification request exists and expired then delete it and proceed
					if vreq.ExpiresAt > time.Now().Unix() {
						log.Debug().Str("reason", "email_verification_pending").Msg("login failed")
						return nil, nil, Unauthenticated(loginGenericErrMsg)
					} else {
						if err := p.StorageProvider.DeleteVerificationRequest(ctx, vreq); err != nil {
							log.Debug().Msg("Failed to delete verification request")
							return nil, nil, err
						} else {
							log.Debug().Msg("Verification request deleted")
						}
					}
				}
				expiresAt := time.Now().Add(1 * time.Minute).Unix()
				otpData, err := p.generateAndStoreOTP(ctx, user, constants.EnvKeyEmailOTPAuthenticator, expiresAt)
				if err != nil {
					log.Debug().Msg("Failed to generate otp")
					return nil, nil, err
				}
				if err := p.setMFASessionWithPurpose(meta, side, user.ID, constants.MFASessionPurposeChallenge, expiresAt, rolesRequest, params.Scope...); err != nil {
					log.Debug().Msg("Failed to set mfa session")
					return nil, nil, err
				}
				asyncutil.Go(p.Log, func() {
					ctx := context.WithoutCancel(ctx)
					// exec it as go routine so that we can reduce the api latency
					if err := p.EmailProvider.SendEmail([]string{email}, constants.VerificationTypeOTP, map[string]any{
						"user":         user.ToMap(),
						"organization": utils.GetOrganization(p.Config),
						"otp":          otpData.Otp,
					}); err != nil {
						log.Debug().Msg("Failed to send otp email")
					}
					_ = p.EventsProvider.RegisterEvent(ctx, constants.UserLoginWebhookEvent, constants.AuthRecipeMethodBasicAuth, user)
				})
				return &model.AuthResponse{
					Message:                  "Please check email inbox for the OTP",
					ShouldShowEmailOtpScreen: refs.NewBoolRef(isEmailLogin),
				}, side, nil
			}
		}
	} else {
		if user.PhoneNumberVerifiedAt == nil {
			if !isSMSServiceEnabled {
				log.Debug().Str("reason", "phone_not_verified_no_sms_service").Msg("login failed")
				return nil, nil, Unauthenticated(loginGenericErrMsg)
			} else {
				expiresAt := time.Now().Add(1 * time.Minute).Unix()
				otpData, err := p.generateAndStoreOTP(ctx, user, constants.EnvKeySMSOTPAuthenticator, expiresAt)
				if err != nil {
					log.Debug().Msg("Failed to generate otp")
					return nil, nil, err
				}
				if err := p.setMFASessionWithPurpose(meta, side, user.ID, constants.MFASessionPurposeChallenge, expiresAt, rolesRequest, params.Scope...); err != nil {
					log.Debug().Msg("Failed to set mfa session")
					return nil, nil, err
				}
				asyncutil.Go(p.Log, func() {
					ctx := context.WithoutCancel(ctx)
					smsBody := strings.Builder{}
					smsBody.WriteString("Your verification code is: ")
					smsBody.WriteString(otpData.Otp)
					_ = p.EventsProvider.RegisterEvent(ctx, constants.UserLoginWebhookEvent, constants.AuthRecipeMethodMobileBasicAuth, user)
					if err := p.SMSProvider.SendSMS(phoneNumber, smsBody.String()); err != nil {
						log.Debug().Msg("Failed to send sms")
					}
				})
				return &model.AuthResponse{
					Message:                   "Please check text message for the OTP",
					ShouldShowMobileOtpScreen: refs.NewBoolRef(isMobileLogin),
				}, side, nil
			}
		}
	}
	roles, rolesOK := p.resolveLoginRoles(user, params.Roles)
	if !rolesOK {
		log.Debug().Msg("Invalid roles")
		return nil, nil, InvalidArgument(`invalid roles`)
	}
	scope := []string{"openid", "email", "profile"}
	if len(params.Scope) > 0 {
		scope = params.Scope
	}

	isMFAEnabled := p.Config.EnableMFA
	isTOTPLoginEnabled := p.Config.EnableTOTPLogin

	// A single check protecting all three MFA branches below (email-OTP,
	// SMS-OTP, TOTP/resolveMFAGate) — not one check per branch. Lockout is
	// set only by explicit user action (lock_mfa), never inferred here.
	if user.MFALockedAt != nil {
		log.Debug().Msg("User's MFA is locked, refusing login")
		p.auditLoginFailed(meta, user, passwordLoginMethod(isEmailLogin), auditReasonMFALocked)
		return nil, nil, FailedPrecondition(mfaLockedErrMsg)
	}

	// Computed up-front (not just inside the TOTP/resolveMFAGate branch below)
	// so the email-OTP and SMS-OTP branches can offer it too: a registered
	// passkey satisfies MFA on its own (see webauthn.go's WebauthnLoginVerify),
	// so it must be offered as an alternative alongside whichever OTP method
	// gets challenged first — the same way it's already offered alongside
	// TOTP. A failed lookup fails the login: treating "couldn't check" as
	// "found none" would sign the caller in without their second factor.
	//
	// Every factor decision below comes from lookupMFAFactors, the same helper
	// mfaSessionMayEnrollFactor uses, so "which factor does this login have to
	// pass" and "may this MFA session enrol a new factor" cannot disagree.
	factors, err := p.lookupMFAFactors(ctx, user)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to look up mfa factors")
		return nil, nil, err
	}
	hasWebauthnCredential := factors.webauthn

	// A verified Email-OTP second factor is challenged on enrollment alone,
	// independent of which identifier (email or phone) the caller logged in
	// with: a user who signed up with email, later verified a phone number,
	// and picked SMS/Email-OTP as their factor must still be challenged for it
	// on an email+password login. The code is sent to the account's own stored
	// contact (user.Email), not the login params, which may be empty for the
	// non-matching identifier.
	if factors.emailOTP {
		expiresAt := time.Now().Add(1 * time.Minute).Unix()
		otpData, err := p.generateAndStoreOTP(ctx, user, constants.EnvKeyEmailOTPAuthenticator, expiresAt)
		if err != nil {
			log.Debug().Msg("Failed to generate otp")
			return nil, nil, err
		}
		if err := p.setMFASession(meta, side, user.ID, expiresAt, rolesRequest, params.Scope...); err != nil {
			log.Debug().Msg("Failed to set mfa session")
			return nil, nil, err
		}
		asyncutil.Go(p.Log, func() {
			ctx := context.WithoutCancel(ctx)
			// exec it as go routine so that we can reduce the api latency
			if err := p.EmailProvider.SendEmail([]string{refs.StringValue(user.Email)}, constants.VerificationTypeOTP, map[string]any{
				"user":         user.ToMap(),
				"organization": utils.GetOrganization(p.Config),
				"otp":          otpData.Otp,
			}); err != nil {
				log.Debug().Msg("Failed to send otp email")
			}
			_ = p.EventsProvider.RegisterEvent(ctx, constants.UserLoginWebhookEvent, constants.AuthRecipeMethodBasicAuth, user)
		})
		res := &model.AuthResponse{
			Message:                  "Please check email inbox for the OTP",
			ShouldShowEmailOtpScreen: refs.NewBoolRef(true),
		}
		if hasWebauthnCredential {
			res.ShouldOfferWebauthnMfaVerify = refs.NewBoolRef(true)
		}
		return res, side, nil
	}
	// SMS-OTP twin of the email branch above: challenged on enrollment alone,
	// sent to user.PhoneNumber regardless of the login identifier. Email wins
	// deterministically if a user somehow enrolled both (email branch returns
	// first).
	if factors.smsOTP {
		expiresAt := time.Now().Add(1 * time.Minute).Unix()
		otpData, err := p.generateAndStoreOTP(ctx, user, constants.EnvKeySMSOTPAuthenticator, expiresAt)
		if err != nil {
			log.Debug().Msg("Failed to generate otp")
			return nil, nil, err
		}
		if err := p.setMFASession(meta, side, user.ID, expiresAt, rolesRequest, params.Scope...); err != nil {
			log.Debug().Msg("Failed to set mfa session")
			return nil, nil, err
		}
		asyncutil.Go(p.Log, func() {
			ctx := context.WithoutCancel(ctx)
			smsBody := strings.Builder{}
			smsBody.WriteString("Your verification code is: ")
			smsBody.WriteString(otpData.Otp)
			_ = p.EventsProvider.RegisterEvent(ctx, constants.UserLoginWebhookEvent, constants.AuthRecipeMethodMobileBasicAuth, user)
			if err := p.SMSProvider.SendSMS(refs.StringValue(user.PhoneNumber), smsBody.String()); err != nil {
				log.Debug().Msg("Failed to send sms")
			}
		})
		res := &model.AuthResponse{
			Message:                   "Please check text message for the OTP",
			ShouldShowMobileOtpScreen: refs.NewBoolRef(true),
		}
		if hasWebauthnCredential {
			res.ShouldOfferWebauthnMfaVerify = refs.NewBoolRef(true)
		}
		return res, side, nil
	}
	// Gate runs whenever MFA applies at all -- NOT scoped to "TOTP
	// specifically is available" (that was the I1 bypass: a WebAuthn-only
	// enforced-MFA server, EnableTOTPLogin=false, skipped this block
	// entirely and issued tokens unconditionally). Mirrors webauthn.go's
	// WebauthnLoginVerify, which calls resolveMFAGate unconditionally and
	// only conditions the TOTP-specific parts of the response on
	// isTOTPLoginEnabled below.
	if isMFAEnabled {
		totpVerified := factors.totp
		// The email/SMS-OTP branches above already returned for a usable OTP
		// factor, so any() here is exactly TOTP-or-passkey.
		gate := resolveMFAGate(
			effectiveMFAEnabled(p.Config, user),
			p.Config.EnforceMFA,
			factors.any(),
			user.HasSkippedMFASetupAt != nil,
		)
		switch gate {
		case mfaGateBlockVerify:
			expiresAt := time.Now().Add(3 * time.Minute).Unix()
			if err := p.setMFASession(meta, side, user.ID, expiresAt, rolesRequest, params.Scope...); err != nil {
				log.Debug().Msg("Failed to set mfa session")
				return nil, nil, err
			}
			res := &model.AuthResponse{Message: `Proceed to mfa verification`}
			// Defense-in-depth: totpVerified can only be true if a TOTP row
			// exists, but a server could have disabled TOTP login after the
			// row was created (stale enrollment). Don't offer a screen the
			// user can no longer complete.
			if totpVerified && isTOTPLoginEnabled {
				res.ShouldShowTotpScreen = refs.NewBoolRef(true)
			}
			if hasWebauthnCredential {
				res.ShouldOfferWebauthnMfaVerify = refs.NewBoolRef(true)
			}
			return res, side, nil
		case mfaGateBlockEnroll:
			expiresAt := time.Now().Add(3 * time.Minute).Unix()
			if err := p.setMFASession(meta, side, user.ID, expiresAt, rolesRequest, params.Scope...); err != nil {
				log.Debug().Msg("Failed to set mfa session")
				return nil, nil, err
			}
			res := &model.AuthResponse{
				Message:                     `Proceed to mfa setup`,
				ShouldOfferWebauthnMfaSetup: refs.NewBoolRef(p.Config.EnableWebauthnMFA),
				ShouldOfferEmailOtpMfaSetup: refs.NewBoolRef(p.Config.EnableEmailOTP && p.Config.IsEmailServiceEnabled),
				ShouldOfferSmsOtpMfaSetup:   refs.NewBoolRef(p.Config.EnableSMSOTP && p.Config.IsSMSServiceEnabled),
			}
			if isTOTPLoginEnabled {
				enrollment, err := p.generateTOTPEnrollment(ctx, user.ID)
				if err != nil {
					log.Debug().Msg("Failed to generate totp")
					return nil, nil, err
				}
				res.ShouldShowTotpScreen = refs.NewBoolRef(true)
				res.AuthenticatorScannerImage = refs.NewStringRef(enrollment.ScannerImage)
				res.AuthenticatorSecret = refs.NewStringRef(enrollment.Secret)
				res.AuthenticatorRecoveryCodes = enrollment.RecoveryCodes
			}
			return res, side, nil
		case mfaGateOfferAll:
			expiresAt := time.Now().Add(3 * time.Minute).Unix()
			if err := p.setMFASession(meta, side, user.ID, expiresAt, rolesRequest, params.Scope...); err != nil {
				log.Debug().Msg("Failed to set mfa session")
				return nil, nil, err
			}
			res := &model.AuthResponse{
				Message:                     `Proceed to mfa setup`,
				ShouldOfferWebauthnMfaSetup: refs.NewBoolRef(p.Config.EnableWebauthnMFA),
				ShouldOfferEmailOtpMfaSetup: refs.NewBoolRef(p.Config.EnableEmailOTP && p.Config.IsEmailServiceEnabled),
				ShouldOfferSmsOtpMfaSetup:   refs.NewBoolRef(p.Config.EnableSMSOTP && p.Config.IsSMSServiceEnabled),
			}
			if isTOTPLoginEnabled {
				enrollment, err := p.generateTOTPEnrollment(ctx, user.ID)
				if err != nil {
					log.Debug().Msg("Failed to generate totp for optional setup")
					return nil, nil, err
				}
				res.ShouldShowTotpScreen = refs.NewBoolRef(true)
				res.AuthenticatorScannerImage = refs.NewStringRef(enrollment.ScannerImage)
				res.AuthenticatorSecret = refs.NewStringRef(enrollment.Secret)
				res.AuthenticatorRecoveryCodes = enrollment.RecoveryCodes
			}
			return res, side, nil
		case mfaGateSkippedSetup:
			side.OfferMFASetupQuiet = true
		case mfaGateNone:
			// fall through, nothing to do
		}
	}

	code := ""
	codeChallenge := ""
	nonce := ""
	oidcNonce := ""
	authorizeRedirectURI := ""
	authorizeResource := ""
	authorizeClientID := ""
	if params.State != nil {
		// Get state from store
		authorizeState, _ := p.MemoryStoreProvider.GetState(codestate.AuthorizeStateKey(refs.StringValue(params.State)))
		if authorizeState != "" {
			// One owner for this positional format — see internal/codestate.
			if codestate.HasCode(authorizeState) {
				// A code is bound only for the browser that made the
				// /authorize request: the state is caller-supplied and its
				// initiator already holds the code (GHSA-pfmh-jvpm-mfww).
				if as := codestate.DecodeAuthorize(authorizeState); as.BoundToBrowser(cookie.GetAuthorizeBindingFromRequest(meta.Request)) {
					code = as.Code
					codeChallenge = as.Challenge
					oidcNonce = as.Nonce
					authorizeRedirectURI = as.RedirectURI
					authorizeResource = as.Resource
					authorizeClientID = as.ClientID
				}
			} else {
				nonce = codestate.DecodeAuthorize(authorizeState).Nonce
			}
			_ = p.MemoryStoreProvider.RemoveState(codestate.AuthorizeStateKey(refs.StringValue(params.State)))
		}
	}

	if nonce == "" {
		nonce = uuid.New().String()
	}
	hostname := meta.HostURL
	// TokenProvider.CreateAuthToken takes *gin.Context but doesn't read from
	// it (only AccessToken-getter and ID-token-getter helpers in the same
	// file do). Synthesize a minimal gin.Context wrapping the inbound
	// *http.Request so the call works for both gin and non-gin transports.
	// TODO(grpc): refactor TokenProvider to take *http.Request directly.
	gcShim := &gin.Context{Request: meta.Request}
	authToken, err := p.TokenProvider.CreateAuthToken(gcShim, &token.AuthTokenConfig{
		User:        user,
		Roles:       roles,
		Scope:       scope,
		Nonce:       nonce,
		OIDCNonce:   oidcNonce,
		Code:        code,
		LoginMethod: constants.AuthRecipeMethodBasicAuth,
		HostName:    hostname,
	})
	if err != nil {
		log.Debug().Msg("Failed to create auth token")
		return nil, nil, err
	}

	// Code challenge could be optional if PKCE flow is not used
	if code != "" {
		if err := p.MemoryStoreProvider.SetState(code, codestate.EncodeCode(codestate.Code{
			Challenge:   codeChallenge,
			Session:     authToken.FingerPrintHash,
			Nonce:       oidcNonce,
			RedirectURI: authorizeRedirectURI,
			Resource:    authorizeResource,
			ClientID:    authorizeClientID,
		})); err != nil {
			log.Debug().Msg("Failed to set state")
			return nil, nil, err
		}
	}

	expiresIn := authToken.AccessToken.ExpiresAt - time.Now().Unix()
	if expiresIn <= 0 {
		expiresIn = 1
	}

	res := &model.AuthResponse{
		Message:     `Logged in successfully`,
		AccessToken: &authToken.AccessToken.Token,
		IDToken:     &authToken.IDToken.Token,
		ExpiresIn:   &expiresIn,
		User:        user.AsAPIUser(),
	}
	for _, c := range cookie.BuildSessionCookies(meta.HostURL, authToken.FingerPrintHash, p.Config.AppCookieSecure, cookie.ParseSameSite(p.Config.AppCookieSameSite)) {
		side.AddCookie(c)
	}
	sessionStoreKey := constants.AuthRecipeMethodBasicAuth + ":" + user.ID
	_ = p.MemoryStoreProvider.SetUserSession(sessionStoreKey, constants.TokenTypeSessionToken+"_"+authToken.FingerPrint, crypto.HashSessionValue(authToken.FingerPrintHash), authToken.SessionTokenExpiresAt)
	_ = p.MemoryStoreProvider.SetUserSession(sessionStoreKey, constants.TokenTypeAccessToken+"_"+authToken.FingerPrint, crypto.HashSessionValue(authToken.AccessToken.Token), authToken.AccessToken.ExpiresAt)

	if authToken.RefreshToken != nil {
		res.RefreshToken = &authToken.RefreshToken.Token
		_ = p.MemoryStoreProvider.SetUserSession(sessionStoreKey, constants.TokenTypeRefreshToken+"_"+authToken.FingerPrint, crypto.HashSessionValue(authToken.RefreshToken.Token), authToken.RefreshToken.ExpiresAt)
	}
	if err := watch.EndIfRevoked(sessionStoreKey, authToken.FingerPrint); err != nil {
		log.Debug().Err(err).Msg("Sessions were revoked during login")
		if errors.Is(err, memory_store.ErrRevoked) {
			return nil, nil, Unauthenticated(loginGenericErrMsg)
		}
		return nil, nil, err
	}

	asyncutil.Go(p.Log, func() {
		ctx := context.WithoutCancel(ctx)
		// Register event
		if isEmailLogin {
			_ = p.EventsProvider.RegisterEvent(ctx, constants.UserLoginWebhookEvent, constants.AuthRecipeMethodBasicAuth, user)
		} else {
			_ = p.EventsProvider.RegisterEvent(ctx, constants.UserLoginWebhookEvent, constants.AuthRecipeMethodMobileBasicAuth, user)
		}
		// Record session
		_ = p.StorageProvider.AddSession(ctx, &schemas.Session{
			UserID:    user.ID,
			UserAgent: meta.UserAgent,
			IP:        meta.IPAddress,
		})
	})
	metrics.RecordAuthEvent(metrics.EventLogin, metrics.StatusSuccess)
	metrics.ActiveSessions.Inc()
	p.AuditProvider.LogEvent(audit.Event{
		Action:   constants.AuditLoginSuccessEvent,
		Protocol: meta.Protocol, ActorID: user.ID,
		ActorType:    constants.AuditActorTypeUser,
		ActorEmail:   refs.StringValue(user.Email),
		ResourceType: constants.AuditResourceTypeSession,
		ResourceID:   user.ID,
		IPAddress:    meta.IPAddress,
		UserAgent:    meta.UserAgent,
	})

	return res, side, nil
}

// passwordLoginMethod names the password login for audit metadata.
func passwordLoginMethod(isEmailLogin bool) string {
	if isEmailLogin {
		return constants.AuthRecipeMethodBasicAuth
	}
	return constants.AuthRecipeMethodMobileBasicAuth
}

// mfaFactorSet is the set of a user's verified second factors that a login
// can actually challenge right now. See usableMFAFactors.
type mfaFactorSet struct {
	totp     bool
	webauthn bool
	emailOTP bool
	smsOTP   bool
}

// any reports whether the user has at least one usable verified factor, which
// makes the MFA gate a verification (mfaGateBlockVerify), never an enrolment.
func (f mfaFactorSet) any() bool {
	return f.totp || f.webauthn || f.emailOTP || f.smsOTP
}

// usableMFAFactors is the single definition of "usable verified second factor"
// shared by Login's gate, the SSO/social-login gate, SkipMFASetup and
// mfaSessionMayEnrollFactor:
//
//   - a verified TOTP authenticator, or a registered passkey;
//   - a verified email-OTP factor only while MFA applies to the user (or is
//     enforced) and email OTP is enabled with a working email service;
//   - a verified SMS-OTP factor only while MFA applies to the user (or is
//     enforced) and SMS OTP is enabled with a working SMS service.
//
// An OTP factor whose channel has since been switched off cannot be
// challenged, so Login treats the user as having no factor and offers setup;
// the setup endpoints must then agree, or the user is stuck. Lookup errors
// count as "no factor" here, so a caller that decides on a login by the answer
// must use lookupMFAFactors instead.
func (p *provider) usableMFAFactors(ctx context.Context, user *schemas.User) mfaFactorSet {
	f, _ := p.lookupMFAFactors(ctx, user)
	return f
}

// lookupMFAFactors is usableMFAFactors that also reports a failed lookup, so
// a storage fault is never mistaken for "this user has no second factor".
func (p *provider) lookupMFAFactors(ctx context.Context, user *schemas.User) (mfaFactorSet, error) {
	var f mfaFactorSet
	var errs []error
	verified := func(method string) bool {
		a, err := p.StorageProvider.GetAuthenticatorDetailsByUserId(ctx, user.ID, method)
		if err != nil && !storage.IsNotFound(err) {
			errs = append(errs, err)
		}
		return err == nil && a != nil && a.VerifiedAt != nil
	}
	f.totp = verified(constants.EnvKeyTOTPAuthenticator)
	creds, err := p.StorageProvider.ListWebauthnCredentialsByUserID(ctx, user.ID)
	if err != nil {
		errs = append(errs, err)
	}
	f.webauthn = len(creds) > 0
	// --enforce-mfa overrides the user's own opt-out (resolveMFAGate), so an
	// enforced login must still challenge the OTP factor they already have:
	// treating it as absent would offer enrolment of a new factor instead.
	otpApplies := (effectiveMFAEnabled(p.Config, user) || p.Config.EnforceMFA) && p.Config.EnableMFA
	if otpApplies && p.Config.EnableEmailOTP && p.Config.IsEmailServiceEnabled {
		f.emailOTP = verified(constants.EnvKeyEmailOTPAuthenticator)
	}
	if otpApplies && p.Config.EnableSMSOTP && p.Config.IsSMSServiceEnabled {
		f.smsOTP = verified(constants.EnvKeySMSOTPAuthenticator)
	}
	return f, errors.Join(errs...)
}
