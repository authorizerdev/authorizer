package integration_tests

// Shared fixtures for the org SSO (OIDC broker + SAML SP) integration tests: a
// signing SAML IdP, a mock upstream OIDC IdP, a router mounting the real
// handlers, and helpers to drive them like a browser would.

import (
	"bytes"
	"compress/flate"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/beevik/etree"
	"github.com/crewjam/saml"
	"github.com/gin-gonic/gin"
	jwtv4 "github.com/golang-jwt/jwt/v4"
	"github.com/google/uuid"
	dsig "github.com/russellhaering/goxmldsig"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/http_handlers"
	"github.com/authorizerdev/authorizer/internal/refs"
)

const orgSSOTestHost = "auth.sso.test"

const orgSSOAppRedirect = "http://localhost:3000/app"

// ssoSAMLIdP is a test SAML IdP holding its own signing key.
type ssoSAMLIdP struct {
	key     *rsa.PrivateKey
	certDER []byte
	certPEM string
}

func newSSOSAMLIdP(t *testing.T) *ssoSAMLIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-idp"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return &ssoSAMLIdP{key: key, certDER: der, certPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
}

// signedResponse builds a base64 <samlp:Response> carrying an assertion signed
// by the IdP, using the real clock (the ACS handler does not pin time).
func (idp *ssoSAMLIdP) signedResponse(t *testing.T, issuer, slug, nameID, email, inResponseTo string) string {
	t.Helper()
	now := time.Now().UTC()
	acs := "http://" + orgSSOTestHost + "/oauth/saml/" + slug + "/acs"
	aud := "http://" + orgSSOTestHost + "/oauth/saml/" + slug + "/metadata"
	a := saml.Assertion{
		ID:           "id-" + uuid.NewString(),
		IssueInstant: now,
		Version:      "2.0",
		Issuer:       saml.Issuer{Value: issuer},
		Subject: &saml.Subject{
			NameID: &saml.NameID{Format: "urn:oasis:names:tc:SAML:2.0:nameid-format:persistent", Value: nameID},
			SubjectConfirmations: []saml.SubjectConfirmation{{
				Method: "urn:oasis:names:tc:SAML:2.0:cm:bearer",
				SubjectConfirmationData: &saml.SubjectConfirmationData{
					InResponseTo: inResponseTo,
					Recipient:    acs,
					NotOnOrAfter: now.Add(5 * time.Minute),
				},
			}},
		},
		Conditions: &saml.Conditions{
			NotBefore:            now.Add(-time.Minute),
			NotOnOrAfter:         now.Add(5 * time.Minute),
			AudienceRestrictions: []saml.AudienceRestriction{{Audience: saml.Audience{Value: aud}}},
		},
		AuthnStatements: []saml.AuthnStatement{{AuthnInstant: now}},
		AttributeStatements: []saml.AttributeStatement{{Attributes: []saml.Attribute{{
			Name: "email", Values: []saml.AttributeValue{{Type: "xs:string", Value: email}},
		}}}},
	}
	sctx, err := dsig.NewSigningContext(idp.key, [][]byte{idp.certDER})
	require.NoError(t, err)
	sctx.Hash = crypto.SHA256
	sctx.Canonicalizer = dsig.MakeC14N10ExclusiveCanonicalizerWithPrefixList("")
	signed, err := sctx.SignEnveloped(a.Element())
	require.NoError(t, err)

	resp := etree.NewElement("samlp:Response")
	resp.CreateAttr("xmlns:samlp", "urn:oasis:names:tc:SAML:2.0:protocol")
	resp.CreateAttr("xmlns:saml", "urn:oasis:names:tc:SAML:2.0:assertion")
	resp.CreateAttr("ID", "id-"+uuid.NewString())
	resp.CreateAttr("Version", "2.0")
	resp.CreateAttr("IssueInstant", now.Format(time.RFC3339))
	if inResponseTo != "" {
		resp.CreateAttr("InResponseTo", inResponseTo)
	}
	resp.CreateAttr("Destination", acs)
	resp.CreateElement("saml:Issuer").SetText(issuer)
	resp.CreateElement("samlp:Status").CreateElement("samlp:StatusCode").CreateAttr("Value", saml.StatusSuccess)
	resp.AddChild(signed)
	doc := etree.NewDocument()
	doc.SetRoot(resp)
	b, err := doc.WriteToBytes()
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(b)
}

// orgSSORouter mounts the real SSO handlers (and the social-login pair, for
// tests that cross the two).
func orgSSORouter(ts *testSetup) *gin.Engine {
	return orgSSORouterFor(ts.HttpProvider)
}

func orgSSORouterFor(h http_handlers.Provider) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.LoadHTMLFiles("../../web/templates/sso_link_confirm.tmpl", "../../web/templates/au_shell.tmpl")
	// As in production (http_routes.go), every route sits behind the CSRF
	// middleware: a handler that works only on a bare router fails for users.
	r.Use(h.CSRFMiddleware())
	r.POST("/oauth/sso/link", h.SSOLinkHandler())
	r.GET("/oauth/saml/:org_slug/login", h.SAMLLoginHandler())
	r.POST("/oauth/saml/:org_slug/acs", h.SAMLACSHandler())
	r.GET("/oauth/sso/:org_slug/login", h.SSOLoginHandler())
	r.GET("/oauth/sso/:org_slug/callback", h.SSOCallbackHandler())
	r.GET("/oauth_login/:oauth_provider", h.OAuthLoginHandler())
	r.GET("/oauth_callback/:oauth_provider", h.OAuthCallbackHandler())
	return r
}

func serveSSO(r *gin.Engine, method, target string, body io.Reader, cookieHeader string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://"+orgSSOTestHost+target, body)
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if cookieHeader != "" {
		req.Header.Set("Cookie", cookieHeader)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func postSAMLACS(r *gin.Engine, slug string, form url.Values, cookieHeader string) *httptest.ResponseRecorder {
	return serveSSO(r, http.MethodPost, "/oauth/saml/"+slug+"/acs", strings.NewReader(form.Encode()), cookieHeader)
}

// setCookieValue returns the value of the named cookie in the response's
// Set-Cookie headers ("" when absent or deleted).
func setCookieValue(w *httptest.ResponseRecorder, name string) string {
	for _, c := range (&http.Response{Header: w.Header()}).Cookies() {
		if c.Name == name && c.MaxAge >= 0 {
			return c.Value
		}
	}
	return ""
}

// setCookieHeader returns the raw Set-Cookie header for the named cookie.
func setCookieHeader(w *httptest.ResponseRecorder, name string) string {
	for _, h := range w.Header().Values("Set-Cookie") {
		if strings.HasPrefix(h, name+"=") {
			return h
		}
	}
	return ""
}

// browserCookies turns a response's Set-Cookie headers into the Cookie header
// the same browser would send on its next request.
func browserCookies(w *httptest.ResponseRecorder) string {
	parts := []string{}
	for _, c := range (&http.Response{Header: w.Header()}).Cookies() {
		if c.MaxAge >= 0 {
			parts = append(parts, c.Name+"="+c.Value)
		}
	}
	return strings.Join(parts, "; ")
}

func appSessionCookie(w *httptest.ResponseRecorder) string {
	return setCookieValue(w, constants.AppCookieName+"_session")
}

func ssoInflateSAMLRequest(t *testing.T, b64 string) []byte {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(b64)
	require.NoError(t, err)
	out, err := io.ReadAll(flate.NewReader(bytes.NewReader(raw)))
	require.NoError(t, err)
	return out
}

// samlLoginStart runs SP-initiated SAML login start and returns the RelayState,
// the AuthnRequest ID and the login response (for its Set-Cookie headers).
func samlLoginStart(t *testing.T, r *gin.Engine, slug string) (string, string, *httptest.ResponseRecorder) {
	t.Helper()
	w := serveSSO(r, http.MethodGet, "/oauth/saml/"+slug+"/login?redirect_uri="+url.QueryEscape(orgSSOAppRedirect)+"&state=app-state", nil, "")
	require.Equal(t, http.StatusFound, w.Code, w.Body.String())
	loc, err := url.Parse(w.Header().Get("Location"))
	require.NoError(t, err)
	var ar saml.AuthnRequest
	require.NoError(t, xml.Unmarshal(ssoInflateSAMLRequest(t, loc.Query().Get("SAMLRequest")), &ar))
	return loc.Query().Get("RelayState"), ar.ID, w
}

// orgWithSAML creates an org administered by an ordinary user (an org admin,
// not a platform admin) who registers the org's SAML connection. Returns the
// org id, slug, IdP entity id and IdP.
func orgWithSAML(t *testing.T, ts *testSetup, allowIdPInitiated bool) (string, string, string, *ssoSAMLIdP) {
	t.Helper()
	_, ctx := createContext(ts)
	clearCookies(ts)
	ts.GinContext.Request.Header.Del("Authorization")

	email := "tenant_admin_" + uuid.NewString() + "@tenant-a.example"
	pw := "Password@123"
	res, err := ts.GraphQLProvider.SignUp(ctx, &model.SignUpRequest{Email: &email, Password: pw, ConfirmPassword: pw})
	require.NoError(t, err)

	setAdminCookie(t, ts)
	slug := "tenant-a-" + uuid.NewString()[:8]
	org, err := ts.GraphQLProvider.CreateOrganization(ctx, &model.CreateOrganizationRequest{Name: slug})
	require.NoError(t, err)
	adminUser, err := ts.StorageProvider.GetUserByEmail(ctx, email)
	require.NoError(t, err)
	_, err = ts.GraphQLProvider.AddOrgMember(ctx, &model.AddOrgMemberRequest{OrgID: org.ID, UserID: adminUser.ID, Roles: []string{constants.OrgRoleAdmin}})
	require.NoError(t, err)

	clearCookies(ts)
	if res.AccessToken != nil {
		ts.GinContext.Request.Header.Set("Authorization", "Bearer "+*res.AccessToken)
	} else {
		// MFA-enabled configs withhold the signup token pending enrollment;
		// the connection is then registered by the platform admin instead.
		setAdminCookie(t, ts)
	}
	idp := newSSOSAMLIdP(t)
	issuer := "https://idp-" + uuid.NewString() + ".tenant-a.example/metadata"
	_, err = ts.GraphQLProvider.CreateOrgSamlConnection(ctx, &model.CreateOrgSAMLConnectionRequest{
		OrgID:             org.ID,
		Name:              "tenant-a-saml",
		IdpEntityID:       issuer,
		IdpSsoURL:         "https://idp.tenant-a.example/sso",
		IdpCertificate:    idp.certPEM,
		AllowIdpInitiated: refs.NewBoolRef(allowIdPInitiated),
	})
	require.NoError(t, err)
	clearCookies(ts)
	ts.GinContext.Request.Header.Del("Authorization")
	return org.ID, slug, issuer, idp
}

// samlIdPInitiatedLogin posts an unsolicited (IdP-initiated) assertion.
func samlIdPInitiatedLogin(t *testing.T, r *gin.Engine, idp *ssoSAMLIdP, issuer, slug, nameID, email string) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{}
	form.Set("SAMLResponse", idp.signedResponse(t, issuer, slug, nameID, email, ""))
	form.Set("redirect_uri", orgSSOAppRedirect)
	return postSAMLACS(r, slug, form, "")
}

// mockOIDCIdP is an upstream OIDC provider for the SSO broker. The token
// endpoint signs an ID token for the current subject/email, echoing the nonce
// of the most recent login start.
type mockOIDCIdP struct {
	srv   *httptest.Server
	key   *rsa.PrivateKey
	mu    sync.Mutex
	nonce string
	sub   string
	email string
}

func newMockOIDCIdP(t *testing.T) *mockOIDCIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	m := &mockOIDCIdP{key: key}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := m.srv.URL
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"issuer": base, "authorization_endpoint": base + "/authorize",
				"token_endpoint": base + "/token", "jwks_uri": base + "/jwks",
			})
		case "/jwks":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"keys": []map[string]string{{
				"kty": "RSA", "kid": "k1", "alg": "RS256", "use": "sig",
				"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
			}}})
		case "/token":
			m.mu.Lock()
			claims := jwtv4.MapClaims{
				"iss": base, "aud": "cid", "sub": m.sub, "nonce": m.nonce,
				"email": m.email, "email_verified": true,
				"exp": time.Now().Add(5 * time.Minute).Unix(), "iat": time.Now().Unix(),
			}
			m.mu.Unlock()
			tok := jwtv4.NewWithClaims(jwtv4.SigningMethodRS256, claims)
			tok.Header["kid"] = "k1"
			s, _ := tok.SignedString(key)
			_ = json.NewEncoder(w).Encode(map[string]string{"id_token": s, "access_token": "x", "token_type": "Bearer"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockOIDCIdP) setPrincipal(sub, email string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sub, m.email = sub, email
}

// orgWithOIDC creates an org with an sso_oidc connection to the mock IdP.
// Requires cfg.Env = e2e so the SSRF-hardened client may reach loopback.
func orgWithOIDC(t *testing.T, ts *testSetup, idp *mockOIDCIdP) (string, string) {
	t.Helper()
	_, ctx := createContext(ts)
	setAdminCookie(t, ts)
	slug := "tenant-o-" + uuid.NewString()[:8]
	org, err := ts.GraphQLProvider.CreateOrganization(ctx, &model.CreateOrganizationRequest{Name: slug})
	require.NoError(t, err)
	_, err = ts.GraphQLProvider.CreateOrgOidcConnection(ctx, &model.CreateOrgOIDCConnectionRequest{
		OrgID: org.ID, Name: "o", IssuerURL: idp.srv.URL, ClientID: "cid", ClientSecret: "csecret",
	})
	require.NoError(t, err)
	clearCookies(ts)
	return org.ID, slug
}

// oidcLoginStart starts the OIDC broker flow, records the nonce on the mock
// IdP, and returns the upstream state and the login response.
func oidcLoginStart(t *testing.T, r *gin.Engine, idp *mockOIDCIdP, slug string) (string, *httptest.ResponseRecorder) {
	t.Helper()
	w := serveSSO(r, http.MethodGet, "/oauth/sso/"+slug+"/login?redirect_uri="+url.QueryEscape(orgSSOAppRedirect)+"&state=app-state", nil, "")
	require.Equal(t, http.StatusTemporaryRedirect, w.Code, w.Body.String())
	loc, err := url.Parse(w.Header().Get("Location"))
	require.NoError(t, err)
	idp.mu.Lock()
	idp.nonce = loc.Query().Get("nonce")
	idp.mu.Unlock()
	return loc.Query().Get("state"), w
}

func oidcCallback(r *gin.Engine, slug, state, cookieHeader string) *httptest.ResponseRecorder {
	return serveSSO(r, http.MethodGet, "/oauth/sso/"+slug+"/callback?code=upstream-code&state="+url.QueryEscape(state), nil, cookieHeader)
}
