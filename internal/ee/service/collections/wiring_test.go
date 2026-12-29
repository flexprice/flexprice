package collections

import (
	"testing"

	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/nylas"
	"github.com/stretchr/testify/require"
)

// wire completes engine params as the server does: the mailbox service on client, then the collections hooks.
func wire(sp service.ServiceParams, client *nylas.Client) service.ServiceParams {
	sp.Mailboxes = service.NewMailboxService(client, sp.ConnectionRepo, sp.DB, sp.EncryptionService, sp.Config, sp.Logger)
	sp.Collections = NewHooks(paramsOf(sp))

	return sp
}

// paramsOf is the collections side of engine params, with the engine services collections calls.
func paramsOf(sp service.ServiceParams) ServiceParams {
	return NewServiceParams(sp, service.NewSettingsService(sp), service.NewEmailNotificationService(sp))
}

func testNylasClient(t *testing.T, baseURL string) *nylas.Client {
	t.Helper()

	client, err := nylas.New(nylas.Config{APIKey: "key", BaseURL: baseURL})
	require.NoError(t, err)

	return client
}
