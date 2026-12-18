package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
	"github.com/samber/lo"
)

// MarketplaceService registers marketplace agreements, linking a Flexprice subscription, customer
// and plan to their AWS identifiers, and publishes the marketplace reporting webhooks.
type MarketplaceService interface {
	RegisterAgreement(ctx context.Context, req dto.RegisterMarketplaceAgreementRequest) (*dto.RegisterMarketplaceAgreementResponse, error)

	// PublishWebhook sends one marketplace event. When eventID is non-empty it is used as the
	// system-event ID so retries deduplicate in system_events and Svix; otherwise a fresh ID is
	// generated. Publication errors are logged and returned to callers that can retry.
	PublishWebhook(ctx context.Context, eventName types.WebhookEventName, entityType types.SystemEntityType, entityID string, event *webhookDto.InternalMarketplaceEvent, eventID string) error
}

type marketplaceService struct {
	ServiceParams
}

// NewMarketplaceService creates a new marketplace service.
func NewMarketplaceService(params ServiceParams) MarketplaceService {
	return &marketplaceService{ServiceParams: params}
}

// RegisterAgreement validates the subscription and the agreement uniqueness rules, then creates
// the plan, subscription and customer mappings in one transaction. The plan mapping holds the
// plan-level AWS configuration (product code, concurrent-agreements flag, dimension) and is created
// once per plan; later agreements for the same plan reuse it.
func (s *marketplaceService) RegisterAgreement(ctx context.Context, req dto.RegisterMarketplaceAgreementRequest) (*dto.RegisterMarketplaceAgreementResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	providerType := string(req.Provider)

	// Pull the provider-specific identifiers out of whichever block Validate() confirmed is set.
	// Everything downstream — the uniqueness checks and the three createMappingIfAbsent calls —
	// consumes these four local values and is otherwise identical for both providers.
	var planProviderEntityID, subProviderEntityID, custProviderEntityID string
	var planMetadata map[string]interface{}
	switch req.Provider {
	case types.SecretProviderAWSMarketplace:
		planProviderEntityID = req.AWS.ProductCode
		planMetadata = map[string]interface{}{
			"concurrent_agreements": req.AWS.ConcurrentAgreements,
			"dimension":             req.AWS.Dimension,
		}
		subProviderEntityID = req.AWS.LicenseArn
		custProviderEntityID = req.AWS.CustomerAWSAccountID
	case types.SecretProviderGCPMarketplace:
		planProviderEntityID = req.GCP.ServiceName
		planMetadata = map[string]interface{}{
			"metric_name": req.GCP.MetricName,
		}
		if req.GCP.MetricValueType != "" {
			planMetadata[types.GCPPlanMetadataMetricValueType] = string(req.GCP.MetricValueType)
		}
		subProviderEntityID = req.GCP.UsageReportingID
		custProviderEntityID = req.GCP.AccountID
	case types.SecretProviderAzureMarketplace:
		planProviderEntityID = req.Azure.PlanID
		planMetadata = map[string]interface{}{
			"dimension": req.Azure.Dimension,
		}
		subProviderEntityID = req.Azure.ResourceID
		custProviderEntityID = req.Azure.BeneficiaryAccountID
	}

	// The subscription must already exist and be active; this endpoint never creates subscriptions.
	sub, err := s.SubRepo.Get(ctx, req.SubscriptionID)
	if err != nil {
		s.Logger.Error(ctx, "marketplace agreement registration failed",
			"subscription_id", req.SubscriptionID, "customer_id", req.CustomerID, "plan_id", req.PlanID,
			"error", err, "stage", "get_subscription")
		return nil, err
	}
	if sub.SubscriptionStatus != types.SubscriptionStatusActive {
		s.Logger.Error(ctx, "marketplace agreement registration failed",
			"subscription_id", req.SubscriptionID, "customer_id", req.CustomerID, "plan_id", req.PlanID,
			"subscription_status", sub.SubscriptionStatus, "error", "subscription is not active", "stage", "validate_subscription")
		return nil, ierr.NewError("subscription is not active").
			WithHintf("Subscription %s must be active to register a marketplace agreement", req.SubscriptionID).
			WithReportableDetails(map[string]any{
				"subscription_id": req.SubscriptionID,
				"status":          sub.SubscriptionStatus,
			}).
			Mark(ierr.ErrValidation)
	}
	if sub.CustomerID != req.CustomerID {
		s.Logger.Error(ctx, "marketplace agreement registration failed",
			"subscription_id", req.SubscriptionID, "customer_id", req.CustomerID, "plan_id", req.PlanID,
			"error", "customer_id does not match subscription", "stage", "validate_customer")
		return nil, ierr.NewError("customer_id does not match subscription").
			WithHintf("Subscription %s belongs to a different customer", req.SubscriptionID).
			Mark(ierr.ErrValidation)
	}
	if sub.PlanID != req.PlanID {
		s.Logger.Error(ctx, "marketplace agreement registration failed",
			"subscription_id", req.SubscriptionID, "customer_id", req.CustomerID, "plan_id", req.PlanID,
			"error", "plan_id does not match subscription", "stage", "validate_plan")
		return nil, ierr.NewError("plan_id does not match subscription").
			WithHintf("Subscription %s belongs to a different plan", req.SubscriptionID).
			Mark(ierr.ErrValidation)
	}

	ctx, err = NewBillingEntityService(s.ServiceParams).ScopeToCustomer(ctx, sub.CustomerID)
	if err != nil {
		s.Logger.Error(ctx, "marketplace agreement registration failed",
			"subscription_id", req.SubscriptionID, "customer_id", req.CustomerID, "plan_id", req.PlanID,
			"error", err, "stage", "scope_billing_entity")
		return nil, err
	}

	conn, err := s.ConnectionRepo.GetByProvider(ctx, req.Provider)
	if err != nil {
		s.Logger.Error(ctx, "marketplace agreement registration failed",
			"subscription_id", req.SubscriptionID, "customer_id", req.CustomerID, "plan_id", req.PlanID,
			"error", err, "stage", "get_connection")
		return nil, err
	}

	// The agreement identifier (license_arn for AWS, usage_reporting_id for GCP) maps to exactly one
	// subscription. It is stored as the subscription mapping's provider_entity_id, so look it up
	// directly by that indexed field.
	existingByAgreementID, err := s.EntityIntegrationMappingRepo.List(ctx, &types.EntityIntegrationMappingFilter{
		QueryFilter:       types.NewNoLimitPublishedQueryFilter(),
		EntityType:        types.IntegrationEntityTypeSubscription,
		ProviderTypes:     []string{providerType},
		ProviderEntityIDs: []string{subProviderEntityID},
	})
	if err != nil {
		s.Logger.Error(ctx, "marketplace agreement registration failed",
			"subscription_id", req.SubscriptionID, "customer_id", req.CustomerID, "plan_id", req.PlanID,
			"error", err, "stage", "list_agreement_id_mappings")
		return nil, err
	}
	if len(existingByAgreementID) > 0 && existingByAgreementID[0].EntityID != req.SubscriptionID {
		s.Logger.Error(ctx, "marketplace agreement registration failed",
			"subscription_id", req.SubscriptionID, "customer_id", req.CustomerID, "plan_id", req.PlanID,
			"existing_subscription_id", existingByAgreementID[0].EntityID,
			"error", "agreement identifier already registered to a different subscription", "stage", "validate_agreement_id_uniqueness")
		return nil, ierr.NewError("agreement identifier already registered").
			WithHintf("This marketplace agreement identifier is registered to subscription %s. Delink it from that subscription to move the agreement", existingByAgreementID[0].EntityID).
			WithReportableDetails(map[string]any{
				"existing_subscription_id": existingByAgreementID[0].EntityID,
			}).
			Mark(ierr.ErrAlreadyExists)
	}

	// A subscription maps to at most one agreement identifier; it cannot be re-pointed to a different one.
	existingSubMapping, err := s.EntityIntegrationMappingRepo.List(ctx, &types.EntityIntegrationMappingFilter{
		QueryFilter:   types.NewNoLimitPublishedQueryFilter(),
		EntityType:    types.IntegrationEntityTypeSubscription,
		EntityID:      req.SubscriptionID,
		ProviderTypes: []string{providerType},
	})
	if err != nil {
		s.Logger.Error(ctx, "marketplace agreement registration failed",
			"subscription_id", req.SubscriptionID, "customer_id", req.CustomerID, "plan_id", req.PlanID,
			"error", err, "stage", "list_subscription_mappings")
		return nil, err
	}
	if len(existingSubMapping) > 0 && existingSubMapping[0].ProviderEntityID != subProviderEntityID {
		s.Logger.Error(ctx, "marketplace agreement registration failed",
			"subscription_id", req.SubscriptionID, "customer_id", req.CustomerID, "plan_id", req.PlanID,
			"error", "subscription already mapped to a different agreement identifier", "stage", "validate_subscription_uniqueness")
		return nil, ierr.NewError("subscription already mapped to a different agreement identifier").
			WithHintf("Subscription %s is already registered against a different marketplace agreement identifier", req.SubscriptionID).
			Mark(ierr.ErrAlreadyExists)
	}

	var planMappingID, subMappingID, custMappingID string

	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		// Plan mapping carries the plan-level provider config (AWS: product_code + dimension +
		// concurrent_agreements; GCP: service_name + metric_name). It may already exist if another
		// agreement for the same plan was registered earlier — created once, never updated.
		planMapping, txErr := s.createMappingIfAbsent(txCtx, conn.ID, providerType, types.IntegrationEntityTypePlan, req.PlanID, planProviderEntityID, planMetadata)
		if txErr != nil {
			return txErr
		}
		planMappingID = planMapping.ID

		// Subscription mapping: the agreement identifier. A new agreement is always a new subscription,
		// so this is always a fresh row.
		subMapping, txErr := s.createMappingIfAbsent(txCtx, conn.ID, providerType, types.IntegrationEntityTypeSubscription, req.SubscriptionID, subProviderEntityID, nil)
		if txErr != nil {
			return txErr
		}
		subMappingID = subMapping.ID

		// Customer mapping: the buyer's account identifier. May already exist if the same customer
		// holds an earlier agreement — created once, never updated.
		custMapping, txErr := s.createMappingIfAbsent(txCtx, conn.ID, providerType, types.IntegrationEntityTypeCustomer, req.CustomerID, custProviderEntityID, nil)
		if txErr != nil {
			return txErr
		}
		custMappingID = custMapping.ID

		return nil
	})
	if err != nil {
		s.Logger.Error(ctx, "marketplace agreement registration failed",
			"subscription_id", req.SubscriptionID, "customer_id", req.CustomerID, "plan_id", req.PlanID,
			"error", err, "stage", "create_mappings")
		return nil, err
	}

	s.Logger.Info(ctx, "marketplace agreement registered",
		"subscription_id", req.SubscriptionID,
		"customer_id", req.CustomerID,
		"plan_id", req.PlanID,
		"provider", req.Provider,
	)

	return &dto.RegisterMarketplaceAgreementResponse{
		PlanMappingID:         planMappingID,
		SubscriptionMappingID: subMappingID,
		CustomerMappingID:     custMappingID,
		Status:                "active",
	}, nil
}

// createMappingIfAbsent creates an entity_integration_mapping row for (entityType, entityID,
// providerType) if one doesn't already exist, and returns the existing row otherwise. It never
// updates an existing mapping — agreement registration only ever creates mappings; a plan or
// customer mapping shared across agreements is left exactly as first written.
func (s *marketplaceService) createMappingIfAbsent(
	ctx context.Context,
	connectionID string,
	providerType string,
	entityType types.IntegrationEntityType,
	entityID string,
	providerEntityID string,
	metadata map[string]interface{},
) (*entityintegrationmapping.EntityIntegrationMapping, error) {
	existing, err := s.EntityIntegrationMappingRepo.List(ctx, &types.EntityIntegrationMappingFilter{
		QueryFilter:   types.NewNoLimitPublishedQueryFilter(),
		EntityID:      entityID,
		EntityType:    entityType,
		ProviderTypes: []string{providerType},
		ConnectionID:  connectionID,
	})
	if err != nil {
		return nil, err
	}
	if len(existing) > 0 {
		return existing[0], nil
	}

	mapping := &entityintegrationmapping.EntityIntegrationMapping{
		ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ENTITY_INTEGRATION_MAPPING),
		EntityID:         entityID,
		EntityType:       entityType,
		ProviderType:     providerType,
		ProviderEntityID: providerEntityID,
		Metadata:         metadata,
		EnvironmentID:    types.GetEnvironmentID(ctx),
		ConnectionID:     lo.ToPtr(connectionID),
		BaseModel:        types.GetDefaultBaseModel(ctx),
	}
	if err := entityintegrationmapping.Validate(mapping); err != nil {
		return nil, err
	}
	if err := entityintegrationmapping.ValidateConnection(mapping); err != nil {
		return nil, err
	}
	if err := s.EntityIntegrationMappingRepo.Create(ctx, mapping); err != nil {
		return nil, err
	}
	return mapping, nil
}

func (s *marketplaceService) PublishWebhook(ctx context.Context, eventName types.WebhookEventName, entityType types.SystemEntityType, entityID string, event *webhookDto.InternalMarketplaceEvent, eventID string) error {
	if s.WebhookPublisher == nil {
		err := ierr.NewError("marketplace webhook publisher is not configured").Mark(ierr.ErrSystem)
		s.Logger.Error(ctx, "failed to publish marketplace webhook event",
			"error", err, "event_name", eventName, "entity_id", entityID)
		return err
	}

	webhookEvent, err := types.NewWebhookEvent(eventName).
		WithID(eventID).
		WithIdentityFromContext(ctx).
		WithEntity(entityType, entityID).
		WithPayload(event).
		Build()
	if err != nil {
		s.Logger.Error(ctx, "failed to build marketplace webhook event",
			"error", err, "event_name", eventName, "entity_id", entityID)
		return err
	}

	if err := s.WebhookPublisher.PublishWebhook(ctx, webhookEvent); err != nil {
		s.Logger.Error(ctx, "failed to publish marketplace webhook event",
			"error", err, "event_name", eventName, "event_id", webhookEvent.ID, "entity_id", entityID)
		return err
	}
	return nil
}
