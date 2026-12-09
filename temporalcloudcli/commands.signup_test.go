package temporalcloudcli_test

import (
	"errors"
	"fmt"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/temporalio/cli/cliext"
	"golang.org/x/oauth2"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/temporalio/cloud-cli/internal/onboarding"
	"github.com/temporalio/cloud-cli/temporalcloudcli"
)

func TestSignupAuthorizeParams(t *testing.T) {
	const audience = "https://onboarding.tmprl.cloud"
	tests := []struct {
		name        string
		domain      string
		loginMethod string
		resume      bool
		email       string
		expected    map[string]string
	}{
		{
			name:     "no login method shows the sign-up page",
			expected: map[string]string{"screen_hint": "signup"},
		},
		{
			name:     "resume with no login method shows the login page",
			resume:   true,
			expected: map[string]string{},
		},
		{
			name:        "google",
			loginMethod: "google",
			expected:    map[string]string{"connection": "google-oauth2"},
		},
		{
			name:        "microsoft in prod",
			domain:      "login.tmprl.cloud",
			loginMethod: "microsoft",
			expected:    map[string]string{"connection": "microsoft-v2"},
		},
		{
			name:        "microsoft elsewhere",
			domain:      "login.tmprl-test.cloud",
			loginMethod: "microsoft",
			expected:    map[string]string{"connection": "microsoft"},
		},
		{
			name:        "password shows the sign-up form",
			loginMethod: "password",
			expected: map[string]string{
				"connection":  "Username-Password-Authentication",
				"screen_hint": "signup",
			},
		},
		{
			name:        "password with resume shows the login form",
			loginMethod: "password",
			resume:      true,
			expected:    map[string]string{"connection": "Username-Password-Authentication"},
		},
		{
			name:     "email prefills",
			email:    "user@example.com",
			expected: map[string]string{"screen_hint": "signup", "login_hint": "user@example.com"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := &temporalcloudcli.CloudSignupCommand{
				Domain:      tt.domain,
				Audience:    audience,
				LoginMethod: cliext.FlagStringEnum{Value: tt.loginMethod},
				Resume:      tt.resume,
				Email:       tt.email,
			}
			config := &oauth2.Config{Endpoint: oauth2.Endpoint{AuthURL: "https://login.example/authorize"}}
			u, err := url.Parse(config.AuthCodeURL("state", temporalcloudcli.SignupAuthorizeParams(cmd)...))
			require.NoError(t, err)
			query := u.Query()

			assert.Equal(t, audience, query.Get("audience"))
			for _, key := range []string{"connection", "screen_hint", "login_hint"} {
				assert.Equal(t, tt.expected[key], query.Get(key), key)
			}
		})
	}
}

func signupRejection(t *testing.T, reason string) error {
	t.Helper()
	st, err := status.New(codes.FailedPrecondition, "refused").
		WithDetails(&errdetails.ErrorInfo{Domain: "cloud.temporal.io", Reason: reason})
	require.NoError(t, err)
	// onboarding.Wait wraps the RPC error.
	return fmt.Errorf("failed to get onboarding state: %w", st.Err())
}

func TestSignupResultStatus(t *testing.T) {
	t.Run("finished signup is ready", func(t *testing.T) {
		status, err := temporalcloudcli.SignupResultStatus(nil)
		require.NoError(t, err)
		assert.Equal(t, "ready", status)
	})

	t.Run("existing account is not a failure", func(t *testing.T) {
		status, err := temporalcloudcli.SignupResultStatus(signupRejection(t, onboarding.ReasonAlreadyOnboarded))
		require.NoError(t, err)
		assert.Equal(t, "existing_account", status)
	})

	t.Run("known refusal gets a friendly message", func(t *testing.T) {
		_, err := temporalcloudcli.SignupResultStatus(signupRejection(t, onboarding.ReasonTrialSignupCancelled))
		var friendly temporalcloudcli.FriendlyError
		require.ErrorAs(t, err, &friendly)
		assert.Equal(t, "your sign-up was cancelled; contact Temporal support", friendly.FriendlyError())
	})

	t.Run("other errors are returned unchanged", func(t *testing.T) {
		waitErr := errors.New("boom")
		_, err := temporalcloudcli.SignupResultStatus(waitErr)
		assert.Equal(t, waitErr, err)
	})
}
