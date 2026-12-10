package http_handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// DashboardHandler is the handler for the /dashboard route.
//
// The shell HTML is the entry point that references the (content-hashed)
// SPA bundle. We send Cache-Control: no-cache so browsers always revalidate
// — otherwise after a deploy users may hold a cached shell that points at
// chunks the new build no longer publishes, breaking the app.
func (h *httpProvider) DashboardHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		// The email template editor loads its script from Unlayer.
		cspNonce, err := h.setSPAShellCSP(c, "https://editor.unlayer.com")
		if err != nil {
			h.Log.Error().Err(err).Msg("Failed to generate CSP nonce")
			c.JSON(http.StatusInternalServerError, gin.H{"error": "internal server error"})
			return
		}
		c.Header("Cache-Control", "no-cache, must-revalidate")
		c.HTML(http.StatusOK, "dashboard.tmpl", gin.H{
			"csp_nonce": cspNonce,
			"data": map[string]interface{}{
				"isOnboardingCompleted": true,
				// Same branding the /app login UI uses (--organization-name /
				// --organization-logo), so the admin login page and sidebar
				// match the deployment instead of always showing Authorizer.
				"organizationName": h.Config.OrganizationName,
				"organizationLogo": h.Config.OrganizationLogo,
			},
		})
	}
}
