package collections

import (
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/stretchr/testify/require"
)

// wire completes engine params as the server does: the mailbox service on client, then the collections hooks.
func wire(sp service.ServiceParams, client nylas.Client) service.ServiceParams {
	sp.Mailboxes = service.NewMailboxService(client, sp.ConnectionRepo, sp.DB, sp.EncryptionService, sp.Config, sp.Logger)
	sp.Collections = NewHooks(NewServiceParams(sp, service.NewSettingsService(sp), service.NewEmailNotificationService(sp)))

	return sp
}

func testNylasClient(t *testing.T, baseURL string) nylas.Client {
	t.Helper()

	cfg := &config.Configuration{}
	cfg.Email.Nylas = config.NylasEmailConfig{APIKey: "key", BaseURL: baseURL}
	client := nylas.NewClient(cfg, logger.NewNoopLogger())
	require.NotNil(t, client)

	return client
}
