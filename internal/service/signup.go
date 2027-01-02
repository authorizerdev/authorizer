package service

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/authorizerdev/authorizer/internal/asyncutil"
	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/codestate"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/cookie"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/metrics"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/token"
	"github.com/authorizerdev/authorizer/internal/utils"
	"github.com/authorizerdev/authorizer/internal/validators"
)

// SignUp registers a new user. Public — no authentication required.
//
// Transport-agnostic: takes a RequestMetadata (host, IP, UA) instead of
// reaching into gin.Context, and returns cookie side-effects for the
// transport to apply.
// signupVerificationSentMessage is returned BOTH when a signup succeeds and
// when the address is already taken. The two must stay byte-identical or the
// account-existence oracle comes back; keeping the string in one place is what
// stops them drifting.
const signupVerificationSentMessage = `Verification email has been sent. Please check your inbox`

func (p *provider) SignUp(ctx context.Context, meta RequestMetadata, params *model.SignUpRequest) (*model.AuthResponse, *ResponseSideEffects, error) {
	log := p.Log.With().Str("func", "SignUp").Logger()
	side := &ResponseSideEffects{}

	// One mailbox, one account: the address is stored and compared in its
	// normalised (trimmed, lower-cased) form, as magic-link login already does.
	email := schemas.NormalizeEmail(refs.StringValue(params.Email))
	phoneNumber := strings.TrimSpace(refs.StringValue(params.PhoneNumber))
	if email == "" && phoneNumber == "" {
		log.Debug().Msg("Email or phone number is required")
		return nil, nil, InvalidArgument("email or phone number is required")
	}

	isSignupEnabled := p.Config.EnableSignup
	if !isSignupEnabled {
		log.Debug().Msg("Signup is disabled")
		return nil, nil, FailedPrecondition("signup is disabled for this instance")
	}

	isBasicAuthEnabled := p.Config.EnableBasicAuthentication
	isMobileBasicAuthEnabled := p.Config.EnableMobileBasicAuthentication
	if params.ConfirmPassword != params.Password {
		log.Debug().Msg("Passwords do not match")
		return nil, nil, InvalidArgument("password and confirm password does not match")
	}
	if err := validators.IsValidPassword(params.Password, !p.Config.EnableStrongPassword); err != nil {
		log.Debug().Msg("Invalid password")
		return nil, nil, InvalidArgument(err.Error())
	}

	log = log.With().Str("email", email).Str("phone_number", phoneNumber).Logger()
	isEmailSignup := email != ""
	isMobileSignup := phoneNumber != ""
	if !isBasicAuthEnabled && isEmailSignup {
		log.Debug().Msg("Basic authentication is disabled")
		return nil, nil, FailedPrecondition("basic authentication is disabled for this instance")
	}
	if !isMobileBasicAuthEnabled && isMobileSignup {
		log.Debug().Msg("Mobile basic authentication is disabled")
		return nil, nil, FailedPrecondition("mobile basic authentication is disabled for this instance")
	}
	if isEmailSignup && !validators.IsValidEmail(email) {
		log.Debug().Msg("Invalid email")
		return nil, nil, InvalidArgument("invalid email address")
	}
	if isMobileSignup && (phoneNumber == "" || len(phoneNumber) < 10) {
		log.Debug().Msg("Invalid phone number")
		return nil, nil, InvalidArgument("invalid phone number")
	}
	// find user with email / phone number
	// Validate the requested roles before looking the address up: a registered
	// address and a new one must get the same answer, so nothing that rejects
	// a request may run only for one of them.
	inputRoles := params.Roles
	if len(inputRoles) > 0 {
		// check if roles exists
		roles := p.Config.Roles
		if !validators.IsValidRoles(inputRoles, roles) {
			log.Debug().Strs("roles", params.Roles).Msg("Invalid roles")
			return nil, nil, InvalidArgument("invalid roles")
		}
		// Explicit protected-role rejection, not just reliance on Roles/
		// ProtectedRoles staying disjoint (http_handlers/oauth_callback.go
		// already defends this way; self-registration via signup must too).
		for _, r := range inputRoles {
			if utils.StringSliceContains(p.Config.ProtectedRoles, r) {
				log.Debug().Strs("roles", params.Roles).Msg("Invalid roles: protected role requested")
				return nil, nil, InvalidArgument("invalid roles")
			}
		}
	} else {
		inputRoles = p.Config.DefaultRoles
	}
	// The redirect URI is used only for the verification email, so it is
	// checked only when one is sent.
	if params.RedirectURI != nil && isEmailSignup && p.Config.EnableEmailVerification && p.Config.IsEmailServiceEnabled &&
		!validators.IsValidRedirectURI(*params.RedirectURI, p.Config.AllowedOrigins, meta.HostURL) {
		log.Debug().Msg("Invalid redirect URI")
		return nil, nil, InvalidArgument("invalid redirect URI")
	}
	if isEmailSignup {
		existingUser, err := p.StorageProvider.GetUserByEmail(ctx, email)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to get user by email")
		}
		if existingUser != nil && (existingUser.EmailVerifiedAt != nil || existingUser.ID != "") {
			log.Debug().Msg("Email is already signed up.")
			p.performDecoySignupHash()
			// Timing was already equalised above, but the RESPONSE still
			// differed — a distinct error for a taken address versus
			// "check your inbox" for a free one is a plain account-existence
			// oracle, usable to build a targeted phishing or
			// credential-stuffing list. Return the success wording verbatim
			// instead. This mirrors what ForgotPassword, ResendVerifyEmail and
			// MagicLinkLogin already do, and the anti-enumeration intent
			// AGENTS.md documents for VerifyEmail.
			//
			// Only possible when verification is enabled: with it off, a real
			// signup answers with tokens, so a collision is distinguishable by
			// shape no matter what the message says. That case keeps the
			// explicit error, since hiding it would be theatre.
			if p.Config.EnableEmailVerification {
				return &model.AuthResponse{Message: signupVerificationSentMessage}, nil, nil
			}
			return nil, nil, InvalidArgument("signup failed. please check your credentials or try a different method")
		}
	} else {
		existingUser, err := p.StorageProvider.GetUserByPhoneNumber(ctx, phoneNumber)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to get user by phone number")
		}
		if existingUser != nil && (existingUser.PhoneNumberVerifiedAt != nil || existingUser.ID != "") {
			log.Debug().Msg("Phone number is already signed up.")
			p.performDecoySignupHash()
			return nil, nil, InvalidArgument("signup failed. please check your credentials or try a different method")
		}
	}

	user := &schemas.User{}
	user.Roles = strings.Join(inputRoles, ",")
	password, err := crypto.HashPassword(p.PasswordHash, params.Password)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to hash password")
		return nil, nil, err
	}
	user.Password = &password
	if email != "" {
		user.SignupMethods = constants.AuthRecipeMethodBasicAuth
		user.Email = &email
	}
	if params.GivenName != nil {
		user.GivenName = params.GivenName
	}

	if params.FamilyName != nil {
		user.FamilyName = params.FamilyName
	}

	if params.MiddleName != nil {
		user.MiddleName = params.MiddleName
	}

	if params.Nickname != nil {
		user.Nickname = params.Nickname
	}

	if params.Gender != nil {
		user.Gender = params.Gender
	}

	if params.Birthdate != nil {
		user.Birthdate = params.Birthdate
	}

	if phoneNumber != "" {
		user.SignupMethods = constants.AuthRecipeMethodMobileBasicAuth
		user.PhoneNumber = refs.NewStringRef(phoneNumber)
	}

	if params.Picture != nil {
		user.Picture = params.Picture
	}

	// SignUpRequest has no is_multi_factor_auth_enabled field (removed from
	// the GraphQL schema and proto — security fix): signup is unauthenticated
	// and public (authorizer.v1.public = true), so the caller creating their
	// own account must never be able to also decide whether MFA applies to
	// it. user.IsMultiFactorAuthEnabled stays nil here, so effectiveMFAEnabled
	// falls back to the server's own --enable-*-mfa config — the only
	// override is the authenticated admin `_update_user` path (see
	// web/dashboard's Users page), which sets it directly on an existing
	// schemas.User.

	isMFAEnforced := p.Config.EnforceMFA
	if isMFAEnforced {
		user.IsMultiFactorAuthEnabled = refs.NewBoolRef(true)
	}

	if params.AppData != nil {
		appDataString := ""
		appDataBytes, err := json.Marshal(params.AppData)
		if err != nil {
			log.Debug().Msg("failed to marshall source app_data")
			return nil, nil, InvalidArgument("malformed app_data")
		}
		appDataString = string(appDataBytes)
		user.AppData = &appDataString
	}
	isEmailServiceEnabled := p.Config.IsEmailServiceEnabled
	isEmailVerificationEnabled := p.Config.EnableEmailVerification && isEmailServiceEnabled
	if !isEmailVerificationEnabled && isEmailSignup {
		now := time.Now().Unix()
		user.EmailVerifiedAt = &now
	}
	isSMSServiceEnabled := p.Config.IsSMSServiceEnabled
	isPhoneVerificationEnabled := p.Config.EnablePhoneVerification && isSMSServiceEnabled
	if !isPhoneVerificationEnabled && isMobileSignup {
		now := time.Now().Unix()
		user.PhoneNumberVerifiedAt = &now
	}
	user, err = p.StorageProvider.AddUser(ctx, user)
	if err != nil {
		log.Debug().Err(err).Msg("failed to add user")
		// The pre-checks above cover only the identifier being signed up
		// with (an email signup's phone number is not checked), and they race
		// with concurrent signups. A conflict then surfaces as a backend error;
		// report it with the same wording the phone pre-check uses instead of
		// a masked 500. A lost race on the email keeps the anti-enumeration
		// answer of the email pre-check.
		emailTaken, phoneTaken := identifierConflict(err)
		if p.Config.EnableEmailVerification && (emailTaken || p.userIdentifierTaken(ctx, email, "")) {
			return &model.AuthResponse{Message: signupVerificationSentMessage}, nil, nil
		}
		if emailTaken || phoneTaken || p.userIdentifierTaken(ctx, email, phoneNumber) {
			return nil, nil, InvalidArgument("signup failed. please check your credentials or try a different method")
		}
		return nil, nil, err
	}

	// Emit user.created and user.signup HERE — the moment the account exists —
	// not at token issuance further down.
	//
	// Every path below this point can return early: the email-verification
	// branch returns "check your inbox", the phone branch returns its OTP
	// prompt, and the MFA gate returns "Proceed to mfa setup". Since 2.4.0 MFA
	// is on by DEFAULT, so that gate fires for ordinary signups and the
	// emissions that used to sit at the bottom of this function became
	// unreachable — a default install emitted NO signup webhook at all, and
	// with email verification on it emitted only user.created. Integrations
	// that provision on signup (CRM records, welcome mail, seat accounting)
	// silently never ran.
	//
	// Emitting at creation also gives the events one unambiguous meaning:
	// "a new account now exists". user.login stays at token issuance, because
	// that is a separate fact — a user who abandons MFA setup has signed up
	// but not logged in, and the events should say exactly that.
	loginMethod := constants.AuthRecipeMethodBasicAuth
	if isMobileSignup {
		loginMethod = constants.AuthRecipeMethodMobileBasicAuth
	}
	asyncutil.Go(p.Log, func() {
		ctx := context.WithoutCancel(ctx)
		_ = p.EventsProvider.RegisterEvent(ctx, constants.UserCreatedWebhookEvent, loginMethod, user)
		_ = p.EventsProvider.RegisterEvent(ctx, constants.UserSignUpWebhookEvent, loginMethod, user)
	})

	roles := strings.Split(user.Roles, ",")
	userToReturn := user.AsAPIUser()
	hostname := meta.HostURL
	if isEmailVerificationEnabled && isEmailSignup {
		// insert verification request
		_, nonceHash, err := utils.GenerateNonce()
		if err != nil {
			log.Debug().Err(err).Msg("Failed to generate nonce")
			return nil, nil, err
		}
		verificationType := constants.VerificationTypeBasicAuthSignup
		redirectURL := hostname + "/app"
		if params.RedirectURI != nil {
			redirectURL = *params.RedirectURI // validated before the user was created
		}
		verificationToken, err := p.TokenProvider.CreateVerificationToken(&token.AuthTokenConfig{
			Nonce:       nonceHash,
			HostName:    hostname,
			User:        user,
			LoginMethod: constants.AuthRecipeMethodBasicAuth,
		}, redirectURL, verificationType)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to create verification token")
			return nil, nil, err
		}
		_, err = p.StorageProvider.AddVerificationRequest(ctx, &schemas.VerificationRequest{
			Token:       verificationToken,
			Identifier:  verificationType,
			ExpiresAt:   time.Now().Add(time.Minute * 30).Unix(),
			Email:       email,
			Nonce:       nonceHash,
			RedirectURI: redirectURL,
		})
		if err != nil {
			log.Debug().Err(err).Msg("Failed to add verification request")
			return nil, nil, err
		}
		// exec it as go routine so that we can reduce the api latency
		asyncutil.Go(p.Log, func() {
			_ = p.EmailProvider.SendEmail([]string{email}, constants.VerificationTypeBasicAuthSignup, map[string]interface{}{
				"user":             user.ToMap(),
				"organization":     utils.GetOrganization(p.Config),
				"verification_url": utils.GetEmailVerificationURL(verificationToken, hostname, redirectURL, nil),
			})
		})

		return &model.AuthResponse{
			Message: signupVerificationSentMessage,
		}, side, nil
	} else if isPhoneVerificationEnabled && isMobileSignup {
		duration, _ := time.ParseDuration("10m")
		smsCode, err := utils.GenerateOTP()
		if err != nil {
			log.Debug().Err(err).Msg("Failed to generate OTP")
			return nil, nil, err
		}
		smsBody := strings.Builder{}
		smsBody.WriteString("Your verification code is: ")
		smsBody.WriteString(smsCode)
		expiresAt := time.Now().Add(duration).Unix()
		// Store the HMAC digest of the OTP; smsCode (plaintext) is sent
		// over SMS by the existing smsBody above.
		_, err = p.StorageProvider.UpsertOTP(ctx, &schemas.OTP{
			Email:       refs.StringValue(user.Email),
			PhoneNumber: phoneNumber,
			Otp:         crypto.HashOTPFor(constants.EnvKeySMSOTPAuthenticator, smsCode, p.Config.EncryptionKey),
			ExpiresAt:   expiresAt,
		})
		if err != nil {
			log.Debug().Err(err).Msg("error while upserting OTP")
			return nil, nil, err
		}
		mfaSession := uuid.NewString()
		// The phone number is not verified yet, so the session is Challenge:
		// it completes only through verify_otp with the OTP just sent, and
		// cannot be used to skip MFA setup or enroll a factor instead.
		err = p.MemoryStoreProvider.SetMfaSession(user.ID, mfaSession, constants.MFASessionPurposeChallenge, expiresAt)
		if err != nil {
			log.Debug().Err(err).Msg("Failed to add mfasession")
			return nil, nil, err
		}
		for _, c := range cookie.BuildMfaSessionCookies(hostname, mfaSession, p.Config.AppCookieSecure, expiresAt) {
			side.AddCookie(c)
		}
		asyncutil.Go(p.Log, func() {
			_ = p.SMSProvider.SendSMS(phoneNumber, smsBody.String())
		})
		return &model.AuthResponse{
			Message:                   "Please check the OTP in your inbox",
			ShouldShowMobileOtpScreen: refs.NewBoolRef(true),
		}, side, nil
	}
	scope := []string{"openid", "email", "profile"}
	if len(params.Scope) > 0 {
		scope = params.Scope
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
	// Gate runs whenever MFA applies at all -- NOT scoped to "TOTP
	// specifically is available" (I1: a WebAuthn-only enforced-MFA server,
	// EnableTOTPLogin=false, skipped this block entirely and issued tokens
	// unconditionally). Mirrors login.go's own guard/switch, which mirrors
	// webauthn.go's WebauthnLoginVerify: resolveMFAGate runs unconditionally
	// and only the TOTP-specific parts of the response are conditioned on
	// p.Config.EnableTOTPLogin (AuthenticatorProvider is nil, and
	// generateTOTPEnrollment panics, whenever EnableTOTPLogin is off).
	if p.Config.EnableMFA {
		gate := resolveMFAGate(effectiveMFAEnabled(p.Config, user), p.Config.EnforceMFA, false, false)
		switch gate {
		case mfaGateOfferAll, mfaGateBlockEnroll:
			expiresAt := time.Now().Add(3 * time.Minute).Unix()
			if err := p.setMFASession(meta, side, user.ID, expiresAt, nil, params.Scope...); err != nil {
				log.Debug().Err(err).Msg("Failed to set mfa session")
				return nil, nil, err
			}
			res := &model.AuthResponse{
				Message:                     `Proceed to mfa setup`,
				ShouldOfferWebauthnMfaSetup: refs.NewBoolRef(p.Config.EnableWebauthnMFA),
				ShouldOfferEmailOtpMfaSetup: refs.NewBoolRef(p.Config.EnableEmailOTP && p.Config.IsEmailServiceEnabled),
				ShouldOfferSmsOtpMfaSetup:   refs.NewBoolRef(p.Config.EnableSMSOTP && p.Config.IsSMSServiceEnabled),
			}
			if p.Config.EnableTOTPLogin {
				enrollment, err := p.generateTOTPEnrollment(ctx, user.ID)
				if err != nil {
					log.Debug().Err(err).Msg("Failed to generate totp")
					return nil, nil, err
				}
				res.ShouldShowTotpScreen = refs.NewBoolRef(true)
				res.AuthenticatorScannerImage = refs.NewStringRef(enrollment.ScannerImage)
				res.AuthenticatorSecret = refs.NewStringRef(enrollment.Secret)
				res.AuthenticatorRecoveryCodes = enrollment.RecoveryCodes
			}
			return res, side, nil
		case mfaGateNone, mfaGateBlockVerify, mfaGateSkippedSetup:
			// A brand-new signup can never be mfaGateBlockVerify (no
			// authenticator exists yet) or mfaGateSkippedSetup (HasSkippedMFASetupAt
			// can't be set yet) — resolveMFAGate is called here with both
			// authenticatorVerified and hasSkippedSetup hardcoded false, so only
			// mfaGateNone and mfaGateOfferAll/mfaGateBlockEnroll are reachable.
			// Fall through to normal token issuance below.
		}
	}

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
		log.Debug().Err(err).Msg("Failed to create auth token")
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
			log.Debug().Err(err).Msg("SetState failed")
			return nil, nil, err
		}
	}

	expiresIn := authToken.AccessToken.ExpiresAt - time.Now().Unix()
	if expiresIn <= 0 {
		expiresIn = 1
	}

	res := &model.AuthResponse{
		Message:     `Signed up successfully.`,
		AccessToken: &authToken.AccessToken.Token,
		ExpiresIn:   &expiresIn,
		User:        userToReturn,
	}

	sessionKey := constants.AuthRecipeMethodBasicAuth + ":" + user.ID
	for _, c := range cookie.BuildSessionCookies(hostname, authToken.FingerPrintHash, p.Config.AppCookieSecure, cookie.ParseSameSite(p.Config.AppCookieSameSite)) {
		side.AddCookie(c)
	}
	_ = p.MemoryStoreProvider.SetUserSession(sessionKey, constants.TokenTypeSessionToken+"_"+authToken.FingerPrint, crypto.HashSessionValue(authToken.FingerPrintHash), authToken.SessionTokenExpiresAt)
	_ = p.MemoryStoreProvider.SetUserSession(sessionKey, constants.TokenTypeAccessToken+"_"+authToken.FingerPrint, crypto.HashSessionValue(authToken.AccessToken.Token), authToken.AccessToken.ExpiresAt)

	if authToken.RefreshToken != nil {
		res.RefreshToken = &authToken.RefreshToken.Token
		_ = p.MemoryStoreProvider.SetUserSession(sessionKey, constants.TokenTypeRefreshToken+"_"+authToken.FingerPrint, crypto.HashSessionValue(authToken.RefreshToken.Token), authToken.RefreshToken.ExpiresAt)
	}

	ipAddress := meta.IPAddress
	userAgent := meta.UserAgent
	asyncutil.Go(p.Log, func() {
		ctx := context.WithoutCancel(ctx)
		// Only user.login here. user.created and user.signup already fired at
		// account creation above — this point is reached solely when a token
		// is issued straight away (no email/phone verification, no MFA offer),
		// so it is the one place that adds "and they are now logged in".
		_ = p.EventsProvider.RegisterEvent(ctx, constants.UserLoginWebhookEvent, loginMethod, user)

		if err := p.StorageProvider.AddSession(ctx, &schemas.Session{
			UserID:    user.ID,
			UserAgent: userAgent,
			IP:        ipAddress,
		}); err != nil {
			log.Debug().Err(err).Msg("Failed to add session")
		}
	})
	metrics.RecordAuthEvent(metrics.EventSignup, metrics.StatusSuccess)
	metrics.ActiveSessions.Inc()
	p.AuditProvider.LogEvent(audit.Event{
		Action:   constants.AuditSignupEvent,
		Protocol: meta.Protocol, ActorID: user.ID,
		ActorType:    constants.AuditActorTypeUser,
		ActorEmail:   refs.StringValue(user.Email),
		ResourceType: constants.AuditResourceTypeUser,
		ResourceID:   user.ID,
		IPAddress:    ipAddress,
		UserAgent:    userAgent,
	})

	return res, side, nil
}
