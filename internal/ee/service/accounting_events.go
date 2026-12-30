package service

import (
	"context"
	"encoding/json"

	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/config"
	domainAccounting "github.com/flexprice/flexprice/internal/domain/accounting"
	domainJournal "github.com/flexprice/flexprice/internal/domain/journal"
	accountingsvc "github.com/flexprice/flexprice/internal/ee/service/accounting"
	billingsvc "github.com/flexprice/flexprice/internal/ee/service/billing"
	revrecsvc "github.com/flexprice/flexprice/internal/ee/service/revrec"
	ierr "github.com/flexprice/flexprice/internal/errors"
	pubsubRouter "github.com/flexprice/flexprice/internal/pubsub/router"
	"github.com/flexprice/flexprice/internal/types"
)

// AccountingEventsConsumer keeps the books and contracts in step with billing from the events on webhook.topic.
type AccountingEventsConsumer struct {
	ServiceParams
	pubSub          types.AccountingEventsPubSub
	settingsService SettingsService
}

func NewAccountingEventsConsumer(params ServiceParams, pubSub types.AccountingEventsPubSub) *AccountingEventsConsumer {
	return &AccountingEventsConsumer{
		ServiceParams:   params,
		pubSub:          pubSub,
		settingsService: NewSettingsService(params),
	}
}

func (c *AccountingEventsConsumer) RegisterHandler(router *pubsubRouter.Router, cfg *config.Configuration) {
	if !cfg.AccountingEvents.Enabled || c.pubSub.PubSub == nil {
		c.Logger.Info(context.Background(), "accounting events handler disabled by configuration")
		return
	}

	router.AddNoPublishHandler(
		"accounting_events_handler",
		cfg.Webhook.Topic,
		cfg.Kafka.TopicDLQ,
		c.pubSub.PubSub,
		c.processEvent,
	)

	c.Logger.Info(context.Background(), "registered accounting events handler",
		"topic", cfg.Webhook.Topic,
		"consumer_group", cfg.AccountingEvents.ConsumerGroup,
	)
}

// processEvent uses only the event's name and entity ID and reads the entity again, so a duplicate or late event is safe.
func (c *AccountingEventsConsumer) processEvent(ctx context.Context, msg *message.Message) error {
	var event types.WebhookEvent
	if err := json.Unmarshal(msg.Payload, &event); err != nil {
		c.Logger.Error(ctx, "failed to unmarshal accounting event, dropping message", "error", err, "message_uuid", msg.UUID)
		return nil
	}

	if !lo.Contains(types.AccountingTriggerWebhookEvents, event.EventName) {
		return nil
	}
	if event.TenantID == "" || event.EnvironmentID == "" || event.EntityID == "" {
		c.Logger.Error(ctx, "invalid accounting event, dropping message",
			"error", errOrMissing(nil, "tenant_id, environment_id or entity_id"), "event_name", event.EventName, "message_uuid", msg.UUID)
		return nil
	}

	ctx = types.SetUserID(types.SetEnvironmentID(types.SetTenantID(ctx, event.TenantID), event.EnvironmentID), event.UserID)
	// The change was only just committed, so a replica may not have it yet.
	ctx = types.WithForceWriter(ctx)

	enabled, err := c.settingsService.IsFeatureEnabled(ctx, types.FeatureFlagRevRec)
	if err != nil {
		return err
	}
	if !enabled {
		return nil
	}

	switch event.EventName {
	case types.WebhookEventInvoiceUpdateFinalized, types.WebhookEventInvoiceUpdateVoided:
		return c.handleInvoice(ctx, event.EntityID)

	case types.WebhookEventCreditNoteUpdated:
		return c.post(ctx, event.EntityID, types.JournalEventCreditNoteFinalized, types.JournalEventCreditNoteVoided)

	case types.WebhookEventPaymentSuccess, types.WebhookEventPaymentUpdated:
		return c.post(ctx, event.EntityID, types.JournalEventPaymentSucceeded, types.JournalEventPaymentReversed)

	case types.WebhookEventRefundSucceeded:
		return c.post(ctx, event.EntityID, types.JournalEventRefundSucceeded)

	default:
		return c.handleSubscription(ctx, event.EntityID)
	}
}

func (c *AccountingEventsConsumer) post(ctx context.Context, documentID string, eventTypes ...types.JournalEventType) error {
	var events []domainAccounting.Event
	for _, eventType := range eventTypes {
		events = append(events, domainAccounting.Event{Type: eventType, SourceID: documentID})
	}
	return c.AccountingService.HandleEvents(ctx, accountingsvc.HandleEventsRequest{Events: events})
}

func (c *AccountingEventsConsumer) handleInvoice(ctx context.Context, invoiceID string) error {
	inv, err := c.InvoiceRepo.GetWithoutLineItems(ctx, invoiceID)
	if ierr.IsNotFound(err) {
		c.Logger.Info(ctx, "skipping accounting, invoice not found", "invoice_id", invoiceID, "error", err)
		return nil
	}
	if err != nil {
		return err
	}

	// An invoice voided as a draft was never in the books, so it has no events.
	return c.AccountingService.HandleEvents(ctx, accountingsvc.HandleEventsRequest{Events: billingsvc.InvoiceEvents(inv)})
}

// handleSubscription updates the statuses of the subscription's contract and obligations, then recalculates its revenue.
func (c *AccountingEventsConsumer) handleSubscription(ctx context.Context, subscriptionID string) error {
	sub, _, err := c.SubRepo.GetWithLineItems(ctx, subscriptionID)
	if ierr.IsNotFound(err) {
		c.Logger.Info(ctx, "skipping contract sync, subscription not found", "subscription_id", subscriptionID, "error", err)
		return nil
	}
	if err != nil {
		return err
	}

	contract, err := c.ContractService.SyncForSubscription(ctx, sub)
	// A standalone subscription's revenue comes from its invoices, which recalculate themselves.
	if err != nil || contract == nil {
		return err
	}
	if _, err := c.POBService.SyncForContract(ctx, contract); err != nil {
		return err
	}
	return c.RevenueRecognitionService.RunRecognition(ctx, revrecsvc.RecognitionRunRequest{
		Scope: domainJournal.Scope{ContractID: contract.ID()},
	})
}
