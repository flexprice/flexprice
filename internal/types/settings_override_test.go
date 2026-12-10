package types

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSettingsOverride_UnknownKeys(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		unknown []string
	}{
		{name: "known keys", body: `{"subscription_config": {"grace_period_days": 3}, "integration_sync": {"invoice": {"disabled_providers": ["stripe"]}}}`},
		{name: "empty", body: `{}`},
		{name: "null key", body: `{"integration_sync": null}`},
		{name: "top level", body: `{"integration_syncs": {}}`, unknown: []string{"integration_syncs"}},
		{name: "subscription_config", body: `{"subscription_config": {"grace_days": 3}}`, unknown: []string{"subscription_config.grace_days"}},
		{name: "integration_sync", body: `{"integration_sync": {"invoices": {}}}`, unknown: []string{"integration_sync.invoices"}},
		{name: "invoice", body: `{"integration_sync": {"invoice": {"disabled_provider": ["stripe"]}}}`, unknown: []string{"integration_sync.invoice.disabled_provider"}},
		{name: "several, sorted", body: `{"z": 1, "integration_sync": {"invoice": {"x": 1}, "a": 1}}`, unknown: []string{"integration_sync.a", "integration_sync.invoice.x", "z"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var s SettingsOverride
			require.NoError(t, json.Unmarshal([]byte(tt.body), &s))
			assert.Equal(t, tt.unknown, s.unknownKeys)

			err := s.Validate()
			if len(tt.unknown) == 0 {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.unknown[0])
		})
	}
}

func TestSettingsOverridePaths(t *testing.T) {
	assert.Equal(t, []string{
		"integration_sync.invoice.disabled_providers",
		"subscription_config.auto_cancellation_enabled",
		"subscription_config.grace_period_days",
	}, settingsOverridePaths)
}
