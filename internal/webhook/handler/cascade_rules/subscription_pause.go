package cascaderules

import (
	"context"
	"encoding/json"

	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

type SubscriptionPauseCascadeRule struct {
	logger *logger.Logger
}

func NewSubscriptionPauseCascadeRule(logger *logger.Logger) CascadeRule {
	return &SubscriptionPauseCascadeRule{logger: logger}
}

func (r *SubscriptionPauseCascadeRule) SourceEvents() []types.WebhookEventName {
	return []types.WebhookEventName{types.WebhookEventSubscriptionPaused, types.WebhookEventSubscriptionResumed}
}

func (r *SubscriptionPauseCascadeRule) TargetEvents() []types.WebhookEventName {
	return []types.WebhookEventName{types.WebhookEventSubscriptionUpdated}
}

func (r *SubscriptionPauseCascadeRule) GetEventsToCascade(ctx context.Context, event *types.WebhookEvent) []*types.WebhookEvent {
	var parsed webhookDto.InternalSubscriptionEvent
	if err := json.Unmarshal(event.Payload, &parsed); err != nil || parsed.SubscriptionID == "" {
		r.logger.Error(ctx, "webhook cascade: failed to read subscription event",
			"error", err,
			"subscription_id", event.EntityID,
			"event_name", event.EventName,
		)
		return nil
	}

	newEvent, err := types.NewWebhookEvent(types.WebhookEventSubscriptionUpdated).
		WithIdentityFrom(event).
		WithEntity(types.SystemEntityTypeSubscription, parsed.SubscriptionID).
		WithPayload(webhookDto.InternalSubscriptionEvent{
			SubscriptionID: parsed.SubscriptionID,
			TenantID:       event.TenantID,
		}).
		Build()
	if err != nil {
		r.logger.Error(ctx, "webhook cascade: failed to build subscription.updated event",
			"error", err,
			"subscription_id", parsed.SubscriptionID,
		)
		return nil
	}

	return []*types.WebhookEvent{newEvent}
}
