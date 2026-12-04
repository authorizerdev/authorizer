package http_handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/authorizerdev/authorizer/internal/asyncutil"
	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/metrics"
	"github.com/authorizerdev/authorizer/internal/parsers"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/service/clientauth"
	"github.com/authorizerdev/authorizer/internal/storage"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/utils"
)

// BackchannelAuthenticationHandler serves POST /oauth/bc-authorize, the CIBA
// backchannel authentication endpoint (OpenID CIBA Core 1.0 §7), poll mode.
//
// A registered service account names a user and an action; the user is sent a
// link to Authorizer's approval page; the client then polls /oauth/token with
// the returned auth_req_id. Requests for a user who cannot approve (unknown,
// revoked, outside the client's organization, over a cap, or blocked) answer
// exactly like real ones and end in expired_token: on an endpoint any allowed
// agent can call, a distinct error would reveal who has an account. That
// departs from CIBA §7.2 item 5, which says an error "should" be returned.
func (h *httpProvider) BackchannelAuthenticationHandler() gin.HandlerFunc {
	return func(gc *gin.Context) {
		log := h.Log.With().Str("func", "BackchannelAuthenticationHandler").Logger()
		gc.Header("Cache-Control", "no-store")
		gc.Header("Pragma", "no-cache")

		hostname := parsers.GetHost(gc)
		// Startup validates these; guarded here too because the cap window
		// divides by the TTL.
		if h.Config.CIBARequestTTL < 1 || h.Config.CIBAPollInterval < 1 {
			log.Error().Msg("CIBA is mounted without a valid --ciba-request-ttl / --ciba-poll-interval")
			gc.JSON(http.StatusInternalServerError, gin.H{"error": "server_error", "error_description": "CIBA is misconfigured"})
			return
		}

		// Client authentication, as at the token endpoint. Only an active
		// service_account may use CIBA; an interactive client is refused before
		// its secret is checked.
		basicClientID, basicClientSecret, hasBasicAuth := gc.Request.BasicAuth()
		client, authErr := h.clientAuthProvider.ResolveClient(gc, clientauth.ResolveParams{
			BodyClientID:              strings.TrimSpace(gc.PostForm("client_id")),
			BodySecret:                strings.TrimSpace(gc.PostForm("client_secret")),
			BasicClientID:             formURLDecodeOrKeep(basicClientID),
			BasicSecret:               formURLDecodeOrKeep(basicClientSecret),
			HasBasicAuth:              hasBasicAuth,
			ClientAssertion:           strings.TrimSpace(gc.PostForm("client_assertion")),
			ClientAssertionType:       strings.TrimSpace(gc.PostForm("client_assertion_type")),
			RequireSecret:             true,
			RequireServiceAccountKind: true,
			// CIBA §7.1: the issuer, token endpoint and backchannel endpoint URLs
			// must all be accepted as a client assertion's audience.
			EquivalentAudiences: []string{hostname, hostname + "/oauth/token", hostname + "/oauth/bc-authorize"},
		})
		if authErr != nil {
			h.respondClientAuthError(gc, authErr, client, false)
			return
		}
		fail := func(status int, code, desc string) {
			metrics.RecordSecurityEvent("ciba_request_rejected", code)
			gc.JSON(status, gin.H{"error": code, "error_description": desc})
		}

		// 1. The client must be registered for CIBA (backchannel_token_delivery_mode).
		if !client.HasGrantType(constants.GrantTypeCIBA) {
			fail(http.StatusBadRequest, "unauthorized_client", "This client is not registered for CIBA")
			return
		}

		// Per-client rate, before anything that depends on the user.
		minute := time.Now().Unix() / 60
		if n, err := h.MemoryStoreProvider.IncrementCache(cibaRateKey(client.ClientID, minute), 120); err != nil {
			log.Debug().Err(err).Msg("rate counter failed")
			fail(http.StatusInternalServerError, "server_error", "Could not process the request")
			return
		} else if n > cibaClientRatePerMinute {
			fail(http.StatusForbidden, "access_denied", "Too many requests from this client")
			return
		}

		// 2. Scope: openid required (CIBA §7.1); never authorizer:* (these tokens
		// never reach Authorizer's own API); intersected with the client's ceiling.
		requested := strings.Fields(gc.PostForm("scope"))
		hasOpenID := false
		for _, s := range requested {
			if s == "openid" {
				hasOpenID = true
			}
			if strings.HasPrefix(s, "authorizer:") {
				fail(http.StatusBadRequest, "invalid_scope", "authorizer: scopes cannot be requested through CIBA")
				return
			}
		}
		if !hasOpenID {
			fail(http.StatusBadRequest, "invalid_scope", "The openid scope is required")
			return
		}
		scopes := intersectScopes(requested, client.ParsedAllowedScopes())
		openIDGranted := false
		for _, s := range scopes {
			if s == "openid" {
				openIDGranted = true
			}
		}
		if !openIDGranted {
			fail(http.StatusBadRequest, "invalid_scope", "The client is not allowed the openid scope")
			return
		}

		// 3. Exactly one hint (CIBA §7.1 / §7.2 item 3).
		loginHint := strings.TrimSpace(gc.PostForm("login_hint"))
		idTokenHint := strings.TrimSpace(gc.PostForm("id_token_hint"))
		loginHintToken := strings.TrimSpace(gc.PostForm("login_hint_token"))
		hints := 0
		for _, v := range []string{loginHint, idTokenHint, loginHintToken} {
			if v != "" {
				hints++
			}
		}
		if hints != 1 {
			fail(http.StatusBadRequest, "invalid_request", "Exactly one of login_hint, id_token_hint or login_hint_token is required")
			return
		}
		if loginHintToken != "" {
			fail(http.StatusBadRequest, "invalid_request", "login_hint_token is not supported; send login_hint or id_token_hint")
			return
		}

		// 4/5. Resolve the hint to a user id.
		userID := ""
		if loginHint != "" {
			if !cibaUserIDPattern.MatchString(loginHint) {
				fail(http.StatusBadRequest, "invalid_request", "login_hint must be the user's id")
				return
			}
			userID = loginHint
		} else {
			claims, err := h.TokenProvider.ParseIDTokenHint(idTokenHint, cibaIDTokenHintMaxExpired)
			if err != nil {
				fail(http.StatusBadRequest, "invalid_request", "id_token_hint is invalid")
				return
			}
			iss, _ := claims["iss"].(string)
			sub, _ := claims["sub"].(string)
			if iss != hostname || sub == "" || !audContains(claims["aud"], client.ClientID) {
				fail(http.StatusBadRequest, "invalid_request", "id_token_hint is invalid")
				return
			}
			userID = sub
		}

		// 6. Binding message: required by this profile (CIBA makes it optional).
		bindingMessage := strings.TrimSpace(gc.PostForm("binding_message"))
		if bindingMessage == "" {
			fail(http.StatusBadRequest, "invalid_request", "binding_message is required")
			return
		}
		if !validBindingMessage(bindingMessage) {
			fail(http.StatusBadRequest, "invalid_binding_message", "binding_message must be at most 64 characters of plain text")
			return
		}

		// 7. authorization_details (RFC 9396), optional.
		var details []map[string]interface{}
		var detailsJSON json.RawMessage
		if raw := strings.TrimSpace(gc.PostForm("authorization_details")); raw != "" {
			parsed, err := parseAuthorizationDetails(raw, h.Config.CIBAAuthorizationDetailsTypes)
			if err != nil {
				fail(http.StatusBadRequest, "invalid_authorization_details", "authorization_details is invalid or uses a type this server does not accept")
				return
			}
			details = parsed
			detailsJSON, _ = json.Marshal(details)
		}

		// 8. Exactly one external resource (RFC 8707, an extension parameter
		// here per CIBA §7). It becomes the token's aud.
		resources := gc.PostFormArray("resource")
		if len(resources) != 1 || strings.TrimSpace(resources[0]) == "" {
			fail(http.StatusBadRequest, "invalid_target", "Exactly one resource parameter is required")
			return
		}
		resource := strings.TrimSpace(resources[0])
		if !isValidResourceIndicator(resource) || isUnderAuthorizerURL(resource, hostname) {
			fail(http.StatusBadRequest, "invalid_target", "resource must be an absolute URI of an external resource server")
			return
		}

		// requested_expiry (CIBA §7.1) may shorten the request, never lengthen it.
		ttl := h.Config.CIBARequestTTL
		if re := strings.TrimSpace(gc.PostForm("requested_expiry")); re != "" {
			n, err := strconv.ParseInt(re, 10, 64)
			if err != nil || n <= 0 {
				fail(http.StatusBadRequest, "invalid_request", "requested_expiry must be a positive integer")
				return
			}
			if n < ttl {
				ttl = n
			}
		}

		// 9. Who can actually approve. Everything below that refuses does so
		// through the fake-success path, never a distinct error.
		approvable, err := h.cibaUserCanBeAsked(gc, client, userID)
		if err != nil {
			log.Debug().Err(err).Msg("could not resolve the CIBA user")
			fail(http.StatusInternalServerError, "server_error", "Could not process the request")
			return
		}

		authReqID, err := cibaRandomHandle(cibaAuthReqIDBytes)
		if err != nil {
			fail(http.StatusInternalServerError, "server_error", "Could not process the request")
			return
		}
		approvalID, err := cibaRandomHandle(cibaApprovalIDBytes)
		if err != nil {
			fail(http.StatusInternalServerError, "server_error", "Could not process the request")
			return
		}
		reqHash := cibaHash(authReqID)
		now := time.Now().Unix()
		record := cibaRequest{
			ClientID:             client.ClientID,
			ClientName:           client.Name,
			Scopes:               scopes,
			Resource:             resource,
			BindingMessage:       bindingMessage,
			AuthorizationDetails: detailsJSON,
			Interval:             h.Config.CIBAPollInterval,
			ExpiresAt:            now + ttl,
			CreatedAt:            now,
		}
		var user *schemas.User
		if approvable != nil {
			user = approvable
			record.UserID = user.ID
		}
		payload, _ := json.Marshal(record)
		// The same writes for every request, approvable or not.
		if err := h.MemoryStoreProvider.SetCache(cibaReqKey(reqHash), string(payload), ttl+cibaGraceSeconds); err != nil {
			fail(http.StatusInternalServerError, "server_error", "Could not process the request")
			return
		}
		if err := h.MemoryStoreProvider.SetCache(cibaApprovalKey(cibaHash(approvalID)), reqHash, ttl); err != nil {
			fail(http.StatusInternalServerError, "server_error", "Could not process the request")
			return
		}

		metrics.RecordSecurityEvent("ciba_requested", "accepted")
		gc.JSON(http.StatusOK, gin.H{
			"auth_req_id": authReqID,
			"expires_in":  ttl,
			"interval":    h.Config.CIBAPollInterval,
		})

		if user == nil {
			return
		}
		h.AuditProvider.LogEvent(audit.Event{
			Action:       constants.AuditCIBARequestedEvent,
			ActorID:      client.ID,
			ActorType:    constants.AuditActorTypeServiceAccount,
			ResourceType: constants.AuditResourceTypeUser,
			ResourceID:   user.ID,
			Metadata:     cibaAuditMetadata(reqHash, resource, bindingMessage),
			IPAddress:    utils.GetIP(gc.Request),
			UserAgent:    utils.GetUserAgent(gc.Request),
		})
		approvalURL := hostname + "/oauth/bc-approve?id=" + url.QueryEscape(approvalID)
		ctx := context.WithoutCancel(gc.Request.Context())
		asyncutil.Go(h.Log, func() {
			h.notifyCIBAUser(ctx, user, &record, details, approvalURL, ttl)
		})
	}
}

// cibaUserCanBeAsked returns the user when a request for them may be shown,
// or nil (with no error) when it must take the fake-success path. Caps are
// counted before the user is looked up, so they count identically for users
// that do not exist. A storage failure is an error, never a nil user.
func (h *httpProvider) cibaUserCanBeAsked(gc *gin.Context, client *schemas.Client, userID string) (*schemas.User, error) {
	userHash := cibaHash(userID)
	blocked, err := h.MemoryStoreProvider.GetCache(cibaBlockKey(client.ClientID, userHash))
	if err != nil {
		return nil, err
	}
	strongBlocked, err := h.MemoryStoreProvider.GetCache(cibaStrongBlockKey(client.ClientID, userHash))
	if err != nil {
		return nil, err
	}
	ttl := h.Config.CIBARequestTTL
	window := time.Now().Unix() / ttl
	perClient, err := h.MemoryStoreProvider.IncrementCache(cibaCapKey(client.ClientID, userHash, window), 2*ttl)
	if err != nil {
		return nil, err
	}
	// Both lookups run for every request, whether or not the user exists, so
	// an unknown user costs the same storage round trips as a known one.
	user, userErr := h.StorageProvider.GetUserByID(gc, userID)
	if userErr != nil && !storage.IsNotFound(userErr) {
		return nil, userErr
	}
	inOrg := true
	if client.OrgID != nil && strings.TrimSpace(*client.OrgID) != "" {
		m, mErr := h.StorageProvider.GetOrgMembership(gc, *client.OrgID, userID)
		switch {
		case storage.IsNotFound(mErr):
			inOrg = false
		case mErr != nil:
			return nil, mErr
		default:
			inOrg = m.Active()
		}
	}
	deliverable := userErr == nil && inOrg && user.RevokedTimestamp == nil &&
		blocked == "" && strongBlocked == "" && perClient <= h.Config.CIBAMaxRequestsPerUser
	// The cross-client total counts only requests that would reach the user,
	// so one client (blocked, out of org, or over its own cap) cannot use up
	// the user's budget and silence every other agent. Non-deliverable
	// requests increment a shadow counter instead: the same operation on every
	// store (on the database store IncrementCache is several statements, so a
	// cheaper call here would make real users measurably slower).
	counterKey := cibaCapShadowKey(userHash, window)
	if deliverable {
		counterKey = cibaCapTotalKey(userHash, window)
	}
	total, err := h.MemoryStoreProvider.IncrementCache(counterKey, 2*ttl)
	if err != nil {
		return nil, err
	}
	if !deliverable || total > h.Config.CIBAMaxRequestsPerUserTotal {
		return nil, nil
	}
	return user, nil
}

// notifyCIBAUser sends the approval link by email (when SMTP is configured
// and the user has an address) and to any user.approval_requested webhook.
// Failures are logged and counted, never reported to the agent.
func (h *httpProvider) notifyCIBAUser(ctx context.Context, user *schemas.User, req *cibaRequest, details []map[string]interface{}, approvalURL string, ttl int64) {
	log := h.Log.With().Str("func", "notifyCIBAUser").Logger()
	rows := displayAuthorizationDetails(details)
	if h.Config.IsEmailServiceEnabled && strings.TrimSpace(refs.StringValue(user.Email)) != "" {
		detailMaps := make([]map[string]string, 0, len(rows))
		for _, r := range rows {
			detailMaps = append(detailMaps, map[string]string{"key": r.Key, "value": r.Value})
		}
		expiresInMinutes := (ttl + 59) / 60
		err := h.EmailProvider.SendEmail([]string{refs.StringValue(user.Email)}, constants.CIBAApprovalEmailEvent, map[string]interface{}{
			"user":               user.ToMap(),
			"organization":       utils.GetOrganization(h.Config),
			"agent_name":         req.ClientName,
			"binding_message":    req.BindingMessage,
			"details":            detailMaps,
			"scopes":             req.Scopes,
			"resource":           req.Resource,
			"expires_in_minutes": expiresInMinutes,
			"approval_url":       approvalURL,
		})
		if err != nil {
			log.Debug().Err(err).Msg("CIBA approval email failed")
			metrics.RecordSecurityEvent("ciba_channel_failed", "email")
		}
	}
	if err := h.EventsProvider.RegisterApprovalRequestedEvent(ctx, user, map[string]interface{}{
		"approval_url":          approvalURL,
		"agent":                 map[string]interface{}{"client_id": req.ClientID, "name": req.ClientName},
		"binding_message":       req.BindingMessage,
		"authorization_details": details,
		"scopes":                req.Scopes,
		"resource":              req.Resource,
		"expires_at":            req.ExpiresAt,
	}); err != nil {
		log.Debug().Err(err).Msg("CIBA approval webhook failed")
		metrics.RecordSecurityEvent("ciba_channel_failed", "webhook")
	}
}

// cibaAuditMetadata records what a request was about without storing the
// agent's text: the request hash, the resource, and the message's length.
func cibaAuditMetadata(reqHash, resource, bindingMessage string) string {
	b, _ := json.Marshal(map[string]interface{}{
		"request":                reqHash,
		"resource":               resource,
		"binding_message_length": len([]rune(bindingMessage)),
	})
	return string(b)
}
