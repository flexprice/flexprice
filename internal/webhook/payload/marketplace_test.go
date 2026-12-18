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
	valid := json.RawMessage(`{"marketplace":"gcp_marketplace","connection_id":"conn_1","error":{"reason":"provider_error","provider_error_code":"5","message":"old diagnostic text"}}`)
	unnamed, err := json.Marshal(webhookDto.InternalMarketplaceEvent{ConnectionID: "conn_1"})
	require.NoError(t, err)
	missingReason, err := json.Marshal(webhookDto.InternalMarketplaceEvent{
		Marketplace:  types.SecretProviderGCPMarketplace,
		ConnectionID: "conn_1",
		Error:        &webhookDto.MarketplaceError{ProviderErrorCode: "5"},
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
		{name: "event carries the provider code and drops a legacy message", eventType: types.WebhookEventMarketplaceUsageReportFailed, data: valid},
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
			assert.NotContains(t, string(out), `"message"`)

			var payload webhookDto.MarketplaceWebhookPayload
			require.NoError(t, json.Unmarshal(out, &payload))
			assert.Equal(t, tt.eventType, payload.EventType)
			if tt.eventType == types.WebhookEventMarketplaceUsageReportFailed {
				assert.Equal(t, types.SecretProviderGCPMarketplace, payload.Marketplace)
				assert.Equal(t, "conn_1", payload.ConnectionID)
				assert.Equal(t, types.MarketplaceFailureReasonProviderError, payload.Error.Reason)
				assert.Equal(t, "5", payload.Error.ProviderErrorCode)
				return
			}
			assert.Empty(t, payload.Marketplace)
			assert.Equal(t, "subs_1", payload.SubscriptionID)
			assert.Equal(t, types.MarketplaceFailureReasonFlushFailed, payload.Error.Reason)
			assert.Empty(t, payload.Error.ProviderErrorCode)
			assert.NotContains(t, string(out), `"provider_error_code"`)
		})
	}
}
