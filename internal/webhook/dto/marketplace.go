package webhookDto

import (
	"time"

	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/types"
)

// MarketplaceUsageRecord is the usage record a report attempt sent, or tried to send.
type MarketplaceUsageRecord struct {
	ID                 string                                `json:"id"`
	CustomerID         string                                `json:"customer_id"`
	CustomerExternalID string                                `json:"customer_external_id,omitempty"`
	SubscriptionID     string                                `json:"subscription_id"`
	PlanID             string                                `json:"plan_id"`
	Amount             decimal.Decimal                       `json:"amount" swaggertype:"string"`
	Currency           string                                `json:"currency"`
	PeriodStart        time.Time                             `json:"period_start"`
	PeriodEnd          time.Time                             `json:"period_end"`
	Synced             bool                                  `json:"synced"`
	Syncs              map[string]types.UsageRecordSyncEntry `json:"syncs,omitempty"`
}

// MarketplaceError is the failure a marketplace event reports. Reason is always a stable constant
// tenants can branch on; Message is populated only when the marketplace itself returned an error
// (with tenant secrets removed).
type MarketplaceError struct {
	Reason     types.MarketplaceFailureReason `json:"reason"`
	Message    string                         `json:"message,omitempty"`
	OccurredAt time.Time                      `json:"occurred_at"`
}

// InternalMarketplaceEvent is what the publisher puts in WebhookEvent.Payload for every marketplace
// event. Each event sets only the fields that apply to it.
type InternalMarketplaceEvent struct {
	Marketplace        types.SecretProvider      `json:"marketplace,omitempty"`
	ConnectionID       string                    `json:"connection_id,omitempty"`
	SubscriptionID     string                    `json:"subscription_id,omitempty"`
	AgreementID        string                    `json:"agreement_id,omitempty"`
	UsageRecord        *MarketplaceUsageRecord   `json:"usage_record,omitempty"`
	FailedUsageRecords []*MarketplaceUsageRecord `json:"failed_usage_records,omitempty"`
	CancelAt           *time.Time                `json:"cancel_at,omitempty"`
	Error              *MarketplaceError         `json:"error,omitempty"`
}

// MarketplaceWebhookPayload is the outbound payload for every marketplace event.
type MarketplaceWebhookPayload struct {
	EventType types.WebhookEventName `json:"event_type"`
	InternalMarketplaceEvent
}

func NewMarketplaceWebhookPayload(internal *InternalMarketplaceEvent, eventType types.WebhookEventName) *MarketplaceWebhookPayload {
	return &MarketplaceWebhookPayload{
		EventType:                eventType,
		InternalMarketplaceEvent: *internal,
	}
}
