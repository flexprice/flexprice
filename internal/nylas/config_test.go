package nylas

import (
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/stretchr/testify/require"
)

// A bad Nylas setting turns connected mailboxes off instead of stopping the server.
func TestNewClientFromConfig_TurnsMailboxesOffWhenNylasIsMisconfigured(t *testing.T) {
	for name, nylasCfg := range map[string]config.NylasEmailConfig{
		"no key":      {},
		"blank key":   {APIKey: "   "},
		"plain http":  {APIKey: "key", BaseURL: "http://api.us.nylas.com"},
		"unparseable": {APIKey: "key", BaseURL: "://"},
		// Nylas sends the code and state to the console, so that hop must not be readable in transit.
		"plain http redirect URL": {APIKey: "key", RedirectURL: "http://console.test/integrations"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := &config.Configuration{}
			cfg.Email.Nylas = nylasCfg
			require.Nil(t, NewClientFromConfig(cfg, logger.NewNoopLogger()))
		})
	}
	cfg := &config.Configuration{}
	cfg.Email.Nylas = config.NylasEmailConfig{APIKey: "key"}
	require.NotNil(t, NewClientFromConfig(cfg, logger.NewNoopLogger()))

	cfg.Email.Nylas.RedirectURL = "http://localhost:3000/integrations"
	require.NotNil(t, NewClientFromConfig(cfg, logger.NewNoopLogger()), "a loopback redirect URL stays allowed for development")
}
