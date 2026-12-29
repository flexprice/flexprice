package cascaderules

import (
	"context"
	"encoding/json"

	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

type SubscriptionCascadeRule struct {
	logger *logger.Logger
}

func NewSubscriptionCascadeRule(logger *logger.Logger) CascadeRule {
	return &SubscriptionCascadeRule{logger: logger}
}

func (r *SubscriptionCascadeRule) SourceEvents() []types.WebhookEventName {
	return []types.WebhookEventName{
		types.WebhookEventSubscriptionPaused,
		types.WebhookEventSubscriptionResumed,
		types.WebhookEventSubscriptionPlanChanged,
	}
}

func (r *SubscriptionCascadeRule) TargetEvents() []types.WebhookEventName {
	return []types.WebhookEventName{types.WebhookEventSubscriptionUpdated}
}

func (r *SubscriptionCascadeRule) GetEventsToCascade(ctx context.Context, event *types.WebhookEvent) []*types.WebhookEvent {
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
