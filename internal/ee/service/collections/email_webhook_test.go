package collections

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/stretchr/testify/require"
)

func signedNylasHeader(body, secret string) http.Header {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(body))

	return http.Header{"X-Nylas-Signature": []string{hex.EncodeToString(mac.Sum(nil))}}
}

func TestHandleNylasWebhook_AGrantNotificationAsksForTheMailboxToBeReconnected(t *testing.T) {
	log := logger.NewNoopLogger()
	cfg := &config.Configuration{Secrets: config.SecretsConfig{EncryptionKey: "webhook-test-key"}}
	cfg.Email.Nylas.WebhookSecret = "secret"
	enc, err := security.NewEncryptionService(cfg, log)
	require.NoError(t, err)

	conns := testutil.NewInMemoryConnectionStore()
	ctx := reminderCtxFor("tenant_a", "env_a")
	require.NoError(t, conns.Create(ctx, &connection.Connection{
		ID: "conn_1", ProviderType: types.SecretProviderNylas, EnvironmentID: "env_a",
		Metadata:  map[string]interface{}{"grant_hash": enc.Hash("grant-1"), types.MailboxMetaSenderStatus: string(types.MailboxStatusConnected)},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}))

	db := testutil.NewMockPostgresClient(log)
	svc := newReminderService(ServiceParams{
		Logger: log, Config: cfg, DB: db, EncryptionService: enc, ConnectionRepo: conns,
		Mailboxes: service.NewMailboxService(service.ServiceParams{
			Logger:            log,
			Config:            cfg,
			ConnectionRepo:    conns,
			DB:                db,
			EncryptionService: enc,
		}),
	})
	status := func() string {
		c, err := conns.Get(ctx, "conn_1")
		require.NoError(t, err)

		return utils.MapString(c.Metadata, types.MailboxMetaSenderStatus)
	}

	body := `{"type":"grant.expired","data":{"object":{"grant_id":"grant-1"}}}`
	err = svc.HandleNylasWebhook(ctx, []byte(body), signedNylasHeader(body, "forged"))
	require.True(t, ierr.IsPermissionDenied(err), "got %v", err)
	require.Equal(t, "connected", status(), "an unsigned notification changes nothing")

	other := `{"type":"thread.replied","data":{"object":{"grant_id":"grant-1"}}}`
	require.NoError(t, svc.HandleNylasWebhook(ctx, []byte(other), signedNylasHeader(other, "secret")))
	require.Equal(t, "connected", status(), "other notification types are ignored")

	require.NoError(t, svc.HandleNylasWebhook(ctx, []byte(body), signedNylasHeader(body, "secret")))
	require.Equal(t, string(types.MailboxStatusReauthRequired), status())
}
