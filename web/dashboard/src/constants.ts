export const LOGO_URL =
	'https://user-images.githubusercontent.com/6964334/147834043-fc384cab-e7ca-40f8-9663-38fc25fd5f3a.png';

export const TextInputType = {
	ACCESS_TOKEN_EXPIRY_TIME: 'ACCESS_TOKEN_EXPIRY_TIME',
	CLIENT_ID: 'CLIENT_ID',
	GOOGLE_CLIENT_ID: 'GOOGLE_CLIENT_ID',
	GITHUB_CLIENT_ID: 'GITHUB_CLIENT_ID',
	FACEBOOK_CLIENT_ID: 'FACEBOOK_CLIENT_ID',
	LINKEDIN_CLIENT_ID: 'LINKEDIN_CLIENT_ID',
	APPLE_CLIENT_ID: 'APPLE_CLIENT_ID',
	DISCORD_CLIENT_ID: 'DISCORD_CLIENT_ID',
	TWITTER_CLIENT_ID: 'TWITTER_CLIENT_ID',
	MICROSOFT_CLIENT_ID: 'MICROSOFT_CLIENT_ID',
	MICROSOFT_ACTIVE_DIRECTORY_TENANT_ID: 'MICROSOFT_ACTIVE_DIRECTORY_TENANT_ID',
	TWITCH_CLIENT_ID: 'TWITCH_CLIENT_ID',
	ROBLOX_CLIENT_ID: 'ROBLOX_CLIENT_ID',
	JWT_ROLE_CLAIM: 'JWT_ROLE_CLAIM',
	REDIS_URL: 'REDIS_URL',
	SMTP_HOST: 'SMTP_HOST',
	SMTP_PORT: 'SMTP_PORT',
	SMTP_USERNAME: 'SMTP_USERNAME',
	SMTP_LOCAL_NAME: 'SMTP_LOCAL_NAME',
	SENDER_EMAIL: 'SENDER_EMAIL',
	SENDER_NAME: 'SENDER_NAME',
	ORGANIZATION_NAME: 'ORGANIZATION_NAME',
	ORGANIZATION_LOGO: 'ORGANIZATION_LOGO',
	DATABASE_NAME: 'DATABASE_NAME',
	DATABASE_TYPE: 'DATABASE_TYPE',
	DATABASE_URL: 'DATABASE_URL',
	GIVEN_NAME: 'given_name',
	MIDDLE_NAME: 'middle_name',
	FAMILY_NAME: 'family_name',
	NICKNAME: 'nickname',
	PHONE_NUMBER: 'phone_number',
	PICTURE: 'picture',
};

export const HiddenInputType = {
	CLIENT_SECRET: 'CLIENT_SECRET',
	GOOGLE_CLIENT_SECRET: 'GOOGLE_CLIENT_SECRET',
	GITHUB_CLIENT_SECRET: 'GITHUB_CLIENT_SECRET',
	FACEBOOK_CLIENT_SECRET: 'FACEBOOK_CLIENT_SECRET',
	LINKEDIN_CLIENT_SECRET: 'LINKEDIN_CLIENT_SECRET',
	APPLE_CLIENT_SECRET: 'APPLE_CLIENT_SECRET',
	DISCORD_CLIENT_SECRET: 'DISCORD_CLIENT_SECRET',
	TWITTER_CLIENT_SECRET: 'TWITTER_CLIENT_SECRET',
	MICROSOFT_CLIENT_SECRET: 'MICROSOFT_CLIENT_SECRET',
	TWITCH_CLIENT_SECRET: 'TWITCH_CLIENT_SECRET',
	ROBLOX_CLIENT_SECRET: 'ROBLOX_CLIENT_SECRET',
	JWT_SECRET: 'JWT_SECRET',
	SMTP_PASSWORD: 'SMTP_PASSWORD',
	ADMIN_SECRET: 'ADMIN_SECRET',
	OLD_ADMIN_SECRET: 'OLD_ADMIN_SECRET',
};

export const ArrayInputType = {
	ROLES: 'ROLES',
	DEFAULT_ROLES: 'DEFAULT_ROLES',
	PROTECTED_ROLES: 'PROTECTED_ROLES',
	ALLOWED_ORIGINS: 'ALLOWED_ORIGINS',
};

export const SelectInputType = {
	JWT_TYPE: 'JWT_TYPE',
	GENDER: 'gender',
	DEFAULT_AUTHORIZE_RESPONSE_TYPE: 'DEFAULT_AUTHORIZE_RESPONSE_TYPE',
	DEFAULT_AUTHORIZE_RESPONSE_MODE: 'DEFAULT_AUTHORIZE_RESPONSE_MODE',
};

export const MultiSelectInputType = {
	USER_ROLES: 'roles',
};

export const TextAreaInputType = {
	CUSTOM_ACCESS_TOKEN_SCRIPT: 'CUSTOM_ACCESS_TOKEN_SCRIPT',
	JWT_PRIVATE_KEY: 'JWT_PRIVATE_KEY',
	JWT_PUBLIC_KEY: 'JWT_PUBLIC_KEY',
};

export const SwitchInputType = {
	APP_COOKIE_SECURE: 'APP_COOKIE_SECURE',
	ADMIN_COOKIE_SECURE: 'ADMIN_COOKIE_SECURE',
	DISABLE_LOGIN_PAGE: 'DISABLE_LOGIN_PAGE',
	DISABLE_MAGIC_LINK_LOGIN: 'DISABLE_MAGIC_LINK_LOGIN',
	DISABLE_EMAIL_VERIFICATION: 'DISABLE_EMAIL_VERIFICATION',
	DISABLE_BASIC_AUTHENTICATION: 'DISABLE_BASIC_AUTHENTICATION',
	DISABLE_MOBILE_BASIC_AUTHENTICATION: 'DISABLE_MOBILE_BASIC_AUTHENTICATION',
	DISABLE_SIGN_UP: 'DISABLE_SIGN_UP',
	DISABLE_REDIS_FOR_ENV: 'DISABLE_REDIS_FOR_ENV',
	DISABLE_STRONG_PASSWORD: 'DISABLE_STRONG_PASSWORD',
	DISABLE_MULTI_FACTOR_AUTHENTICATION: 'DISABLE_MULTI_FACTOR_AUTHENTICATION',
	ENFORCE_MULTI_FACTOR_AUTHENTICATION: 'ENFORCE_MULTI_FACTOR_AUTHENTICATION',
	DISABLE_PLAYGROUND: 'DISABLE_PLAYGROUND',
	DISABLE_TOTP_LOGIN: 'DISABLE_TOTP_LOGIN',
	DISABLE_MAIL_OTP_LOGIN: 'DISABLE_MAIL_OTP_LOGIN',
};

export const DateInputType = {
	BIRTHDATE: 'birthdate',
};

export const ArrayInputOperations = {
	APPEND: 'APPEND',
	REMOVE: 'REMOVE',
};

export const HMACEncryptionType = {
	HS256: 'HS256',
	HS384: 'HS384',
	HS512: 'HS512',
};

export const RSAEncryptionType = {
	RS256: 'RS256',
	RS384: 'RS384',
	RS512: 'RS512',
};

export const ECDSAEncryptionType = {
	ES256: 'ES256',
	ES384: 'ES384',
	ES512: 'ES512',
};

export interface envVarTypes {
	GOOGLE_CLIENT_ID: string;
	GOOGLE_CLIENT_SECRET: string;
	GITHUB_CLIENT_ID: string;
	GITHUB_CLIENT_SECRET: string;
	FACEBOOK_CLIENT_ID: string;
	FACEBOOK_CLIENT_SECRET: string;
	LINKEDIN_CLIENT_ID: string;
	LINKEDIN_CLIENT_SECRET: string;
	APPLE_CLIENT_ID: string;
	APPLE_CLIENT_SECRET: string;
	DISCORD_CLIENT_ID: string;
	DISCORD_CLIENT_SECRET: string;
	TWITTER_CLIENT_ID: string;
	TWITTER_CLIENT_SECRET: string;
	MICROSOFT_CLIENT_ID: string;
	MICROSOFT_CLIENT_SECRET: string;
	MICROSOFT_ACTIVE_DIRECTORY_TENANT_ID: string;
	TWITCH_CLIENT_ID: string;
	TWITCH_CLIENT_SECRET: string;
	ROBLOX_CLIENT_ID: string;
	ROBLOX_CLIENT_SECRET: string;
	ROLES: [string] | [];
	DEFAULT_ROLES: [string] | [];
	PROTECTED_ROLES: [string] | [];
	JWT_TYPE: string;
	JWT_SECRET: string;
	JWT_ROLE_CLAIM: string;
	JWT_PRIVATE_KEY: string;
	JWT_PUBLIC_KEY: string;
	REDIS_URL: string;
	SMTP_HOST: string;
	SMTP_PORT: string;
	SMTP_USERNAME: string;
	SMTP_PASSWORD: string;
	SMTP_LOCAL_NAME: string;
	SENDER_EMAIL: string;
	SENDER_NAME: string;
	ALLOWED_ORIGINS: [string] | [];
	ORGANIZATION_NAME: string;
	ORGANIZATION_LOGO: string;
	CUSTOM_ACCESS_TOKEN_SCRIPT: string;
	ADMIN_SECRET: string;
	APP_COOKIE_SECURE: boolean;
	ADMIN_COOKIE_SECURE: boolean;
	DISABLE_LOGIN_PAGE: boolean;
	DISABLE_MAGIC_LINK_LOGIN: boolean;
	DISABLE_EMAIL_VERIFICATION: boolean;
	DISABLE_BASIC_AUTHENTICATION: boolean;
	DISABLE_MOBILE_BASIC_AUTHENTICATION: boolean;
	DISABLE_SIGN_UP: boolean;
	DISABLE_STRONG_PASSWORD: boolean;
	OLD_ADMIN_SECRET: string;
	DATABASE_NAME: string;
	DATABASE_TYPE: string;
	DATABASE_URL: string;
	ACCESS_TOKEN_EXPIRY_TIME: string;
	DISABLE_MULTI_FACTOR_AUTHENTICATION: boolean;
	ENFORCE_MULTI_FACTOR_AUTHENTICATION: boolean;
	DEFAULT_AUTHORIZE_RESPONSE_TYPE: string;
	DEFAULT_AUTHORIZE_RESPONSE_MODE: string;
	DISABLE_PLAYGROUND: boolean;
	DISABLE_TOTP_LOGIN: boolean;
	DISABLE_MAIL_OTP_LOGIN: boolean;
}

export const envSubViews = {
	INSTANCE_INFO: 'instance-info',
	ROLES: 'roles',
	JWT_CONFIG: 'jwt-config',
	SESSION_STORAGE: 'session-storage',
	EMAIL_CONFIG: 'email-config',
	WHITELIST_VARIABLES: 'whitelist-variables',
	ORGANIZATION_INFO: 'organization-info',
	ACCESS_TOKEN: 'access-token',
	FEATURES: 'features',
	ADMIN_SECRET: 'admin-secret',
	DB_CRED: 'db-cred',
};

export enum WebhookInputDataFields {
	ID = 'id',
	EVENT_DESCRIPTION = 'event_description',
	EVENT_NAME = 'event_name',
	ENDPOINT = 'endpoint',
	ENABLED = 'enabled',
	HEADERS = 'headers',
}

export enum EmailTemplateInputDataFields {
	ID = 'id',
	EVENT_NAME = 'event_name',
	SUBJECT = 'subject',
	CREATED_AT = 'created_at',
	TEMPLATE = 'template',
	DESIGN = 'design',
}

export enum WebhookInputHeaderFields {
	KEY = 'key',
	VALUE = 'value',
}

export enum UpdateModalViews {
	ADD = 'add',
	Edit = 'edit',
}

export const pageLimits: number[] = [5, 10, 15];

export const webhookEventNames = {
	'User signup': 'user.signup',
	'User created': 'user.created',
	'User login': 'user.login',
	'User deleted': 'user.deleted',
	'User access enabled': 'user.access_enabled',
	'User access revoked': 'user.access_revoked',
	'User deactivated': 'user.deactivated',
	'User provisioned': 'user.provisioned',
	'User deprovisioned': 'user.deprovisioned',
	'User SCIM updated': 'user.scim_updated',
	'Group created': 'group.created',
	'Group updated': 'group.updated',
	'Group deleted': 'group.deleted',
	'User approval requested (CIBA)': 'user.approval_requested',
};

export const emailTemplateEventNames = {
	Signup: 'basic_auth_signup',
	'Magic Link Login': 'magic_link_login',
	'Update Email': 'update_email',
	'Forgot Password': 'forgot_password',
	'Verify Otp': 'verify_otp',
	'Invite member': 'invite_member',
	'CIBA approval request': 'ciba_approval',
};

export enum webhookVerifiedStatus {
	VERIFIED = 'verified',
	NOT_VERIFIED = 'not_verified',
	PENDING = 'verification_pending',
}

export const emailTemplateVariables = {
	'user.id': {
		description: `User identifier`,
		value: '{.user.id}}',
	},
	'user.email': {
		description: 'User email address',
		value: '{.user.email}}',
	},
	'user.given_name': {
		description: `User first name`,
		value: '{.user.given_name}}',
	},
	'user.family_name': {
		description: `User last name`,
		value: '{.user.family_name}}',
	},
	'user.middle_name': {
		description: `Middle name of user`,
		value: '{.user.middle_name}}',
	},
	'user.nickname': {
		description: `Nick name of user`,
		value: '{.user.nickname}}',
	},
	'user.preferred_username': {
		description: `Username, by default it is email`,
		value: '{.user.preferred_username}}',
	},
	'user.signup_methods': {
		description: `Comma separated list of methods using which user has signed up`,
		value: '{.user.signup_methods}}',
	},
	'user.email_verified': {
		description: `Whether email is verified or not`,
		value: '{.user.email_verified}}',
	},
	'user.picture': {
		description: `URL of the user profile picture`,
		value: '{.user.picture}}',
	},
	'user.roles': {
		description: `Comma separated list of roles assigned to user`,
		value: '{.user.roles}}',
	},
	'user.gender': {
		description: `Gender of user`,
		value: '{.user.gender}}',
	},
	'user.birthdate': {
		description: `BirthDate of user`,
		value: '{.user.birthdate}}',
	},
	'user.phone_number': {
		description: `Phone number of user`,
		value: '{.user.phone_number}}',
	},
	'user.phone_number_verified': {
		description: `Whether phone number is verified or not`,
		value: '{.user.phone_number_verified}}',
	},
	'user.created_at': {
		description: `User created at time`,
		value: '{.user.created_at}}',
	},
	'user.updated_at': {
		description: `Last updated time at user`,
		value: '{.user.updated_at}}',
	},
	'organization.name': {
		description: `Organization name`,
		value: '{.organization.name}}',
	},
	'organization.logo': {
		description: `Organization logo`,
		value: '{.organization.logo}}',
	},
	verification_url: {
		description: `Verification URL in case of events other than verify otp`,
		value: '{.verification_url}}',
	},
	otp: {
		description: `OTP sent during login with Multi factor authentication`,
		value: '{.otp}}',
	},
	agent_name: {
		description: `CIBA approval: name of the agent asking for approval`,
		value: '{.agent_name}}',
	},
	binding_message: {
		description: `CIBA approval: the agent's own message (not verified)`,
		value: '{.binding_message}}',
	},
	approval_url: {
		description: `CIBA approval: link to the approval page`,
		value: '{.approval_url}}',
	},
	expires_in_minutes: {
		description: `CIBA approval: minutes until the request expires`,
		value: '{.expires_in_minutes}}',
	},
	resource: {
		description: `CIBA approval: the API the agent will call`,
		value: '{.resource}}',
	},
	scopes: {
		description: `CIBA approval: requested scopes, a list (use {{range .scopes}}{{.}}{{end}})`,
		value: '{.scopes}}',
	},
	details: {
		description: `CIBA approval: the action as key/value rows (use {{range .details}}{{.key}}: {{.value}}{{end}})`,
		value: '{.details}}',
	},
};

// cibaEmailTemplateVariables are only rendered for the CIBA approval email.
export const cibaEmailTemplateVariables = [
	'agent_name',
	'binding_message',
	'approval_url',
	'expires_in_minutes',
	'resource',
	'scopes',
	'details',
];

export const webhookPayloadExample: string = `{
	"event_name":"user.login",
	"user":{
	   "birthdate":null,
	   "created_at":1657524721,
	   "email":"lakhan.m.samani@gmail.com",
	   "email_verified":true,
	   "family_name":"Samani",
	   "gender":null,
	   "given_name":"Lakhan",
	   "id":"466d0b31-1b87-420e-bea5-09d05d79c586",
	   "middle_name":null,
	   "nickname":null,
	   "phone_number":null,
	   "phone_number_verified":false,
	   "picture":"https://lh3.googleusercontent.com/a-/AFdZucppvU6a2zIDkX0wvhhapVjT0ZMKDlYCkQDi3NxcUg=s96-c",
	   "preferred_username":"lakhan.m.samani@gmail.com",
	   "revoked_timestamp":null,
	   "roles":[
		  "user"
	   ],
	   "signup_methods":"google",
	   "updated_at":1657526492
	},
	"auth_recipe":"google"
 }`;

export enum EmailTemplateEditors {
	UNLAYER_EDITOR = 'unlayer_editor',
	PLAIN_HTML_EDITOR = 'plain_html_editor',
}

export const ResponseTypes = {
	token: 'token',
	code: 'code',
	id_token: 'id_token',
};

export const ResponseModes = {
	query: 'query',
	form_post: 'form_post',
	fragment: 'fragment',
	web_message: 'web_message',
};

export const pageLimitsExtended: number[] = [10, 25, 50];

export const auditActorTypes = [
	'user',
	'admin',
	'agent',
	'service_account',
	'scim',
	'anonymous',
];

export const auditActionCategories: Record<string, string[]> = {
	'Agents (acting for a user)': [
		'agent.action',
		'agent.action_denied',
		'agent.token_rejected',
	],
	'User Auth': [
		'user.login_success',
		'user.login_failed',
		'user.login_locked',
		'user.signup',
		'user.logout',
		'user.password_changed',
		'user.password_reset',
		'user.magic_link_requested',
		'user.email_verified',
		'user.phone_verified',
		'user.forgot_password_requested',
	],
	'User MFA': [
		'user.mfa_enabled',
		'user.mfa_disabled',
		'user.mfa_recovery_code_used',
		'user.webauthn_credential_added',
		'user.webauthn_credential_deleted',
		'user.mfa_locked',
		'user.mfa_setup_skipped',
		'user.otp_failed',
		'user.otp_locked',
	],
	'User Account': [
		'user.profile_updated',
		'user.deactivated',
		'user.otp_resent',
		'user.verify_email_resent',
		'user.unvouched_credentials_removed',
	],
	Admin: [
		'admin.login_success',
		'admin.login_failed',
		'admin.logout',
		'admin.user_created',
		'admin.user_updated',
		'admin.user_deleted',
		'admin.access_revoked',
		'admin.access_enabled',
		'admin.invite_sent',
		'admin.config_changed',
		'admin.webhook_created',
		'admin.webhook_updated',
		'admin.webhook_deleted',
		'admin.email_template_created',
		'admin.email_template_updated',
		'admin.email_template_deleted',
	],
	OAuth: [
		'oauth.login_initiated',
		'oauth.callback_success',
		'oauth.callback_failed',
		'oauth.unverified_account_replaced',
		'oauth.consent_granted',
		'oauth.consent_denied',
		'oauth.client_registered',
	],
	Tokens: [
		'token.issued',
		'token.refreshed',
		'token.revoked',
		'token.refresh_reuse_detected',
		'token.exchange_failed',
		'token.client_credentials',
		'token.client_credentials_failed',
	],
	Sessions: ['session.created', 'session.terminated'],
	'Permissions (FGA)': [
		'admin.fga_model_written',
		'admin.fga_tuples_written',
		'admin.fga_tuples_deleted',
		'admin.fga_reset',
	],
	'SSO and SAML': [
		'sso.login_initiated',
		'sso.callback_success',
		'sso.callback_failed',
		'saml.login_initiated',
		'saml.acs_success',
		'saml.acs_failed',
		'sso.federated_identity_removed',
		'sso.federated_identity_linked',
		'saml.idp_assertion_issued',
		'saml.idp_assertion_failed',
		'saml.idp_key_rotated',
		'saml.idp_key_retired',
		'saml.idp_service_provider_changed',
		'admin.org_oidc_connection_created',
		'admin.org_oidc_connection_updated',
		'admin.org_oidc_connection_deleted',
		'admin.org_saml_connection_created',
		'admin.org_saml_connection_updated',
		'admin.org_saml_connection_deleted',
	],
	'Clients and trusted issuers': [
		'admin.client_created',
		'admin.client_updated',
		'admin.client_deleted',
		'admin.client_secret_rotated',
		'admin.trusted_issuer_created',
		'admin.trusted_issuer_updated',
		'admin.trusted_issuer_deleted',
	],
	Organizations: [
		'admin.organization_created',
		'admin.organization_create_failed',
		'admin.organization_updated',
		'admin.organization_update_failed',
		'admin.organization_deleted',
		'admin.organization_delete_failed',
		'admin.org_member_added',
		'admin.org_member_add_failed',
		'admin.org_member_removed',
		'admin.org_member_remove_failed',
		'admin.org_domain_requested',
		'admin.org_domain_request_failed',
		'admin.org_domain_verified',
		'admin.org_domain_verify_failed',
		'admin.org_domain_deleted',
		'admin.org_domain_delete_failed',
	],
	SCIM: [
		'admin.scim_endpoint_created',
		'admin.scim_endpoint_create_failed',
		'admin.scim_token_rotated',
		'admin.scim_token_rotate_failed',
		'admin.scim_endpoint_deleted',
		'admin.scim_endpoint_delete_failed',
		'scim.user_provisioned',
		'scim.user_provision_failed',
		'scim.user_updated',
		'scim.user_update_failed',
		'scim.user_deprovisioned',
		'scim.user_reprovisioned',
		'scim.group_created',
		'scim.group_create_failed',
		'scim.group_updated',
		'scim.group_update_failed',
		'scim.group_deleted',
		'scim.group_delete_failed',
	],
	'Human approval (CIBA)': [
		'ciba.requested',
		'ciba.approved',
		'ciba.denied',
		'ciba.blocked',
		'ciba.expired',
		'ciba.token_issued',
	],
};

export const auditResourceTypes = [
	'user',
	'webhook',
	'email_template',
	'session',
	'token',
	'service_account',
	'admin_session',
	'fga_model',
	'fga_tuple',
	'trusted_issuer',
	'org_oidc_connection',
	'org_saml_connection',
	'organization',
	'org_membership',
	'scim_endpoint',
	'org_domain',
	'scim_group',
];
