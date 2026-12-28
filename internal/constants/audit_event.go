package constants

// Audit actor type constants identify who performed an auditable action.
const (
	// AuditActorTypeUser identifies a regular user as the audit actor.
	AuditActorTypeUser = "user"
	// AuditActorTypeAdmin identifies an admin as the audit actor.
	AuditActorTypeAdmin = "admin"
	// AuditActorTypeAgent identifies an AI agent acting ON BEHALF OF a user via
	// an RFC 8693 delegated token.
	//
	// Distinct from AuditActorTypeServiceAccount, which is an autonomous
	// machine acting as ITSELF with no user in the picture. The distinction is
	// the whole point of delegation: RFC 8693 §1.1 defines it as "A
	// representing B" where A keeps its own identity, as opposed to
	// impersonation where A "is indistinguishable from B".
	//
	// Before this existed, a delegated action was recorded as though the human
	// had performed it — the agent vanished from the audit trail entirely. An
	// agent doing something damaging looked exactly like the user doing it,
	// with no signal anything unusual had happened.
	//
	// ActorID carries the AGENT's client_id; the delegating user is recorded in
	// the event Metadata under "on_behalf_of" so both halves of "who did
	// this, and for whom" survive.
	AuditActorTypeAgent = "agent"
	// AuditActorTypeAnonymous identifies an unauthenticated caller, e.g. a client
	// registering itself.
	AuditActorTypeAnonymous = "anonymous"
	// AuditActorTypeServiceAccount identifies a machine/workload service account
	// as the audit actor (client_credentials grant, RFC 6749 §4.4).
	AuditActorTypeServiceAccount = "service_account"
)

// Audit auth-mode constants record HOW a super-admin authenticated.
//
// Super-admin is a single shared AdminSecret, or a session cookie derived from
// it — there is no per-admin identity, so an audit record cannot name a person.
// Recording the mode is the honest alternative: it says which credential was
// used, and makes a shared-secret action distinguishable from a dashboard
// session without inventing an identity the system does not have.
//
// The session HANDLE is never recorded. It is a live bearer credential and the
// dashboard renders the audit table.
const (
	// AuditAuthModeAdminSession means the caller presented a valid admin
	// session cookie (dashboard login).
	AuditAuthModeAdminSession = "admin_session"
	// AuditAuthModeSharedSecret means the caller presented the
	// x-authorizer-admin-secret header.
	AuditAuthModeSharedSecret = "shared_secret"
)

// Audit resource type constants identify the type of resource affected by an auditable action.
const (
	// AuditResourceTypeUser represents a user entity.
	AuditResourceTypeUser = "user"
	// AuditResourceTypeSession represents a user session.
	AuditResourceTypeSession = "session"
	// AuditResourceTypeAdminSession represents an admin session.
	AuditResourceTypeAdminSession = "admin_session"
	// AuditResourceTypeWebhook represents a webhook entity.
	AuditResourceTypeWebhook = "webhook"
	// AuditResourceTypeEmailTemplate represents an email template entity.
	AuditResourceTypeEmailTemplate = "email_template"
	// AuditResourceTypeToken represents an auth token.
	AuditResourceTypeToken = "token"
	// AuditResourceTypeClient identifies an OAuth client by its client_id. Used
	// for clients nobody vouched for: self-registered ones, and consent to them.
	AuditResourceTypeClient = "client"
	// AuditResourceTypeFgaModel represents a fine-grained authorization model.
	AuditResourceTypeFgaModel = "fga_model"
	// AuditResourceTypeFgaTuple represents a fine-grained authorization tuple.
	AuditResourceTypeFgaTuple = "fga_tuple"
	// AuditResourceTypeServiceAccount represents a machine/workload service account.
	AuditResourceTypeServiceAccount = "service_account"
	// AuditResourceTypeTrustedIssuer represents a trusted external JWT issuer.
	AuditResourceTypeTrustedIssuer = "trusted_issuer"
	// AuditResourceTypeOrgOIDCConnection represents a per-org upstream OIDC IdP.
	AuditResourceTypeOrgOIDCConnection = "org_oidc_connection"
	// AuditResourceTypeOrgSAMLConnection represents a per-org upstream SAML IdP.
	AuditResourceTypeOrgSAMLConnection = "org_saml_connection"
	// AuditResourceTypeOrganization represents an organization entity.
	AuditResourceTypeOrganization = "organization"
	// AuditResourceTypeOrgMembership represents an org membership entity.
	AuditResourceTypeOrgMembership = "org_membership"
	// AuditResourceTypeScimEndpoint represents a per-org SCIM endpoint.
	AuditResourceTypeScimEndpoint = "scim_endpoint"
	// AuditResourceTypeOrgDomain represents a per-org verified domain.
	AuditResourceTypeOrgDomain = "org_domain"
)

// Audit event type constants used for structured audit logging.
// Each constant represents a specific auditable action in the system,
// organized by domain: user authentication, admin operations, OAuth,
// token lifecycle, and session management.
const (
	// AuditLoginSuccessEvent is logged when a user successfully authenticates.
	AuditLoginSuccessEvent = "user.login_success"
	// AuditLoginFailedEvent is logged when a user authentication attempt fails.
	AuditLoginFailedEvent = "user.login_failed"
	// AuditLoginLockedEvent is logged once when failed password attempts lock an
	// account's login for the lockout window.
	AuditLoginLockedEvent = "user.login_locked"
	// AuditSignupEvent is logged when a new user registers.
	AuditSignupEvent = "user.signup"
	// AuditLogoutEvent is logged when a user logs out.
	AuditLogoutEvent = "user.logout"
	// AuditPasswordChangedEvent is logged when a user changes their own password
	// via UpdateProfile. Emitted IN ADDITION to AuditProfileUpdatedEvent, so a
	// password change is findable without reading every profile edit.
	AuditPasswordChangedEvent = "user.password_changed"
	// AuditPasswordResetEvent is logged when a user resets their password via token or OTP.
	AuditPasswordResetEvent = "user.password_reset"
	// AuditForgotPasswordEvent is logged when a user requests a password reset.
	AuditForgotPasswordEvent = "user.forgot_password_requested"
	// AuditMagicLinkRequestedEvent is logged when a user requests a magic link login.
	AuditMagicLinkRequestedEvent = "user.magic_link_requested"
	// AuditEmailVerifiedEvent is logged when a user's email is verified.
	AuditEmailVerifiedEvent = "user.email_verified"
	// AuditPhoneVerifiedEvent is logged when a user's phone number is verified.
	AuditPhoneVerifiedEvent = "user.phone_verified"
	// AuditWebauthnCredentialAddedEvent is logged when a user registers a passkey.
	AuditWebauthnCredentialAddedEvent = "user.webauthn_credential_added"
	// AuditWebauthnCredentialDeletedEvent is logged when a user deletes a passkey.
	AuditWebauthnCredentialDeletedEvent = "user.webauthn_credential_deleted"
	// AuditMFAEnabledEvent is logged when a user enables multi-factor authentication.
	AuditMFAEnabledEvent = "user.mfa_enabled"
	// AuditMFADisabledEvent is logged when a user disables multi-factor
	// authentication via UpdateProfile. Emitted IN ADDITION to
	// AuditProfileUpdatedEvent — turning MFA off is a security event, not a
	// profile edit.
	AuditMFADisabledEvent = "user.mfa_disabled"
	// AuditMFALockedEvent is logged when a user locks their own account
	// after losing access to their MFA factor(s).
	AuditMFALockedEvent = "user.mfa_locked"
	// AuditMFARecoveryCodeUsedEvent is logged when a TOTP recovery code is
	// accepted at login. Metadata "reenrollment" says whether it started an
	// authenticator re-enrollment ("started") or completed the login directly
	// ("skipped", e.g. it was the last unused code).
	AuditMFARecoveryCodeUsedEvent = "user.mfa_recovery_code_used"
	// AuditMFASetupSkippedEvent is logged when a user declines the optional MFA
	// setup offered at login.
	AuditMFASetupSkippedEvent = "user.mfa_setup_skipped"
	// AuditOTPFailedEvent is logged when verify_otp refuses a code (TOTP,
	// recovery, email or SMS), or reset_password refuses an SMS code (metadata
	// "purpose":"password_reset"). Metadata holds the factor and the reason.
	AuditOTPFailedEvent = "user.otp_failed"
	// AuditOTPLockedEvent is logged once when failed codes lock an account's
	// code verification, or one password reset session. Not to be confused with
	// AuditMFALockedEvent, which the user triggers themselves.
	AuditOTPLockedEvent = "user.otp_locked"
	// AuditProfileUpdatedEvent is logged when a user updates their profile.
	AuditProfileUpdatedEvent = "user.profile_updated"
	// AuditUserDeactivatedEvent is logged when a user deactivates their account.
	AuditUserDeactivatedEvent = "user.deactivated"
	// AuditOTPResentEvent is logged when an OTP is resent to a user.
	AuditOTPResentEvent = "user.otp_resent"
	// AuditVerifyEmailResentEvent is logged when a verification email is resent.
	AuditVerifyEmailResentEvent = "user.verify_email_resent"
	// AuditUnvouchedCredentialsRemovedEvent is logged when proving ownership of
	// a never-verified email address removes the credentials the account
	// collected before that proof (account pre-hijacking defense), or a password
	// reset by SMS removes a never-verified email address. The metadata names
	// what was removed.
	AuditUnvouchedCredentialsRemovedEvent = "user.unvouched_credentials_removed"
	// AuditOAuthUnverifiedAccountReplacedEvent is logged when a social login
	// deletes an unverified pre-existing account holding the same email
	// (account pre-hijacking defense) and provisions a fresh one for the
	// principal who actually controls the address. The account is verified to
	// be stateless first, but a row is still destroyed — record it.
	AuditOAuthUnverifiedAccountReplacedEvent = "oauth.unverified_account_replaced"

	// AuditAdminLoginSuccessEvent is logged when an admin successfully authenticates.
	AuditAdminLoginSuccessEvent = "admin.login_success"
	// AuditAdminLoginFailedEvent is logged when an admin authentication attempt fails.
	AuditAdminLoginFailedEvent = "admin.login_failed"
	// AuditAdminLogoutEvent is logged when an admin logs out.
	AuditAdminLogoutEvent = "admin.logout"
	// AuditAdminUserCreatedEvent: RESERVED, never emitted. There is no admin
	// create-user operation — AdminProvider exposes Users/User/UpdateUser/DeleteUser
	// and creation happens through the invite flow, which logs
	// AuditAdminInviteSentEvent. Kept so a future create path has a name; it is not
	// evidence of a missing log call.
	AuditAdminUserCreatedEvent = "admin.user_created"
	// AuditAdminUserUpdatedEvent is logged when an admin updates a user.
	AuditAdminUserUpdatedEvent = "admin.user_updated"
	// AuditAdminUserDeletedEvent is logged when an admin deletes a user.
	AuditAdminUserDeletedEvent = "admin.user_deleted"
	// AuditAdminAccessRevokedEvent is logged when an admin revokes a user's access.
	AuditAdminAccessRevokedEvent = "admin.access_revoked"
	// AuditAdminAccessEnabledEvent is logged when an admin restores a user's access.
	AuditAdminAccessEnabledEvent = "admin.access_enabled"
	// AuditAdminInviteSentEvent is logged when an admin sends a user invitation.
	AuditAdminInviteSentEvent = "admin.invite_sent"
	// AuditAdminConfigChangedEvent: RESERVED, never emitted — server configuration is CLI-flag driven in v2 and cannot be modified at runtime, so nothing can emit this.
	AuditAdminConfigChangedEvent = "admin.config_changed"
	// AuditAdminWebhookCreatedEvent is logged when an admin creates a webhook.
	AuditAdminWebhookCreatedEvent = "admin.webhook_created"
	// AuditAdminWebhookUpdatedEvent is logged when an admin updates a webhook.
	AuditAdminWebhookUpdatedEvent = "admin.webhook_updated"
	// AuditAdminWebhookDeletedEvent is logged when an admin deletes a webhook.
	AuditAdminWebhookDeletedEvent = "admin.webhook_deleted"
	// AuditAdminEmailTemplateCreatedEvent is logged when an admin creates an email template.
	AuditAdminEmailTemplateCreatedEvent = "admin.email_template_created"
	// AuditAdminEmailTemplateUpdatedEvent is logged when an admin updates an email template.
	AuditAdminEmailTemplateUpdatedEvent = "admin.email_template_updated"
	// AuditAdminEmailTemplateDeletedEvent is logged when an admin deletes an email template.
	AuditAdminEmailTemplateDeletedEvent = "admin.email_template_deleted"
	// AuditAdminFgaModelWrittenEvent is logged when an admin writes a fine-grained authorization model.
	AuditAdminFgaModelWrittenEvent = "admin.fga_model_written"
	// AuditAdminFgaTuplesWrittenEvent is logged when an admin writes fine-grained authorization tuples.
	AuditAdminFgaTuplesWrittenEvent = "admin.fga_tuples_written"
	// AuditAdminFgaTuplesDeletedEvent is logged when an admin deletes fine-grained authorization tuples.
	AuditAdminFgaTuplesDeletedEvent = "admin.fga_tuples_deleted"
	// AuditAdminFgaResetEvent is logged when an admin resets the fine-grained authorization store
	// (deletes the model, all its versions, and all tuples).
	AuditAdminFgaResetEvent = "admin.fga_reset"

	// AuditOAuthLoginInitiatedEvent is logged when an OAuth login flow is started.
	AuditOAuthLoginInitiatedEvent = "oauth.login_initiated"
	// AuditOAuthCallbackSuccessEvent is logged when an OAuth callback completes successfully.
	AuditOAuthCallbackSuccessEvent = "oauth.callback_success"
	// AuditOAuthCallbackFailedEvent is logged when an OAuth callback fails.
	AuditOAuthCallbackFailedEvent = "oauth.callback_failed"
	// AuditOAuthConsentGrantedEvent is logged when a user approves a
	// self-registered client's access on the consent page.
	AuditOAuthConsentGrantedEvent = "oauth.consent_granted"
	// AuditOAuthConsentDeniedEvent is logged when a user refuses it.
	AuditOAuthConsentDeniedEvent = "oauth.consent_denied"
	// AuditClientSelfRegisteredEvent is logged when a client registers itself
	// through /oauth/register (RFC 7591). The caller is anonymous.
	AuditClientSelfRegisteredEvent = "oauth.client_registered"
	// AuditSSOLoginInitiatedEvent is logged when an org OIDC SSO login is started.
	AuditSSOLoginInitiatedEvent = "sso.login_initiated"
	// AuditSSOCallbackSuccessEvent is logged when an org OIDC SSO callback succeeds.
	AuditSSOCallbackSuccessEvent = "sso.callback_success"
	// AuditSSOCallbackFailedEvent is logged when an org OIDC SSO callback is
	// refused. Metadata is "<org slug>:<error code>", like AuditSAMLACSFailedEvent.
	AuditSSOCallbackFailedEvent = "sso.callback_failed"
	// AuditSAMLLoginInitiatedEvent is logged when an org SAML SP login is started.
	AuditSAMLLoginInitiatedEvent = "saml.login_initiated"
	// AuditSAMLACSSuccessEvent is logged when an org SAML ACS assertion is accepted.
	AuditSAMLACSSuccessEvent = "saml.acs_success"
	// AuditSAMLACSFailedEvent is logged when an org SAML ACS assertion is rejected.
	AuditSAMLACSFailedEvent = "saml.acs_failed"
	// AuditFederatedIdentityRemovedEvent is logged when proving ownership of an
	// account's email unlinks an org SSO identity whose org has not verified
	// that email's domain.
	AuditFederatedIdentityRemovedEvent = "sso.federated_identity_removed"
	// AuditFederatedIdentityLinkedEvent is logged when an account owner,
	// signed in with their own credential, confirms linking an org SSO
	// identity to their existing account.
	AuditFederatedIdentityLinkedEvent = "sso.federated_identity_linked"
	// AuditSAMLIDPAssertionIssuedEvent is logged when Authorizer (as SAML IdP)
	// issues a signed assertion to a registered downstream SP.
	AuditSAMLIDPAssertionIssuedEvent = "saml.idp_assertion_issued"
	// AuditSAMLIDPAssertionFailedEvent is logged when an IdP SSO request is
	// rejected (unknown SP, ACS mismatch, IdP-initiated disabled, etc.).
	AuditSAMLIDPAssertionFailedEvent = "saml.idp_assertion_failed"
	// AuditSAMLIDPKeyRotatedEvent is logged when an org's SAML IdP signing key is
	// rotated (a new current key generated).
	AuditSAMLIDPKeyRotatedEvent = "saml.idp_key_rotated"
	// AuditSAMLIDPKeyRetiredEvent is logged when a superseded SAML IdP signing key
	// is explicitly retired.
	AuditSAMLIDPKeyRetiredEvent = "saml.idp_key_retired"
	// AuditSAMLIDPServiceProviderChangedEvent is logged when an admin creates,
	// updates, or deletes a registered downstream SAML service provider.
	AuditSAMLIDPServiceProviderChangedEvent = "saml.idp_service_provider_changed"

	// AuditTokenIssuedEvent is logged when a new token is issued.
	AuditTokenIssuedEvent = "token.issued"
	// AuditTokenRefreshedEvent is logged when a token is refreshed.
	AuditTokenRefreshedEvent = "token.refreshed"
	// AuditTokenRevokedEvent is logged when a token is revoked.
	AuditTokenRevokedEvent = "token.revoked"
	// AuditRefreshTokenReuseEvent is logged when an already-rotated refresh
	// token is replayed outside the double-submit grace window. Either the
	// replayer or the holder of the live token may be a thief, so the live
	// session of that token family is revoked.
	AuditRefreshTokenReuseEvent = "token.refresh_reuse_detected"

	// AuditSessionCreatedEvent: RESERVED, never emitted — session creation is covered by the login/signup events that cause it.
	AuditSessionCreatedEvent = "session.created"
	// AuditSessionTerminatedEvent is logged when a session is terminated.
	AuditSessionTerminatedEvent = "session.terminated"

	// AuditClientCreatedEvent is logged when an admin creates a client.
	AuditClientCreatedEvent = "admin.client_created"
	// AuditClientUpdatedEvent is logged when an admin updates a client.
	AuditClientUpdatedEvent = "admin.client_updated"
	// AuditClientDeletedEvent is logged when an admin deletes a client.
	AuditClientDeletedEvent = "admin.client_deleted"
	// AuditClientSecretRotatedEvent is logged when a client secret is rotated.
	AuditClientSecretRotatedEvent = "admin.client_secret_rotated"
	// AuditClientDeactivatedEvent: RESERVED, never emitted — client activation state is changed through UpdateClient, which logs the generic admin client-updated event.
	// Distinct from the generic update event so incident responders can query the kill-switch
	// signal directly without scanning all update payloads.
	AuditClientDeactivatedEvent = "admin.client_deactivated"
	// AuditClientActivatedEvent: RESERVED, never emitted — as above.
	AuditClientActivatedEvent = "admin.client_activated"

	// AuditOrgOIDCConnectionCreatedEvent is logged when an admin creates an org OIDC connection.
	AuditOrgOIDCConnectionCreatedEvent = "admin.org_oidc_connection_created"
	// AuditOrgOIDCConnectionUpdatedEvent is logged when an admin updates an org OIDC connection.
	AuditOrgOIDCConnectionUpdatedEvent = "admin.org_oidc_connection_updated"
	// AuditOrgOIDCConnectionDeletedEvent is logged when an admin deletes an org OIDC connection.
	AuditOrgOIDCConnectionDeletedEvent = "admin.org_oidc_connection_deleted"
	// AuditOrgSAMLConnectionCreatedEvent is logged when an admin creates an org SAML connection.
	AuditOrgSAMLConnectionCreatedEvent = "admin.org_saml_connection_created"
	// AuditOrgSAMLConnectionUpdatedEvent is logged when an admin updates an org SAML connection.
	AuditOrgSAMLConnectionUpdatedEvent = "admin.org_saml_connection_updated"
	// AuditOrgSAMLConnectionDeletedEvent is logged when an admin deletes an org SAML connection.
	AuditOrgSAMLConnectionDeletedEvent = "admin.org_saml_connection_deleted"
	// AuditTrustedIssuerCreatedEvent is logged when an admin adds a trusted issuer.
	AuditTrustedIssuerCreatedEvent = "admin.trusted_issuer_created"
	// AuditTrustedIssuerUpdatedEvent is logged when an admin updates a trusted issuer.
	AuditTrustedIssuerUpdatedEvent = "admin.trusted_issuer_updated"
	// AuditTrustedIssuerDeletedEvent is logged when an admin deletes a trusted issuer.
	AuditTrustedIssuerDeletedEvent = "admin.trusted_issuer_deleted"
	// AuditTrustedIssuerTokenReviewChangedEvent: RESERVED, never emitted — UpdateTrustedIssuer logs a single admin trusted-issuer-updated event covering every field.
	// Downgrading from online (true) to offline (false) is a security-posture change and
	// must be queryable independently of generic trusted_issuer_updated events.
	AuditTrustedIssuerTokenReviewChangedEvent = "admin.trusted_issuer_token_review_changed"

	// AuditOrganizationCreatedEvent is logged when an admin creates an organization.
	AuditOrganizationCreatedEvent = "admin.organization_created"
	// AuditOrganizationCreateFailedEvent is logged when organization creation fails.
	AuditOrganizationCreateFailedEvent = "admin.organization_create_failed"
	// AuditOrganizationUpdatedEvent is logged when an admin updates an organization.
	AuditOrganizationUpdatedEvent = "admin.organization_updated"
	// AuditOrganizationUpdateFailedEvent is logged when an organization update fails.
	AuditOrganizationUpdateFailedEvent = "admin.organization_update_failed"
	// AuditOrganizationDeletedEvent is logged when an admin deletes an organization.
	AuditOrganizationDeletedEvent = "admin.organization_deleted"
	// AuditOrganizationDeleteFailedEvent is logged when an organization delete fails.
	AuditOrganizationDeleteFailedEvent = "admin.organization_delete_failed"
	// AuditOrgMemberAddedEvent is logged when an admin adds a user to an organization.
	AuditOrgMemberAddedEvent = "admin.org_member_added"
	// AuditOrgMemberAddFailedEvent is logged when adding an org member fails.
	AuditOrgMemberAddFailedEvent = "admin.org_member_add_failed"
	// AuditOrgMemberRemovedEvent is logged when an admin removes a user from an organization.
	AuditOrgMemberRemovedEvent = "admin.org_member_removed"
	// AuditOrgMemberRemoveFailedEvent is logged when removing an org member fails.
	AuditOrgMemberRemoveFailedEvent = "admin.org_member_remove_failed"

	// AuditScimEndpointCreatedEvent is logged when an admin creates a SCIM endpoint.
	AuditScimEndpointCreatedEvent = "admin.scim_endpoint_created"
	// AuditScimEndpointCreateFailedEvent is logged when SCIM endpoint creation fails.
	AuditScimEndpointCreateFailedEvent = "admin.scim_endpoint_create_failed"
	// AuditScimTokenRotatedEvent is logged when an admin rotates a SCIM token.
	AuditScimTokenRotatedEvent = "admin.scim_token_rotated"
	// AuditScimTokenRotateFailedEvent is logged when a SCIM token rotation fails.
	AuditScimTokenRotateFailedEvent = "admin.scim_token_rotate_failed"
	// AuditScimEndpointDeletedEvent is logged when an admin deletes a SCIM endpoint.
	AuditScimEndpointDeletedEvent = "admin.scim_endpoint_deleted"
	// AuditScimEndpointDeleteFailedEvent is logged when a SCIM endpoint delete fails.
	AuditScimEndpointDeleteFailedEvent = "admin.scim_endpoint_delete_failed"

	// AuditOrgDomainRequestedEvent is logged when an org admin requests a domain
	// verification challenge (a DNS TXT proof is minted; no durable row yet).
	AuditOrgDomainRequestedEvent = "admin.org_domain_requested"
	// AuditOrgDomainRequestFailedEvent is logged when a domain request fails.
	AuditOrgDomainRequestFailedEvent = "admin.org_domain_request_failed"
	// AuditOrgDomainVerifiedEvent is logged when a domain is verified (DNS TXT or
	// super-admin trusted-assert) and the verified row is inserted.
	AuditOrgDomainVerifiedEvent = "admin.org_domain_verified"
	// AuditOrgDomainVerifyFailedEvent is logged when a domain verification fails.
	AuditOrgDomainVerifyFailedEvent = "admin.org_domain_verify_failed"
	// AuditOrgDomainDeletedEvent is logged when a verified domain is deleted.
	AuditOrgDomainDeletedEvent = "admin.org_domain_deleted"
	// AuditOrgDomainDeleteFailedEvent is logged when a verified domain delete fails.
	AuditOrgDomainDeleteFailedEvent = "admin.org_domain_delete_failed"

	// AuditTokenClientCredentialsEvent is logged when a service account obtains a token
	// via the client_credentials grant (RFC 6749 §4.4).
	AuditTokenClientCredentialsEvent = "token.client_credentials"
	// AuditTokenClientCredentialsFailedEvent is logged when a client_credentials
	// authentication attempt fails (unknown client_id, inactive account, or
	// wrong secret) — mirrors AuditLoginFailedEvent for the human login path.
	AuditTokenClientCredentialsFailedEvent = "token.client_credentials_failed"
	// AuditTokenExchangeEvent is logged when a token exchange occurs (RFC 8693).
	//
	// Reserved, deliberately unused: a successful exchange is recorded as
	// AuditTokenIssuedEvent with grant_type=token-exchange in its Metadata, and
	// ROADMAP_V2.md documents "token.issued" as the issuance event. Switching the
	// action would silently break any query already filtering on it. Failures use
	// AuditTokenExchangeFailedEvent below, mirroring the client_credentials pair.
	AuditTokenExchangeEvent = "token.exchange"
	// AuditTokenExchangeFailedEvent is logged when an RFC 8693 token exchange is
	// REJECTED.
	//
	// Every rejection on that endpoint used to be silent — 14 refusal paths, none
	// audited — while the client_credentials path already audited its failures.
	// An agent probing the delegation endpoint therefore left no trail at all,
	// which is the opposite of what a delegation surface needs: the whole point of
	// the act chain is that an agent's activity is attributable.
	AuditTokenExchangeFailedEvent = "token.exchange_failed"
	// AuditWorkloadAuthEvent: RESERVED, never emitted — a workload authenticating
	// via client_assertion (K8s SA token, SPIFFE JWT-SVID, or generic OIDC
	// workload token) succeeds through the client_credentials path, which logs
	// AuditTokenClientCredentialsEvent.
	AuditWorkloadAuthEvent = "token.workload_auth"
)

// SCIM provisioning audit constants. SCIM writes are driven by an organization's
// external IdP through a per-org bearer token, so the actor is that org's SCIM
// connection: ActorType is AuditActorTypeScim and ActorID is the org id (one
// SCIM endpoint per org).
const (
	// AuditActorTypeScim identifies an organization's SCIM connection as the actor.
	AuditActorTypeScim = "scim"
	// AuditResourceTypeScimGroup represents an org's SCIM-provisioned group.
	AuditResourceTypeScimGroup = "scim_group"

	// AuditScimUserProvisionedEvent is logged when SCIM creates a user.
	AuditScimUserProvisionedEvent = "scim.user_provisioned"
	// AuditScimUserProvisionFailedEvent is logged when a SCIM user create fails.
	AuditScimUserProvisionFailedEvent = "scim.user_provision_failed"
	// AuditScimUserUpdatedEvent is logged when SCIM changes a user's attributes.
	AuditScimUserUpdatedEvent = "scim.user_updated"
	// AuditScimUserUpdateFailedEvent is logged when a SCIM user replace, patch,
	// activation change or delete fails (including a refused identifier change).
	AuditScimUserUpdateFailedEvent = "scim.user_update_failed"
	// AuditScimUserDeprovisionedEvent is logged when SCIM deprovisions a user
	// from its org (active:false or DELETE).
	AuditScimUserDeprovisionedEvent = "scim.user_deprovisioned"
	// AuditScimUserReprovisionedEvent is logged when SCIM reactivates a user in
	// its org.
	AuditScimUserReprovisionedEvent = "scim.user_reprovisioned"
	// AuditScimGroupCreatedEvent is logged when SCIM creates a group.
	AuditScimGroupCreatedEvent = "scim.group_created"
	// AuditScimGroupCreateFailedEvent is logged when a SCIM group create fails.
	AuditScimGroupCreateFailedEvent = "scim.group_create_failed"
	// AuditScimGroupUpdatedEvent is logged when SCIM replaces or patches a group
	// (name, external id or membership).
	AuditScimGroupUpdatedEvent = "scim.group_updated"
	// AuditScimGroupUpdateFailedEvent is logged when a SCIM group replace or
	// patch fails.
	AuditScimGroupUpdateFailedEvent = "scim.group_update_failed"
	// AuditScimGroupDeletedEvent is logged when SCIM deletes a group.
	AuditScimGroupDeletedEvent = "scim.group_deleted"
	// AuditScimGroupDeleteFailedEvent is logged when a SCIM group delete fails.
	AuditScimGroupDeleteFailedEvent = "scim.group_delete_failed"
)

// Agent events record API calls made with an RFC 8693 delegated token, on every
// transport. ActorID is the agent, ResourceID the user it acted for.
const (
	// AuditAgentActionEvent is logged when an agent's call passed the scope
	// gate. The metadata outcome says whether it then succeeded.
	AuditAgentActionEvent = "agent.action"
	// AuditAgentActionDeniedEvent is logged when the scope gate refused the
	// call.
	AuditAgentActionDeniedEvent = "agent.action_denied"
	// AuditAgentTokenRejectedEvent is logged when a genuine delegated token is
	// refused before any operation runs: its user's session is gone, its user is
	// inactive, or it was issued for another resource. Once per token and reason.
	AuditAgentTokenRejectedEvent = "agent.token_rejected"
)
