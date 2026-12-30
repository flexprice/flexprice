package collections

import (
	"context"
	"encoding/json"

	"github.com/ThreeDotsLabs/watermill/message"
	"golang.org/x/time/rate"

	"github.com/flexprice/flexprice/internal/config"
	ierr "github.com/flexprice/flexprice/internal/errors"
	pubsubRouter "github.com/flexprice/flexprice/internal/pubsub/router"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

func (s *dunningService) RegisterHandler(router *pubsubRouter.Router, cfg *config.Configuration) {
	if !cfg.DunningEvents.Enabled || s.DunningEventsPubSub.PubSub == nil {
		s.Logger.Info(context.Background(), "dunning events handler disabled by configuration")
		return
	}

	// The limit counts only Dunning events, so other traffic on the webhook topic cannot delay them.
	limiter := rate.NewLimiter(rate.Limit(cfg.DunningEvents.RateLimit), 1)
	router.AddNoPublishHandler(
		"dunning_events_handler",
		cfg.Webhook.Topic,
		cfg.Kafka.TopicDLQ,
		s.DunningEventsPubSub.PubSub,
		func(ctx context.Context, msg *message.Message) error {
			return s.processDunningEvent(ctx, msg, limiter)
		},
	)

	s.Logger.Info(context.Background(), "registered dunning events handler",
		"topic", cfg.Webhook.Topic,
		"consumer_group", cfg.DunningEvents.ConsumerGroup,
		"rate_limit", cfg.DunningEvents.RateLimit,
	)
}

// processDunningEvent starts a run for an overdue invoice and tells a running one about a payment or a void; other
// events are acked and ignored.
func (s *dunningService) processDunningEvent(ctx context.Context, msg *message.Message, limiter *rate.Limiter) error {
	var event types.WebhookEvent
	if err := json.Unmarshal(msg.Payload, &event); err != nil {
		s.Logger.Error(ctx, "failed to unmarshal dunning event, dropping message", "error", err, "message_uuid", msg.UUID)
		return nil
	}
	handle, ok := map[types.WebhookEventName]func(context.Context, string) error{
		types.WebhookEventInvoiceOverdue:       s.StartRun,
		types.WebhookEventInvoiceUpdatePayment: s.SignalPaymentReceived,
		types.WebhookEventInvoiceUpdateVoided:  s.SignalInvoiceVoided,
	}[event.EventName]
	if !ok {
		return nil
	}

	if err := limiter.Wait(ctx); err != nil {
		return err
	}

	var payload webhookDto.InternalInvoiceEvent
	if err := json.Unmarshal(event.Payload, &payload); err != nil || payload.InvoiceID == "" {
		s.Logger.Error(ctx, "invalid invoice payload, dropping dunning event", "error", err, "message_uuid", msg.UUID)
		return nil
	}

	ctx = context.WithValue(ctx, types.CtxTenantID, event.TenantID)
	ctx = context.WithValue(ctx, types.CtxEnvironmentID, event.EnvironmentID)
	ctx = context.WithValue(ctx, types.CtxUserID, event.UserID)

	err := handle(ctx, payload.InvoiceID)
	if ierr.IsNotFound(err) {
		s.Logger.Info(ctx, "dunning event skipped, referenced data not found",
			"event_name", event.EventName, "invoice_id", payload.InvoiceID, "message_uuid", msg.UUID, "error", err)
		return nil
	}
	return err
}
