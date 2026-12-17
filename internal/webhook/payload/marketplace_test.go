package payload

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

func TestMarketplacePayloadBuilder_BuildPayload(t *testing.T) {
	valid, err := json.Marshal(webhookDto.InternalMarketplaceEvent{
		Marketplace:  types.SecretProviderAzureMarketplace,
		ConnectionID: "conn_1",
		Error:        &webhookDto.MarketplaceError{Reason: types.MarketplaceFailureReasonAuthFailed, Message: "status 401: invalid_client"},
	})
	require.NoError(t, err)
	unnamed, err := json.Marshal(webhookDto.InternalMarketplaceEvent{ConnectionID: "conn_1"})
	require.NoError(t, err)
	missingReason, err := json.Marshal(webhookDto.InternalMarketplaceEvent{
		Marketplace:  types.SecretProviderGCPMarketplace,
		ConnectionID: "conn_1",
		Error:        &webhookDto.MarketplaceError{Message: "something failed"},
	})
	require.NoError(t, err)
	preAgreementFlushFailure, err := json.Marshal(webhookDto.InternalMarketplaceEvent{
		SubscriptionID: "subs_1",
		Error:          &webhookDto.MarketplaceError{Reason: types.MarketplaceFailureReasonFlushFailed},
	})
	require.NoError(t, err)

	tests := []struct {
		name      string
		eventType types.WebhookEventName
		data      json.RawMessage
		wantErr   bool
	}{
		{name: "event passes through with its event type", eventType: types.WebhookEventMarketplaceConnectionAuthFailed, data: valid},
		{name: "pre-agreement flush failure passes through without a marketplace", eventType: types.WebhookEventMarketplaceUsageFlushFailed, data: preAgreementFlushFailure},
		{name: "malformed json is rejected", eventType: types.WebhookEventMarketplaceConnectionAuthFailed, data: json.RawMessage(`{`), wantErr: true},
		{name: "non-flush event without a marketplace is rejected", eventType: types.WebhookEventMarketplaceConnectionAuthFailed, data: unnamed, wantErr: true},
		{name: "flush failure without marketplace or error is rejected", eventType: types.WebhookEventMarketplaceUsageFlushFailed, data: unnamed, wantErr: true},
		{name: "error without a valid failure reason is rejected", eventType: types.WebhookEventMarketplaceConnectionAuthFailed, data: missingReason, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := NewMarketplacePayloadBuilder(nil).BuildPayload(context.Background(), tt.eventType, tt.data)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			var payload webhookDto.MarketplaceWebhookPayload
			require.NoError(t, json.Unmarshal(out, &payload))
			assert.Equal(t, tt.eventType, payload.EventType)
			if tt.eventType == types.WebhookEventMarketplaceConnectionAuthFailed {
				assert.Equal(t, types.SecretProviderAzureMarketplace, payload.Marketplace)
				assert.Equal(t, "conn_1", payload.ConnectionID)
				assert.Equal(t, types.MarketplaceFailureReasonAuthFailed, payload.Error.Reason)
				assert.Equal(t, "status 401: invalid_client", payload.Error.Message)
				return
			}
			assert.Empty(t, payload.Marketplace)
			assert.Equal(t, "subs_1", payload.SubscriptionID)
			assert.Equal(t, types.MarketplaceFailureReasonFlushFailed, payload.Error.Reason)
			assert.Empty(t, payload.Error.Message)
		})
	}
}
