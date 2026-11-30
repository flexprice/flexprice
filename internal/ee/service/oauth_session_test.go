package service

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

type plainEncryption struct{ security.EncryptionService }

func (plainEncryption) Encrypt(s string) (string, error) { return s, nil }
func (plainEncryption) Decrypt(s string) (string, error) { return s, nil }

func TestStoreOAuthSessionIgnoresReservedMetadataKeys(t *testing.T) {
	ctx := context.Background()
	ctx = types.SetTenantID(ctx, "tenant_1")
	ctx = types.SetEnvironmentID(ctx, "env_1")

	log := logger.NewNoopLogger()
	params := ServiceParams{Logger: log, DB: testutil.NewMockPostgresClient(log), SettingsRepo: testutil.NewInMemorySettingsStore()}
	svc := NewOAuthService(testutil.NewInMemoryConnectionStore(), plainEncryption{}, nil, nil, log, params)

	expiresAt := clock.Now().Add(10 * time.Minute)
	session := &types.OAuthSession{
		SessionID:     "real_session",
		Provider:      types.OAuthProviderZohoBooks,
		TenantID:      "tenant_1",
		EnvironmentID: "env_1",
		Name:          "zoho",
		Credentials:   map[string]string{types.OAuthCredentialClientID: "id", types.OAuthCredentialClientSecret: "secret"},
		CSRFState:     "real_csrf",
		ExpiresAt:     expiresAt,
		Metadata: map[string]string{
			"session_id":        "evil_session",
			"csrf_state":        "evil_csrf",
			"expires_at":        "2999-01-01T00:00:00Z",
			"oauth_provider":    "quickbooks",
			"credentials":       "evil",
			"sync_config":       "evil",
			"billing_entity_id": "evil",
			"organization_name": "kept",
		},
	}
	require.NoError(t, svc.StoreOAuthSession(ctx, session))

	got, err := svc.GetOAuthSession(ctx, "real_session")
	require.NoError(t, err)
	require.Equal(t, "real_session", got.SessionID)
	require.Equal(t, "real_csrf", got.CSRFState)
	require.Equal(t, types.OAuthProviderZohoBooks, got.Provider)
	require.WithinDuration(t, expiresAt, got.ExpiresAt, time.Second)
	require.Equal(t, "kept", got.Metadata["organization_name"])
	require.Len(t, got.Credentials, 2)
	require.Nil(t, got.BillingEntityID)
	require.NotContains(t, got.Metadata, "billing_entity_id")

	_, err = svc.GetOAuthSession(ctx, "evil_session")
	require.Error(t, err)
}

func TestBuildOAuthURLZohoDefaultScopesCoverCreditNoteSync(t *testing.T) {
	log := logger.NewNoopLogger()
	params := ServiceParams{Logger: log, DB: testutil.NewMockPostgresClient(log), SettingsRepo: testutil.NewInMemorySettingsStore()}
	svc := NewOAuthService(testutil.NewInMemoryConnectionStore(), plainEncryption{}, nil, nil, log, params)

	authURL, err := svc.BuildOAuthURL(types.OAuthProviderZohoBooks, "client_1", "http://localhost:3000/callback", "state_1", map[string]string{})
	require.NoError(t, err)

	parsed, err := url.Parse(authURL)
	require.NoError(t, err)
	scopes := strings.Split(parsed.Query().Get("scope"), ",")
	for _, scope := range []string{"ZohoBooks.creditnotes.CREATE", "ZohoBooks.creditnotes.READ", "ZohoBooks.invoices.DELETE", "ZohoBooks.invoices.CREATE"} {
		require.Contains(t, scopes, scope)
	}
}

func TestGetOAuthSessionKeepsCreditNoteSyncConfig(t *testing.T) {
	ctx := context.Background()
	ctx = types.SetTenantID(ctx, "tenant_1")
	ctx = types.SetEnvironmentID(ctx, "env_1")

	log := logger.NewNoopLogger()
	params := ServiceParams{Logger: log, DB: testutil.NewMockPostgresClient(log), SettingsRepo: testutil.NewInMemorySettingsStore()}
	svc := NewOAuthService(testutil.NewInMemoryConnectionStore(), plainEncryption{}, nil, nil, log, params)

	syncConfig := &types.SyncConfig{
		Invoice:    &types.EntitySyncConfig{Outbound: true},
		Customer:   &types.EntitySyncConfig{Inbound: true},
		CreditNote: &types.EntitySyncConfig{Outbound: true},
		InvoiceSyncSettings: &types.InvoiceSyncSettings{
			ZohoInvoiceSyncSettings: types.ZohoInvoiceSyncSettings{
				DepositToAccountID: "4602000000000361",
				PaymentGateways: &types.ZohoPaymentGatewaySettings{
					Enabled:  true,
					Gateways: []types.ZohoPaymentGateway{"razorpay"},
				},
			},
		},
	}
	session := &types.OAuthSession{
		SessionID:     "session_1",
		Provider:      types.OAuthProviderZohoBooks,
		TenantID:      "tenant_1",
		EnvironmentID: "env_1",
		Name:          "zoho",
		Credentials:   map[string]string{types.OAuthCredentialClientID: "id", types.OAuthCredentialClientSecret: "secret"},
		CSRFState:     "csrf_1",
		ExpiresAt:     clock.Now().Add(10 * time.Minute),
		SyncConfig:    syncConfig,
	}
	require.NoError(t, svc.StoreOAuthSession(ctx, session))

	got, err := svc.GetOAuthSession(ctx, "session_1")
	require.NoError(t, err)
	require.Equal(t, syncConfig, got.SyncConfig)
}

func TestStoreOAuthSessionValidatesCreditNoteDepositAccount(t *testing.T) {
	withDeposit := func(id string) *types.InvoiceSyncSettings {
		return &types.InvoiceSyncSettings{ZohoInvoiceSyncSettings: types.ZohoInvoiceSyncSettings{DepositToAccountID: id}}
	}
	tests := []struct {
		name       string
		creditNote *types.EntitySyncConfig
		settings   *types.InvoiceSyncSettings
		wantErr    bool
	}{
		{name: "credit note sync with no invoice sync settings", creditNote: &types.EntitySyncConfig{Outbound: true}, wantErr: true},
		{name: "credit note sync with empty deposit account", creditNote: &types.EntitySyncConfig{Outbound: true}, settings: withDeposit(""), wantErr: true},
		{name: "credit note sync with blank deposit account", creditNote: &types.EntitySyncConfig{Outbound: true}, settings: withDeposit("   "), wantErr: true},
		{name: "credit note sync with deposit account", creditNote: &types.EntitySyncConfig{Outbound: true}, settings: withDeposit("4602000000000361")},
		{name: "credit note sync off without deposit account", creditNote: &types.EntitySyncConfig{Outbound: false}},
		{name: "no credit note config", settings: withDeposit("")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			ctx = types.SetTenantID(ctx, "tenant_1")
			ctx = types.SetEnvironmentID(ctx, "env_1")

			log := logger.NewNoopLogger()
			params := ServiceParams{Logger: log, DB: testutil.NewMockPostgresClient(log), SettingsRepo: testutil.NewInMemorySettingsStore()}
			svc := NewOAuthService(testutil.NewInMemoryConnectionStore(), plainEncryption{}, nil, nil, log, params)

			syncConfig := &types.SyncConfig{
				Invoice:             &types.EntitySyncConfig{Outbound: true},
				CreditNote:          tt.creditNote,
				InvoiceSyncSettings: tt.settings,
			}
			session := &types.OAuthSession{
				SessionID:     "session_1",
				Provider:      types.OAuthProviderZohoBooks,
				TenantID:      "tenant_1",
				EnvironmentID: "env_1",
				Name:          "zoho",
				Credentials:   map[string]string{types.OAuthCredentialClientID: "id", types.OAuthCredentialClientSecret: "secret"},
				CSRFState:     "csrf_1",
				ExpiresAt:     clock.Now().Add(10 * time.Minute),
				SyncConfig:    syncConfig,
			}
			err := svc.StoreOAuthSession(ctx, session)
			if tt.wantErr {
				require.Error(t, err)
				require.True(t, ierr.IsValidation(err))
				_, err = svc.GetOAuthSession(ctx, "session_1")
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			got, err := svc.GetOAuthSession(ctx, "session_1")
			require.NoError(t, err)
			require.Equal(t, syncConfig.CreditNote, got.SyncConfig.CreditNote)
			require.Equal(t, syncConfig.InvoiceSyncSettings.ZohoDepositToAccountID(), got.SyncConfig.InvoiceSyncSettings.ZohoDepositToAccountID())
		})
	}
}
