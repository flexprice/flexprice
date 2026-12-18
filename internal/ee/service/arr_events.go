package service

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"time"

	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/ThreeDotsLabs/watermill/message/router/middleware"
	"github.com/flexprice/flexprice/internal/config"
	ierr "github.com/flexprice/flexprice/internal/errors"
	pubsubRouter "github.com/flexprice/flexprice/internal/pubsub/router"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
)

func (s *arrService) RegisterHandler(router *pubsubRouter.Router, cfg *config.Configuration) {
	if !cfg.ARREvents.Enabled || s.ARREventsPubSub.PubSub == nil {
		s.Logger.Info(context.Background(), "arr events handler disabled by configuration")
		return
	}

	throttle := middleware.NewThrottle(cfg.ARREvents.RateLimit, time.Second)

	router.AddNoPublishHandler(
		"arr_events_handler",
		cfg.Webhook.Topic,
		cfg.Kafka.TopicDLQ,
		s.ARREventsPubSub.PubSub,
		s.processARREvent,
		throttle.Middleware,
	)

	s.Logger.Info(context.Background(), "registered arr events handler",
		"topic", cfg.Webhook.Topic,
		"consumer_group", cfg.ARREvents.ConsumerGroup,
		"rate_limit", cfg.ARREvents.RateLimit,
	)
}

func (s *arrService) processARREvent(ctx context.Context, msg *message.Message) error {
	var event types.WebhookEvent
	if err := json.Unmarshal(msg.Payload, &event); err != nil {
		s.Logger.Error(ctx, "failed to unmarshal arr event, dropping message", "error", err, "message_uuid", msg.UUID)
		return nil
	}

	switch event.EventName {
	case types.WebhookEventSubscriptionCreated,
		types.WebhookEventSubscriptionActivated,
		types.WebhookEventSubscriptionUpdated,
		types.WebhookEventSubscriptionPaused,
		types.WebhookEventSubscriptionCancelled,
		types.WebhookEventSubscriptionResumed,
		types.WebhookEventSubscriptionPlanChanged,
		types.WebhookEventSubscriptionPhaseCreated,
		types.WebhookEventSubscriptionPhaseUpdated,
		types.WebhookEventSubscriptionPhaseDeleted,
		types.WebhookEventCommitmentCreated,
		types.WebhookEventCommitmentUpdated,
		types.WebhookEventCommitmentTerminated,
		types.WebhookEventPriceSyncCompleted,
		types.WebhookEventPriceProductAssigned:
	default:
		return nil
	}

	ctx = context.WithValue(ctx, types.CtxTenantID, event.TenantID)
	ctx = context.WithValue(ctx, types.CtxEnvironmentID, event.EnvironmentID)
	ctx = context.WithValue(ctx, types.CtxUserID, event.UserID)

	enabled, err := NewSettingsService(s.ServiceParams).IsFeatureEnabled(ctx, types.FeatureFlagARR)
	if err != nil {
		return err
	}
	if !enabled {
		return nil
	}

	return s.dispatchARREvent(ctx, &event, msg.UUID)
}

func (s *arrService) dispatchARREvent(ctx context.Context, event *types.WebhookEvent, msgUUID string) error {
	eventID := event.ID
	if eventID == "" {
		eventID = msgUUID
	}

	switch event.EventName {
	case types.WebhookEventSubscriptionCreated,
		types.WebhookEventSubscriptionActivated,
		types.WebhookEventSubscriptionUpdated,
		types.WebhookEventSubscriptionPaused,
		types.WebhookEventSubscriptionCancelled,
		types.WebhookEventSubscriptionResumed,
		types.WebhookEventSubscriptionPlanChanged:
		var payload webhookDto.InternalSubscriptionEvent
		if err := json.Unmarshal(event.Payload, &payload); err != nil || payload.SubscriptionID == "" {
			s.Logger.Error(ctx, "invalid subscription payload, dropping arr event", "error", err, "event_name", event.EventName, "message_uuid", msgUUID)
			return nil
		}
		return s.computeSubscriptionForEvent(ctx, payload.SubscriptionID, msgUUID)

	case types.WebhookEventSubscriptionPhaseCreated,
		types.WebhookEventSubscriptionPhaseUpdated,
		types.WebhookEventSubscriptionPhaseDeleted:
		var payload webhookDto.InternalSubscriptionPhaseEvent
		if err := json.Unmarshal(event.Payload, &payload); err != nil || payload.PhaseID == "" {
			s.Logger.Error(ctx, "invalid subscription phase payload, dropping arr event", "error", err, "event_name", event.EventName, "message_uuid", msgUUID)
			return nil
		}
		phase, err := s.SubscriptionPhaseRepo.Get(ctx, payload.PhaseID)
		if ierr.IsNotFound(err) {
			s.Logger.Info(ctx, "skipping arr compute, subscription phase not found", "phase_id", payload.PhaseID, "message_uuid", msgUUID, "error", err)
			return nil
		}
		if err != nil {
			return err
		}
		return s.computeSubscriptionForEvent(ctx, phase.SubscriptionID, msgUUID)

	case types.WebhookEventCommitmentCreated,
		types.WebhookEventCommitmentUpdated,
		types.WebhookEventCommitmentTerminated:
		var payload webhookDto.InternalCommitmentEvent
		if err := json.Unmarshal(event.Payload, &payload); err != nil || payload.SubscriptionID == "" {
			s.Logger.Error(ctx, "invalid commitment payload, dropping arr event", "error", err, "event_name", event.EventName, "message_uuid", msgUUID)
			return nil
		}
		return s.computeSubscriptionForEvent(ctx, payload.SubscriptionID, msgUUID)

	case types.WebhookEventPriceSyncCompleted:
		var payload webhookDto.InternalPriceSyncEvent
		if err := json.Unmarshal(event.Payload, &payload); err != nil || payload.EntityID == "" {
			s.Logger.Error(ctx, "invalid price sync payload, dropping arr event", "error", err, "message_uuid", msgUUID)
			return nil
		}
		switch payload.EntityType {
		case types.SystemEntityTypePlan:
			return s.startARRComputeForEvent(ctx, eventID, types.ARRComputeScopePlan, payload.EntityID)
		case types.SystemEntityTypeAddon:
			return s.startARRComputeForEvent(ctx, eventID, types.ARRComputeScopeAddon, payload.EntityID)
		default:
			return nil
		}

	case types.WebhookEventPriceProductAssigned:
		var payload webhookDto.InternalPriceProductAssignedEvent
		if err := json.Unmarshal(event.Payload, &payload); err != nil || payload.EntityID == "" {
			s.Logger.Error(ctx, "invalid price product assigned payload, dropping arr event", "error", err, "message_uuid", msgUUID)
			return nil
		}
		switch payload.EntityType {
		case types.PRICE_ENTITY_TYPE_SUBSCRIPTION:
			return s.computeSubscriptionForEvent(ctx, payload.EntityID, msgUUID)
		case types.PRICE_ENTITY_TYPE_PLAN:
			return s.startARRComputeForEvent(ctx, eventID, types.ARRComputeScopePlan, payload.EntityID)
		case types.PRICE_ENTITY_TYPE_ADDON:
			return s.startARRComputeForEvent(ctx, eventID, types.ARRComputeScopeAddon, payload.EntityID)
		default:
			return nil
		}
	}

	return nil
}

func (s *arrService) computeSubscriptionForEvent(ctx context.Context, subscriptionID, msgUUID string) error {
	err := s.ComputeSubscription(ctx, subscriptionID)
	if ierr.IsNotFound(err) {
		s.Logger.Info(ctx, "skipping arr compute, subscription not found",
			"subscription_id", subscriptionID,
			"message_uuid", msgUUID,
			"error", err,
		)
		return nil
	}
	return err
}

func (s *arrService) startARRComputeForEvent(ctx context.Context, eventID string, scope types.ARRComputeScope, scopeID string) error {
	temporalSvc := arrTemporalService()
	if temporalSvc == nil {
		return ierr.NewError("temporal service not initialized").
			WithHint("Temporal service must be initialized before starting ARR compute").
			Mark(ierr.ErrInternal)
	}

	opts := models.StartWorkflowOptions{
		ID:                                       "arr-compute-" + eventID,
		TaskQueue:                                types.TemporalARRComputeWorkflow.TaskQueueName(),
		WorkflowIDReusePolicy:                    enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
		WorkflowExecutionErrorWhenAlreadyStarted: true,
	}

	input := models.ARRComputeInput{
		TenantID:       types.GetTenantID(ctx),
		EnvironmentID:  types.GetEnvironmentID(ctx),
		Scope:          scope,
		ScopeID:        scopeID,
		ARRCalcVersion: s.CalcVersion(ctx),
	}

	_, err := temporalSvc.StartWorkflow(ctx, opts, types.TemporalARRComputeWorkflow, input)
	if err != nil {
		_, isAlreadyStarted := stderrors.AsType[*serviceerror.WorkflowExecutionAlreadyStarted](err)
		if isAlreadyStarted || ierr.IsAlreadyExists(err) {
			return nil
		}
		return err
	}
	return nil
}
