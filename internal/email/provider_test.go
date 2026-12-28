package email

import (
	"testing"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/stretchr/testify/require"
)

// A bad Nylas setting turns connected mailboxes off instead of stopping the server.
func TestNewNylasClient_TurnsMailboxesOffWhenNylasIsMisconfigured(t *testing.T) {
	for name, nylasCfg := range map[string]config.NylasEmailConfig{
		"no key":      {},
		"blank key":   {APIKey: "   "},
		"plain http":  {APIKey: "key", BaseURL: "http://api.us.nylas.com"},
		"unparseable": {APIKey: "key", BaseURL: "://"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := &config.Configuration{}
			cfg.Email.Nylas = nylasCfg
			require.Nil(t, NewNylasClient(cfg, logger.NewNoopLogger()))
		})
	}
	cfg := &config.Configuration{}
	cfg.Email.Nylas = config.NylasEmailConfig{APIKey: "key"}
	require.NotNil(t, NewNylasClient(cfg, logger.NewNoopLogger()))
}
