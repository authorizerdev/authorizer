package service

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/authorizerdev/authorizer/internal/asyncutil"
	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/metrics"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/token"
	"github.com/authorizerdev/authorizer/internal/utils"
	"github.com/authorizerdev/authorizer/internal/validators"
)

// genericMagicLinkMessage is returned on every non-error path (and on the
// account-revoked path) so a caller cannot probe whether an account exists.
const genericMagicLinkMessage = `If an account exists for this email, a magic link has been sent. Please check your inbox. If you don't receive it within a few minutes, double-check the email address for typos.`

// MagicLinkLogin logs a user in via a magic link, creating the user on the fly
// when signup is enabled. Transport-agnostic port of
// graphqlProvider.MagicLinkLogin.
//
// Permissions: none.
func (p *provider) MagicLinkLogin(ctx context.Context, meta RequestMetadata, params *model.MagicLinkLoginRequest) (*model.Response, *ResponseSideEffects, error) {
	log := p.Log.With().Str("func", "MagicLinkLogin").Logger()

	isMagicLinkLoginEnabled := p.Config.EnableMagicLinkLogin
	if !isMagicLinkLoginEnabled {
		log.Debug().Msg("Magic link login is disabled")
		return nil, nil, FailedPrecondition(`magic link login is disabled for this instance`)
	}

	// Trimmed, not lower-cased: storage resolves the address case-insensitively,
	// and an older account stored in mixed case is only found by its exact form.
	params.Email = strings.TrimSpace(params.Email)
	log = log.With().Str("email", params.Email).Logger()

	if !validators.IsValidEmail(params.Email) {
		log.Debug().Msg("Invalid email address")
		return nil, nil, InvalidArgument(`invalid email address`)
	}

	// Validate redirect_uri on every request, not only when it is stored for
	// the emailed link: clients navigate to it once this call succeeds. An
	// empty value means "not supplied", as before. Checked before any user is
	// created or updated. The server's own origin is always accepted (the "*"
	// rule: http(s) on this host only): the hosted login UI sends its own /app
	// URL here, and an allow-list written for CORS often omits the server.
	if redirectURI := refs.StringValue(params.RedirectURI); redirectURI != "" &&
		!validators.IsValidRedirectURI(redirectURI, p.Config.AllowedOrigins, meta.HostURL) &&
		!validators.IsValidRedirectURI(redirectURI, []string{"*"}, meta.HostURL) {
		log.Debug().Msg("Invalid redirect URI")
		return nil, nil, InvalidArgument("invalid redirect URI")
	}

	inputRoles := []string{}
	user := &schemas.User{
		Email: refs.NewStringRef(params.Email),
	}

	// find user with email
	existingUser, err := p.StorageProvider.GetUserByEmail(ctx, params.Email)
	if err != nil {
		isSignupEnabled := p.Config.EnableSignup
		if !isSignupEnabled {
			log.Debug().Msg("Signup is disabled")
			return nil, nil, FailedPrecondition(`signup is disabled for this instance`)
		}

		user.SignupMethods = constants.AuthRecipeMethodMagicLinkLogin
		// define roles for new user
		if len(params.Roles) > 0 {
			// check if roles exists
			roles := p.Config.Roles
			if !validators.IsValidRoles(params.Roles, roles) {
				log.Debug().Msg("Invalid roles")
				return nil, nil, InvalidArgument(`invalid roles`)
			}
			// Explicit protected-role rejection — same rationale as signup.go;
			// this new-user branch must not rely on Roles/ProtectedRoles
			// staying disjoint by operator convention.
			hasProtectedRole := false
			for _, r := range params.Roles {
				if utils.StringSliceContains(p.Config.ProtectedRoles, r) {
					hasProtectedRole = true
				}
			}
			if hasProtectedRole {
				log.Debug().Msg("Invalid roles: protected role requested")
				return nil, nil, InvalidArgument(`invalid roles`)
			}
			inputRoles = params.Roles
		} else {
			inputRoles = p.Config.DefaultRoles
		}

		params.Email = schemas.NormalizeEmail(params.Email)
		user.Email = refs.NewStringRef(params.Email)
		user.Roles = strings.Join(inputRoles, ",")
		created, err := p.StorageProvider.AddUser(ctx, user)
		if err != nil {
			// The address is already held: another request created it
			// concurrently, or older accounts store case variants of it. That
			// request (or the account's own address) gets the link; answer as
			// for any address, without announcing an account this call did not
			// create. See conflict.go.
			if emailTaken, _ := identifierConflict(err); emailTaken || p.userIdentifierTaken(ctx, params.Email, "") {
				log.Debug().Msg("address already held; no magic link issued by this request")
				return &model.Response{Message: genericMagicLinkMessage}, nil, nil
			}
			log.Debug().Err(err).Msg("Failed to add user")
			return nil, nil, err
		}
		user = created
		asyncutil.Go(p.Log, func() {
			ctx := context.WithoutCancel(ctx)
			_ = p.EventsProvider.RegisterEvent(ctx, constants.UserCreatedWebhookEvent, constants.AuthRecipeMethodMagicLinkLogin, user)
		})
	} else {
		user = existingUser
		// Address the link, its request row and its token to the account's
		// stored address, whatever case the caller typed.
		params.Email = refs.StringValue(existingUser.Email)
		// There multiple scenarios with roles here in magic link login
		// 1. user has access to protected roles + roles and trying to login
		// 2. user has not signed up for one of the available role but trying to signup.
		// 		Need to modify roles in this case

		if user.RevokedTimestamp != nil {
			// Do not reveal that the account exists but is revoked. Return the
			// same generic "magic link sent" response a successful path would
			// return; the real reason is recorded at debug level.
			log.Debug().Str("reason", "account_revoked").Msg("magic link silently dropped")
			metrics.RecordSecurityEvent("account_revoked", "magic_link_login")
			p.auditLoginFailed(meta, user, constants.AuthRecipeMethodMagicLinkLogin, auditReasonAccountRevoked)
			return &model.Response{
				Message: genericMagicLinkMessage,
			}, nil, nil
		}

		// find the unassigned roles
		if len(params.Roles) <= 0 {
			inputRolesString := p.Config.DefaultRoles
			inputRoles = inputRolesString
		}
		existingRoles := strings.Split(existingUser.Roles, ",")
		unasignedRoles := []string{}
		for _, ir := range inputRoles {
			if !utils.StringSliceContains(existingRoles, ir) {
				unasignedRoles = append(unasignedRoles, ir)
			}
		}

		if len(unasignedRoles) > 0 {
			// check if it contains protected unassigned role
			hasProtectedRole := false
			protectedRoles := p.Config.ProtectedRoles
			for _, ur := range unasignedRoles {
				if utils.StringSliceContains(protectedRoles, ur) {
					hasProtectedRole = true
				}
			}

			if hasProtectedRole {
				log.Debug().Msg("Protected roles cannot be assigned")
				return nil, nil, InvalidArgument(`invalid roles`)
			} else {
				user.Roles = existingUser.Roles + "," + strings.Join(unasignedRoles, ",")
			}
		} else {
			user.Roles = existingUser.Roles
		}

		signupMethod := existingUser.SignupMethods
		if !strings.Contains(signupMethod, constants.AuthRecipeMethodMagicLinkLogin) {
			signupMethod = signupMethod + "," + constants.AuthRecipeMethodMagicLinkLogin
		}

		user.SignupMethods = signupMethod
		user, err = p.StorageProvider.UpdateUser(ctx, user)
		if err != nil {
			log.Debug().Msg("Failed to update user")
			return nil, nil, errors.New("failed to update user")
		}
	}

	hostname := meta.HostURL
	// Matches signup.go's isEmailVerificationEnabled guard: without also
	// requiring IsEmailServiceEnabled (SMTP fully configured, including a
	// sender email), this branch would still create a VerificationRequest
	// row and fire an async SendEmail that's guaranteed to fail - the
	// caller gets a success message, but no email is ever deliverable and
	// the failure is only visible at debug log level.
	isEmailVerificationEnabled := p.Config.EnableEmailVerification && p.Config.IsEmailServiceEnabled
	if isEmailVerificationEnabled {
		// insert verification request
		_, nonceHash, err := utils.GenerateNonce()
		if err != nil {
			log.Debug().Msg("Failed to generate nonce")
			return nil, nil, err
		}
		// roles/state/scope travel as top-level parameters of the emailed
		// /verify_email link, which is where VerifyEmailHandler reads them.
		// They used to be appended to the redirect URI itself, so the
		// redirect_uri /verify_email received was "<uri>?roles=..." and never
		// exactly matched a --redirect-uris entry. The redirect URI is now
		// stored and sent exactly as the caller supplied it.
		linkParams := url.Values{}
		linkParams.Set("roles", strings.Join(inputRoles, ","))
		if params.State != nil {
			linkParams.Set("state", refs.StringValue(params.State))
		}
		if len(params.Scope) > 0 {
			linkParams.Set("scope", strings.Join(params.Scope, " "))
		}
		redirectURL := hostname + "/app"
		if params.RedirectURI != nil {
			redirectURL = *params.RedirectURI
			// Same rule as the early check above: the allow-list, or this
			// server's own origin (the hosted login page's default target).
			if !validators.IsValidRedirectURI(redirectURL, p.Config.AllowedOrigins, hostname) &&
				!validators.IsValidRedirectURI(redirectURL, []string{"*"}, hostname) {
				log.Debug().Msg("Invalid redirect URI")
				return nil, nil, InvalidArgument("invalid redirect URI")
			}
		}

		verificationType := constants.VerificationTypeMagicLinkLogin
		// params.Email, verificationType, hostname, nonceHash, redirectURL
		verificationToken, err := p.TokenProvider.CreateVerificationToken(&token.AuthTokenConfig{
			User:        user,
			HostName:    hostname,
			Nonce:       nonceHash,
			LoginMethod: constants.AuthRecipeMethodMagicLinkLogin,
		}, redirectURL, verificationType)
		if err != nil {
			log.Debug().Msg("Failed to create verification token")
			return nil, nil, err
		}
		_, err = p.StorageProvider.AddVerificationRequest(ctx, &schemas.VerificationRequest{
			Token:       verificationToken,
			Identifier:  verificationType,
			ExpiresAt:   time.Now().Add(time.Minute * 30).Unix(),
			Email:       params.Email,
			Nonce:       nonceHash,
			RedirectURI: redirectURL,
		})
		if err != nil {
			log.Debug().Msg("Failed to add verification request")
			return nil, nil, err
		}

		// exec it as go routine so that we can reduce the api latency
		asyncutil.Go(p.Log, func() {
			_ = p.EmailProvider.SendEmail([]string{params.Email}, constants.VerificationTypeMagicLinkLogin, map[string]any{
				"user":             user.ToMap(),
				"organization":     utils.GetOrganization(p.Config),
				"verification_url": utils.GetEmailVerificationURL(verificationToken, hostname, redirectURL, linkParams),
			})
		})
	}

	// Metered like every other authentication entry point. EventMagicLink was
	// declared and never recorded, so magic-link volume was invisible next to
	// login/signup/oauth on the same dashboard.
	metrics.RecordAuthEvent(metrics.EventMagicLink, metrics.StatusSuccess)
	p.AuditProvider.LogEvent(audit.Event{
		Action:   constants.AuditMagicLinkRequestedEvent,
		Protocol: meta.Protocol, ActorID: user.ID,
		ActorType:    constants.AuditActorTypeUser,
		ActorEmail:   params.Email,
		ResourceType: constants.AuditResourceTypeUser,
		ResourceID:   user.ID,
		IPAddress:    meta.IPAddress,
		UserAgent:    meta.UserAgent,
	})

	return &model.Response{
		Message: genericMagicLinkMessage,
	}, nil, nil
}
