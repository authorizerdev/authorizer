package integration_tests

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewjam/saml"
	"github.com/crewjam/saml/samlsp"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/authctx"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/crypto"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
	"github.com/authorizerdev/authorizer/internal/service"
	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// legacySAMLKeypair builds an RSA keypair and self-signed cert of the given
// size, as releases up to 2.5.0 generated them (2048 bits).
func legacySAMLKeypair(t *testing.T, bits int) (string, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, bits)
	require.NoError(t, err)
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	require.NoError(t, err)
	now := time.Now()
	tmpl := x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "legacy idp"},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return crypto.ExportRsaPrivateKeyAsPemStr(key), string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func certBits(t *testing.T, certPEM string) int {
	t.Helper()
	c, err := crypto.ParseCertificateFromPemStr(certPEM)
	require.NoError(t, err)
	return c.PublicKey.(*rsa.PublicKey).N.BitLen()
}

// samlKeyOrg is an org with a registered SP, a member, and (optionally) an
// existing 2048-bit signing key, served by the real IdP handlers.
type samlKeyOrg struct {
	ts       *testSetup
	router   *gin.Engine
	org      *schemas.Organization
	member   *schemas.User
	slug     string
	legacyID string
}

const (
	samlKeySPEntity = "https://sp.rotation.test/metadata"
	samlKeySPACS    = "https://sp.rotation.test/acs"
)

func newSAMLKeyOrg(t *testing.T, withLegacyKey bool) *samlKeyOrg {
	t.Helper()
	ts := initTestSetup(t, getTestConfig())
	ctx := context.Background()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/saml/idp/:org_slug/metadata", ts.HttpProvider.SAMLIDPMetadataHandler())
	router.GET("/saml/idp/:org_slug/sso", ts.HttpProvider.SAMLIDPSSOHandler())

	o := &samlKeyOrg{ts: ts, router: router, slug: "rot-idp-" + uuid.NewString()[:8]}
	var err error
	o.org, err = ts.StorageProvider.AddOrganization(ctx, &schemas.Organization{Name: o.slug, Enabled: true})
	require.NoError(t, err)

	if withLegacyKey {
		privPEM, certPEM := legacySAMLKeypair(t, 2048)
		enc, err := crypto.EncryptAES(ts.Config.ClientSecret, privPEM)
		require.NoError(t, err)
		legacy, err := ts.StorageProvider.AddSAMLIDPKey(ctx, &schemas.SAMLIDPKey{
			OrgID: o.org.ID, CertPEM: certPEM, PrivateKeyEnc: enc, Algorithm: "RS256", Status: schemas.SAMLIDPKeyStatusCurrent,
		})
		require.NoError(t, err)
		o.legacyID = legacy.ID
	}

	now := time.Now().Unix()
	o.member, err = ts.StorageProvider.AddUser(ctx, &schemas.User{
		Email:           refs.NewStringRef("member-" + uuid.NewString()[:8] + "@rotation.example.com"),
		EmailVerifiedAt: &now,
		SignupMethods:   constants.AuthRecipeMethodBasicAuth,
	})
	require.NoError(t, err)
	_, err = ts.StorageProvider.AddOrgMembership(ctx, &schemas.OrgMembership{OrgID: o.org.ID, UserID: o.member.ID, Roles: "member"})
	require.NoError(t, err)
	_, err = ts.StorageProvider.AddSAMLServiceProvider(ctx, &schemas.SAMLServiceProvider{
		OrgID: o.org.ID, Name: "RotationSP", EntityID: samlKeySPEntity, ACSURL: samlKeySPACS,
		NameIDFormat: "urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress", IsActive: true,
	})
	require.NoError(t, err)
	return o
}

// importMetadata returns an SP that trusts the IdP metadata as published now,
// and the number of certificates in it.
func (o *samlKeyOrg) importMetadata(t *testing.T) (*saml.ServiceProvider, int) {
	t.Helper()
	w := samlIDPGet(o.router, "/saml/idp/"+o.slug+"/metadata", "")
	require.Equal(t, http.StatusOK, w.Code)
	meta, err := samlsp.ParseMetadata(w.Body.Bytes())
	require.NoError(t, err)
	certs := 0
	for _, d := range meta.IDPSSODescriptors {
		for _, kd := range d.KeyDescriptors {
			certs += len(kd.KeyInfo.X509Data.X509Certificates)
		}
	}
	return &saml.ServiceProvider{
		EntityID: samlKeySPEntity, MetadataURL: mustURL(t, samlKeySPEntity), AcsURL: mustURL(t, samlKeySPACS), IDPMetadata: meta,
	}, certs
}

// login runs an SP-initiated SSO for the member and returns the SP's verdict
// on the assertion the IdP signs.
func (o *samlKeyOrg) login(t *testing.T, sp *saml.ServiceProvider) error {
	t.Helper()
	ssoURL := samlIDPTestHost + "/saml/idp/" + o.slug + "/sso"
	authnReq, err := sp.MakeAuthenticationRequest(ssoURL, saml.HTTPRedirectBinding, saml.HTTPPostBinding)
	require.NoError(t, err)
	redirect, err := authnReq.Redirect("relay", sp)
	require.NoError(t, err)
	w := samlIDPGet(o.router, "/saml/idp/"+o.slug+"/sso?"+redirect.RawQuery, samlIDPLoginCookie(t, o.ts, o.member))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	_, err = sp.ParseXMLResponse(extractSAMLResponse(t, w.Body.String()), []string{authnReq.ID}, sp.AcsURL)
	return err
}

func (o *samlKeyOrg) rotate(t *testing.T) *model.SAMLIDPKey {
	t.Helper()
	ctx := authctx.WithPrincipal(context.Background(), &authctx.Principal{IsSuperAdmin: true})
	k, _, err := adminSvc(t, o.ts).RotateSAMLIDPCert(ctx, service.RequestMetadata{}, &model.RotateSAMLIDPCertRequest{OrgID: o.org.ID})
	require.NoError(t, err)
	return k
}

// An org whose signing key was generated by an earlier release (2048 bits)
// keeps issuing assertions that service providers accept.
func TestSAMLIDPExistingKeyKeepsSigning(t *testing.T) {
	o := newSAMLKeyOrg(t, true)
	sp, certs := o.importMetadata(t)
	assert.Equal(t, 1, certs)
	require.NoError(t, o.login(t, sp))
}

// Rotating away from an existing 2048-bit key: the new key is at least 3072
// bits, the old one stays published (status "active") until retired, and a
// service provider that re-imports metadata keeps working throughout.
func TestSAMLIDPRotationFromLegacyKey(t *testing.T) {
	o := newSAMLKeyOrg(t, true)

	newKey := o.rotate(t)
	assert.GreaterOrEqual(t, certBits(t, newKey.CertPem), 3072, "rotation must generate a 3072-bit or larger key")

	keys, err := o.ts.StorageProvider.ListSAMLIDPKeys(context.Background(), o.org.ID)
	require.NoError(t, err)
	for _, k := range keys {
		if k.ID == o.legacyID {
			assert.Equal(t, schemas.SAMLIDPKeyStatusActive, k.Status, "the old key is demoted, not deleted")
		}
	}

	sp, certs := o.importMetadata(t)
	assert.Equal(t, 2, certs, "old and new certs are both published until the old one is retired")
	require.NoError(t, o.login(t, sp))

	ctx := authctx.WithPrincipal(context.Background(), &authctx.Principal{IsSuperAdmin: true})
	_, _, err = adminSvc(t, o.ts).RetireSAMLIDPKey(ctx, service.RequestMetadata{}, &model.RetireSAMLIDPKeyRequest{ID: o.legacyID})
	require.NoError(t, err)
	_, certs = o.importMetadata(t)
	assert.Equal(t, 1, certs, "a retired key is no longer published")
	assert.NoError(t, o.login(t, sp), "retiring the old key must not affect an SP on the new cert")
}

// Rotation switches signing to the new key at once. A service provider that
// still holds the old metadata rejects assertions until it re-imports; the
// rotation runbook depends on this, so it is pinned here.
func TestSAMLIDPRotationNeedsMetadataReimport(t *testing.T) {
	o := newSAMLKeyOrg(t, true)
	staleSP, _ := o.importMetadata(t)
	require.NoError(t, o.login(t, staleSP))

	o.rotate(t)
	assert.Error(t, o.login(t, staleSP), "an SP holding only the old cert must reject new-key assertions")
	freshSP, _ := o.importMetadata(t)
	assert.NoError(t, o.login(t, freshSP))
}

// Concurrent first requests for an org with no key yet (the metadata endpoint
// is unauthenticated) create exactly one signing key.
func TestSAMLIDPFirstKeyCreatedOnce(t *testing.T) {
	o := newSAMLKeyOrg(t, false)
	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = samlIDPGet(o.router, "/saml/idp/"+o.slug+"/metadata", "").Code
		}(i)
	}
	wg.Wait()
	for _, c := range codes {
		assert.Equal(t, http.StatusOK, c)
	}
	keys, err := o.ts.StorageProvider.ListSAMLIDPKeys(context.Background(), o.org.ID)
	require.NoError(t, err)
	assert.Len(t, keys, 1, "concurrent first requests must create one key, got %d", len(keys))
	if len(keys) > 0 {
		assert.True(t, strings.Contains(keys[0].CertPEM, "CERTIFICATE"))
	}
}
