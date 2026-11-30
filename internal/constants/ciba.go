package constants

// OpenID CIBA Core 1.0 (poll mode) constants.
const (
	// UserApprovalRequestedWebhookEvent fires when an agent asks a user to
	// approve an action through CIBA. The payload carries the user and an
	// `approval_request` object with the approval link, so an app can reach
	// the user through its own channel (for example a mobile push).
	UserApprovalRequestedWebhookEvent = `user.approval_requested`

	// CIBAApprovalEmailEvent is the email template event for a CIBA approval
	// request: it carries the link to the approval page.
	CIBAApprovalEmailEvent = "ciba_approval"

	// AuditCIBARequestedEvent records a backchannel authentication request
	// for a user that can be approved.
	AuditCIBARequestedEvent = "ciba.requested"
	// AuditCIBAApprovedEvent records the user approving a CIBA request.
	AuditCIBAApprovedEvent = "ciba.approved"
	// AuditCIBADeniedEvent records the user denying a CIBA request.
	AuditCIBADeniedEvent = "ciba.denied"
	// AuditCIBABlockedEvent records the user denying a CIBA request and
	// blocking the agent from asking again for 24 hours.
	AuditCIBABlockedEvent = "ciba.blocked"
	// AuditCIBATokenIssuedEvent records the tokens issued for an approved
	// CIBA request.
	AuditCIBATokenIssuedEvent = "ciba.token_issued"
	// AuditCIBAExpiredEvent records a request that expired undecided. It is
	// written the first time the agent's poll finds it expired: the memory
	// store cannot be scanned on every backend, so there is no sweep, and a
	// request the agent never polls again leaves only ciba.requested.
	AuditCIBAExpiredEvent = "ciba.expired"
)
