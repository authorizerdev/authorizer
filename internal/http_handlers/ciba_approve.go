package http_handlers

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/cookie"
	"github.com/authorizerdev/authorizer/internal/metrics"
	"github.com/authorizerdev/authorizer/internal/parsers"
	"github.com/authorizerdev/authorizer/internal/token"
	"github.com/authorizerdev/authorizer/internal/utils"
)

// CIBAApproveHandler serves GET and POST /oauth/bc-approve, where a user
// approves or denies a CIBA request (design §4.3).
//
// Only Authorizer's own session cookie can approve: the page validates it with
// ValidateBrowserSession (which checks the session is still live, not just
// that the cookie decrypts) and never reads a bearer token, so no OAuth
// client, including the agent's own UI holding the user's token, can approve
// for the user. The session must be recent (--ciba-step-up-max-age) and not a
// magic-link sign-in, because the approval link itself arrived by email.
//
// The approval id in the URL is a lookup handle, not a credential: knowing it
// only shows the page to the user it belongs to, once they are signed in.
func (h *httpProvider) CIBAApproveHandler() gin.HandlerFunc {
	return func(gc *gin.Context) {
		gc.Header("Cache-Control", "no-store, no-cache, must-revalidate")
		gc.Header("Pragma", "no-cache")
		gc.Header("Content-Security-Policy",
			"default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https:; "+
				"frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
		if gc.Request.Method == http.MethodPost {
			h.cibaDecide(gc)
			return
		}
		h.cibaShowApproval(gc)
	}
}

// cibaNotice renders a message page. actionURL/actionLabel add a link.
func (h *httpProvider) cibaNotice(gc *gin.Context, status int, title, message, actionURL, actionLabel string) {
	gc.HTML(status, "ciba_approve.tmpl", gin.H{
		"notice":            true,
		"title":             title,
		"message":           message,
		"action_url":        actionURL,
		"action_label":      actionLabel,
		"organization_name": h.Config.OrganizationName,
		"organization_logo": h.Config.OrganizationLogo,
	})
}

func (h *httpProvider) cibaNotFound(gc *gin.Context) {
	h.cibaNotice(gc, http.StatusNotFound, "Request not found",
		"This approval request does not exist, has expired, or is for a different account.", "", "")
}

// cibaLoginURL sends the user through the login UI and back to the approval
// page, the same detour the SAML IdP continuation uses (bounceSAMLIDPToLogin).
func cibaLoginURL(hostname, approvalID string) string {
	return cibaLoginURLWith(hostname, approvalID, nil)
}

// cibaMFAParams are the MFA-gate parameters a social or SSO login appends to
// its redirect_uri when it withholds the session pending MFA
// (EvaluateMFAGateForOAuth). The login UI reads them from its own URL.
var cibaMFAParams = []string{"mfa_required", "mfa_methods", "mfa_gate"}

// cibaLoginURLWith is cibaLoginURL carrying the MFA-gate parameters from the
// current request, so a social login that stopped for MFA continues to the MFA
// screen instead of starting the login over (which would loop).
func cibaLoginURLWith(hostname, approvalID string, current url.Values) string {
	back := hostname + "/oauth/bc-approve?id=" + url.QueryEscape(approvalID)
	q := url.Values{"redirect_uri": {back}}
	for _, k := range cibaMFAParams {
		if v := current.Get(k); v != "" {
			q.Set(k, v)
		}
	}
	return "/app?" + q.Encode()
}

// cibaSession returns the caller's live browser session, or nil.
func (h *httpProvider) cibaSession(gc *gin.Context) (*token.SessionData, string) {
	sessionToken, err := cookie.GetSession(gc)
	if err != nil || sessionToken == "" {
		return nil, ""
	}
	sd, err := h.TokenProvider.ValidateBrowserSession(gc, sessionToken)
	if err != nil {
		return nil, ""
	}
	return sd, sessionToken
}

// cibaStepUpNeeded reports why a session cannot approve, or "" when it can.
func (h *httpProvider) cibaStepUpNeeded(sd *token.SessionData) string {
	if sd.LoginMethod == constants.AuthRecipeMethodMagicLinkLogin {
		return "magic_link"
	}
	if time.Now().Unix()-sd.EffectiveAuthTime() > h.Config.CIBAStepUpMaxAge {
		return "stale"
	}
	return ""
}

func (h *httpProvider) cibaShowApproval(gc *gin.Context) {
	approvalID := strings.TrimSpace(gc.Query("id"))
	if approvalID == "" {
		h.cibaNotFound(gc)
		return
	}
	reqHash, err := h.MemoryStoreProvider.GetCache(cibaApprovalKey(cibaHash(approvalID)))
	if err != nil || reqHash == "" {
		h.cibaNotFound(gc)
		return
	}
	req, err := h.loadCIBARequest(reqHash)
	if err != nil || req == nil || req.UserID == "" {
		h.cibaNotFound(gc)
		return
	}
	hostname := parsers.GetHost(gc)

	sd, sessionToken := h.cibaSession(gc)
	if sd == nil {
		gc.Redirect(http.StatusFound, cibaLoginURLWith(hostname, approvalID, gc.Request.URL.Query()))
		return
	}
	if sd.Subject != req.UserID {
		h.cibaNotFound(gc)
		return
	}
	if time.Now().Unix() > req.ExpiresAt {
		h.cibaNotice(gc, http.StatusGone, "Request expired", "This approval request has expired. Nothing was approved.", "", "")
		return
	}
	if d, err := h.loadCIBADecision(reqHash); err != nil || d != nil {
		h.cibaNotice(gc, http.StatusConflict, "Already answered", "This request has already been approved or denied.", "", "")
		return
	}
	switch h.cibaStepUpNeeded(sd) {
	case "magic_link":
		// Not an automatic redirect: signing in by magic link again would come
		// straight back here.
		h.revokeBrowserSession(gc, sessionToken)
		h.cibaNotice(gc, http.StatusOK, "Sign in again to approve",
			"This request was sent to your email, so signing in with an email link cannot confirm it. "+
				"Sign in with your password, a passkey, or a social or SSO account.",
			cibaLoginURL(hostname, approvalID), "Sign in")
		return
	case "stale":
		h.revokeBrowserSession(gc, sessionToken)
		gc.Redirect(http.StatusFound, cibaLoginURL(hostname, approvalID))
		return
	}

	formID := uuid.NewString()
	state, _ := json.Marshal(cibaFormState{ReqHash: reqHash, UserID: sd.Subject, SessionNonce: sd.Nonce})
	if err := h.MemoryStoreProvider.SetState(cibaFormStatePrefix+formID, string(state)); err != nil {
		h.cibaNotice(gc, http.StatusInternalServerError, "Something went wrong", "Please open the link again.", "", "")
		return
	}
	remaining := req.ExpiresAt - time.Now().Unix()
	metrics.RecordSecurityEvent("ciba_approval_shown", "ok")
	gc.HTML(http.StatusOK, "ciba_approve.tmpl", gin.H{
		"agent_name":        req.ClientName,
		"agent_id":          req.ClientID,
		"details":           displayAuthorizationDetails(decodeAuthorizationDetails(req.AuthorizationDetails)),
		"resource":          req.Resource,
		"scopes":            req.Scopes,
		"binding_message":   req.BindingMessage,
		"expires_in":        (remaining + 59) / 60,
		"form_token":        formID,
		"organization_name": h.Config.OrganizationName,
		"organization_logo": h.Config.OrganizationLogo,
	})
}

func (h *httpProvider) cibaDecide(gc *gin.Context) {
	hostname := parsers.GetHost(gc)
	// The form token is the CSRF defence (single use, bound to the session it
	// was rendered for); the Origin check is a second one.
	if !sameOrigin(gc.GetHeader("Origin"), hostname) {
		h.cibaNotice(gc, http.StatusForbidden, "Request refused", "This form must be submitted from the approval page.", "", "")
		return
	}
	action := gc.PostForm("decision")
	if action != "approve" && action != "deny" && action != "deny_block" {
		h.cibaNotice(gc, http.StatusBadRequest, "Request refused", "Unknown decision.", "", "")
		return
	}
	raw, err := h.MemoryStoreProvider.GetAndRemoveState(cibaFormStatePrefix + strings.TrimSpace(gc.PostForm("form_token")))
	if err != nil || raw == "" {
		h.cibaNotice(gc, http.StatusBadRequest, "This page has expired",
			"The approval form expired or was already submitted. Open the link from your email again.", "", "")
		return
	}
	var fs cibaFormState
	if err := json.Unmarshal([]byte(raw), &fs); err != nil {
		h.cibaNotFound(gc)
		return
	}
	sd, _ := h.cibaSession(gc)
	if sd == nil || sd.Subject != fs.UserID || sd.Nonce != fs.SessionNonce {
		h.cibaNotice(gc, http.StatusForbidden, "Request refused", "Your session changed. Open the link from your email again.", "", "")
		return
	}
	if h.cibaStepUpNeeded(sd) != "" {
		h.cibaNotice(gc, http.StatusForbidden, "Sign in again to approve",
			"Your sign-in is no longer recent enough to approve. Open the link from your email again.", "", "")
		return
	}
	req, err := h.loadCIBARequest(fs.ReqHash)
	if err != nil || req == nil || req.UserID != sd.Subject {
		h.cibaNotFound(gc)
		return
	}
	now := time.Now().Unix()
	if now > req.ExpiresAt {
		h.cibaNotice(gc, http.StatusGone, "Request expired", "This approval request has expired. Nothing was approved.", "", "")
		return
	}
	decision := cibaDecision{
		Approved:    action == "approve",
		AuthTime:    sd.EffectiveAuthTime(),
		LoginMethod: sd.LoginMethod,
		DecidedAt:   now,
	}
	payload, _ := json.Marshal(decision)
	// First decision wins (approve/deny race, double submit).
	claimed, err := h.MemoryStoreProvider.SetCacheNX(cibaDecisionKey(fs.ReqHash), string(payload), cibaRemainingTTL(req, now))
	if err != nil {
		h.cibaNotice(gc, http.StatusInternalServerError, "Something went wrong", "Nothing was approved. Please try again.", "", "")
		return
	}
	if !claimed {
		h.cibaNotice(gc, http.StatusConflict, "Already answered", "This request has already been approved or denied.", "", "")
		return
	}

	auditAction := constants.AuditCIBAApprovedEvent
	if !decision.Approved {
		blockKey, blockFor := cibaBlockKey(req.ClientID, cibaHash(req.UserID)), int64(cibaDenyBlockSeconds)
		auditAction = constants.AuditCIBADeniedEvent
		if action == "deny_block" {
			// Its own key, so a later plain deny cannot shorten it.
			blockKey, blockFor = cibaStrongBlockKey(req.ClientID, cibaHash(req.UserID)), cibaDenyAndBlockSeconds
			auditAction = constants.AuditCIBABlockedEvent
		}
		if err := h.MemoryStoreProvider.SetCache(blockKey, "1", blockFor); err != nil {
			// The denial itself is recorded; only the follow-up block is lost.
			h.Log.Warn().Err(err).Msg("could not record CIBA block after a deny")
		}
	}
	h.AuditProvider.LogEvent(audit.Event{
		Action:       auditAction,
		ActorID:      sd.Subject,
		ActorType:    constants.AuditActorTypeUser,
		ResourceType: constants.AuditResourceTypeServiceAccount,
		ResourceID:   req.ClientID,
		Metadata:     cibaAuditMetadata(fs.ReqHash, req.Resource, req.BindingMessage),
		IPAddress:    utils.GetIP(gc.Request),
		UserAgent:    utils.GetUserAgent(gc.Request),
	})
	metrics.RecordSecurityEvent("ciba_decision", action)
	outcome := metrics.CIBAOutcomeApproved
	switch action {
	case "deny":
		outcome = metrics.CIBAOutcomeDenied
	case "deny_block":
		outcome = metrics.CIBAOutcomeBlocked
	}
	metrics.RecordCIBAOutcome(req.ClientID, outcome, now-req.CreatedAt)

	switch action {
	case "approve":
		h.cibaNotice(gc, http.StatusOK, "Approved", req.ClientName+" can now complete this one request. You can close this page.", "", "")
	case "deny":
		h.cibaNotice(gc, http.StatusOK, "Denied", "Nothing was approved. "+req.ClientName+" cannot ask you again for an hour.", "", "")
	default:
		h.cibaNotice(gc, http.StatusOK, "Denied and blocked", "Nothing was approved. "+req.ClientName+" cannot ask you again for 24 hours.", "", "")
	}
}

// sameOrigin reports whether an Origin header names the same origin as base.
func sameOrigin(origin, base string) bool {
	if origin == "" {
		return false
	}
	o, err := url.Parse(origin)
	if err != nil {
		return false
	}
	b, err := url.Parse(base)
	if err != nil {
		return false
	}
	return strings.EqualFold(o.Scheme, b.Scheme) && strings.EqualFold(o.Host, b.Host)
}
