package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

func oauthTestService() *reminderService {
	cfg := &config.Configuration{}
	cfg.Email.Nylas.ClientSecret = "client-secret"
	cfg.Email.Nylas.ConsoleURL = "https://console.test"
	cfg.CustomerPortal.URL = "https://portal.test/customer-portal"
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

func TestStartEmailSenderOAuth_RefusesAnIncompleteNylasConfiguration(t *testing.T) {
	complete := func() *reminderService {
		s := oauthTestService()
		s.Config.Email.Nylas.APIKey = "api-key"
		s.Config.Email.Nylas.ClientID = "client-id"
		s.Config.Email.Nylas.CallbackURL = "https://api.test/callback"
		s.Config.Email.Nylas.WebhookSecret = "webhook-secret"
		return s
	}
	req := &dto.StartEmailSenderOAuthRequest{Provider: "google", ReturnTo: "settings"}

	_, err := complete().StartEmailSenderOAuth(testutil.SetupContext(), req)
	require.NoError(t, err)
	for name, unset := range map[string]func(*config.NylasEmailConfig){
		"no API key":     func(c *config.NylasEmailConfig) { c.APIKey = "" },
		"no console URL": func(c *config.NylasEmailConfig) { c.ConsoleURL = "" },
	} {
		s := complete()
		unset(&s.Config.Email.Nylas)
		_, err := s.StartEmailSenderOAuth(testutil.SetupContext(), req)
		require.True(t, ierr.IsInvalidOperation(err), name)
	}
}

// Nylas issues a new grant ID only after the old grant was deleted, so a different grant replaces the stored one.
func TestStoreEmailSender_ReplacesTheGrantOfAConnectedMailboxOnlyWhenItDiffers(t *testing.T) {
	nylasAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"email":"AR@flex.test","name":"AR"}}`))
	}))
	defer nylasAPI.Close()

	for name, tc := range map[string]struct {
		authorized string
		wantResult string
	}{
		"same grant":      {authorized: "grant-old", wantResult: "already_connected"},
		"different grant": {authorized: "grant-new", wantResult: "connected"},
	} {
		t.Run(name, func(t *testing.T) {
			s, repo := emailSenderStoreTestService(t)
			ctx := testutil.SetupContext()
			encrypted, err := s.EncryptionService.Encrypt("grant-old")
			require.NoError(t, err)
			stored := &connection.Connection{
				ID: types.GenerateUUIDWithPrefix("conn"), Name: "ar@flex.test", ProviderType: types.SecretProviderNylas,
				EnvironmentID:       types.GetEnvironmentID(ctx),
				EncryptedSecretData: types.ConnectionMetadata{Nylas: &types.NylasConnectionMetadata{GrantID: encrypted}},
				Metadata: map[string]interface{}{
					"email_address": "ar@flex.test", "sender_status": "connected", "purpose": escalationEmailPurpose,
					"grant_hash": s.EncryptionService.Hash("grant-old"),
				},
				BaseModel: types.GetDefaultBaseModel(ctx),
			}
			require.NoError(t, repo.Create(ctx, stored))

			result, err := s.storeEmailSender(ctx, nylasAPI.URL, tc.authorized, emailOAuthState{Provider: "google"})
			require.NoError(t, err)
			require.Equal(t, tc.wantResult, result)

			_, grantID, err := nylasGrant(ctx, s.ServiceParams, stored.ID)
			require.NoError(t, err)
			require.Equal(t, tc.authorized, grantID, "the stored grant is the one just authorized")
			after, err := repo.Get(ctx, stored.ID)
			require.NoError(t, err)
			require.Equal(t, s.EncryptionService.Hash(tc.authorized), after.Metadata["grant_hash"])
			require.Equal(t, escalationEmailPurpose, after.Metadata["purpose"], "purpose kept")
		})
	}
}

func emailSenderStoreTestService(t *testing.T) (*reminderService, *testutil.InMemoryConnectionStore) {
	t.Helper()
	log := logger.NewNoopLogger()
	cfg := &config.Configuration{Secrets: config.SecretsConfig{EncryptionKey: "test-encryption-key-for-unit-tests-only"}}
	cfg.Email.Nylas.APIKey = "api-key"
	encSvc, err := security.NewEncryptionService(cfg, log)
	require.NoError(t, err)
	repo := testutil.NewInMemoryConnectionStore()
	return &reminderService{ServiceParams: ServiceParams{
		Logger: log, Config: cfg, ConnectionRepo: repo, EncryptionService: encSvc, DB: testutil.NewMockPostgresClient(log),
	}}, repo
}
