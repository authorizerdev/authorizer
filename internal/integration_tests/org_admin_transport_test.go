package integration_tests

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	authorizerv1 "github.com/authorizerdev/authorizer/gen/go/authorizer/v1"
	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
)

// TestOrgAdminEnrolmentAndSuspensionAcrossTransports: the verified-domain
// enrolment rule and the disabled-org suspension hold identically on gRPC and
// REST, not only on GraphQL.
func TestOrgAdminEnrolmentAndSuspensionAcrossTransports(t *testing.T) {
	s := newSurfaces(t)
	const pw = "Password@123"
	signup := func(domain string) (string, string) {
		clearCookies(s.ts)
		s.ts.GinContext.Request.Header.Del("Authorization")
		email := "tr_" + uuid.NewString() + "@" + domain
		res, err := s.ts.GraphQLProvider.SignUp(s.gqlCtx, &model.SignUpRequest{Email: &email, Password: pw, ConfirmPassword: pw})
		require.NoError(t, err)
		return res.User.ID, *res.AccessToken
	}

	domain := "tr-" + uuid.NewString() + ".test"
	s.asAdmin(t)
	org, err := s.ts.GraphQLProvider.CreateOrganization(s.gqlCtx, &model.CreateOrganizationRequest{Name: "tr-" + uuid.NewString()})
	require.NoError(t, err)
	s.asAdmin(t)
	_, err = s.ts.GraphQLProvider.AddVerifiedOrgDomain(s.gqlCtx, &model.AddVerifiedOrgDomainRequest{OrgID: org.ID, Domain: domain})
	require.NoError(t, err)
	adminID, token := signup("authorizer.dev")
	s.asAdmin(t)
	_, err = s.ts.GraphQLProvider.AddOrgMember(s.gqlCtx, &model.AddOrgMemberRequest{OrgID: org.ID, UserID: adminID, Roles: []string{constants.OrgRoleAdmin}})
	require.NoError(t, err)

	t.Run("unrelated account refused, in-domain account accepted", func(t *testing.T) {
		outsiderGRPC, _ := signup("authorizer.dev")
		outsiderREST, _ := signup("authorizer.dev")
		insiderGRPC, _ := signup(domain)
		insiderREST, _ := signup(domain)

		_, err := s.grpc.AddOrgMember(s.grpcBearer(token), &authorizerv1.AddOrgMemberRequest{OrgId: org.ID, UserId: outsiderGRPC})
		assert.Error(t, err, "gRPC let an org-admin enrol an unrelated account")
		status := s.restBearer(t, "/v1/admin/add_org_member", token, `{"org_id":"`+org.ID+`","user_id":"`+outsiderREST+`"}`)
		assert.NotEqual(t, http.StatusOK, status, "REST let an org-admin enrol an unrelated account")

		_, err = s.grpc.AddOrgMember(s.grpcBearer(token), &authorizerv1.AddOrgMemberRequest{OrgId: org.ID, UserId: insiderGRPC})
		assert.NoError(t, err)
		status = s.restBearer(t, "/v1/admin/add_org_member", token, `{"org_id":"`+org.ID+`","user_id":"`+insiderREST+`"}`)
		assert.Equal(t, http.StatusOK, status)
	})

	t.Run("disabled org suspends the org-admin on every transport", func(t *testing.T) {
		s.asAdmin(t)
		_, err := s.ts.GraphQLProvider.UpdateOrganization(s.gqlCtx, &model.UpdateOrganizationRequest{ID: org.ID, Enabled: refs.NewBoolRef(false)})
		require.NoError(t, err)

		_, err = s.grpc.OrgMembers(s.grpcBearer(token), &authorizerv1.OrgMembersRequest{OrgId: org.ID})
		assert.Error(t, err, "gRPC served a disabled org's org-admin")
		status := s.restBearer(t, "/v1/admin/org_members", token, `{"org_id":"`+org.ID+`"}`)
		assert.NotEqual(t, http.StatusOK, status, "REST served a disabled org's org-admin")
		_, err = s.grpc.OrgMembers(s.grpcCtx, &authorizerv1.OrgMembersRequest{OrgId: org.ID})
		assert.NoError(t, err, "the super-admin still manages a disabled org")

		s.asAdmin(t)
		_, err = s.ts.GraphQLProvider.UpdateOrganization(s.gqlCtx, &model.UpdateOrganizationRequest{ID: org.ID, Enabled: refs.NewBoolRef(true)})
		require.NoError(t, err)
		_, err = s.grpc.OrgMembers(s.grpcBearer(token), &authorizerv1.OrgMembersRequest{OrgId: org.ID})
		assert.NoError(t, err, "re-enabling restores the org-admin")
	})
}
