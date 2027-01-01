package service

import (
	"context"
	"encoding/json"

	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/flexprice/flexprice/internal/config"
	ierr "github.com/flexprice/flexprice/internal/errors"
	pubsubRouter "github.com/flexprice/flexprice/internal/pubsub/router"
	"github.com/flexprice/flexprice/internal/types"
)

// DunningThreadsConsumer closes the dunning threads of an invoice no longer owed from the invoice.update.payment and
// invoice.update.voided events on webhook.topic. The publish is best effort: if it fails, the threads stay open until the invoice's next payment event,
// while its reminders still stop because the invoice is no longer owed.
type DunningThreadsConsumer struct {
	ServiceParams
	pubSub types.DunningThreadEventsPubSub
}

func NewDunningThreadsConsumer(params ServiceParams, pubSub types.DunningThreadEventsPubSub) *DunningThreadsConsumer {
	return &DunningThreadsConsumer{
		ServiceParams: params,
		pubSub:        pubSub,
	}
}

func (c *DunningThreadsConsumer) RegisterHandler(router *pubsubRouter.Router, cfg *config.Configuration) {
	if !cfg.DunningThreadEvents.Enabled || c.pubSub.PubSub == nil {
		c.Logger.Info(context.Background(), "dunning thread events handler disabled by configuration")
		return
	}

	router.AddNoPublishHandler(
		"dunning_thread_events_handler",
		cfg.Webhook.Topic,
		cfg.Kafka.TopicDLQ,
		c.pubSub.PubSub,
		c.processEvent,
	)

	c.Logger.Info(context.Background(), "registered dunning thread events handler",
		"topic", cfg.Webhook.Topic,
		"consumer_group", cfg.DunningThreadEvents.ConsumerGroup,
	)
}

// processEvent reads the invoice again rather than trusting the event, so a duplicate or late event is safe: closing
// a closed thread changes nothing, and an invoice that is owed again keeps its threads open.
func (c *DunningThreadsConsumer) processEvent(ctx context.Context, msg *message.Message) error {
	var event types.WebhookEvent
	if err := json.Unmarshal(msg.Payload, &event); err != nil {
		c.Logger.Error(ctx, "failed to unmarshal dunning thread event, dropping message", "error", err, "message_uuid", msg.UUID)
		return nil
	}

	if event.EventName != types.WebhookEventInvoiceUpdatePayment && event.EventName != types.WebhookEventInvoiceUpdateVoided {
		return nil
	}

	if event.TenantID == "" || event.EnvironmentID == "" || event.EntityID == "" {
		c.Logger.Error(ctx, "invalid dunning thread event, dropping message",
			"error", "missing tenant_id, environment_id or entity_id",
			"event_name", event.EventName,
			"message_uuid", msg.UUID,
		)
		return nil
	}

	ctx = types.SetEnvironmentID(types.SetTenantID(ctx, event.TenantID), event.EnvironmentID)
	// The change was only just committed, so a replica may not have it yet.
	ctx = types.WithForceWriter(ctx)

	inv, err := c.InvoiceRepo.Get(ctx, event.EntityID)
	if ierr.IsNotFound(err) {
		c.Logger.Info(ctx, "invoice of a dunning thread event not found, nothing to close", "invoice_id", event.EntityID)
		return nil
	}

	if err != nil {
		return err
	}

	if !inv.NoLongerOwed() {
		return nil
	}

	return c.DB.WithTx(ctx, func(txCtx context.Context) error {
		return NewEmailThreadService(c.ServiceParams).CloseInvoiceThreads(txCtx, inv.ID)
	})
}
