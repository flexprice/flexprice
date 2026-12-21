package payload

import (
	"context"
	"encoding/json"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

// MarketplacePayloadBuilder builds every marketplace event payload. Pass-through: the publisher
// snapshots the identifiers and record into the message, so nothing is re-fetched and a late or
// repeated delivery still describes the run that produced it.
type MarketplacePayloadBuilder struct {
	services *Services
}

func NewMarketplacePayloadBuilder(services *Services) PayloadBuilder {
	return &MarketplacePayloadBuilder{services: services}
}

func (b *MarketplacePayloadBuilder) BuildPayload(ctx context.Context, eventType types.WebhookEventName, data json.RawMessage) (json.RawMessage, error) {
	var internal webhookDto.InternalMarketplaceEvent
	if err := json.Unmarshal(data, &internal); err != nil {
		return nil, ierr.WithError(err).
			WithHint("Unable to unmarshal marketplace event payload").
			Mark(ierr.ErrInvalidOperation)
	}

	// A flush that fails while listing subscription mappings has no known marketplace yet, so
	// usage_flush.failed may omit it as long as it carries an error.
	if internal.Marketplace == "" && !(eventType == types.WebhookEventMarketplaceUsageFlushFailed && internal.Error != nil) {
		return nil, ierr.NewError("invalid data for marketplace event").
			WithHint("Please provide the marketplace").
			Mark(ierr.ErrInvalidOperation)
	}
	if internal.Error != nil {
		if err := internal.Error.Reason.Validate(); err != nil {
			return nil, err
		}
	}

	return json.Marshal(webhookDto.NewMarketplaceWebhookPayload(&internal, eventType))
}
