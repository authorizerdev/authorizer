// Package metrics defines Prometheus collectors and helpers for Authorizer observability
// (HTTP traffic, auth events, GraphQL, security signals, and database health).
package metrics

import (
	"strings"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/vektah/gqlparser/v2/ast"
)

var initOnce sync.Once

// Auth event names used as label values for AuthEventsTotal.
const (
	EventLogin         = "login"
	EventSignup        = "signup"
	EventLogout        = "logout"
	EventForgotPwd     = "forgot_password"
	EventResetPwd      = "reset_password"
	EventVerifyEmail   = "verify_email"
	EventVerifyOTP     = "verify_otp"
	EventMagicLink     = "magic_link_login"
	EventAdminLogin    = "admin_login"
	EventAdminLogout   = "admin_logout"
	EventOAuthLogin    = "oauth_login"
	EventOAuthCallback = "oauth_callback"
	EventTokenIssued   = "token_issued"
	EventTokenRefresh  = "token_refresh"
	EventTokenRevoke   = "token_revoke"
	// EventTokenExchange counts RFC 8693 delegation exchanges specifically,
	// success and failure. EventTokenIssued stays the count of ALL issuance
	// (unchanged, so existing dashboards keep working) — but it carries no grant
	// label, so before this there was no way to see delegated issuance apart from
	// authorization_code or client_credentials, and no failure count at all to
	// compute a rate against.
	EventTokenExchange = "token_exchange"

	StatusSuccess = "success"
	StatusFailure = "failure"
)

// Security event labels for RecordSecurityEvent. All values must be
// low-cardinality; never pass user-controlled strings as event or reason.
const (
	// SecurityEventGinContextMissing fires when a GraphQL resolver cannot
	// extract a gin.Context from the request context. This should never happen
	// in production — it indicates the resolver was called outside the normal
	// HTTP middleware chain.
	SecurityEventGinContextMissing = "gin_context_missing"
)

var (
	// HTTPRequestsTotal is the total number of HTTP requests received.
	HTTPRequestsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "authorizer_http_requests_total",
			Help: "Total number of HTTP requests",
		},
		[]string{"method", "path", "status"},
	)

	// HTTPRequestDuration tracks the duration of HTTP requests in seconds.
	HTTPRequestDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "authorizer_http_request_duration_seconds",
			Help:    "HTTP request duration in seconds",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"method", "path"},
	)

	// AuthEventsTotal is the total number of authentication events.
	AuthEventsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "authorizer_auth_events_total",
			Help: "Total number of authentication events",
		},
		[]string{"event", "status"},
	)

	// APIOperationsTotal counts API operations by the protocol they were served
	// over (graphql, grpc, rest), the operation name, and the result status.
	// All three labels are low-cardinality (protocol constants, method/operation
	// names, ok|error), so this lets dashboards attribute every operation to its
	// transport.
	APIOperationsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "authorizer_api_operations_total",
			Help: "Total number of API operations by protocol, operation, and status",
		},
		[]string{"protocol", "operation", "status"},
	)

	// ActiveSessions is the current number of active sessions.
	ActiveSessions = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "authorizer_active_sessions",
			Help: "Number of active sessions",
		},
	)

	// SecurityEventsTotal tracks security-sensitive events for alerting.
	SecurityEventsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "authorizer_security_events_total",
			Help: "Total number of security-relevant events (failed logins, invalid tokens, etc.)",
		},
		[]string{"event", "reason"},
	)

	// GraphQLErrorsTotal tracks GraphQL responses that contain errors (HTTP 200 but with errors).
	GraphQLErrorsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "authorizer_graphql_errors_total",
			Help: "Total number of GraphQL responses containing errors. operation is the single root field selected (bounded by the schema), or introspection|multiple|other",
		},
		[]string{"operation"},
	)

	// GraphQLLimitRejectionsTotal tracks GraphQL operations rejected because
	// they exceeded one of the configured query limits (depth, complexity,
	// alias count, body size). Use this to spot abuse patterns or to tune
	// the limits — a sustained non-zero rate on the legitimate operation
	// surface usually means the limit is too tight.
	GraphQLLimitRejectionsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "authorizer_graphql_limit_rejections_total",
			Help: "GraphQL operations rejected for exceeding a configured query limit. limit label is one of: depth, complexity, alias, body_size",
		},
		[]string{"limit"},
	)

	// GraphQLRequestDuration tracks GraphQL operation latency.
	GraphQLRequestDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "authorizer_graphql_request_duration_seconds",
			Help:    "GraphQL operation duration in seconds. operation is the single root field selected (bounded by the schema), or introspection|multiple|other",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"operation"},
	)

	// DBHealthCheckTotal tracks database health check outcomes.
	DBHealthCheckTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "authorizer_db_health_check_total",
			Help: "Total number of database health checks by result",
		},
		[]string{"status"},
	)

	// ClientIDHeaderMissingTotal counts allowed requests with no X-Authorizer-Client-ID header.
	ClientIDHeaderMissingTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "authorizer_client_id_header_missing_total",
			Help: "Total requests that omitted X-Authorizer-Client-ID (allowed for some routes)",
		},
	)

	// FgaChecksTotal is the headline fine-grained-authorization access-decision
	// counter: every access-decision check by outcome, across every decision
	// surface (client-facing checks, session/token required-relations gating,
	// and login/SSO-time claim derivation). Use it for FGA adoption tracking
	// and denial/error alerting.
	// operation: check_permissions | list_permissions | required_relations |
	// derived_roles. result: allowed | denied | error.
	// NOTE: required_relations runs on the session/JWT-validation hot path and
	// derived_roles on every login/SSO claim derivation — both are far
	// higher-QPS than the admin-triggered check_permissions/list_permissions
	// calls. A PromQL query that aggregates this family WITHOUT filtering by
	// `operation` will be dominated by these two series.
	FgaChecksTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "authorizer_fga_checks_total",
			Help: "Total fine-grained authorization access decisions. operation=check_permissions|list_permissions|required_relations|derived_roles, result=allowed|denied|error",
		},
		[]string{"operation", "result"},
	)

	// FgaDelegatedChecksTotal counts access decisions made for an RFC 8693
	// DELEGATED caller — an agent acting on behalf of a user — and, when
	// denied, which side of the intersection refused.
	//
	// A separate series rather than another label on FgaChecksTotal: adding a
	// dimension there would fan out every existing series and silently change
	// the meaning of dashboards and alerts already aggregating that family.
	//
	// The outcome label is what makes an intersection denial diagnosable.
	// Without it, an agent losing access looks identical to any other denial,
	// and the operator cannot tell whether to grant the AGENT a tuple or fix
	// the USER's access — the single most likely support question once agent
	// subjects are in play.
	FgaDelegatedChecksTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "authorizer_fga_delegated_checks_total",
			Help: "Fine-grained authorization decisions for delegated (agent-acting-for-user) callers. operation=check_permissions|list_permissions, outcome=allowed|denied_by_agent|denied_by_user|not_enforced",
		},
		[]string{"operation", "outcome"},
	)

	// FgaCheckDuration tracks the latency of FGA access-decision calls (the
	// OpenFGA engine Check/ListObjects call), in seconds, across every
	// decision surface — see FgaChecksTotal's doc comment for the QPS caveat
	// on required_relations/derived_roles.
	// operation: check_permissions | list_permissions | required_relations |
	// derived_roles.
	FgaCheckDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "authorizer_fga_check_duration_seconds",
			Help:    "Fine-grained authorization engine call duration in seconds. operation=check_permissions|list_permissions|required_relations|derived_roles",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"operation"},
	)

	// FgaOperationsTotal counts non-decision FGA operations (model/tuple
	// management, enumeration, reset) by outcome — useful for auditing admin
	// authorization changes and alerting on failures.
	// operation: get_model|write_model|read_tuples|write_tuples|delete_tuples|list_users|expand|list_permissions|reset.
	// result: success | error.
	FgaOperationsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "authorizer_fga_operations_total",
			Help: "Total non-decision fine-grained authorization operations by outcome. result=success|error",
		},
		[]string{"operation", "result"},
	)

	// WeakSignatureVerificationsTotal counts signatures from trusted issuers
	// (client assertions) and SSO connections (upstream ID tokens) that were
	// accepted with a key below current guidance: RSA under 3072 bits or P-256.
	// Both labels are bounded: surface=client_assertion|sso_id_token, and alg is
	// one of the verifier's allow-listed algorithms.
	WeakSignatureVerificationsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "authorizer_weak_signature_verifications_total",
			Help: "Signatures from trusted issuers and SSO connections accepted with a key below current guidance (RSA under 3072 bits, P-256). surface=client_assertion|sso_id_token",
		},
		[]string{"surface", "alg"},
	)

	// CIBAOutcomesTotal counts how CIBA requests that could reach a user ended,
	// per client, so a deny rate can be alerted on per agent:
	//   sum by (client_id) (rate(authorizer_ciba_outcomes_total{outcome=~"denied|blocked"}[1h]))
	//   / sum by (client_id) (rate(authorizer_ciba_outcomes_total[1h]))
	// client_id is bounded: only admin-registered service accounts can use
	// CIBA. Requests that could never reach a user (unknown, blocked or capped
	// users) are not counted. outcome=approved|denied|blocked|expired; expired
	// is counted when the agent's poll first finds the request expired.
	CIBAOutcomesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "authorizer_ciba_outcomes_total",
			Help: "CIBA requests by how they ended. outcome=approved|denied|blocked|expired",
		},
		[]string{"client_id", "outcome"},
	)

	// CIBATimeToDecision is how long users take to approve or deny a CIBA
	// request, from the request to the decision. outcome=approved|denied|blocked.
	CIBATimeToDecision = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "authorizer_ciba_time_to_decision_seconds",
			Help:    "Seconds from a CIBA request to the user's decision. outcome=approved|denied|blocked",
			Buckets: []float64{5, 10, 20, 30, 60, 120, 180, 300, 450, 600},
		},
		[]string{"outcome"},
	)

	// PanicsRecoveredTotal counts panics recovered from fire-and-forget
	// background goroutines (internal/asyncutil.Go). Any nonzero rate means a
	// background side-effect (email/SMS send, webhook, audit log) hit a bug
	// that would otherwise have crashed the whole process — always worth
	// alerting on.
	PanicsRecoveredTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "authorizer_panics_recovered_total",
			Help: "Total panics recovered from fire-and-forget background goroutines",
		},
	)

	// AgentActionsTotal counts API calls made with an RFC 8693 delegated token.
	AgentActionsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "authorizer_agent_actions_total",
			Help: "API calls made by agents acting for a user. operation is the delegatable operation's name or other, outcome=success|error|not_delegatable|scope_missing",
		},
		[]string{"operation", "protocol", "outcome"},
	)

	// AuditWriteFailuresTotal counts audit records lost because storage refused
	// the write. Any nonzero rate means the audit trail has holes.
	AuditWriteFailuresTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "authorizer_audit_write_failures_total",
			Help: "Audit log records that could not be stored and were lost",
		},
	)
)

// staticAssetPathSuffixes are path suffixes (after lowercasing) treated as static files
// for HTTP metrics filtering (images, icons, fonts, source maps, PWA manifest).
var staticAssetPathSuffixes = []string{
	".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg", ".ico", ".bmp", ".avif", ".jfif",
	".woff", ".woff2", ".ttf", ".otf", ".eot",
	".webmanifest",
	".map",
}

// SkipHTTPRequestMetrics reports whether a request path should be omitted from
// HTTP request counters and histograms (UI routes, static assets, favicons, images, fonts).
func SkipHTTPRequestMetrics(path string) bool {
	if path == "" {
		return false
	}
	if path == "/app" || strings.HasPrefix(path, "/app/") {
		return true
	}
	if path == "/dashboard" || strings.HasPrefix(path, "/dashboard/") {
		return true
	}
	if path == "/metrics" {
		return true
	}
	for _, seg := range strings.Split(path, "/") {
		if strings.HasPrefix(seg, "chunk-") {
			return true
		}
	}
	return skipHTTPRequestMetricsStaticAsset(path)
}

func skipHTTPRequestMetricsStaticAsset(path string) bool {
	p := strings.ToLower(path)
	if i := strings.Index(p, "?"); i >= 0 {
		p = p[:i]
	}
	switch p {
	case "/robots.txt", "/sitemap.xml", "/humans.txt", "/security.txt":
		return true
	}
	for _, suf := range staticAssetPathSuffixes {
		if strings.HasSuffix(p, suf) {
			return true
		}
	}
	file := p
	if i := strings.LastIndex(p, "/"); i >= 0 {
		file = p[i+1:]
	}
	if file == "" {
		return false
	}
	if strings.HasPrefix(file, "favicon") {
		return true
	}
	// Common browser / PWA icon filenames without matching suffix rules above.
	if strings.Contains(file, "apple-touch-icon") ||
		strings.Contains(file, "android-chrome") ||
		strings.Contains(file, "safari-pinned-tab") ||
		strings.Contains(file, "mstile-") {
		return true
	}
	return false
}

// Init registers all metrics with the default prometheus registry.
// It is safe to call multiple times; registration happens only once.
func Init() {
	initOnce.Do(func() {
		prometheus.MustRegister(HTTPRequestsTotal)
		prometheus.MustRegister(HTTPRequestDuration)
		prometheus.MustRegister(AuthEventsTotal)
		prometheus.MustRegister(APIOperationsTotal)
		prometheus.MustRegister(ActiveSessions)
		prometheus.MustRegister(SecurityEventsTotal)
		prometheus.MustRegister(GraphQLErrorsTotal)
		prometheus.MustRegister(GraphQLLimitRejectionsTotal)
		prometheus.MustRegister(GraphQLRequestDuration)
		prometheus.MustRegister(DBHealthCheckTotal)
		prometheus.MustRegister(ClientIDHeaderMissingTotal)
		prometheus.MustRegister(FgaChecksTotal)
		prometheus.MustRegister(FgaDelegatedChecksTotal)
		prometheus.MustRegister(FgaCheckDuration)
		prometheus.MustRegister(FgaOperationsTotal)
		prometheus.MustRegister(PanicsRecoveredTotal)
		prometheus.MustRegister(AgentActionsTotal)
		prometheus.MustRegister(AuditWriteFailuresTotal)
		prometheus.MustRegister(WeakSignatureVerificationsTotal)
		prometheus.MustRegister(CIBAOutcomesTotal)
		prometheus.MustRegister(CIBATimeToDecision)
	})
}

// Fixed values of the GraphQL `operation` label besides schema root-field names.
const (
	// GraphQLOperationIntrospection labels operations that select only
	// introspection fields (__schema, __type, __typename).
	GraphQLOperationIntrospection = "introspection"
	// GraphQLOperationMultiple labels operations that select more than one
	// distinct root field. Combinations are not enumerated: they are
	// client-chosen and their number grows exponentially with the schema.
	GraphQLOperationMultiple = "multiple"
	// GraphQLOperationOther labels anything that cannot be attributed to a
	// schema root field.
	GraphQLOperationOther = "other"
)

// maxFragmentDepth bounds the walk through root-level fragments. The validator
// already rejects fragment cycles; this is only a backstop.
const maxFragmentDepth = 16

// GraphQLOperationLabel maps a parsed, validated GraphQL operation to the
// value of the `operation` label on the GraphQL metrics.
//
// The label is the name of the single root field the operation selects (e.g.
// "login", "meta"), GraphQLOperationIntrospection, GraphQLOperationMultiple or
// GraphQLOperationOther. Every value is therefore a schema root field or one of
// three constants, so the label set is bounded by the schema no matter what a
// client sends. The client-chosen operationName is deliberately ignored: any
// function of it (even a hash) mints one series per distinct name.
//
// A root field is only used once the validator has resolved it against the
// schema (ast.Field.Definition set); anything else is GraphQLOperationOther.
// Aliases are ignored (Field.Name, not Field.Alias), as are @skip/@include.
func GraphQLOperationLabel(op *ast.OperationDefinition) string {
	if op == nil {
		return GraphQLOperationOther
	}
	names := map[string]struct{}{}
	if !collectRootFieldNames(op.SelectionSet, 0, names) || len(names) == 0 {
		return GraphQLOperationOther
	}
	if len(names) > 1 {
		allIntrospection := true
		for n := range names {
			if !strings.HasPrefix(n, "__") {
				allIntrospection = false
				break
			}
		}
		if allIntrospection {
			return GraphQLOperationIntrospection
		}
		return GraphQLOperationMultiple
	}
	for n := range names {
		if strings.HasPrefix(n, "__") {
			return GraphQLOperationIntrospection
		}
		return n
	}
	return GraphQLOperationOther
}

// collectRootFieldNames adds the names of the schema fields selected at the
// root of set (following fragments) to out. It reports false when a field was
// not resolved against the schema or the fragment nesting is implausibly deep.
func collectRootFieldNames(set ast.SelectionSet, depth int, out map[string]struct{}) bool {
	if depth > maxFragmentDepth {
		return false
	}
	for _, sel := range set {
		switch s := sel.(type) {
		case *ast.Field:
			if s.Definition == nil {
				return false
			}
			out[s.Name] = struct{}{}
		case *ast.InlineFragment:
			if !collectRootFieldNames(s.SelectionSet, depth+1, out) {
				return false
			}
		case *ast.FragmentSpread:
			if s.Definition == nil || !collectRootFieldNames(s.Definition.SelectionSet, depth+1, out) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// RecordAuthEvent records an authentication event with given status.
// event and status must be low-cardinality values (package constants); do not pass user input.
func RecordAuthEvent(event, status string) {
	AuthEventsTotal.WithLabelValues(event, status).Inc()
}

// OperationStatusOK / OperationStatusError are the low-cardinality status label
// values for RecordAPIOperation.
const (
	OperationStatusOK    = "ok"
	OperationStatusError = "error"
)

// RecordAPIOperation records a performed API operation labeled by transport
// protocol (constants.Protocol*), operation name, and status. All three must be
// low-cardinality (protocol constants, method/operation names, ok|error) — never
// pass user-controlled strings.
func RecordAPIOperation(protocol, operation, status string) {
	APIOperationsTotal.WithLabelValues(protocol, operation, status).Inc()
}

// RecordSecurityEvent records a security-relevant event for alerting.
// event and reason must be low-cardinality values; do not pass user-controlled strings.
func RecordSecurityEvent(event, reason string) {
	SecurityEventsTotal.WithLabelValues(event, reason).Inc()
}

// RecordWeakSignatureVerification counts one signature accepted with a weak
// key. surface is client_assertion or sso_id_token; alg must be an
// allow-listed algorithm, never a raw header value.
func RecordWeakSignatureVerification(surface, alg string) {
	WeakSignatureVerificationsTotal.WithLabelValues(surface, alg).Inc()
}

// RecordGraphQLError records a GraphQL response containing errors. label must
// come from GraphQLOperationLabel; never pass a client-supplied operation name.
func RecordGraphQLError(label string) {
	GraphQLErrorsTotal.WithLabelValues(label).Inc()
}

// GraphQL query-limit kind labels (low-cardinality, package-internal).
const (
	GraphQLLimitDepth      = "depth"
	GraphQLLimitComplexity = "complexity"
	GraphQLLimitAlias      = "alias"
	GraphQLLimitBodySize   = "body_size"
)

// RecordGraphQLLimitRejection records a GraphQL operation rejected for
// exceeding one of the configured query limits. limit must be one of the
// GraphQLLimit* constants above.
func RecordGraphQLLimitRejection(limit string) {
	GraphQLLimitRejectionsTotal.WithLabelValues(limit).Inc()
}

// RecordClientIDHeaderMissing records a request that had no client ID header.
func RecordClientIDHeaderMissing() {
	ClientIDHeaderMissingTotal.Inc()
}

// FGA operation labels (low-cardinality, package constants). Never pass
// user-controlled strings as label values.
const (
	FgaOpCheckPermissions = "check_permissions"
	FgaOpListPermissions  = "list_permissions"
	FgaOpGetModel         = "get_model"
	FgaOpWriteModel       = "write_model"
	// FgaOpReadTuples is recorded once per engine-level page read, not once per
	// logical caller request — a caller that paginates internally (e.g. SCIM's
	// group-membership listing) increments this once per page.
	FgaOpReadTuples   = "read_tuples"
	FgaOpWriteTuples  = "write_tuples"
	FgaOpDeleteTuples = "delete_tuples"
	FgaOpListUsers    = "list_users"
	FgaOpExpand       = "expand"
	FgaOpReset        = "reset"
	// FgaOpRequiredRelations is the session/token-validation-time gate
	// (enforceRequiredRelations) — a Check call, decision-family like
	// check_permissions/list_permissions.
	FgaOpRequiredRelations = "required_relations"
	// FgaOpDerivedRoles is the login/SSO-time claim-derivation lookup shared by
	// SAML group assertion and JWT role derivation (both ListObjects calls).
	// The two call sites share this one label — the series does not
	// distinguish which of the two triggered a given sample.
	FgaOpDerivedRoles = "derived_roles"
)

// FGA result labels.
const (
	FgaResultAllowed = "allowed"
	FgaResultDenied  = "denied"
	FgaResultError   = "error"
	FgaResultSuccess = "success"
)

// Outcomes for FgaDelegatedChecksTotal.
const (
	// FgaDelegatedAllowed means both the agent and the delegating user were
	// permitted — the intersection held.
	FgaDelegatedAllowed = "allowed"
	// FgaDelegatedDeniedByAgent means the agent lacks its own grant. The user
	// may well have access; the agent was not given it. Fix: grant the AGENT.
	FgaDelegatedDeniedByAgent = "denied_by_agent"
	// FgaDelegatedDeniedByUser means the agent had its grant but the
	// delegating user does not have access. This is the Confused Deputy case
	// the intersection exists to stop. Fix: do NOT widen the agent — the user
	// genuinely lacks access.
	FgaDelegatedDeniedByUser = "denied_by_user"
	// FgaDelegatedNotEnforced means a delegated caller arrived but the active
	// authorization model declares no `agent` type, so the agent half of the
	// intersection could not be evaluated and the request was authorized as
	// the delegating USER ALONE.
	//
	// This is the only outcome that reports a security property NOT being
	// enforced, and it is silent by construction — the request succeeds and
	// nothing in the response says the agent was unconstrained. Alert on it:
	// a non-zero rate means agent tokens are carrying their user's full
	// authority. Fix: declare `type agent` in the model and grant the agents.
	FgaDelegatedNotEnforced = "not_enforced"
)

// RecordFgaDelegatedCheck records one delegated access decision and, on a
// denial, which side of the intersection refused.
func RecordFgaDelegatedCheck(operation, outcome string) {
	FgaDelegatedChecksTotal.WithLabelValues(operation, outcome).Inc()
}

// RecordFgaCheck records a single FGA access decision.
// operation must be FgaOpCheckPermissions; result must be one of
// FgaResultAllowed / FgaResultDenied / FgaResultError.
func RecordFgaCheck(operation, result string) {
	FgaChecksTotal.WithLabelValues(operation, result).Inc()
}

// RecordFgaCheckResult is a convenience wrapper that maps a boolean decision to
// the allowed/denied result label.
func RecordFgaCheckResult(operation string, allowed bool) {
	if allowed {
		RecordFgaCheck(operation, FgaResultAllowed)
		return
	}
	RecordFgaCheck(operation, FgaResultDenied)
}

// ObserveFgaCheckDuration records the latency of an FGA engine call in seconds.
// operation must be one of the FgaOp* constants for client-facing reads.
func ObserveFgaCheckDuration(operation string, seconds float64) {
	FgaCheckDuration.WithLabelValues(operation).Observe(seconds)
}

// RecordFgaOperation records a non-decision FGA operation outcome.
// operation must be an FgaOp* constant; result must be FgaResultSuccess or
// FgaResultError.
func RecordFgaOperation(operation, result string) {
	FgaOperationsTotal.WithLabelValues(operation, result).Inc()
}

// RecordPanicRecovered records a panic recovered from a fire-and-forget
// background goroutine.
func RecordPanicRecovered() {
	PanicsRecoveredTotal.Inc()
}

// Outcome labels for RecordAgentAction.
const (
	AgentOutcomeSuccess = "success"
	AgentOutcomeError   = "error"
	// AgentOutcomeNotDelegatable means no delegated token may call the
	// operation: a client bug, or probing.
	AgentOutcomeNotDelegatable = "not_delegatable"
	// AgentOutcomeScopeMissing means this token was not granted the scope.
	AgentOutcomeScopeMissing = "scope_missing"
)

// AgentOperationOther labels operations that are not delegatable, which keeps
// the operation label to the few names in the delegatedscope table.
const AgentOperationOther = "other"

// RecordAgentAction counts one API call made with a delegated token.
func RecordAgentAction(operation, protocol, outcome string) {
	AgentActionsTotal.WithLabelValues(operation, protocol, outcome).Inc()
}

// RecordAuditWriteFailure counts an audit record that could not be stored.
func RecordAuditWriteFailure() {
	AuditWriteFailuresTotal.Inc()
}

// CIBA outcome labels for RecordCIBAOutcome.
const (
	CIBAOutcomeApproved = "approved"
	CIBAOutcomeDenied   = "denied"
	CIBAOutcomeBlocked  = "blocked"
	CIBAOutcomeExpired  = "expired"
)

// RecordCIBAOutcome counts how a CIBA request ended. A decision (not expired)
// also records the seconds the user took; pass a negative value to skip it.
// clientID must be the authenticated client's id, never request input.
func RecordCIBAOutcome(clientID, outcome string, secondsToDecision int64) {
	CIBAOutcomesTotal.WithLabelValues(clientID, outcome).Inc()
	if outcome != CIBAOutcomeExpired && secondsToDecision >= 0 {
		CIBATimeToDecision.WithLabelValues(outcome).Observe(float64(secondsToDecision))
	}
}
