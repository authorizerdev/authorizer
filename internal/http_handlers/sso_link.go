package http_handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/authorizerdev/authorizer/internal/audit"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/cookie"
	"github.com/authorizerdev/authorizer/internal/metrics"
	"github.com/authorizerdev/authorizer/internal/parsers"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/service"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
	"github.com/authorizerdev/authorizer/internal/token"
	"github.com/authorizerdev/authorizer/internal/utils"
)

// Re-linking an org SSO identity to an existing account.
//
// A first-time SSO principal whose email belongs to an existing account is
// refused (account-takeover defence): an org's IdP can assert any address
// without the mailbox owner's involvement. That also locks out a legitimate
// employee whose SSO link was removed when they proved mailbox ownership
// (pruneUnvouchedFederatedIdentities). The account owner may restore the link,
// but only by proving they ARE the account owner and only by explicit consent:
//
//   - the browser finishing the SSO login holds a live Authorizer session for
//     that same account (same user id, and the account's email equals the
//     IdP-asserted one);
//   - that session came from a first-factor login of the account's own
//     (password, magic link, passkey) within ssoLinkMaxSessionAge, never from
//     SSO;
//   - the user then confirms on a server-rendered page, by a POST carrying a
//     single-use form token that is bound to the pending link and to that
//     session and expires after ssoLinkFormTTL.
//
// A crafted link that starts the org's SSO in a signed-in victim's browser
// therefore gets no further than a confirmation page naming the organization;
// nothing is linked without the user's click. Anything else keeps the refusal.
//
// The session cookie must reach the callback/ACS. For SAML that is a
// cross-site POST, so with --app-cookie-same-site=lax|strict the link is not
// offered for SAML and the refusal stands.

const (
	// ssoLinkMaxSessionAge bounds how recently the first-factor login behind
	// the browser session must have happened.
	ssoLinkMaxSessionAge = 5 * 60
	// ssoLinkFormTTL bounds how long the confirmation page stays usable.
	ssoLinkFormTTL = 5 * 60
	// ssoLinkFormPrefix namespaces pending links in the state store.
	ssoLinkFormPrefix = "sso_link_form:"
	// ssoLinkTemplate is the confirmation page.
	ssoLinkTemplate = "sso_link_confirm.tmpl"
	// ssoLinkPath is where the confirmation form posts.
	ssoLinkPath = "/oauth/sso/link"

	ssoLinkProtocolOIDC = "oidc"
	ssoLinkProtocolSAML = "saml"
)

// ssoEmailCollisionError is jitProvisionFederatedUser's refusal of a
// first-time principal whose email belongs to an existing account. It carries
// that account so the caller can offer the owner a link (offerSSOLink).
type ssoEmailCollisionError struct {
	existing *schemas.User
}

func (e *ssoEmailCollisionError) Error() string {
	return "an account with this email already exists"
}

// ssoPendingLink is a link awaiting the account owner's confirmation, plus
// what is needed to finish the interrupted SSO login afterwards.
type ssoPendingLink struct {
	Protocol     string `json:"protocol"`
	ConnID       string `json:"conn_id"`
	OrgID        string `json:"org_id"`
	OrgSlug      string `json:"org_slug"`
	Issuer       string `json:"issuer"`
	Subject      string `json:"subject"`
	UserID       string `json:"user_id"`
	Email        string `json:"email"`
	SessionNonce string `json:"session_nonce"`
	// UpstreamNonce is the OIDC flow nonce issueSSOSession stamps on tokens.
	UpstreamNonce string `json:"upstream_nonce,omitempty"`
	AppRedirect   string `json:"app_redirect"`
	AppState      string `json:"app_state"`
	ExpiresAt     int64  `json:"expires_at"`
}

// ssoLinkFirstFactorMethods are the session login methods that prove the
// account owner signed in with a credential of the account's own.
var ssoLinkFirstFactorMethods = map[string]bool{
	constants.AuthRecipeMethodBasicAuth:      true,
	constants.AuthRecipeMethodMagicLinkLogin: true,
	constants.AuthRecipeMethodWebauthn:       true,
}

// ssoLinkSession returns the browser's live Authorizer session if it may
// confirm a link to existing for assertedEmail, else nil.
func (h *httpProvider) ssoLinkSession(c *gin.Context, existing *schemas.User, assertedEmail string) *token.SessionData {
	if existing == nil || existing.ID == "" || existing.RevokedTimestamp != nil {
		return nil
	}
	accountEmail := strings.TrimSpace(refs.StringValue(existing.Email))
	if accountEmail == "" || !strings.EqualFold(accountEmail, strings.TrimSpace(assertedEmail)) {
		return nil
	}
	sessionToken, err := cookie.GetSession(c)
	if err != nil || sessionToken == "" {
		return nil
	}
	sd, err := h.TokenProvider.ValidateBrowserSession(c, sessionToken)
	if err != nil || sd == nil || sd.Subject != existing.ID {
		return nil
	}
	if !ssoLinkFirstFactorMethods[sd.LoginMethod] {
		return nil
	}
	if time.Now().Unix()-sd.EffectiveAuthTime() > ssoLinkMaxSessionAge {
		return nil
	}
	return sd
}

// offerSSOLink renders the link confirmation page when the browser's session
// qualifies (see ssoLinkSession) and reports whether it did. When it returns
// false nothing was written and the caller keeps its refusal.
func (h *httpProvider) offerSSOLink(c *gin.Context, existing *schemas.User, assertedEmail string, link ssoPendingLink) bool {
	sd := h.ssoLinkSession(c, existing, assertedEmail)
	if sd == nil {
		return false
	}
	org, err := h.StorageProvider.GetOrganizationByID(c.Request.Context(), link.OrgID)
	if err != nil || org == nil || !org.Enabled {
		return false
	}
	nonce, err := h.setSPAShellCSP(c, "")
	if err != nil {
		return false
	}
	link.UserID = existing.ID
	link.Email = refs.StringValue(existing.Email)
	link.SessionNonce = sd.Nonce
	link.ExpiresAt = time.Now().Unix() + ssoLinkFormTTL
	blob, err := json.Marshal(link)
	if err != nil {
		return false
	}
	formToken := uuid.NewString()
	if err := h.MemoryStoreProvider.SetState(ssoLinkFormPrefix+formToken, string(blob)); err != nil {
		h.Log.Debug().Err(err).Msg("failed to persist pending sso link")
		return false
	}
	metrics.RecordSecurityEvent("sso_link_offered", link.OrgSlug)
	c.Header("Cache-Control", "no-store, no-cache, must-revalidate")
	c.Header("Pragma", "no-cache")
	c.HTML(http.StatusOK, ssoLinkTemplate, gin.H{
		"email":             link.Email,
		"org_name":          ssoOrgDisplayName(org),
		"form_token":        formToken,
		"action":            ssoLinkPath,
		"nonce":             nonce,
		"organization_name": h.Config.OrganizationName,
		"organization_logo": h.Config.OrganizationLogo,
	})
	return true
}

func ssoOrgDisplayName(org *schemas.Organization) string {
	if name := strings.TrimSpace(refs.StringValue(org.DisplayName)); name != "" {
		return name
	}
	return org.Name
}

// ssoLinkNotice renders the confirmation page in message mode.
func (h *httpProvider) ssoLinkNotice(c *gin.Context, status int, title, message string) {
	nonce, _ := h.setSPAShellCSP(c, "")
	c.Header("Cache-Control", "no-store, no-cache, must-revalidate")
	c.HTML(status, ssoLinkTemplate, gin.H{
		"notice":            true,
		"title":             title,
		"message":           message,
		"nonce":             nonce,
		"organization_name": h.Config.OrganizationName,
		"organization_logo": h.Config.OrganizationLogo,
	})
}

// SSOLinkHandler is POST /oauth/sso/link, the confirmation page's form: it
// links the org SSO identity to the account (decision=confirm) and finishes
// the SSO login, or drops the pending link (anything else).
func (h *httpProvider) SSOLinkHandler() gin.HandlerFunc {
	log := h.Log.With().Str("func", "SSOLinkHandler").Logger()
	return func(c *gin.Context) {
		ctx := c.Request.Context()
		refuse := func(status int, message string) {
			metrics.RecordSecurityEvent("sso_link_refused", "")
			h.ssoLinkNotice(c, status, "Account not linked", message)
		}
		// The single-use form token bound to the session is the CSRF defence;
		// the Origin check is a second one.
		if !sameOrigin(c.GetHeader("Origin"), parsers.GetHost(c)) {
			refuse(http.StatusForbidden, "This form must be submitted from the confirmation page.")
			return
		}
		formToken := strings.TrimSpace(c.PostForm("form_token"))
		if formToken == "" {
			refuse(http.StatusBadRequest, "This page has expired. Sign in with single sign-on again.")
			return
		}
		raw, err := h.MemoryStoreProvider.GetAndRemoveState(ssoLinkFormPrefix + formToken)
		if err != nil || strings.TrimSpace(raw) == "" {
			refuse(http.StatusBadRequest, "This page has expired or was already used. Sign in with single sign-on again.")
			return
		}
		var link ssoPendingLink
		if err := json.Unmarshal([]byte(raw), &link); err != nil {
			refuse(http.StatusBadRequest, "This page has expired. Sign in with single sign-on again.")
			return
		}
		if time.Now().Unix() > link.ExpiresAt {
			refuse(http.StatusBadRequest, "This page has expired. Sign in with single sign-on again.")
			return
		}
		// The same live session the page was rendered for.
		sessionToken, _ := cookie.GetSession(c)
		sd, err := h.TokenProvider.ValidateBrowserSession(c, sessionToken)
		if err != nil || sd == nil || sd.Subject != link.UserID || sd.Nonce != link.SessionNonce || !ssoLinkFirstFactorMethods[sd.LoginMethod] {
			refuse(http.StatusForbidden, "Your session changed. Sign in again, then sign in with single sign-on.")
			return
		}
		if c.PostForm("decision") != "confirm" {
			h.ssoLinkNotice(c, http.StatusOK, "Account not linked", "Nothing was changed. An account with this email already exists, so single sign-on cannot be used for it.")
			return
		}

		user, err := h.StorageProvider.GetUserByID(ctx, link.UserID)
		if err != nil || user == nil || user.RevokedTimestamp != nil || !strings.EqualFold(strings.TrimSpace(refs.StringValue(user.Email)), strings.TrimSpace(link.Email)) {
			refuse(http.StatusForbidden, "This account can no longer be linked.")
			return
		}
		// The org and its connection may have been disabled since.
		org, err := h.StorageProvider.GetOrganizationByID(ctx, link.OrgID)
		conn, cErr := h.StorageProvider.GetTrustedIssuerByID(ctx, link.ConnID)
		if err != nil || org == nil || !org.Enabled || cErr != nil || conn == nil || !conn.IsActive || conn.OrgID != link.OrgID {
			refuse(http.StatusForbidden, "Single sign-on is no longer available for this organization.")
			return
		}

		if err := h.linkFederatedIdentity(ctx, link.OrgID, link.Issuer, link.Subject, user.ID); err != nil {
			log.Debug().Err(err).Msg("failed to link federated identity")
			refuse(http.StatusConflict, "This single sign-on identity could not be linked.")
			return
		}
		h.AuditProvider.LogEvent(audit.Event{
			Action:       constants.AuditFederatedIdentityLinkedEvent,
			ActorID:      user.ID,
			ActorType:    constants.AuditActorTypeUser,
			ActorEmail:   refs.StringValue(user.Email),
			ResourceType: constants.AuditResourceTypeUser,
			ResourceID:   user.ID,
			Metadata:     `{"org_id":"` + link.OrgID + `","protocol":"` + link.Protocol + `"}`,
			IPAddress:    utils.GetIP(c.Request),
			UserAgent:    utils.GetUserAgent(c.Request),
		})

		// Finish the SSO login exactly as a returning principal: the
		// federated identity now resolves, with the usual revocation and
		// active-membership checks.
		user, _, err = h.jitProvisionFederatedUser(ctx, link.OrgID, link.Issuer, link.Subject, federatedProfile{})
		if err != nil {
			log.Debug().Err(err).Msg("linked sso login rejected")
			refuse(http.StatusForbidden, publicErrorMessage(&log, err))
			return
		}
		h.finishLinkedSSOLogin(c, &link, user)
	}
}

// linkFederatedIdentity records the (org, issuer, subject) → user link and the
// org membership JIT provisioning would create. An existing row for the same
// triple is accepted only when it already points at this user.
func (h *httpProvider) linkFederatedIdentity(ctx context.Context, orgID, issuer, subject, userID string) error {
	if fi, err := h.StorageProvider.GetFederatedIdentity(ctx, orgID, issuer, subject); err == nil && fi != nil {
		if fi.UserID != userID {
			return errors.New("federated identity is linked to another account")
		}
		return nil
	}
	if _, err := h.StorageProvider.AddFederatedIdentity(ctx, &schemas.FederatedIdentity{
		OrgID:   orgID,
		Issuer:  issuer,
		Subject: subject,
		UserID:  userID,
	}); err != nil {
		return err
	}
	h.addJITMembership(ctx, orgID, userID)
	return nil
}

// finishLinkedSSOLogin completes the SSO login the link interrupted: MFA gate,
// then the protocol's own session issuance.
func (h *httpProvider) finishLinkedSSOLogin(c *gin.Context, link *ssoPendingLink, user *schemas.User) {
	log := h.Log.With().Str("func", "finishLinkedSSOLogin").Logger()
	roles := h.ssoSessionRoles(c.Request.Context(), link.OrgID, user)
	auditAction := constants.AuditSSOCallbackSuccessEvent
	if link.Protocol == ssoLinkProtocolSAML {
		auditAction = constants.AuditSAMLACSSuccessEvent
	}
	withheld, err := h.applySSOMFAGate(c, link.AppRedirect, link.AppState, user, service.SSOMFALogin{
		Roles:       roles,
		AuditAction: auditAction,
		OrgSlug:     link.OrgSlug,
	})
	if err != nil {
		h.ssoLinkNotice(c, http.StatusForbidden, "Sign-in refused", publicErrorMessage(&log, err))
		return
	}
	if withheld {
		return
	}
	if link.Protocol == ssoLinkProtocolSAML {
		err = h.issueSAMLSession(c, link.OrgSlug, link.AppRedirect, link.AppState, user, roles, false)
	} else {
		err = h.issueSSOSession(c, &ssoFlowState{
			OrgSlug:     link.OrgSlug,
			Nonce:       link.UpstreamNonce,
			AppRedirect: link.AppRedirect,
			AppState:    link.AppState,
		}, user, roles, false)
	}
	if err != nil {
		log.Debug().Err(err).Msg("failed to issue session after sso link")
		h.ssoLinkNotice(c, http.StatusInternalServerError, "Sign-in failed", "Your account was linked, but signing in failed. Sign in with single sign-on again.")
	}
}
