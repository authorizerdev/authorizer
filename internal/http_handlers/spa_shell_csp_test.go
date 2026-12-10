package http_handlers

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/config"
)

// serveShell renders /app or /dashboard through the production middleware and
// templates and returns the response.
func serveShell(t *testing.T, cfg *config.Config, path string) *httptest.ResponseRecorder {
	t.Helper()
	logger := zerolog.Nop()
	h := &httpProvider{Config: cfg, Dependencies: Dependencies{Log: &logger}}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(h.SecurityHeadersMiddleware())
	router.SetFuncMap(TemplateFuncMap())
	router.LoadHTMLFiles("../../web/templates/app.tmpl", "../../web/templates/dashboard.tmpl")
	router.GET("/app", h.AppHandler())
	router.GET("/dashboard", h.DashboardHandler())
	router.GET("/other", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

// cspDirective returns the value of one directive of a CSP header.
func cspDirective(csp, name string) string {
	for _, d := range strings.Split(csp, ";") {
		d = strings.TrimSpace(d)
		if strings.HasPrefix(d, name+" ") {
			return strings.TrimPrefix(d, name+" ")
		}
	}
	return ""
}

var scriptTagRe = regexp.MustCompile(`<script([^>]*)>`)

func TestSPAShellCSPUsesNonceNotUnsafeInline(t *testing.T) {
	for _, tc := range []struct {
		path         string
		extraAllowed string
	}{
		{"/app", ""},
		{"/dashboard", "https://editor.unlayer.com"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			rec := serveShell(t, &config.Config{EnableLoginPage: true}, tc.path)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			csp := rec.Header().Get("Content-Security-Policy")
			scriptSrc := cspDirective(csp, "script-src")
			require.NotEmpty(t, scriptSrc, "CSP: %s", csp)
			assert.NotContains(t, scriptSrc, "'unsafe-inline'")
			assert.NotContains(t, scriptSrc, "'unsafe-eval'")
			assert.Contains(t, scriptSrc, "'self'")
			if tc.extraAllowed != "" {
				assert.Contains(t, scriptSrc, tc.extraAllowed)
			} else {
				assert.NotContains(t, scriptSrc, "unlayer")
			}
			assert.Contains(t, csp, "frame-ancestors 'none'")

			m := regexp.MustCompile(`'nonce-([A-Za-z0-9_-]{22})'`).FindStringSubmatch(scriptSrc)
			require.Len(t, m, 2, "script-src must carry a nonce: %s", scriptSrc)
			nonce := m[1]

			// Every inline script carries the nonce; external ones are 'self'.
			body := rec.Body.String()
			tags := scriptTagRe.FindAllStringSubmatch(body, -1)
			require.NotEmpty(t, tags)
			for _, tag := range tags {
				if strings.Contains(tag[1], "src=") {
					continue
				}
				assert.Contains(t, tag[1], `nonce="`+nonce+`"`, "inline script without the nonce: %s", tag[0])
			}
			assert.Contains(t, body, "window.__authorizer__ =")

			// A fresh nonce on every response.
			again := serveShell(t, &config.Config{EnableLoginPage: true}, tc.path)
			assert.NotEqual(t, csp, again.Header().Get("Content-Security-Policy"))
		})
	}

	t.Run("other routes keep the default policy", func(t *testing.T) {
		rec := serveShell(t, &config.Config{}, "/other")
		assert.Equal(t, defaultCSP, rec.Header().Get("Content-Security-Policy"))
	})

	t.Run("--disable-csp sets no header on the shells", func(t *testing.T) {
		for _, p := range []string{"/app", "/dashboard"} {
			rec := serveShell(t, &config.Config{EnableLoginPage: true, DisableCSP: true}, p)
			require.Equal(t, http.StatusOK, rec.Code)
			assert.Empty(t, rec.Header().Get("Content-Security-Policy"), p)
		}
	})
}
