package handler

import (
	"context"
	"encoding/json"
	"time"

	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/ThreeDotsLabs/watermill/message/router/middleware"
	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/systemevent"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/httpclient"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/metrics"
	"github.com/flexprice/flexprice/internal/pubsub"
	pubsubRouter "github.com/flexprice/flexprice/internal/pubsub/router"
	"github.com/flexprice/flexprice/internal/svix"
	"github.com/flexprice/flexprice/internal/telemetry"
	"github.com/flexprice/flexprice/internal/tracing"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/webhook/payload"
	"github.com/samber/lo"
)

// Handler interface for processing webhook events
type Handler interface {
	RegisterHandler(router *pubsubRouter.Router)
	// DeliverWebhook builds the outbound payload and delivers it (Svix or native HTTP)
	// without publishing to Kafka. Used for synchronous retries (e.g. API retrigger).
	DeliverWebhook(ctx context.Context, event *types.WebhookEvent) error
}

// handler implements handler.Handler using watermill's gochannel
type handler struct {
	pubSub          pubsub.PubSub
	config          *config.Webhook
	dlqTopic        string
	factory         payload.PayloadBuilderFactory
	client          httpclient.Client
	logger          *logger.Logger
	tracing         *tracing.Service
	svixClient      *svix.Client
	systemEventRepo systemevent.Repository
	cascader        EventCascader
	telemetry       *telemetry.Reporter
}

// NewHandler creates a new memory-based handler
func NewHandler(
	pubSub pubsub.PubSub,
	cfg *config.Configuration,
	factory payload.PayloadBuilderFactory,
	client httpclient.Client,
	logger *logger.Logger,
	tracingSvc *tracing.Service,
	svixClient *svix.Client,
	systemEventRepo systemevent.Repository,
	cascader EventCascader,
	telemetryReporter *telemetry.Reporter,
) (Handler, error) {
	return &handler{
		pubSub:          pubSub,
		config:          &cfg.Webhook,
		dlqTopic:        cfg.Kafka.TopicDLQ,
		factory:         factory,
		client:          client,
		logger:          logger,
		tracing:         tracingSvc,
		svixClient:      svixClient,
		systemEventRepo: systemEventRepo,
		cascader:        cascader,
		telemetry:       telemetryReporter,
	}, nil
}

func (h *handler) RegisterHandler(router *pubsubRouter.Router) {
	if !h.config.Enabled {
		h.logger.Info(context.Background(), "webhook handler disabled by configuration, skipping registration")
		return
	}
	rateLimit := h.config.RateLimit
	if rateLimit <= 0 {
		h.logger.Info(context.Background(), "webhook rate limit is invalid", "rate_limit", rateLimit)
		return
	}
	throttle := middleware.NewThrottle(rateLimit, time.Second)
	router.AddNoPublishHandler(
		"webhook_handler",
		h.config.Topic,
		h.dlqTopic,
		h.pubSub,
		h.processMessage,
		throttle.Middleware,
	)
	h.logger.Debug(context.Background(), "registered webhook handler",
		"topic", h.config.Topic,
		"consumer_group", h.config.ConsumerGroup,
		"rate_limit", rateLimit,
	)
}

// DeliverWebhook implements synchronous delivery for API-driven retries.
func (h *handler) DeliverWebhook(ctx context.Context, event *types.WebhookEvent) error {
	if !h.config.Enabled {
		return ierr.NewError("webhook delivery is disabled").
			WithHint("Enable webhooks in configuration to retrigger system events.").
			Mark(ierr.ErrInvalidOperation)
	}
	if event == nil {
		return ierr.NewError("webhook event is required").
			Mark(ierr.ErrValidation)
	}

	ctx = context.WithValue(ctx, types.CtxTenantID, event.TenantID)
	ctx = context.WithValue(ctx, types.CtxEnvironmentID, event.EnvironmentID)
	ctx = context.WithValue(ctx, types.CtxUserID, event.UserID)

	if skipped, err := h.skipInternalEvent(ctx, event); skipped {
		return err
	}

	eventID := event.ID
	h.logger.Debug(ctx, "delivering webhook synchronously",
		"event_id", eventID,
		"event_name", event.EventName,
		"tenant_id", event.TenantID,
	)

	var deliveryErr error
	if h.config.Svix.Enabled {
		deliveryErr = h.deliverSvix(ctx, event, eventID)
	} else {
		deliveryErr = h.deliverNative(ctx, event, eventID)
	}
	if deliveryErr != nil {
		h.logger.Error(ctx, "failed to deliver webhook synchronously",
			"error", deliveryErr,
			"event_id", eventID,
			"event_name", event.EventName,
			"tenant_id", event.TenantID,
		)
		if h.systemEventRepo != nil && event.ID != "" {
			if dbErr := h.systemEventRepo.OnFailed(ctx, event.ID, deliveryErr.Error()); dbErr != nil {
				h.logger.Info(ctx, "failed to persist webhook failure_reason",
					"error", dbErr,
					"event_id", event.ID,
				)
			}
		}
	}
	return deliveryErr
}

// webhookMissingDataError is true when the failure is permanent (referenced entity missing).
// Those cases should ack and not consume router-level retries or DLQ.
func webhookMissingDataError(err error) bool {
	if err == nil {
		return false
	}
	return ierr.IsNotFound(err) || ent.IsNotFound(err)
}

// recordDelivery counts one delivery of an event the tenant is subscribed to.
func recordDelivery(ctx context.Context, transport string, eventName types.WebhookEventName, err error) {
	// Svix only acknowledges receipt; a native 2xx means the customer endpoint accepted it.
	outcome := lo.Ternary(transport == "svix", "enqueued", "delivered")
	switch {
	case webhookMissingDataError(err):
		outcome = "skipped"
	case err != nil:
		outcome = "error"
	}

	metrics.RecordCounter(ctx, metrics.WebhookDeliveries, 1,
		metrics.L(metrics.KeyTransport, transport),
		metrics.L(metrics.KeyEventType, string(eventName)),
		metrics.L(metrics.KeyOutcome, outcome),
	)
}

// absorbDeliveryError logs delivery failures for the Kafka consumer path and always acks.
// It also persists the failure reason on the system_events row so it is never silently dropped.
func (h *handler) absorbDeliveryError(ctx context.Context, transport string, err error, event *types.WebhookEvent, messageUUID string) {
	if err == nil {
		return
	}
	if webhookMissingDataError(err) {
		h.logger.Error(ctx, "skipping webhook; referenced data not found (ack, no retry)",
			"transport", transport,
			"error", err,
			"message_uuid", messageUUID,
			"event_name", event.EventName,
			"tenant_id", event.TenantID,
		)
	} else {
		h.logger.Error(ctx, "failed to send webhook",
			"transport", transport,
			"error", err,
			"message_uuid", messageUUID,
			"tenant_id", event.TenantID,
			"event", event.EventName,
		)
	}
	if h.systemEventRepo != nil && event.ID != "" {
		if dbErr := h.systemEventRepo.OnFailed(ctx, event.ID, err.Error()); dbErr != nil {
			h.logger.Info(ctx, "failed to persist webhook failure_reason",
				"error", dbErr,
				"event_id", event.ID,
			)
		}
	}
}

// processMessage processes a single webhook message from the system_events topic:
// 1) unmarshal and verify, 2) call deliverSvix/deliverNative to send to Svix or native HTTP.
func (h *handler) processMessage(ctx context.Context, msg *message.Message) error {
	h.logger.Debug(ctx, "context",
		"tenant_id", types.GetTenantID(ctx),
		"event_name", types.GetRequestID(ctx),
	)

	var event types.WebhookEvent
	if err := json.Unmarshal(msg.Payload, &event); err != nil {
		h.logger.Error(ctx, "failed to unmarshal webhook event",
			"error", err,
			"message_uuid", msg.UUID,
		)
		// Track the failure in the DB so the event doesn't stay as a zombie
		// (published_at=NULL, failure_count=0) forever. msg.UUID equals the
		// system_event ID because the publisher sets it from event.ID.
		if h.systemEventRepo != nil && msg.UUID != "" {
			if dbErr := h.systemEventRepo.OnFailed(ctx, msg.UUID, "unmarshal failed: "+err.Error()); dbErr != nil {
				h.logger.Info(ctx, "failed to persist webhook failure_reason on unmarshal error",
					"error", dbErr,
					"message_uuid", msg.UUID,
				)
			}
		}
		return nil // Don't retry on unmarshal errors
	}

	ctx = context.WithValue(ctx, types.CtxTenantID, event.TenantID)
	ctx = context.WithValue(ctx, types.CtxEnvironmentID, event.EnvironmentID)
	ctx = context.WithValue(ctx, types.CtxUserID, event.UserID)

	if skipped, _ := h.skipInternalEvent(ctx, &event); skipped {
		return nil
	}

	h.logger.Debug(ctx, "consumed webhook from topic and delivering",
		"topic", h.config.Topic,
		"message_uuid", msg.UUID,
		"event_name", event.EventName,
		"tenant_id", event.TenantID,
	)

	// Only the send is skipped: a retry delivers without cascading, so this may be
	// the first time the steps below run for this event.
	if h.alreadyDelivered(ctx, &event) {
		h.logger.Info(ctx, "webhook already delivered, not sending again",
			"event_id", event.ID,
			"event_name", event.EventName,
			"tenant_id", event.TenantID,
		)
	} else if h.config.Svix.Enabled {
		h.absorbDeliveryError(ctx, "svix", h.deliverSvix(ctx, &event, msg.UUID), &event, msg.UUID)
	} else {
		h.absorbDeliveryError(ctx, "native", h.deliverNative(ctx, &event, msg.UUID), &event, msg.UUID)
	}

	if h.cascader != nil && h.config.EventCascadingEnabled {
		h.cascader.Cascade(ctx, &event)
	}

	if h.telemetry != nil {
		h.telemetry.ReportEvent(ctx, &event)
	}

	return nil
}

// alreadyDelivered reports whether the event's webhook was sent before, by the stale-webhook
// retry job or an earlier copy of the message. A failed lookup counts as not delivered.
func (h *handler) alreadyDelivered(ctx context.Context, event *types.WebhookEvent) bool {
	if h.systemEventRepo == nil || event.ID == "" {
		return false
	}

	systemEvent, err := h.systemEventRepo.GetByID(types.WithForceWriter(ctx), event.TenantID, event.EnvironmentID, event.ID)
	if err != nil {
		h.logger.Info(ctx, "could not check whether the webhook was already delivered, sending it",
			"error", err,
			"event_id", event.ID,
		)
		return false
	}
	return systemEvent.PublishedAt != nil
}

func (h *handler) skipInternalEvent(ctx context.Context, event *types.WebhookEvent) (bool, error) {
	if !lo.Contains(types.InternalWebhookEvents, event.EventName) {
		return false, nil
	}
	if h.systemEventRepo != nil && event.ID != "" {
		if err := h.systemEventRepo.OnDelivered(ctx, event.ID, nil); err != nil {
			h.logger.Info(ctx, "system_events OnDelivered failed for internal event",
				"error", err,
				"event_id", event.ID,
				"event_name", event.EventName,
			)
			return true, err
		}
	}
	h.logger.Debug(ctx, "skipping internal event for customer webhook delivery",
		"event_id", event.ID,
		"event_name", event.EventName,
		"tenant_id", event.TenantID,
	)
	return true, nil
}

// deliverSvix sends a webhook via Svix.
func (h *handler) deliverSvix(ctx context.Context, event *types.WebhookEvent, eventID string) (err error) {
	appID, err := h.svixClient.GetOrCreateApplication(ctx, event.TenantID, event.EnvironmentID)
	if err != nil {
		if err.Error() == "application not found" {
			return ierr.NewError("Svix application not found for this tenant and environment").
				WithHint("Configure Svix before retriggering this webhook.").
				Mark(ierr.ErrInvalidOperation)
		}
		return err
	}

	subscribed, subErr := h.svixClient.IsEventSubscribed(ctx, appID, event.EventName)
	if subErr != nil {
		// Fail-open: if we can't confirm subscription state, fall through to send.
		h.logger.Info(ctx, "svix subscription lookup failed, sending anyway",
			"error", subErr,
			"event_name", event.EventName,
			"tenant_id", event.TenantID,
		)
	} else if !subscribed {
		h.logger.Debug(ctx, "svix skipping unsubscribed event",
			"event_name", event.EventName,
			"tenant_id", event.TenantID,
			"environment_id", event.EnvironmentID,
		)
		if h.systemEventRepo != nil && event.ID != "" {
			if err := h.systemEventRepo.OnDelivered(ctx, event.ID, nil); err != nil {
				h.logger.Info(ctx, "system_events OnDelivered failed for unsubscribed event",
					"error", err,
					"event_id", event.ID,
					"event_name", event.EventName,
				)
				return err
			}
		}
		return nil
	}
	defer func() { recordDelivery(ctx, "svix", event.EventName, err) }()

	builder, err := h.factory.GetBuilder(event.EventName)
	if err != nil {
		return err
	}

	h.logger.Debug(ctx, "building webhook payload",
		"event_name", event.EventName,
		"builder", builder,
	)

	webHookPayload, err := builder.BuildPayload(ctx, event.EventName, event.Payload)
	if err != nil {
		return err
	}

	svixOut, err := h.svixClient.SendMessage(ctx, appID, eventID, event.EventName, json.RawMessage(webHookPayload))
	if err != nil {
		return err
	}

	if svixOut == "" {
		return ierr.NewError("webhook was not delivered (Svix returned no message id)").
			WithHint("Check Svix configuration and application status for this environment.").
			Mark(ierr.ErrInvalidOperation)
	}

	if err := h.systemEventRepo.OnDelivered(ctx, event.ID, lo.ToPtr(svixOut)); err != nil {
		h.logger.Info(ctx, "system_events OnDelivered failed",
			"error", err,
			"event_id", event.ID,
			"event_name", event.EventName,
		)
		return err
	}

	h.logger.Info(ctx, "webhook sent successfully via Svix",
		"event_id", eventID,
		"tenant_id", event.TenantID,
		"event", event.EventName,
	)

	return nil
}

// deliverNative sends a webhook to the configured HTTP endpoint.
func (h *handler) deliverNative(ctx context.Context, event *types.WebhookEvent, eventID string) (err error) {
	tenantCfg, ok := h.config.TenantConfig(event.TenantID)
	if !ok {
		return ierr.NewError("native webhook is not configured for this tenant").
			WithHint("Add the tenant to webhook.tenants in configuration.").
			Mark(ierr.ErrNotFound)
	}

	if !tenantCfg.Enabled {
		return ierr.NewError("webhooks are disabled for this tenant in native configuration").
			Mark(ierr.ErrInvalidOperation)
	}

	for _, excludedEvent := range tenantCfg.ExcludedEvents {
		if excludedEvent == event.EventName {
			return ierr.NewErrorf("event %q is excluded from native webhooks for this tenant", event.EventName).
				Mark(ierr.ErrInvalidOperation)
		}
	}
	defer func() { recordDelivery(ctx, "native", event.EventName, err) }()

	builder, err := h.factory.GetBuilder(event.EventName)
	if err != nil {
		return err
	}

	h.logger.Debug(ctx, "building webhook payload",
		"event_name", event.EventName,
		"builder", builder,
	)

	webHookPayload, err := builder.BuildPayload(ctx, event.EventName, event.Payload)
	if err != nil {
		return err
	}

	h.logger.Debug(ctx, "built webhook payload",
		"event_name", event.EventName,
		"payload", string(webHookPayload),
	)

	req := &httpclient.Request{
		Method:  "POST",
		URL:     tenantCfg.Endpoint,
		Headers: tenantCfg.Headers,
		Body:    webHookPayload,
	}

	resp, err := h.client.Send(ctx, req)
	if err != nil {
		return err
	}

	h.logger.Info(ctx, "webhook sent successfully",
		"event_id", eventID,
		"tenant_id", event.TenantID,
		"event", event.EventName,
		"status_code", resp.StatusCode,
	)

	if err := h.systemEventRepo.OnDelivered(ctx, event.ID, nil); err != nil {
		h.logger.Info(ctx, "system_events OnDelivered failed",
			"error", err,
			"event_id", event.ID,
			"event_name", event.EventName,
		)
		return err
	}

	return nil
}
