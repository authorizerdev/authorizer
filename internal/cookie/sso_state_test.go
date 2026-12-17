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
		assert.Equal(t, SSOStateCookieName("v"), c.Name)
		assert.True(t, strings.HasPrefix(c.Name, SSOStateCookiePrefix))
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
		assert.Equal(t, "state-value_-", GetSSOState(gc2, "state-value_-"))
		assert.Equal(t, "", GetSSOState(gc2, "another-state"), "another flow has no binding here")

		rec3 := httptest.NewRecorder()
		gc3, _ := gin.CreateTestContext(rec3)
		gc3.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		DeleteSSOState(gc3, "state-value_-", secure)
		cookies := (&http.Response{Header: rec3.Header()}).Cookies()
		require.Len(t, cookies, 1)
		assert.Equal(t, SSOStateCookieName("state-value_-"), cookies[0].Name)
		assert.Negative(t, cookies[0].MaxAge)
	}

	gc, _ := gin.CreateTestContext(httptest.NewRecorder())
	gc.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	assert.Equal(t, "", GetSSOState(gc, "x"), "absent cookie reads as empty")
}

// Each flow gets its own cookie, so a second login started in the same browser
// does not overwrite the first one's binding.
func TestSSOStateCookiePerFlow(t *testing.T) {
	assert.NotEqual(t, SSOStateCookieName("a"), SSOStateCookieName("b"))
	assert.Equal(t, SSOStateCookieName("a"), SSOStateCookieName("a"))
	// Arbitrary state values still give a valid cookie name.
	assert.Regexp(t, `^authorizer-sso-state-[0-9a-f]{16}$`, SSOStateCookieName("weird ;=,\x00 value"))

	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	gc, _ := gin.CreateTestContext(rec)
	gc.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	gc.Request.AddCookie(&http.Cookie{Name: SSOStateCookieName("first"), Value: "first"})
	SetSSOState(gc, "second", true)
	cookies := (&http.Response{Header: rec.Header()}).Cookies()
	require.Len(t, cookies, 1, "starting a second flow leaves the first binding alone")
	assert.Equal(t, SSOStateCookieName("second"), cookies[0].Name)
}

// Abandoned flows cannot pile up: with the cap reached, starting another flow
// clears the oldest bindings (first in the Cookie header) and keeps the rest.
func TestSSOStateCookieCap(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	gc, _ := gin.CreateTestContext(rec)
	gc.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	held := []string{}
	for i := 0; i < maxSSOStateCookies+2; i++ {
		st := "held-" + string(rune('a'+i))
		held = append(held, st)
		gc.Request.AddCookie(&http.Cookie{Name: SSOStateCookieName(st), Value: st})
	}
	gc.Request.AddCookie(&http.Cookie{Name: "unrelated", Value: "x"})
	SetSSOState(gc, "new", false)

	expired := map[string]bool{}
	set := ""
	for _, c := range (&http.Response{Header: rec.Header()}).Cookies() {
		if c.MaxAge < 0 {
			expired[c.Name] = true
		} else {
			set = c.Name
		}
	}
	assert.Equal(t, SSOStateCookieName("new"), set)
	// held has max+1 entries beyond the cap-1 kept: the first 3 go.
	keep := maxSSOStateCookies - 1
	for i, st := range held {
		assert.Equal(t, i < len(held)-keep, expired[SSOStateCookieName(st)], st)
	}
	assert.False(t, expired["unrelated"])

	// Below the cap nothing is cleared.
	rec = httptest.NewRecorder()
	gc, _ = gin.CreateTestContext(rec)
	gc.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	for _, st := range held[:keep] {
		gc.Request.AddCookie(&http.Cookie{Name: SSOStateCookieName(st), Value: st})
	}
	SetSSOState(gc, "new", false)
	require.Len(t, (&http.Response{Header: rec.Header()}).Cookies(), 1)
}
