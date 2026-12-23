package service

import (
	"context"
	"net/url"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/config"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func oauthTestService() *reminderService {
	cfg := &config.Configuration{}
	cfg.Email.Nylas.ClientSecret = "client-secret"
	cfg.CustomerPortal.URL = "https://console.test"
	return &reminderService{ServiceParams: ServiceParams{Config: cfg}}
}

func oauthState(t *testing.T, s *reminderService, userID string) string {
	token, err := signEmailOAuthState(emailOAuthState{
		TenantID: "tenant_a", EnvironmentID: "env_a", UserID: userID,
		Provider: "google", ReturnTo: "settings", IssuedAt: clock.Now().Unix(),
	}, s.Config.Email.Nylas.ClientSecret)
	require.NoError(t, err)
	return token
}

func TestEmailSenderOAuthCallback_HandsTheCodeToTheConsoleWithoutConnecting(t *testing.T) {
	s := oauthTestService()
	state := oauthState(t, s, "user_a")

	got, err := s.EmailSenderOAuthCallback("code-1", state, "")
	require.NoError(t, err)
	u, err := url.Parse(got)
	require.NoError(t, err)
	require.Equal(t, "console.test", u.Host)
	require.Equal(t, "code-1", u.Query().Get("email_oauth_code"))
	require.Equal(t, state, u.Query().Get("email_oauth_state"))

	declined, err := s.EmailSenderOAuthCallback("", state, "access_denied")
	require.NoError(t, err)
	require.Contains(t, declined, "email_connection=failed")

	_, err = s.EmailSenderOAuthCallback("code-1", state+"x", "")
	require.True(t, ierr.IsValidation(err), "a tampered state is refused")
}

func TestCompleteEmailSenderOAuth_RefusesAnAuthorizationStartedByAnotherSession(t *testing.T) {
	s := oauthTestService()
	state := oauthState(t, s, "user_a")
	at := func(tenant, env, user string) context.Context {
		return types.SetUserID(types.SetEnvironmentID(types.SetTenantID(context.Background(), tenant), env), user)
	}

	for name, ctx := range map[string]context.Context{
		"another user":        at("tenant_a", "env_a", "user_b"),
		"another tenant":      at("tenant_b", "env_a", "user_a"),
		"another environment": at("tenant_a", "env_b", "user_a"),
	} {
		_, err := s.CompleteEmailSenderOAuth(ctx, &dto.CompleteEmailSenderOAuthRequest{Code: "code-1", State: state})
		require.True(t, ierr.IsPermissionDenied(err), name)
	}
}

func TestEmailSenderOAuthCallback_RefusesStatesWhenNoSecretIsConfigured(t *testing.T) {
	s := oauthTestService()
	s.Config.Email.Nylas.ClientSecret = ""
	forged, err := signEmailOAuthState(emailOAuthState{
		TenantID: "tenant_a", EnvironmentID: "env_a", UserID: "user_a",
		Provider: "google", ReturnTo: "settings", IssuedAt: clock.Now().Unix(),
	}, "")
	require.NoError(t, err)

	_, err = s.EmailSenderOAuthCallback("code-1", forged, "")
	require.True(t, ierr.IsValidation(err), "a state signed with the empty key is refused")
}
