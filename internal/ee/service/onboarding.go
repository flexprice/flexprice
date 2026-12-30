package service

import (
	"context"
	"math/rand" // nosemgrep: go.lang.security.audit.crypto.math_random.math-random-used -- synthetic demo data, non-security
	"strconv"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"encoding/json"

	"github.com/ThreeDotsLabs/watermill"
	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/ThreeDotsLabs/watermill/message/router/middleware"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/environment"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/user"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/httpclient"
	"github.com/flexprice/flexprice/internal/pubsub"
	"github.com/flexprice/flexprice/internal/pubsub/kafka"
	pubsubRouter "github.com/flexprice/flexprice/internal/pubsub/router"
	"github.com/flexprice/flexprice/internal/types"
)

// OnboardingService handles onboarding-related operations
type OnboardingService interface {
	GenerateEvents(ctx context.Context, req *dto.OnboardingEventsRequest) (*dto.OnboardingEventsResponse, error)
	RegisterHandler(router *pubsubRouter.Router, cfg *config.Configuration)
	OnboardNewUserWithTenant(ctx context.Context, req dto.OnboardNewUserWithTenantRequest) (*dto.TenantResponse, error)
	SetupSandboxEnvironment(ctx context.Context, tenantID, userID, envID string) error
}

type onboardingService struct {
	ServiceParams
	pubSub pubsub.PubSub
}

// NewOnboardingService creates a new onboarding service
func NewOnboardingService(
	params ServiceParams,
) OnboardingService {
	svc := &onboardingService{
		ServiceParams: params,
	}

	pubSub, err := kafka.NewPubSubFromConfig(
		params.Config,
		params.Logger,
		params.Config.OnboardingEvents.ConsumerGroup,
	)
	if err != nil {
		params.Logger.Info(context.Background(), "failed to create pubsub for onboarding events, event generation will be unavailable", "error", err)
	} else {
		svc.pubSub = pubSub
	}

	return svc
}

// GenerateEvents generates events for a specific customer and feature or subscription
func (s *onboardingService) GenerateEvents(ctx context.Context, req *dto.OnboardingEventsRequest) (*dto.OnboardingEventsResponse, error) {
	var customerID string
	meters := make([]types.MeterInfo, 0)
	featureService := NewFeatureService(s.ServiceParams)
	featureFilter := types.NewNoLimitFeatureFilter()
	featureFilter.Expand = lo.ToPtr(string(types.ExpandMeters))

	// If subscription ID is provided, fetch customer and feature information from the subscription
	if req.SubscriptionID != "" {
		// Get subscription
		subscription, subscriptionLineItems, err := s.SubRepo.GetWithLineItems(ctx, req.SubscriptionID)
		if err != nil {
			return nil, err
		}

		// Set customer ID from subscription
		customerID = subscription.CustomerID

		featureFilter.MeterIDs = []string{}
		for _, lineItem := range subscriptionLineItems {
			if lineItem.PriceType == types.PRICE_TYPE_USAGE {
				featureFilter.MeterIDs = append(featureFilter.MeterIDs, lineItem.MeterID)
			}
		}

	} else {
		customerID = req.CustomerID
		featureFilter.FeatureIDs = []string{req.FeatureID}
	}

	customer, err := s.CustomerRepo.Get(ctx, customerID)
	if err != nil {
		return nil, err
	}

	features, err := featureService.GetFeatures(ctx, featureFilter)
	if err != nil {
		return nil, err
	}

	for _, feature := range features.Items {
		meters = append(meters, createMeterInfoFromMeter(feature.Meter))
	}

	if len(meters) == 0 {
		return nil, ierr.NewError("no meters found for feature %s").
			WithHint("No meters found for feature").
			WithReportableDetails(
				map[string]interface{}{
					"feature_id": req.FeatureID,
				},
			).
			Mark(ierr.ErrValidation)
	}

	// Set the customer and feature IDs in the request for logging
	selectedFeature := features.Items[0]
	req.CustomerID = customerID
	req.FeatureID = selectedFeature.ID

	// Create a message with the request details
	msg := &types.OnboardingEventsMessage{
		CustomerID:       customerID,
		CustomerExtID:    customer.ExternalID,
		FeatureID:        selectedFeature.ID,
		FeatureName:      selectedFeature.Name,
		Duration:         req.Duration,
		Meters:           meters,
		TenantID:         types.GetTenantID(ctx),
		EnvironmentID:    types.GetEnvironmentID(ctx),
		UserID:           types.GetUserID(ctx),
		RequestTimestamp: clock.Now(),
		SubscriptionID:   req.SubscriptionID,
	}

	// Publish the message to the onboarding events topic
	messageID := watermill.NewUUID()
	payload, err := msg.Marshal()
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to marshal message").
			Mark(ierr.ErrValidation)
	}

	watermillMsg := message.NewMessage(messageID, payload)
	watermillMsg.Metadata.Set("tenant_id", types.GetTenantID(ctx))
	watermillMsg.Metadata.Set("environment_id", types.GetEnvironmentID(ctx))
	watermillMsg.Metadata.Set("user_id", types.GetUserID(ctx))

	s.Logger.Info(ctx, "publishing onboarding events message",
		"message_id", messageID,
		"customer_id", customerID,
		"feature_id", selectedFeature.ID,
		"subscription_id", req.SubscriptionID,
		"duration", req.Duration,
	)

	topic := s.Config.OnboardingEvents.Topic
	if s.pubSub == nil {
		s.Logger.Info(ctx, "onboarding events pubsub unavailable, skipping message publication")
	}
	if err := s.pubSub.Publish(ctx, topic, watermillMsg); err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to publish message").
			Mark(ierr.ErrValidation)
	}

	return &dto.OnboardingEventsResponse{
		Message:        "Event generation started",
		StartedAt:      clock.Now(),
		Duration:       req.Duration,
		Count:          req.Duration * 5, // Five events per second
		CustomerID:     customerID,
		FeatureID:      selectedFeature.ID,
		SubscriptionID: req.SubscriptionID,
	}, nil
}

// Helper function to create MeterInfo from a Meter
func createMeterInfoFromMeter(m *dto.MeterResponse) types.MeterInfo {
	filterInfos := make([]types.FilterInfo, len(m.Filters))
	for j, f := range m.Filters {
		filterInfos[j] = types.FilterInfo{
			Key:     f.Key,
			Values:  f.Values,
			Exclude: f.Exclude,
		}
	}

	return types.MeterInfo{
		ID:        m.ID,
		EventName: m.EventName,
		Aggregation: types.AggregationInfo{
			Type:  m.Aggregation.Type,
			Field: m.Aggregation.Field,
		},
		Filters: filterInfos,
	}
}

// RegisterHandler registers a handler for onboarding events
func (s *onboardingService) RegisterHandler(router *pubsubRouter.Router, cfg *config.Configuration) {
	if !cfg.OnboardingEvents.Enabled {
		s.Logger.Info(context.Background(), "onboarding events handler disabled by configuration, skipping registration")
		return
	}
	if s.pubSub == nil {
		s.Logger.Info(context.Background(), "onboarding events pubsub is nil, skipping handler registration — check Kafka connectivity at startup")
	}
	rateLimit := cfg.OnboardingEvents.RateLimit
	if rateLimit <= 0 {
		s.Logger.Info(context.Background(), "onboarding events rate limit is invalid", "rate_limit", rateLimit)
		return
	}
	throttle := middleware.NewThrottle(rateLimit, time.Second)

	router.AddNoPublishHandler(
		"onboarding_events_handler",
		cfg.OnboardingEvents.Topic,
		cfg.Kafka.TopicDLQ,
		s.pubSub,
		s.processMessage,
		throttle.Middleware,
	)

	s.Logger.Debug(context.Background(), "registered onboarding events handler",
		"topic", cfg.OnboardingEvents.Topic,
		"consumer_group", cfg.OnboardingEvents.ConsumerGroup,
		"rate_limit", rateLimit,
	)
}

// processMessage processes a single onboarding event message
func (s *onboardingService) processMessage(ctx context.Context, msg *message.Message) error {
	// We don't need the message context anymore since we're using a background context
	// Just log the message UUID for tracing
	s.Logger.Debug(ctx, "received onboarding event message", "message_uuid", msg.UUID)

	// Unmarshal the message
	var eventMsg types.OnboardingEventsMessage
	if err := eventMsg.Unmarshal(msg.Payload); err != nil {
		s.Logger.Error(ctx, "failed to unmarshal onboarding event message",
			"error", err,
			"message_uuid", msg.UUID,
		)
		return nil // Don't retry on unmarshal errors
	}

	s.Logger.Info(ctx, "processing onboarding events",
		"customer_id", eventMsg.CustomerID,
		"feature_id", eventMsg.FeatureID,
		"subscription_id", eventMsg.SubscriptionID,
		"duration", eventMsg.Duration,
		"meters_count", len(eventMsg.Meters),
		"tenant_id", eventMsg.TenantID,
		"environment_id", eventMsg.EnvironmentID,
	)

	// Create a new background context instead of using the message context
	// This prevents the event generation from being cancelled when the HTTP request completes
	bgCtx := types.WithWriterPinning(context.Background())

	// Copy tenant ID from original context to background context
	bgCtx = context.WithValue(bgCtx, types.CtxTenantID, eventMsg.TenantID)
	bgCtx = context.WithValue(bgCtx, types.CtxEnvironmentID, eventMsg.EnvironmentID)
	bgCtx = context.WithValue(bgCtx, types.CtxUserID, eventMsg.UserID)

	// Start a goroutine to generate events at a rate of 1 per second
	go s.generateEvents(bgCtx, &eventMsg)

	return nil
}

// generateEvents generates events at a rate of 1 per second
func (s *onboardingService) generateEvents(ctx context.Context, eventMsg *types.OnboardingEventsMessage) {
	eventService := NewEventService(s.EventRepo, s.MeterUsageRepo, s.MeterRepo, s.EventPublisher, s.Logger, s.Config, s.TracingSvc, nil)

	// Calculate total events to generate
	totalEvents := eventMsg.Duration * 5
	numMeters := len(eventMsg.Meters)

	if numMeters == 0 {
		s.Logger.Info(ctx, "no meters found, skipping event generation",
			"customer_id", eventMsg.CustomerID,
			"feature_id", eventMsg.FeatureID,
		)
		return
	}

	// Calculate events per meter using floor division
	baseEventsPerMeter := totalEvents / numMeters
	remainder := totalEvents % numMeters

	// Create a counter for successful events
	successCount := 0
	errorCount := 0

	s.Logger.Info(ctx, "starting event generation",
		"customer_id", eventMsg.CustomerID,
		"feature_id", eventMsg.FeatureID,
		"duration", eventMsg.Duration,
		"total_events", totalEvents,
		"num_meters", numMeters,
		"base_events_per_meter", baseEventsPerMeter,
		"remainder", remainder,
	)

	// Create a ticker to generate events at a rate of 5 per second
	ticker := time.NewTicker(time.Millisecond * 200)
	defer ticker.Stop()

	// Generate events for each meter with proper distribution
	for meterIdx, meter := range eventMsg.Meters {
		// Calculate events for this specific meter
		eventsForThisMeter := baseEventsPerMeter
		if meterIdx < remainder {
			eventsForThisMeter++ // Give +1 extra event to first 'remainder' meters
		}

		s.Logger.Info(ctx, "generating events for meter",
			"meter_index", meterIdx+1,
			"meter_name", meter.EventName,
			"events_to_generate", eventsForThisMeter,
		)

		candidates, ok := onboardingCandidates(meter)
		if !ok {
			s.Logger.Info(ctx, "skipping onboarding meter with no matching values", "meter_id", meter.ID)
			errorCount += eventsForThisMeter
			continue
		}

		// Generate the allocated events for this meter
		for i := 0; i < eventsForThisMeter; i++ {
			select {
			case <-ticker.C:
				// Create event request
				eventReq := s.createEventRequest(eventMsg, &meter, candidates)

				// Ingest the event
				if err := eventService.CreateEvent(ctx, &eventReq); err != nil {
					errorCount++
					s.Logger.Error(ctx, "failed to create event",
						"error", err,
						"customer_id", eventMsg.CustomerID,
						"event_name", meter.EventName,
						"meter_index", meterIdx+1,
						"event_number", i+1,
						"total_events_for_meter", eventsForThisMeter,
					)
					continue
				}

				successCount++
				s.Logger.Info(ctx, "created onboarding event",
					"customer_id", eventMsg.CustomerID,
					"event_name", meter.EventName,
					"event_id", eventReq.EventID,
					"meter_index", meterIdx+1,
					"event_number", i+1,
					"total_events_for_meter", eventsForThisMeter,
				)
			case <-ctx.Done():
				s.Logger.Info(ctx, "context cancelled, stopping event generation",
					"customer_id", eventMsg.CustomerID,
					"feature_id", eventMsg.FeatureID,
					"events_generated", successCount,
					"events_failed", errorCount,
					"total_expected", totalEvents,
					"reason", ctx.Err(),
				)
				return
			}
		}
	}

	s.Logger.Info(ctx, "completed generating onboarding events",
		"customer_id", eventMsg.CustomerID,
		"feature_id", eventMsg.FeatureID,
		"duration", eventMsg.Duration,
		"total_events_expected", totalEvents,
		"events_generated", successCount,
		"events_failed", errorCount,
	)
}

// Prepare candidates once per meter so each generated event satisfies every rule.
func onboardingCandidates(info types.MeterInfo) (map[string][]any, bool) {
	m := meter.Meter{}
	for _, rule := range info.Filters {
		m.Filters = append(m.Filters, meter.Filter(rule))
	}
	excluded := m.ExclusionFilters()
	candidates := make(map[string][]any)
	for key, values := range m.InclusionFilters() {
		for _, value := range values {
			if !lo.Contains(excluded[key], value) {
				candidates[key] = append(candidates[key], value)
			}
		}
		if len(candidates[key]) == 0 {
			return nil, false
		}
	}
	field := info.Aggregation.Field
	if field != "" && len(candidates[field]) == 0 {
		switch info.Aggregation.Type {
		case types.AggregationSum, types.AggregationCountUnique, types.AggregationAvg, types.AggregationMax:
			for n := 1; n <= 100; n++ {
				if !lo.Contains(excluded[field], strconv.Itoa(n)) {
					candidates[field] = append(candidates[field], n)
				}
			}
			if len(candidates[field]) == 0 {
				return nil, false
			}
		}
	}
	return candidates, true
}

func (s *onboardingService) createEventRequest(eventMsg *types.OnboardingEventsMessage, meter *types.MeterInfo, candidates map[string][]any) dto.IngestEventRequest {
	properties := make(map[string]any, len(candidates))
	for key, values := range candidates {
		properties[key] = values[rand.Intn(len(values))] // #nosec G404 -- synthetic demo data, non-security
	}
	return dto.IngestEventRequest{
		EventID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EVENT),
		ExternalCustomerID: eventMsg.CustomerExtID,
		EventName:          meter.EventName,
		Timestamp:          clock.Now(),
		Properties:         properties,
		Source:             "onboarding",
	}
}

// OnboardNewUserWithTenant creates a new tenant, assigns it to the user, and sets up default environments.
// It returns the tenant so the caller can provision self-billing once its transaction commits.
func (s *onboardingService) OnboardNewUserWithTenant(ctx context.Context, req dto.OnboardNewUserWithTenantRequest) (*dto.TenantResponse, error) {
	tenantName := req.TenantName
	if tenantName == "" {
		tenantName = s.Config.Onboarding.DefaultTenantName
	}

	tenantService := NewTenantService(s.ServiceParams)

	resp, err := tenantService.CreateTenant(ctx, dto.CreateTenantRequest{
		Name:           tenantName,
		ID:             req.TenantID,
		Metadata:       req.Metadata,
		BillingDetails: &dto.TenantBillingDetails{Email: req.Email},
	})
	if err != nil {
		return nil, err
	}

	tenantID := resp.ID

	// Create a new user without a tenant ID initially
	newUser := &user.User{
		ID:       req.UserID,
		Email:    req.Email,
		Type:     types.UserTypeUser,
		Roles:    []string{types.RoleSuperAdmin.String()},
		Metadata: req.Metadata,
		BaseModel: types.BaseModel{
			TenantID:  tenantID,
			Status:    types.StatusPublished,
			CreatedBy: req.UserID,
			UpdatedBy: req.UserID,
			CreatedAt: clock.Now(),
			UpdatedAt: clock.Now(),
		},
	}

	if err := s.UserRepo.Create(ctx, newUser); err != nil {
		return nil, err
	}

	// Create default environments (development, production, sandbox)
	envTypes := []types.EnvironmentType{
		types.EnvironmentDevelopment,
	}

	for _, envType := range envTypes {
		env := &environment.Environment{
			ID:   types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ENVIRONMENT),
			Name: envType.DisplayTitle(),
			Type: envType,
			BaseModel: types.BaseModel{
				TenantID:  tenantID,
				Status:    types.StatusPublished,
				CreatedBy: req.UserID,
				UpdatedBy: req.UserID,
				CreatedAt: clock.Now(),
				UpdatedAt: clock.Now(),
			},
		}

		if err := s.EnvironmentRepo.Create(ctx, env); err != nil {
			return nil, err
		}
		StartARRBackfillIfEnabled(types.SetEnvironmentID(types.SetTenantID(ctx, tenantID), env.ID), s.ServiceParams)

		// if envType == types.EnvironmentDevelopment {
		// 	if err := s.SetupSandboxEnvironment(ctx, tenantID, req.UserID, env.ID); err != nil {
		// 		return nil, err
		// 	}
		// }
	}

	// Send Zapier webhook for onboarding (never fails - errors are logged internally)
	_ = s.sendZapierWebhook(ctx, req.Email)

	return resp, nil
}

// SetupSandboxEnvironment sets up the sandbox environment with generic AI-focused features for hackathon participants
func (s *onboardingService) SetupSandboxEnvironment(ctx context.Context, tenantID, userID, envID string) error {
	// Set tenant ID in context
	ctx = context.WithValue(ctx, types.CtxTenantID, tenantID)

	// Set environment ID in context
	ctx = context.WithValue(ctx, types.CtxEnvironmentID, envID)

	// Set user ID in context
	ctx = context.WithValue(ctx, types.CtxUserID, userID)

	// validate if development environment
	env, err := s.EnvironmentRepo.Get(ctx, envID)
	if err != nil {
		return err
	}

	if env.Type != types.EnvironmentDevelopment {
		return ierr.NewError("environment to set up data must be a development environment").
			WithHint("Can only set up data for development environment").
			Mark(ierr.ErrInvalidOperation)
	}

	// create a db transaction
	err = s.DB.WithTx(ctx, func(ctx context.Context) error {
		s.Logger.Info(ctx, "setting up sandbox environment with generic AI pricing model for hackathon",
			"tenant_id", tenantID,
			"user_id", userID,
			"environment_id", envID,
		)

		// Step 1: Create meters
		meters, err := s.createDefaultMeters(ctx)
		if err != nil {
			return err
		}

		// Step 2: Create features using the meters
		features, err := s.createDefaultFeatures(ctx, meters)
		if err != nil {
			return err
		}

		// Step 3: Create plans (Starter, Basic, Pro)
		plans, err := s.createDefaultPlans(ctx, features, meters)
		if err != nil {
			return err
		}

		// Step 4: Create customers
		customers, err := s.createDefaultCustomers(ctx)
		if err != nil {
			return err
		}

		// Step 5: Create subscriptions for the customers and plans
		err = s.createDefaultSubscriptions(ctx, customers, plans)
		if err != nil {
			return err
		}

		s.Logger.Info(ctx, "successfully set up sandbox environment with generic AI pricing model",
			"tenant_id", tenantID,
			"user_id", userID,
			"environment_id", envID,
		)

		return nil
	})

	return err
}

func (s *onboardingService) createDefaultMeters(ctx context.Context) ([]*meter.Meter, error) {
	s.Logger.Info(ctx, "creating AI-focused meters for hackathon environment")

	// Create a meter service instance
	meterService := NewMeterService(s.MeterRepo)

	// Define simple LLM usage meter
	modelFilters := []meter.Filter{
		{
			Key:    "model",
			Values: []string{"gpt-4", "gpt-3.5-turbo", "claude-3", "claude-2", "llama-2", "palm-2"},
		},
	}

	llmUsageMeter := &dto.CreateMeterRequest{
		Name:      "LLM Usage",
		EventName: "llm_usage",
		Aggregation: meter.Aggregation{
			Type:  types.AggregationSum,
			Field: "value",
		},
		Filters: modelFilters,
	}

	// Create meter
	llmUsageResp, err := meterService.CreateMeter(ctx, llmUsageMeter)
	if err != nil {
		return nil, err
	}
	s.Logger.Info(ctx, "created LLM usage meter", "meter_id", llmUsageResp.ID)

	return []*meter.Meter{llmUsageResp}, nil
}

func (s *onboardingService) createDefaultFeatures(ctx context.Context, meters []*meter.Meter) ([]*dto.FeatureResponse, error) {
	s.Logger.Info(ctx, "creating simple LLM usage feature for hackathon environment")

	var llmUsageMeter *meter.Meter
	for _, m := range meters {
		if m.Name == "LLM Usage" {
			llmUsageMeter = m
			break
		}
	}

	// Create a feature service instance
	featureService := NewFeatureService(s.ServiceParams)

	// Define single LLM usage feature
	feature := dto.CreateFeatureRequest{
		Name:        "LLM Usage",
		Description: "LLM API usage and requests",
		Type:        types.FeatureTypeMetered,
		LookupKey:   "llm_usage",
		MeterID:     llmUsageMeter.ID,
	}

	// Create feature
	resp, err := featureService.CreateFeature(ctx, feature)
	if err != nil {
		return nil, err
	}
	s.Logger.Info(ctx, "created feature",
		"feature_id", resp.ID,
		"feature_name", resp.Name,
		"feature_type", resp.Type,
	)

	return []*dto.FeatureResponse{resp}, nil
}

func (s *onboardingService) createDefaultPlans(ctx context.Context, features []*dto.FeatureResponse, meters []*meter.Meter) ([]*dto.CreatePlanResponse, error) {
	s.Logger.Info(ctx, "creating AI-focused plans for hackathon environment")

	// Create a plan service instance with all required dependencies
	planService := NewPlanService(
		s.ServiceParams,
	)

	// Define plans based on AI usage tiers
	plans := []*dto.CreatePlanRequest{
		{
			Name:        "Pro",
			Description: "Professional tier with unlimited AI usage",
			LookupKey:   "pro",
		},
		{
			Name:        "Basic",
			Description: "Basic tier with moderate AI usage limits",
			LookupKey:   "basic",
		},
		{
			Name:        "Starter",
			Description: "Starter tier for getting started with AI",
			LookupKey:   "starter",
		},
	}

	// Create each plan first
	planResponses := make([]*dto.CreatePlanResponse, 0, len(plans))
	for i := range plans {
		resp, err := planService.CreatePlan(ctx, lo.FromPtr(plans[i]))
		if err != nil {
			return nil, err
		}
		s.Logger.Info(ctx, "created plan",
			"plan_id", resp.ID,
			"plan_name", resp.Name,
		)

		planResponses = append(planResponses, resp)
	}

	// Create prices for each plan using the new flow
	priceService := NewPriceService(s.ServiceParams)
	err := s.createDefaultPrices(ctx, planResponses, priceService)
	if err != nil {
		return nil, err
	}

	return planResponses, nil
}

// createDefaultPrices creates prices for plans using the new flow (separate from plan creation)
func (s *onboardingService) createDefaultPrices(ctx context.Context, planResponses []*dto.CreatePlanResponse, priceService PriceService) error {
	s.Logger.Info(ctx, "creating AI-focused prices for hackathon environment")

	// Find plans by name
	var starterPlan, basicPlan, proPlan *dto.CreatePlanResponse
	for _, p := range planResponses {
		switch p.Name {
		case "Starter":
			starterPlan = p
		case "Basic":
			basicPlan = p
		case "Pro":
			proPlan = p
		}
	}

	// Validate that we found all required plans
	if starterPlan == nil || basicPlan == nil || proPlan == nil {
		return ierr.NewError("not all required plans were found").
			WithHint("Not all required plans were found").
			Mark(ierr.ErrValidation)
	}

	// Starter Plan - Free tier
	starterPriceReq := dto.CreatePriceRequest{
		Amount:             lo.ToPtr(decimal.Zero),
		Currency:           "USD",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           starterPlan.ID,
		Type:               types.PRICE_TYPE_FIXED,
		PriceUnitType:      types.PRICE_UNIT_TYPE_FIAT,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		Description:        "Free tier with usage limits",
		// DisplayName will be automatically extracted by getDisplayName helper
	}
	_, err := priceService.CreatePrice(ctx, starterPriceReq)
	if err != nil {
		return ierr.WithError(err).
			WithHint("Failed to create price for Starter plan").
			Mark(ierr.ErrDatabase)
	}

	// Basic Plan - $10/month
	basicPriceReq := dto.CreatePriceRequest{
		Amount:             lo.ToPtr(decimal.NewFromInt(10)),
		Currency:           "USD",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           basicPlan.ID,
		Type:               types.PRICE_TYPE_FIXED,
		PriceUnitType:      types.PRICE_UNIT_TYPE_FIAT,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		Description:        "Basic tier with moderate usage",
		// DisplayName will be automatically extracted by getDisplayName helper
	}
	_, err = priceService.CreatePrice(ctx, basicPriceReq)
	if err != nil {
		return ierr.WithError(err).
			WithHint("Failed to create price for Basic plan").
			Mark(ierr.ErrDatabase)
	}

	// Pro Plan - $50/month
	proPriceReq := dto.CreatePriceRequest{
		Amount:             lo.ToPtr(decimal.NewFromInt(50)),
		Currency:           "USD",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           proPlan.ID,
		Type:               types.PRICE_TYPE_FIXED,
		PriceUnitType:      types.PRICE_UNIT_TYPE_FIAT,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		Description:        "Pro tier with high usage limits",
		// DisplayName will be automatically extracted by getDisplayName helper
	}
	_, err = priceService.CreatePrice(ctx, proPriceReq)
	if err != nil {
		return ierr.WithError(err).
			WithHint("Failed to create price for Pro plan").
			Mark(ierr.ErrDatabase)
	}

	s.Logger.Info(ctx, "created prices for all plans")
	return nil
}

func (s *onboardingService) createDefaultCustomers(ctx context.Context) ([]*dto.CustomerResponse, error) {
	s.Logger.Info(ctx, "creating default customers for Cursor pricing model")

	// Create a customer service instance
	customerService := NewCustomerService(s.ServiceParams)

	// Create a default customer
	customer := dto.CreateCustomerRequest{
		Name:       "Demo User",
		Email:      "demo@example.com",
		ExternalID: "demo_user_123",
	}

	resp, err := customerService.CreateCustomer(ctx, customer)
	if err != nil {
		return nil, err
	}

	s.Logger.Info(ctx, "created customer",
		"customer_id", resp.ID,
		"customer_name", resp.Name,
		"customer_email", resp.Email,
	)

	return []*dto.CustomerResponse{resp}, nil
}

func (s *onboardingService) createDefaultSubscriptions(ctx context.Context, customers []*dto.CustomerResponse, plans []*dto.CreatePlanResponse) error {
	s.Logger.Info(ctx, "creating default subscriptions for Cursor pricing model")
	subscriptionService := NewSubscriptionService(s.ServiceParams)

	// Validate that we have at least one customer
	if len(customers) == 0 {
		return ierr.NewError("no customers found to create subscriptions for").
			WithHint("No customers found to create subscriptions for").
			Mark(ierr.ErrValidation)
	}

	// Find the Pro plan
	var proPlan *dto.CreatePlanResponse
	for _, p := range plans {
		if p.Name == "Pro" {
			proPlan = p
			break
		}
	}

	if proPlan == nil {
		return ierr.NewError("pro plan not found").
			WithHint("Pro plan not found").
			Mark(ierr.ErrValidation)
	}

	// Get the first customer
	customer := customers[0]

	// Create a subscription for the customer
	subscription := dto.CreateSubscriptionRequest{
		CustomerID:         customer.ID,
		PlanID:             proPlan.ID,
		Currency:           "USD",
		StartDate:          lo.ToPtr(clock.Now()),
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
	}

	resp, err := subscriptionService.CreateSubscription(ctx, subscription)
	if err != nil {
		return err
	}

	s.Logger.Info(ctx, "created subscription",
		"subscription_id", resp.ID,
		"subscription_status", resp.Status,
	)

	return nil
}

// ZapierWebhookPayload represents the data sent to Zapier webhook
type ZapierWebhookPayload struct {
	Email string `json:"email"`
}

// sendZapierWebhook sends a webhook event to Zapier for user signup
// This function is fail-safe and will never break the onboarding flow
func (s *onboardingService) sendZapierWebhook(ctx context.Context, email string) error {
	// Get Zapier webhook URL from config
	zapierWebhookURL := s.Config.Email.ZapierWebhookURL

	// Skip if webhook URL is not configured
	if zapierWebhookURL == "" {
		s.Logger.Debug(ctx, "Zapier webhook URL not configured, skipping webhook")
		return nil
	}

	// Build the payload - only send email
	payload := ZapierWebhookPayload{
		Email: email,
	}

	// Marshal payload to JSON
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		s.Logger.Error(ctx, "failed to marshal Zapier webhook payload",
			"error", err,
			"email", email,
		)
		return nil // Don't fail onboarding
	}

	// Create HTTP client with timeout
	httpClient := httpclient.NewDefaultClient()

	// Create request
	req := &httpclient.Request{
		Method: "POST",
		URL:    zapierWebhookURL,
		Headers: map[string]string{
			"Content-Type": "application/json",
		},
		Body: payloadBytes,
	}

	// Send request
	s.Logger.Info(ctx, "sending Zapier webhook",
		"email", email,
	)

	resp, err := httpClient.Send(ctx, req)
	if err != nil {
		s.Logger.Error(ctx, "failed to send Zapier webhook",
			"error", err,
			"email", email,
		)
		return nil // Don't fail onboarding
	}

	// Check response
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		s.Logger.Info(ctx, "Zapier webhook request failed with non-2xx status",
			"status_code", resp.StatusCode,
			"response_body", string(resp.Body),
			"email", email,
		)
		return nil // Don't fail onboarding
	}

	s.Logger.Info(ctx, "successfully sent Zapier webhook",
		"email", email,
		"status_code", resp.StatusCode,
	)

	return nil
}
