package http_handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/storage/schemas"
)

// An org's IdP may vouch for an email address only inside a domain that org has
// verified. These tests pin the rule in jitProvisionFederatedUser, which both
// the OIDC broker and the SAML SP go through.

func verifyDomainFor(store *jitStore, orgID, domain string) {
	store.orgDomains[domain] = &schemas.OrgDomain{ID: domain, Domain: domain, OrgID: orgID}
}

func TestSSOJITEmailVerification_OrgVerifiedDomain(t *testing.T) {
	tests := []struct {
		name          string
		domains       map[string]string // verified domain -> owning org
		email         string
		emailVerified bool // the IdP's own attestation
		lookupErr     error
		wantVerified  bool
	}{
		{name: "in-domain and attested", domains: map[string]string{"corp.example.com": "org-1"}, email: "alice@corp.example.com", emailVerified: true, wantVerified: true},
		{name: "mixed-case address matches normalized domain", domains: map[string]string{"corp.example.com": "org-1"}, email: "Alice@Corp.Example.COM", emailVerified: true, wantVerified: true},
		{name: "foreign domain", domains: map[string]string{"corp.example.com": "org-1"}, email: "victim@gmail.com", emailVerified: true},
		{name: "org has no verified domains", email: "alice@corp.example.com", emailVerified: true},
		{name: "domain verified by a different org", domains: map[string]string{"corp.example.com": "org-2"}, email: "alice@corp.example.com", emailVerified: true},
		{name: "subdomain of a verified domain is not covered", domains: map[string]string{"corp.example.com": "org-1"}, email: "alice@eu.corp.example.com", emailVerified: true},
		{name: "parent of a verified domain is not covered", domains: map[string]string{"eu.corp.example.com": "org-1"}, email: "alice@corp.example.com", emailVerified: true},
		{name: "IdP does not attest the address", domains: map[string]string{"corp.example.com": "org-1"}, email: "alice@corp.example.com", emailVerified: false},
		{name: "domain lookup failure leaves it unverified", domains: map[string]string{"corp.example.com": "org-1"}, email: "alice@corp.example.com", emailVerified: true, lookupErr: errors.New("db down")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := newJITStore()
			for d, org := range tc.domains {
				verifyDomainFor(store, org, d)
			}
			store.orgDomainErr = tc.lookupErr
			h := newJITProvider(store, true)

			user, isSignUp, err := h.jitProvisionFederatedUser(context.Background(), "org-1", ssoTestIssuer, "sub-1",
				federatedProfile{Email: tc.email, EmailVerified: tc.emailVerified})
			require.NoError(t, err, "an unverifiable address must not refuse the login")
			require.True(t, isSignUp)
			if tc.wantVerified {
				assert.NotNil(t, user.EmailVerifiedAt)
			} else {
				assert.Nil(t, user.EmailVerifiedAt)
			}
		})
	}
}

// OIDC: the email_verified claim stays a necessary condition — an in-domain
// address the IdP marks unverified is provisioned unverified.
func TestSSOJITEmailVerification_OIDCClaim(t *testing.T) {
	store := newJITStore()
	verifyDomainFor(store, "org-1", "corp.example.com")
	h := newJITProvider(store, true)

	attested := jitClaims("oidc-attested", "a@corp.example.com")
	user, _, err := h.jitProvisionSSOUser(context.Background(), jitFlow(), attested)
	require.NoError(t, err)
	assert.NotNil(t, user.EmailVerifiedAt)

	unattested := jitClaims("oidc-unattested", "b@corp.example.com")
	unattested["email_verified"] = false
	user, _, err = h.jitProvisionSSOUser(context.Background(), jitFlow(), unattested)
	require.NoError(t, err)
	assert.Nil(t, user.EmailVerifiedAt)

	foreign := jitClaims("oidc-foreign", "c@gmail.com")
	user, _, err = h.jitProvisionSSOUser(context.Background(), jitFlow(), foreign)
	require.NoError(t, err)
	assert.Nil(t, user.EmailVerifiedAt, "an attested address outside the org's verified domains stays unverified")
}

// SAML: a signed assertion is the attestation, but only an in-domain address
// is marked verified.
func TestSSOJITEmailVerification_SAMLAssertion(t *testing.T) {
	idp := newSAMLIdP(t)

	inDomain := extractSAMLProfile(parseValidAssertion(t, idp, defaultAssertionParams()), nil)
	require.Equal(t, samlTestEmail, inDomain.Email)

	p := defaultAssertionParams()
	p.attributes = map[string]string{"email": "victim@gmail.com"}
	foreign := extractSAMLProfile(parseValidAssertion(t, idp, p), nil)

	store := newJITStore()
	verifyDomainFor(store, samlOrgAID, "corp.example.com")
	h := newJITProvider(store, true)

	user, _, err := h.jitProvisionFederatedUser(context.Background(), samlOrgAID, samlIdPEntityID, "saml-in-domain", inDomain)
	require.NoError(t, err)
	assert.NotNil(t, user.EmailVerifiedAt)

	user, _, err = h.jitProvisionFederatedUser(context.Background(), samlOrgAID, samlIdPEntityID, "saml-foreign", foreign)
	require.NoError(t, err)
	assert.Nil(t, user.EmailVerifiedAt)
}

// A returning principal resolves to its existing account unchanged: the rule
// applies at provisioning only and never rewrites an existing row.
func TestSSOJITEmailVerification_ReturningPrincipalUnaffected(t *testing.T) {
	store := newJITStore()
	h := newJITProvider(store, true)
	profile := federatedProfile{Email: "a@corp.example.com", EmailVerified: true}

	first, _, err := h.jitProvisionFederatedUser(context.Background(), "org-1", ssoTestIssuer, "sub-r", profile)
	require.NoError(t, err)
	require.Nil(t, first.EmailVerifiedAt)

	// The org verifies its domain later: the existing account is not touched
	// by a subsequent login, and no second account is created.
	verifyDomainFor(store, "org-1", "corp.example.com")
	again, isSignUp, err := h.jitProvisionFederatedUser(context.Background(), "org-1", ssoTestIssuer, "sub-r", profile)
	require.NoError(t, err)
	assert.False(t, isSignUp)
	assert.Equal(t, first.ID, again.ID)
	assert.Nil(t, again.EmailVerifiedAt)
	assert.Equal(t, 1, store.addUserCalls)
}
