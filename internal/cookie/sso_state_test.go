package cookie

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The SAML ACS is a cross-site POST: with Secure cookies the binding must be
// SameSite=None so the browser sends it there; on plain http (where None is
// refused without Secure) the attribute is omitted rather than set to Lax or
// Strict, neither of which is sent on a cross-site POST.
func TestSSOStateCookieShape(t *testing.T) {
	secure := BuildSSOStateCookie("v", true)
	assert.Equal(t, http.SameSiteNoneMode, secure.SameSite)
	assert.True(t, secure.Secure)

	insecure := BuildSSOStateCookie("v", false)
	assert.Equal(t, http.SameSiteDefaultMode, insecure.SameSite)
	assert.False(t, insecure.Secure)

	for _, c := range []*http.Cookie{secure, insecure} {
		assert.Equal(t, SSOStateCookieName, c.Name)
		assert.True(t, c.HttpOnly)
		assert.Empty(t, c.Domain, "host-only")
		assert.Equal(t, "/", c.Path)
		assert.Positive(t, c.MaxAge)
	}
}

func TestSSOStateCookieSetGetDelete(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, secure := range []bool{true, false} {
		rec := httptest.NewRecorder()
		gc, _ := gin.CreateTestContext(rec)
		gc.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		SetSSOState(gc, "state-value_-", secure)

		header := rec.Header().Get("Set-Cookie")
		require.NotEmpty(t, header)
		assert.True(t, strings.Contains(header, "SameSite=None") == secure, header)
		assert.NotContains(t, header, "SameSite=Lax")
		assert.NotContains(t, header, "SameSite=Strict")

		next := httptest.NewRequest(http.MethodGet, "/", nil)
		for _, c := range (&http.Response{Header: rec.Header()}).Cookies() {
			next.AddCookie(c)
		}
		gc2, _ := gin.CreateTestContext(httptest.NewRecorder())
		gc2.Request = next
		assert.Equal(t, "state-value_-", GetSSOState(gc2))

		rec3 := httptest.NewRecorder()
		gc3, _ := gin.CreateTestContext(rec3)
		gc3.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		DeleteSSOState(gc3, secure)
		cookies := (&http.Response{Header: rec3.Header()}).Cookies()
		require.Len(t, cookies, 1)
		assert.Negative(t, cookies[0].MaxAge)
	}

	gc, _ := gin.CreateTestContext(httptest.NewRecorder())
	gc.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	assert.Equal(t, "", GetSSOState(gc), "absent cookie reads as empty")
}
