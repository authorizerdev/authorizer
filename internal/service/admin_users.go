package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/authorizerdev/authorizer/internal/asyncutil"
	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/parsers"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/token"
	"github.com/authorizerdev/authorizer/internal/utils"
	"github.com/authorizerdev/authorizer/internal/validators"
)

// isMFAServiceAvailable reports whether multi-factor auth can actually be used
// on this instance. It mirrors the login-time gating exactly (see login.go): at
// least one method must be usable — email OTP needs SMTP, SMS OTP needs Twilio,
// TOTP needs nothing extra. This is precisely config.EnableMFA, which is derived
// (config.Finalize) as the OR of those usable methods. The admin UpdateUser and
// self-service update_profile MFA-enable paths use this so they never accept an
// MFA state that login would be unable to honor.
func (p *provider) isMFAServiceAvailable() bool {
	c := p.Config
	return c.EnableMFA && (c.EnableWebauthnMFA ||
		(c.EnableEmailOTP && c.IsEmailServiceEnabled) ||
		(c.EnableSMSOTP && c.IsSMSServiceEnabled) ||
		c.EnableTOTPLogin)
}

// Users returns a paginated list of all users, optionally filtered by a
// case-insensitive substring search (params.Query) over email/given_name/
// family_name/nickname and by email verification (params.EmailVerified),
// ordered by created_at (params.CreatedAtOrder, default newest first). Requires super-admin auth. Logic migrated from
// internal/graphql/users.go.
func (p *provider) Users(ctx context.Context, meta RequestMetadata, params *model.ListUsersRequest) (*model.Users, *ResponseSideEffects, error) {
	log := p.Log.With().Str("func", "Users").Logger()
	if err := p.requireSuperAdmin(ctx, meta); err != nil {
		return nil, nil, err
	}

	var opts schemas.ListUsersOptions
	var pagination *model.Pagination
	if params != nil {
		pagination = utils.GetPagination(params.Pagination)
		opts.Query = refs.StringValue(params.Query)
		opts.EmailVerified = params.EmailVerified
		opts.CreatedAtAsc = params.CreatedAtOrder != nil && *params.CreatedAtOrder == model.SortOrderAsc
	} else {
		pagination = utils.GetPagination(nil)
	}
	res, pagination, err := p.StorageProvider.ListUsers(ctx, pagination, opts)
	if err != nil {
		log.Debug().Err(err).Msg("failed ListUsers")
		return nil, nil, err
	}
	resItems := make([]*model.User, len(res))
	for i, user := range res {
		resItems[i] = user.AsAPIUser()
	}
	return &model.Users{
		Pagination: pagination,
		Users:      resItems,
	}, nil, nil
}

// User returns a single user by id or email. Requires super-admin auth.
// Logic migrated from internal/graphql/user.go.
func (p *provider) User(ctx context.Context, meta RequestMetadata, params *model.GetUserRequest) (*model.User, *ResponseSideEffects, error) {
	log := p.Log.With().Str("func", "User").Logger()
	if err := p.requireSuperAdmin(ctx, meta); err != nil {
		return nil, nil, err
	}
	// Try getting user by ID.
	if params.ID != nil && strings.Trim(*params.ID, " ") != "" {
		res, err := p.StorageProvider.GetUserByID(ctx, *params.ID)
		if err != nil {
			log.Debug().Err(err).Msg("failed GetUserByID")
			if storage.IsNotFound(err) {
				return nil, nil, NotFound("user not found")
			}
			return nil, nil, err
		}
		return res.AsAPIUser(), nil, nil
	}
	// Try getting user by email.
	if params.Email != nil && strings.Trim(*params.Email, " ") != "" {
		res, err := p.StorageProvider.GetUserByEmail(ctx, *params.Email)
		if err != nil {
			log.Debug().Err(err).Msg("failed GetUserByEmail")
			if storage.IsNotFound(err) {
				return nil, nil, NotFound("user not found")
			}
			return nil, nil, err
		}
		return res.AsAPIUser(), nil, nil
	}
	// Return error if no params are provided.
	return nil, nil, InvalidArgument("invalid params, user id or email is required")
}

// UpdateUser updates a user's profile, roles, MFA, or verification state and
// returns the updated user. Requires super-admin auth. Logic migrated from
// internal/graphql/update_user.go.
func (p *provider) UpdateUser(ctx context.Context, meta RequestMetadata, params *model.UpdateUserRequest) (*model.User, *ResponseSideEffects, error) {
	log := p.Log.With().Str("func", "UpdateUser").Logger()
	if err := p.requireSuperAdmin(ctx, meta); err != nil {
		return nil, nil, err
	}

	if params.ID == "" {
		log.Debug().Msg("user id is missing")
		return nil, nil, InvalidArgument("user_id is missing")
	}

	log = log.With().Str("user_id", params.ID).Logger()

	if params.GivenName == nil &&
		params.FamilyName == nil &&
		params.Picture == nil &&
		params.MiddleName == nil &&
		params.Nickname == nil &&
		params.Email == nil &&
		params.Birthdate == nil &&
		params.Gender == nil &&
		params.PhoneNumber == nil &&
		params.Roles == nil &&
		params.IsMultiFactorAuthEnabled == nil &&
		params.ResetMfa == nil &&
		// EmailVerified/PhoneNumberVerified were missing from this gate even
		// though both are applied further down, so an admin force-verifying an
		// address — the operator's escape hatch when a user cannot receive mail
		// — was rejected with "please enter atleast one param to update" unless
		// they padded the call with an unrelated field.
		params.EmailVerified == nil &&
		params.PhoneNumberVerified == nil &&
		params.AppData == nil {
		log.Debug().Msg("please enter atleast one param to update")
		return nil, nil, InvalidArgument("please enter atleast one param to update")
	}

	user, err := p.StorageProvider.GetUserByID(ctx, params.ID)
	if err != nil {
		log.Debug().Err(err).Msg("failed GetUserByID")
		return nil, nil, NotFound(`User not found`)
	}

	if params.GivenName != nil && refs.StringValue(user.GivenName) != refs.StringValue(params.GivenName) {
		user.GivenName = params.GivenName
	}

	if params.FamilyName != nil && refs.StringValue(user.FamilyName) != refs.StringValue(params.FamilyName) {
		user.FamilyName = params.FamilyName
	}

	if params.MiddleName != nil && refs.StringValue(user.MiddleName) != refs.StringValue(params.MiddleName) {
		user.MiddleName = params.MiddleName
	}

	if params.Nickname != nil && refs.StringValue(user.Nickname) != refs.StringValue(params.Nickname) {
		user.Nickname = params.Nickname
	}

	if params.Birthdate != nil && refs.StringValue(user.Birthdate) != refs.StringValue(params.Birthdate) {
		user.Birthdate = params.Birthdate
	}

	if params.Gender != nil && refs.StringValue(user.Gender) != refs.StringValue(params.Gender) {
		user.Gender = params.Gender
	}
	if params.Picture != nil && refs.StringValue(user.Picture) != refs.StringValue(params.Picture) {
		user.Picture = params.Picture
	}

	if params.AppData != nil {
		appDataString := ""
		appDataBytes, err := json.Marshal(params.AppData)
		if err != nil {
			log.Debug().Err(err).Msg("failed to marshal app_data")
			return nil, nil, InvalidArgument("malformed app_data")
		}
		appDataString = string(appDataBytes)
		user.AppData = &appDataString
	}

	// user.IsMultiFactorAuthEnabled == nil is checked explicitly (not just via
	// refs.BoolValue's zero-collapse) because BoolValue(nil) == false: without
	// this, an admin explicitly setting false on a user whose flag was never
	// set (nil) would compare as "false != false" — no change detected — and
	// the assignment below would be silently skipped, leaving the flag stuck
	// at nil instead of the requested false.
	if params.IsMultiFactorAuthEnabled != nil &&
		(user.IsMultiFactorAuthEnabled == nil || refs.BoolValue(user.IsMultiFactorAuthEnabled) != refs.BoolValue(params.IsMultiFactorAuthEnabled)) {
		// Only gate the enable action; disabling MFA is always allowed so an admin
		// can still turn it off after the server has stopped offering any method.
		if refs.BoolValue(params.IsMultiFactorAuthEnabled) && !p.isMFAServiceAvailable() {
			log.Debug().Msg("cannot enable multi factor authentication as no mfa method is available")
			return nil, nil, FailedPrecondition("cannot enable MFA: no MFA method is available on this server — ensure TOTP is enabled (do not set --disable-totp-login) or configure an email (SMTP) or SMS (Twilio) provider for OTP")
		}
		// EnforceMFA is absolute: an admin must not be able to persist an opt-out
		// while the org enforces MFA (same guard self-service update_profile.go
		// already applies).
		if p.Config.EnforceMFA && !refs.BoolValue(params.IsMultiFactorAuthEnabled) {
			log.Debug().Msg("cannot disable multi factor authentication as it is enforced by organization")
			return nil, nil, FailedPrecondition("cannot disable multi factor authentication as it is enforced by organization")
		}
		user.IsMultiFactorAuthEnabled = params.IsMultiFactorAuthEnabled
	}

	if params.EmailVerified != nil {
		if *params.EmailVerified {
			now := time.Now().Unix()
			user.EmailVerifiedAt = &now
		} else {
			user.EmailVerifiedAt = nil
		}
	}
	if params.PhoneNumberVerified != nil {
		if *params.PhoneNumberVerified {
			now := time.Now().Unix()
			user.PhoneNumberVerifiedAt = &now
		} else {
			user.PhoneNumberVerifiedAt = nil
		}
	}

	// A changed email, phone number or role ends every session, once written.
	revokeSessions := false
	// Compared normalised: resubmitting a user's own address in another letter
	// case is not a change, and must not be refused as "already exists".
	if params.Email != nil && schemas.NormalizeEmail(refs.StringValue(user.Email)) != schemas.NormalizeEmail(*params.Email) {
		// check if valid email
		if !validators.IsValidEmail(*params.Email) {
			log.Debug().Str("email", *params.Email).Msg("Invalid email address")
			return nil, nil, InvalidArgument("invalid email address")
		}
		newEmail := schemas.NormalizeEmail(*params.Email)
		// check if user with new email exists
		_, err = p.StorageProvider.GetUserByEmail(ctx, newEmail)
		// err = nil means user exists
		if err == nil {
			log.Debug().Str("email", newEmail).Msg("User with email already exists")
			return nil, nil, AlreadyExists("user with this email address already exists")
		}

		revokeSessions = true

		// gin-shim: parsers.GetHost / GetAppURL still take a *gin.Context.
		gc := &gin.Context{Request: meta.Request}
		hostname := parsers.GetHost(gc)
		user.Email = &newEmail
		user.EmailVerifiedAt = nil
		// insert verification request
		_, nonceHash, err := utils.GenerateNonce()
		if err != nil {
			log.Debug().Err(err).Msg("Failed to generate nonce")
			return nil, nil, err
		}
		verificationType := constants.VerificationTypeUpdateEmail
		redirectURL := parsers.GetAppURL(gc)
		// newEmail, verificationType, hostname, nonceHash, redirectURL
		verificationToken, err := p.TokenProvider.CreateVerificationToken(&token.AuthTokenConfig{
			User:        user,
			Nonce:       nonceHash,
			HostName:    hostname,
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
			Email:       newEmail,
			Nonce:       nonceHash,
			RedirectURI: redirectURL,
		})
		if err != nil {
			log.Debug().Err(err).Msg("Failed to add verification request")
			return nil, nil, err
		}

		// exec it as go routine so that we can reduce the api latency
		asyncutil.Go(p.Log, func() {
			_ = p.EmailProvider.SendEmail([]string{refs.StringValue(user.Email)}, constants.VerificationTypeBasicAuthSignup, map[string]interface{}{
				"user":             user.ToMap(),
				"organization":     utils.GetOrganization(p.Config),
				"verification_url": utils.GetEmailVerificationURL(verificationToken, hostname, redirectURL, nil),
			})
		})
	}

	if params.PhoneNumber != nil && refs.StringValue(user.PhoneNumber) != refs.StringValue(params.PhoneNumber) {
		phone := strings.TrimSpace(refs.StringValue(params.PhoneNumber))
		if len(phone) < 10 || len(phone) > 15 {
			log.Debug().Str("phone", phone).Msg("Invalid phone number")
			return nil, nil, InvalidArgument("invalid phone number")
		}
		// check if user with new phone number exists
		_, err = p.StorageProvider.GetUserByPhoneNumber(ctx, phone)
		// err = nil means user exists
		if err == nil {
			log.Debug().Str("phone", phone).Msg("User with phone number already exists")
			return nil, nil, AlreadyExists("user with this phone number already exists")
		}
		revokeSessions = true
		user.PhoneNumber = &phone
		user.PhoneNumberVerifiedAt = nil
	}

	rolesToSave := ""
	if len(params.Roles) > 0 {
		currentRoles := strings.Split(user.Roles, ",")
		inputRoles := []string{}
		for _, item := range params.Roles {
			inputRoles = append(inputRoles, *item)
		}

		roles := p.Config.Roles
		protectedRoles := p.Config.ProtectedRoles

		if !validators.IsValidRoles(inputRoles, append([]string{}, append(roles, protectedRoles...)...)) {
			log.Debug().Msg("Invalid list of roles")
			return nil, nil, InvalidArgument("invalid list of roles")
		}

		if !validators.IsStringArrayEqual(inputRoles, currentRoles) {
			rolesToSave = strings.Join(inputRoles, ",")
		}

		revokeSessions = true
	}

	if rolesToSave != "" {
		user.Roles = rolesToSave
	}

	if refs.BoolValue(params.ResetMfa) {
		user.MFALockedAt = nil
		user.IsMultiFactorAuthEnabled = nil
		user.HasSkippedMFASetupAt = nil
		if err := p.StorageProvider.DeleteAuthenticatorsByUserID(ctx, user.ID); err != nil {
			log.Debug().Err(err).Msg("failed to delete authenticators during MFA reset")
			return nil, nil, err
		}
		creds, err := p.StorageProvider.ListWebauthnCredentialsByUserID(ctx, user.ID)
		if err != nil {
			log.Debug().Err(err).Msg("failed to list webauthn credentials during MFA reset")
			return nil, nil, err
		}
		for _, c := range creds {
			if err := p.StorageProvider.DeleteWebauthnCredential(ctx, c); err != nil {
				log.Debug().Err(err).Msg("failed to delete webauthn credential during MFA reset")
				return nil, nil, err
			}
		}
	}

	user, err = p.StorageProvider.UpdateUser(ctx, user)
	if err != nil {
		log.Debug().Err(err).Msg("failed UpdateUser")
		// The pre-checks above race with concurrent writers and do not see
		// an address held only in another letter case; storage refuses both.
		if emailTaken, phoneTaken := identifierConflict(err); emailTaken {
			return nil, nil, AlreadyExists("user with this email address already exists")
		} else if phoneTaken {
			return nil, nil, AlreadyExists("user with this phone number already exists")
		}
		return nil, nil, err
	}
	// After the write, so that no sign-in with the old values can start in
	// between, and before the admin is told it is done.
	if revokeSessions {
		if err := p.MemoryStoreProvider.DeleteAllUserSessions(user.ID); err != nil {
			log.Debug().Err(err).Msg("Failed to revoke sessions after user update")
		}
	}
	p.AuditProvider.LogEvent(audit.Event{
		Action:   constants.AuditAdminUserUpdatedEvent,
		Protocol: meta.Protocol, ActorType: constants.AuditActorTypeAdmin,
		ResourceType: constants.AuditResourceTypeUser,
		ResourceID:   user.ID,
		IPAddress:    meta.IPAddress,
		UserAgent:    meta.UserAgent,
	})

	return user.AsAPIUser(), nil, nil
}

// DeleteUser deletes a user (and associated OTP/verification data) by email.
// Requires super-admin auth. Logic migrated from internal/graphql/delete_user.go.
func (p *provider) DeleteUser(ctx context.Context, meta RequestMetadata, params *model.DeleteUserRequest) (*model.Response, *ResponseSideEffects, error) {
	log := p.Log.With().Str("func", "DeleteUser").Logger()
	if err := p.requireSuperAdmin(ctx, meta); err != nil {
		return nil, nil, err
	}

	// By id only. Email was never an identifier every account has — a phone-only
	// signup has none — so the previous email-keyed delete could not reach those
	// accounts at all, and there was no second way in.
	id := strings.TrimSpace(params.ID)
	if id == "" {
		log.Debug().Msg("user id is missing")
		return nil, nil, InvalidArgument("id is required")
	}

	log = log.With().Str("user_id", id).Logger()
	user, err := p.StorageProvider.GetUserByID(ctx, id)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to get user by id")
		if storage.IsNotFound(err) {
			return nil, nil, NotFound("user not found")
		}
		return nil, nil, err
	}

	// FGA tuples live outside StorageProvider, so the storage cascade cannot
	// reach them. Revoke them BEFORE deleting the account, and fail the delete
	// if that fails: the account then still exists, so retrying the delete
	// finishes the job. It may already have lost some or all of its grants
	// (the revocation runs in batches, and the storage delete below can fail
	// after it), which is what the admin asked for. Deleting first made a
	// failed revocation permanent, since a retry found no user, and the
	// grants outlived it.
	if err := p.purgeFgaTuplesForUser(ctx, user.ID); err != nil {
		log.Error().Err(err).Msg("failed to revoke the user's FGA grants; user not deleted")
		return nil, nil, fmt.Errorf("revoking the user's permissions failed, so the user was not deleted; retry")
	}

	err = p.StorageProvider.DeleteUser(ctx, user)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to delete user")
		return nil, nil, err
	}

	// Again, after the delete. A SCIM group write that passed its membership
	// checks before the delete removed the user's memberships can land between
	// the revocation above and the delete; this pass removes it. The account is
	// gone and its grants already revoked once, so a failure is logged.
	if err := p.purgeFgaTuplesForUser(ctx, user.ID); err != nil {
		log.Warn().Err(err).Msg("second revocation of the deleted user's FGA grants failed; a grant written during the delete may remain")
	}

	res := &model.Response{
		Message: `user deleted successfully`,
	}

	// An identifier this account does not have must NEVER be used to look up
	// rows to delete.
	//
	// generateAndStoreOTP writes Email and PhoneNumber as plain strings, so an
	// account that has only one of them stores the OTHER as "" — not NULL. The
	// lookups below are `WHERE email = ?` / `WHERE phone_number = ?`, so passing
	// "" MATCHES every other account in the same shape, and the row it returns
	// is then deleted. Deleting one phone-only user would delete a different
	// phone-only user's live OTP.
	//
	// The phone side of this is reachable today for email-only accounts; the
	// email side becomes reachable now that phone-only accounts can be deleted
	// at all. Both are guarded here rather than in each storage provider,
	// because the empty value is meaningless at the call site and six backends
	// would each have to get the same guard right.
	deletedEmail := refs.StringValue(user.Email)
	deletedPhone := refs.StringValue(user.PhoneNumber)

	asyncutil.Go(p.Log, func() {
		ctx := context.WithoutCancel(ctx)
		// delete otp for given email
		if deletedEmail != "" {
			otp, err := p.StorageProvider.GetOTPByEmail(ctx, deletedEmail)
			if err != nil {
				log.Debug().Err(err).Msg("No OTP found for email")
				// continue
			} else if err := p.StorageProvider.DeleteOTP(ctx, otp); err != nil {
				log.Debug().Err(err).Msg("Failed to delete otp for given email")
				// continue
			}
		}

		// delete otp for given phone number
		if deletedPhone != "" {
			otp, err := p.StorageProvider.GetOTPByPhoneNumber(ctx, deletedPhone)
			if err != nil {
				log.Debug().Err(err).Msg("No OTP found for phone number")
				// continue
			} else if err := p.StorageProvider.DeleteOTP(ctx, otp); err != nil {
				log.Debug().Err(err).Msg("Failed to delete otp for given phone number")
				// continue
			}
		}

		// delete verification requests for given email
		if deletedEmail != "" {
			for _, vt := range constants.VerificationTypes {
				verificationRequest, err := p.StorageProvider.GetVerificationRequestByEmail(ctx, deletedEmail, vt)
				if err != nil {
					log.Debug().Err(err).Msg("No verification request found for email")
					// continue
				} else if err := p.StorageProvider.DeleteVerificationRequest(ctx, verificationRequest); err != nil {
					log.Debug().Err(err).Msg("Failed to delete verification request for given email")
					// continue
				}
			}
		}

		_ = p.MemoryStoreProvider.DeleteAllUserSessions(user.ID)
		_ = p.EventsProvider.RegisterEvent(ctx, constants.UserDeletedWebhookEvent, "", user)
	})
	p.AuditProvider.LogEvent(audit.Event{
		Action:   constants.AuditAdminUserDeletedEvent,
		Protocol: meta.Protocol, ActorType: constants.AuditActorTypeAdmin,
		ResourceType: constants.AuditResourceTypeUser,
		ResourceID:   user.ID,
		IPAddress:    meta.IPAddress,
		UserAgent:    meta.UserAgent,
	})

	return res, nil, nil
}

// VerificationRequests returns a paginated list of pending verification
// requests. Requires super-admin auth. Logic migrated from
// internal/graphql/verification_requests.go.
func (p *provider) VerificationRequests(ctx context.Context, meta RequestMetadata, params *model.PaginationRequest) (*model.VerificationRequests, *ResponseSideEffects, error) {
	log := p.Log.With().Str("func", "VerificationRequests").Logger()
	if err := p.requireSuperAdmin(ctx, meta); err != nil {
		return nil, nil, err
	}

	pagination := utils.GetPagination(params)
	requests, pagination, err := p.StorageProvider.ListVerificationRequests(ctx, pagination)
	if err != nil {
		log.Debug().Err(err).Msg("failed ListVerificationRequests")
		return nil, nil, err
	}

	res := make([]*model.VerificationRequest, len(requests))
	for i, request := range requests {
		res[i] = request.AsAPIVerificationRequest()
	}

	return &model.VerificationRequests{
		Pagination:           pagination,
		VerificationRequests: res,
	}, nil, nil
}
