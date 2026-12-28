package service

import (
	"context"
	"encoding/json"
	"time"

	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/flexprice/flexprice/internal/config"
	ierr "github.com/flexprice/flexprice/internal/errors"
	pubsubRouter "github.com/flexprice/flexprice/internal/pubsub/router"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
	"github.com/samber/lo"
	enumspb "go.temporal.io/api/enums/v1"
	"golang.org/x/time/rate"
)

const defaultARREventsRateLimit int64 = 50

func (s *arrService) RegisterHandler(router *pubsubRouter.Router, cfg *config.Configuration) {
	if !cfg.ARREvents.Enabled || s.ARREventsPubSub.PubSub == nil {
		s.Logger.Info(context.Background(), "arr events handler disabled by configuration")
		return
	}

	rateLimit := cfg.ARREvents.RateLimit
	if rateLimit <= 0 || time.Second/time.Duration(rateLimit) <= 0 {
		s.Logger.Info(context.Background(), "invalid arr_events.rate_limit, using default",
			"configured_rate_limit", rateLimit,
			"default_rate_limit", defaultARREventsRateLimit,
		)
		rateLimit = defaultARREventsRateLimit
	}
	burst := int(min(rateLimit, int64(defaultARREventsRateLimit)))
	if burst < 1 {
		burst = 1
	}
	limiter := rate.NewLimiter(rate.Limit(rateLimit), burst)

	router.AddNoPublishHandler(
		"arr_events_handler",
		cfg.Webhook.Topic,
		cfg.Kafka.TopicDLQ,
		s.ARREventsPubSub.PubSub,
		func(ctx context.Context, msg *message.Message) error {
			return s.processARREventWithLimiter(ctx, msg, limiter)
		},
	)

	s.Logger.Info(context.Background(), "registered arr events handler",
		"topic", cfg.Webhook.Topic,
		"consumer_group", cfg.ARREvents.ConsumerGroup,
		"rate_limit", rateLimit,
	)
}

func (s *arrService) processARREvent(ctx context.Context, msg *message.Message) error {
	return s.processARREventWithLimiter(ctx, msg, nil)
}

func (s *arrService) processARREventWithLimiter(ctx context.Context, msg *message.Message, limiter *rate.Limiter) error {
	var event types.WebhookEvent
	if err := json.Unmarshal(msg.Payload, &event); err != nil {
		s.Logger.Error(ctx, "failed to unmarshal arr event, dropping message", "error", err, "message_uuid", msg.UUID)
		return nil
	}

	if !lo.Contains(types.ARRTriggerWebhookEvents, event.EventName) {
		return nil
	}

	ctx = types.SetUserID(types.SetEnvironmentID(types.SetTenantID(ctx, event.TenantID), event.EnvironmentID), event.UserID)

	enabled, err := s.settingsService.IsFeatureEnabled(ctx, types.FeatureFlagARR)
	if err != nil {
		return err
	}
	if !enabled {
		return nil
	}

	if limiter != nil {
		if err := limiter.Wait(ctx); err != nil {
			return err
		}
	}

	return s.dispatchARREvent(ctx, &event, msg.UUID)
}

func (s *arrService) dispatchARREvent(ctx context.Context, event *types.WebhookEvent, msgUUID string) error {
	subID, bulkScope, bulkScopeID, err := s.ResolveEventTarget(ctx, event.EventName, event.Payload)
	if err != nil {
		return err
	}
	if subID != "" {
		return s.ComputeSubscription(ctx, subID)
	}
	if bulkScope != "" && bulkScopeID != "" {
		eventID := event.ID
		if eventID == "" {
			eventID = msgUUID
		}
		return s.startARRComputeForEvent(ctx, eventID, bulkScope, bulkScopeID)
	}
	return nil
}

// ResolveEventTarget extracts either a single subscription ID or a bulk (plan/addon) compute target
// from an ARR trigger event payload. Invalid payloads and missing subscription phases are logged and
// skipped (returning empty targets and nil error).
func (s *arrService) ResolveEventTarget(ctx context.Context, eventName types.WebhookEventName, rawPayload json.RawMessage) (string, types.ARRComputeScope, string, error) {
	switch eventName {
	case types.WebhookEventSubscriptionCreated,
		types.WebhookEventSubscriptionActivated,
		types.WebhookEventSubscriptionUpdated,
		types.WebhookEventSubscriptionPaused,
		types.WebhookEventSubscriptionCancelled,
		types.WebhookEventSubscriptionResumed,
		types.WebhookEventSubscriptionPlanChanged:
		var payload webhookDto.InternalSubscriptionEvent
		if err := json.Unmarshal(rawPayload, &payload); err != nil || payload.SubscriptionID == "" {
			s.Logger.Error(ctx, "invalid subscription payload, dropping arr event", "error", errOrMissing(err, "subscription_id"), "event_name", eventName)
			return "", "", "", nil
		}
		return payload.SubscriptionID, "", "", nil

	case types.WebhookEventSubscriptionPhaseCreated,
		types.WebhookEventSubscriptionPhaseUpdated,
		types.WebhookEventSubscriptionPhaseDeleted:
		var payload webhookDto.InternalSubscriptionPhaseEvent
		if err := json.Unmarshal(rawPayload, &payload); err != nil || payload.PhaseID == "" {
			s.Logger.Error(ctx, "invalid subscription phase payload, dropping arr event", "error", errOrMissing(err, "phase_id"), "event_name", eventName)
			return "", "", "", nil
		}
		phase, err := s.SubscriptionPhaseRepo.Get(ctx, payload.PhaseID)
		if ierr.IsNotFound(err) {
			s.Logger.Info(ctx, "skipping arr compute, subscription phase not found", "phase_id", payload.PhaseID, "error", err)
			return "", "", "", nil
		}
		if err != nil {
			return "", "", "", err
		}
		return phase.SubscriptionID, "", "", nil

	case types.WebhookEventCommitmentCreated,
		types.WebhookEventCommitmentUpdated,
		types.WebhookEventCommitmentTerminated:
		var payload webhookDto.InternalCommitmentEvent
		if err := json.Unmarshal(rawPayload, &payload); err != nil || payload.SubscriptionID == "" {
			s.Logger.Error(ctx, "invalid commitment payload, dropping arr event", "error", errOrMissing(err, "subscription_id"), "event_name", eventName)
			return "", "", "", nil
		}
		return payload.SubscriptionID, "", "", nil

	case types.WebhookEventPriceSyncCompleted:
		var payload webhookDto.InternalPriceSyncEvent
		if err := json.Unmarshal(rawPayload, &payload); err != nil || payload.EntityID == "" {
			s.Logger.Error(ctx, "invalid price sync payload, dropping arr event", "error", errOrMissing(err, "entity_id"), "event_name", eventName)
			return "", "", "", nil
		}
		switch payload.EntityType {
		case types.SystemEntityTypePlan:
			return "", types.ARRComputeScopePlan, payload.EntityID, nil
		case types.SystemEntityTypeAddon:
			return "", types.ARRComputeScopeAddon, payload.EntityID, nil
		default:
			return "", "", "", nil
		}

	case types.WebhookEventPriceProductChanged:
		var payload webhookDto.InternalPriceProductChangedEvent
		if err := json.Unmarshal(rawPayload, &payload); err != nil || payload.EntityID == "" {
			s.Logger.Error(ctx, "invalid price product changed payload, dropping arr event", "error", errOrMissing(err, "entity_id"), "event_name", eventName)
			return "", "", "", nil
		}
		switch payload.EntityType {
		case types.PRICE_ENTITY_TYPE_SUBSCRIPTION:
			return payload.EntityID, "", "", nil
		case types.PRICE_ENTITY_TYPE_PLAN, types.PRICE_ENTITY_TYPE_ADDON:
			// Scope by price_id so cancelled and plan-switched subscriptions with historical
			// line items referencing this price also receive the newly assigned product_id.
			if payload.PriceID != "" {
				return "", types.ARRComputeScopePrice, payload.PriceID, nil
			}
			if payload.EntityType == types.PRICE_ENTITY_TYPE_PLAN {
				return "", types.ARRComputeScopePlan, payload.EntityID, nil
			}
			return "", types.ARRComputeScopeAddon, payload.EntityID, nil
		default:
			return "", "", "", nil
		}
	}

	return "", "", "", nil
}

func errOrMissing(err error, field string) error {
	if err != nil {
		return err
	}
	return ierr.NewErrorf("missing %s in payload", field).Mark(ierr.ErrValidation)
}

func (s *arrService) startARRComputeForEvent(ctx context.Context, eventID string, scope types.ARRComputeScope, scopeID string) error {
	version, err := s.CalcVersion(ctx)
	if err != nil {
		return err
	}
	input := models.ARRComputeInput{
		TenantID:       types.GetTenantID(ctx),
		EnvironmentID:  types.GetEnvironmentID(ctx),
		Scope:          scope,
		ScopeID:        scopeID,
		ARRCalcVersion: version,
	}
	_, err = s.startARRComputeWorkflow(ctx, "arr-compute-"+eventID, enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY, input)
	return err
}

func (s *arrService) StartProductCompute(ctx context.Context, productID, runID string) error {
	enabled, err := s.settingsService.IsFeatureEnabled(ctx, types.FeatureFlagARR)
	if err != nil || !enabled {
		return err
	}
	return s.startARRComputeForEvent(ctx, runID, types.ARRComputeScopeProduct, productID)
}
