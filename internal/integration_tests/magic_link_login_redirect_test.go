package integration_tests

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/authorizerdev/authorizer/internal/constants"
	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/refs"
)

// TestMagicLinkLoginRedirectURIValidation: redirect_uri is validated against
// the allow-list on every magic_link_login request, whether or not email
// verification is on, and before any user is created.
func TestMagicLinkLoginRedirectURIValidation(t *testing.T) {
	for _, verification := range []bool{false, true} {
		name := "email verification off"
		if verification {
			name = "email verification on"
		}
		t.Run(name, func(t *testing.T) {
			cfg := getTestConfig()
			cfg.EnableMagicLinkLogin = true
			// "*" beside an explicit origin admits only the server itself.
			cfg.AllowedOrigins = []string{"http://localhost:3000", "*"}
			if verification {
				cfg.SMTPHost = "localhost"
				cfg.SMTPPort = 1025
				cfg.SMTPSenderEmail = "test@authorizer.dev"
				cfg.SMTPSenderName = "Test"
				cfg.SMTPLocalName = "Test"
				cfg.SMTPSkipTLSVerification = true
				cfg.IsEmailServiceEnabled = true
				cfg.EnableEmailVerification = true
			} else {
				cfg.EnableEmailVerification = false
			}
			ts := initTestSetup(t, cfg)
			_, ctx := createContext(ts)

			for _, bad := range []string{
				"javascript:alert(document.domain)",
				"JavaScript:alert(1)",
				" javascript:alert(1)",
				"java\tscript:alert(1)",
				"data:text/html,<script>alert(1)</script>",
				"vbscript:msgbox(1)",
				"//evil.example.com/cb",
				"https://evil.example.com/cb",
			} {
				t.Run("rejects "+bad, func(t *testing.T) {
					email := "magic_redirect_" + uuid.NewString() + "@authorizer.dev"
					res, err := ts.GraphQLProvider.MagicLinkLogin(ctx, &model.MagicLinkLoginRequest{
						Email:       email,
						RedirectURI: refs.NewStringRef(bad),
					})
					require.Error(t, err)
					assert.Nil(t, res)
					assert.Contains(t, err.Error(), "invalid redirect URI")
					_, err = ts.StorageProvider.GetUserByEmail(ctx, email)
					assert.Error(t, err, "a rejected request must not create the user")
				})
			}

			t.Run("accepts an allow-listed redirect", func(t *testing.T) {
				email := "magic_redirect_" + uuid.NewString() + "@authorizer.dev"
				res, err := ts.GraphQLProvider.MagicLinkLogin(ctx, &model.MagicLinkLoginRequest{
					Email:       email,
					RedirectURI: refs.NewStringRef("http://localhost:3000/callback"),
				})
				require.NoError(t, err)
				require.NotNil(t, res)
				if verification {
					vr, err := ts.StorageProvider.GetVerificationRequestByEmail(ctx, email, constants.VerificationTypeMagicLinkLogin)
					require.NoError(t, err)
					assert.Equal(t, "http://localhost:3000/callback", vr.RedirectURI)
				}
			})

			t.Run("accepts the server's own origin", func(t *testing.T) {
				res, err := ts.GraphQLProvider.MagicLinkLogin(ctx, &model.MagicLinkLoginRequest{
					Email:       "magic_redirect_" + uuid.NewString() + "@authorizer.dev",
					RedirectURI: refs.NewStringRef(testAuthorizerHost(ts) + "/app"),
				})
				require.NoError(t, err)
				require.NotNil(t, res)
			})

			t.Run("no redirect is still accepted", func(t *testing.T) {
				res, err := ts.GraphQLProvider.MagicLinkLogin(ctx, &model.MagicLinkLoginRequest{
					Email: "magic_redirect_" + uuid.NewString() + "@authorizer.dev",
				})
				require.NoError(t, err)
				require.NotNil(t, res)
			})
		})
	}
}

// An explicit allow-list that omits the server itself (common when it was
// written for CORS) must not break magic-link login from the hosted UI, which
// always sends its own /app URL; foreign and script URLs stay rejected.
func TestMagicLinkLoginAcceptsOwnOriginWithStrictAllowList(t *testing.T) {
	cfg := getTestConfig()
	cfg.EnableMagicLinkLogin = true
	cfg.EnableEmailVerification = false
	cfg.AllowedOrigins = []string{"http://localhost:3000"}
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)

	res, err := ts.GraphQLProvider.MagicLinkLogin(ctx, &model.MagicLinkLoginRequest{
		Email:       "magic_strict_" + uuid.NewString() + "@authorizer.dev",
		RedirectURI: refs.NewStringRef(testAuthorizerHost(ts) + "/app"),
	})
	require.NoError(t, err)
	require.NotNil(t, res)

	for _, bad := range []string{"javascript:alert(1)", "https://evil.example.com/cb"} {
		_, err := ts.GraphQLProvider.MagicLinkLogin(ctx, &model.MagicLinkLoginRequest{
			Email:       "magic_strict_" + uuid.NewString() + "@authorizer.dev",
			RedirectURI: refs.NewStringRef(bad),
		})
		require.Error(t, err, bad)
	}
}

// TestMagicLinkLoginOwnOriginWithEmailVerification: with email verification on,
// the link is stored and mailed by a second redirect check. That check must
// accept the server's own origin too, or the hosted login page's default
// redirect is refused whenever --allowed-origins lists only the apps.
func TestMagicLinkLoginOwnOriginWithEmailVerification(t *testing.T) {
	cfg := getTestConfig()
	cfg.EnableMagicLinkLogin = true
	cfg.EnableEmailVerification = true
	cfg.IsEmailServiceEnabled = true
	cfg.SMTPHost = "localhost"
	cfg.SMTPPort = 1025
	cfg.SMTPSenderEmail = "test@authorizer.dev"
	cfg.SMTPSenderName = "Test"
	cfg.SMTPLocalName = "Test"
	cfg.SMTPSkipTLSVerification = true
	cfg.AllowedOrigins = []string{"http://localhost:3000"}
	ts := initTestSetup(t, cfg)
	_, ctx := createContext(ts)

	own := testAuthorizerHost(ts) + "/app"
	email := "magic_own_verify_" + uuid.NewString() + "@authorizer.dev"
	_, err := ts.GraphQLProvider.MagicLinkLogin(ctx, &model.MagicLinkLoginRequest{Email: email, RedirectURI: refs.NewStringRef(own)})
	require.NoError(t, err, "the server's own /app must be accepted")
	vr, err := ts.StorageProvider.GetVerificationRequestByEmail(ctx, email, constants.VerificationTypeMagicLinkLogin)
	require.NoError(t, err, "the magic link must be issued")
	assert.Equal(t, own, vr.RedirectURI)

	for _, bad := range []string{"javascript:alert(1)", "https://evil.example.com/cb"} {
		_, err := ts.GraphQLProvider.MagicLinkLogin(ctx, &model.MagicLinkLoginRequest{
			Email:       "magic_own_verify_" + uuid.NewString() + "@authorizer.dev",
			RedirectURI: refs.NewStringRef(bad),
		})
		require.Error(t, err, bad)
	}
}
