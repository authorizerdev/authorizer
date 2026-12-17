package integration_tests

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
)

// TestEmailTemplateDuplicateEvent: each event has at most one template. A
// second one for the same event, or an edit that moves a template onto an
// event that already has one, used to fail with a masked "internal server
// error" from the unique index. It now says what is wrong.
func TestEmailTemplateDuplicateEvent(t *testing.T) {
	cfg := getTestConfig()
	ts := initTestSetup(t, cfg)
	req, ctx := createContext(ts)
	h, err := newAdminSessionToken(ts)
	require.NoError(t, err)
	req.Header.Set("Cookie", fmt.Sprintf("%s=%s", constants.AdminCookieName, h))

	// Start from no templates for the two events used here.
	for _, ev := range []string{constants.VerificationTypeForgotPassword, constants.VerificationTypeMagicLinkLogin} {
		if existing, err := ts.StorageProvider.GetEmailTemplateByEventName(ctx, ev); err == nil && existing != nil {
			require.NoError(t, ts.StorageProvider.DeleteEmailTemplate(ctx, existing))
		}
	}

	add := func(ev string) error {
		_, err := ts.GraphQLProvider.AddEmailTemplate(ctx, &model.AddEmailTemplateRequest{EventName: ev, Subject: "s", Template: "t"})
		return err
	}
	require.NoError(t, add(constants.VerificationTypeForgotPassword))
	require.NoError(t, add(constants.VerificationTypeMagicLinkLogin))

	t.Run("a second template for an event is refused with a clear message", func(t *testing.T) {
		err := add(constants.VerificationTypeForgotPassword)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "an email template for the forgot_password event already exists")
		assert.NotContains(t, err.Error(), "internal server error")
	})

	t.Run("moving a template onto an event that has one is refused", func(t *testing.T) {
		magic, err := ts.StorageProvider.GetEmailTemplateByEventName(ctx, constants.VerificationTypeMagicLinkLogin)
		require.NoError(t, err)
		_, err = ts.GraphQLProvider.UpdateEmailTemplate(ctx, &model.UpdateEmailTemplateRequest{
			ID: magic.ID, EventName: refs.NewStringRef(constants.VerificationTypeForgotPassword),
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "an email template for the forgot_password event already exists")
	})

	t.Run("editing a template without changing its event still works", func(t *testing.T) {
		fp, err := ts.StorageProvider.GetEmailTemplateByEventName(ctx, constants.VerificationTypeForgotPassword)
		require.NoError(t, err)
		_, err = ts.GraphQLProvider.UpdateEmailTemplate(ctx, &model.UpdateEmailTemplateRequest{
			ID: fp.ID, EventName: refs.NewStringRef(constants.VerificationTypeForgotPassword), Subject: refs.NewStringRef("new subject"),
		})
		require.NoError(t, err)
	})
}
