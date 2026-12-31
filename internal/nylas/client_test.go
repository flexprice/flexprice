package nylas

import (
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/stretchr/testify/require"
)

// A bad Nylas setting turns connected mailboxes off instead of stopping the server.
func TestNewClient_TurnsMailboxesOffWhenNylasIsMisconfigured(t *testing.T) {
	for name, nylasCfg := range map[string]config.NylasEmailConfig{
		"no key":      {},
		"blank key":   {APIKey: "   "},
		"plain http":  {APIKey: "key", BaseURL: "http://api.us.nylas.com"},
		"unparseable": {APIKey: "key", BaseURL: "://"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := &config.Configuration{}
			cfg.Email.Nylas = nylasCfg
			require.Nil(t, NewClient(cfg, logger.NewNoopLogger()))
		})
	}

	cfg := &config.Configuration{}
	cfg.Email.Nylas = config.NylasEmailConfig{APIKey: "key"}
	require.NotNil(t, NewClient(cfg, logger.NewNoopLogger()))

	cfg.Email.Nylas.RedirectURL = "http://localhost:3000/integrations"
	require.NotNil(t, NewClient(cfg, logger.NewNoopLogger()), "a loopback redirect URL stays allowed for development")
}

// testClient is a client of the Nylas API at baseURL, with the default URL when it is empty.
func testClient(t *testing.T, baseURL string) *client {
	t.Helper()

	cfg := &config.Configuration{}
	cfg.Email.Nylas = config.NylasEmailConfig{APIKey: "key", BaseURL: baseURL}
	c := NewClient(cfg, logger.NewNoopLogger())
	require.NotNil(t, c)

	return c.(*client)
}

// A redirect URL is used only to connect new mailboxes, so a bad one leaves the client to the mailboxes already
// connected: they still send, read replies and revoke their grant when removed. Connecting is refused instead.
func TestNewClient_KeepsTheClientWhenOnlyTheRedirectURLIsBad(t *testing.T) {
	cfg := &config.Configuration{}
	cfg.Email.Nylas = config.NylasEmailConfig{APIKey: "key", RedirectURL: "http://console.test/integrations"}
	require.NotNil(t, NewClient(cfg, logger.NewNoopLogger()))
}
