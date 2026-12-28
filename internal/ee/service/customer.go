package service

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/activity"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/postgres"
	workflowModels "github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

type CustomerService = interfaces.CustomerService

type customerService struct {
	ServiceParams
}

func NewCustomerService(params ServiceParams) CustomerService {
	return &customerService{
		ServiceParams: params,
	}
}

func (s *customerService) CreateCustomer(ctx context.Context, req dto.CreateCustomerRequest) (*dto.CustomerResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	cust := req.ToCustomer(ctx)

	// Validate address fields
	if err := customer.ValidateAddress(cust); err != nil {
		return nil, ierr.WithError(err).
			WithHint("Invalid address information provided").
			Mark(ierr.ErrValidation)
	}

	if cust.BillingCurrency != nil {
		if err := s.validateBillingCurrency(ctx, cust.ID, cust.BillingCurrency); err != nil {
			return nil, err
		}
	}

	billingEntityService := NewBillingEntityService(s.ServiceParams)
	if err := billingEntityService.WithMode(ctx, func(txCtx context.Context, mode types.BillingEntityMode) error {
		requested := req.BillingEntityID
		// Inbound provider events carry their connection's entity in ctx.
		if requested == nil && mode == types.BillingEntityModeEnabled && types.GetBillingEntityID(txCtx) != "" {
			requested = lo.ToPtr(types.GetBillingEntityID(txCtx))
		}
		billingEntityID, err := billingEntityService.ResolveBillingEntityID(txCtx, mode, requested)
		if err != nil {
			return err
		}
		cust.BillingEntityID = billingEntityID

		if err := s.CustomerRepo.Create(txCtx, cust); err != nil {
			// No need to wrap the error as the repository already returns properly formatted errors
			return err
		}

		taxService := NewTaxService(s.ServiceParams)

		// Link tax rates to customer if provided
		// If no tax rate overrides are provided, link the tenant tax rate to the customer
		if len(req.TaxRateOverrides) > 0 {
			err := taxService.LinkTaxRatesToEntity(txCtx, dto.LinkTaxRateToEntityRequest{
				EntityType:       types.TaxRateEntityTypeCustomer,
				EntityID:         cust.ID,
				TaxRateOverrides: req.TaxRateOverrides,
			})
			if err != nil {
				return err
			}
		}

		// If no tax rate overrides are provided, link the entity's (or, without one, the tenant's) default rates
		if req.TaxRateOverrides == nil {
			filter := types.NewNoLimitTaxAssociationFilter()
			filter.EntityType = types.TaxRateEntityTypeTenant
			filter.EntityID = types.GetTenantID(txCtx)
			if cust.BillingEntityID != nil {
				filter.EntityType = types.TaxRateEntityTypeBillingEntity
				filter.EntityID = *cust.BillingEntityID
			}
			filter.AutoApply = lo.ToPtr(true)
			tenantTaxAssociations, err := taxService.ListTaxAssociations(txCtx, filter)
			if err != nil {
				return err
			}

			err = taxService.LinkTaxRatesToEntity(txCtx, dto.LinkTaxRateToEntityRequest{
				EntityType:              types.TaxRateEntityTypeCustomer,
				EntityID:                cust.ID,
				ExistingTaxAssociations: tenantTaxAssociations.Items,
			})
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}

	// Publish webhook event for customer creation
	s.publishSystemEvent(ctx, types.WebhookEventCustomerCreated, cust.ID)

	// Check if we should skip the customer onboarding workflow
	// This flag is used when a customer is created via a workflow to prevent infinite loops
	if !req.SkipOnboardingWorkflow {
		if err := s.handleCustomerOnboarding(ctx, cust, req.OnboardingWorkflowName); err != nil {
			s.Logger.Error(ctx, "failed to handle customer onboarding workflow", "customer_id", cust.ID, "error", err)
		}
	} else {
		s.Logger.Debug(ctx, "skipping customer onboarding workflow",
			"customer_id", cust.ID,
			"external_id", cust.ExternalID,
			"reason", "skip_onboarding_workflow flag is true")
	}

	return &dto.CustomerResponse{Customer: cust}, nil
}

func (s *customerService) GetCustomer(ctx context.Context, id string) (*dto.CustomerResponse, error) {
	if id == "" {
		return nil, ierr.NewError("customer ID is required").
			WithHint("Customer ID is required").
			Mark(ierr.ErrValidation)
	}

	customer, err := s.CustomerRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	return &dto.CustomerResponse{Customer: customer}, nil
}

func (s *customerService) GetCustomers(ctx context.Context, filter *types.CustomerFilter) (*dto.ListCustomersResponse, error) {
	if filter == nil {
		filter = &types.CustomerFilter{
			QueryFilter: types.NewDefaultQueryFilter(),
		}
	}

	// Validate expand fields
	if err := filter.GetExpand().Validate(types.CustomerExpandConfig); err != nil {
		return nil, err
	}
	if err := NewBillingEntityService(s.ServiceParams).ValidateFilter(ctx, filter.BillingEntityID); err != nil {
		return nil, err
	}

	if err := filter.Validate(); err != nil {
		return nil, ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation)
	}

	customers, err := s.CustomerRepo.List(ctx, filter)
	if err != nil {
		// No need to wrap the error as the repository already returns properly formatted errors
		return nil, err
	}

	total, err := s.CustomerRepo.Count(ctx, filter)
	if err != nil {
		// No need to wrap the error as the repository already returns properly formatted errors
		return nil, err
	}

	response := make([]*dto.CustomerResponse, 0, len(customers))
	for _, c := range customers {
		response = append(response, &dto.CustomerResponse{Customer: c})
	}

	if len(response) == 0 {
		return &dto.ListCustomersResponse{
			Items:      response,
			Pagination: types.NewPaginationResponse(total, filter.GetLimit(), filter.GetOffset()),
		}, nil
	}

	// Expand integration mappings if requested
	var integrationsByCustomerID map[string][]*dto.EntityIntegrationMappingResponse
	if filter.GetExpand().Has(types.ExpandIntegrations) {
		customerIDs := make([]string, 0, len(customers))
		for _, c := range customers {
			customerIDs = append(customerIDs, c.ID)
		}

		entityMappingService := NewEntityIntegrationMappingService(s.ServiceParams)
		mappingFilter := types.NewNoLimitEntityIntegrationMappingFilter()
		mappingFilter.EntityType = types.IntegrationEntityTypeCustomer
		mappingFilter.EntityIDs = customerIDs

		mappings, err := entityMappingService.GetEntityIntegrationMappings(ctx, mappingFilter)
		if err != nil {
			return nil, err
		}

		integrationsByCustomerID = make(map[string][]*dto.EntityIntegrationMappingResponse)
		for _, m := range mappings.Items {
			integrationsByCustomerID[m.EntityID] = append(integrationsByCustomerID[m.EntityID], m)
		}
	}

	for _, resp := range response {
		if filter.GetExpand().Has(types.ExpandIntegrations) {
			resp.Integrations = integrationsByCustomerID[resp.Customer.ID]
		}
	}

	return &dto.ListCustomersResponse{
		Items:      response,
		Pagination: types.NewPaginationResponse(total, filter.GetLimit(), filter.GetOffset()),
	}, nil
}

func (s *customerService) UpdateCustomer(ctx context.Context, id string, req dto.UpdateCustomerRequest) (*dto.CustomerResponse, error) {
	if id == "" {
		return nil, ierr.NewError("customer ID is required").
			WithHint("Customer ID is required").
			Mark(ierr.ErrValidation)
	}

	if err := req.Validate(); err != nil {
		return nil, err
	}

	cust, err := s.CustomerRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	before := *cust

	// Update basic fields
	if req.ExternalID != nil && *req.ExternalID != cust.ExternalID {
		cust.ExternalID = *req.ExternalID
		oldExternalIDs, ok := cust.Metadata["old_external_ids"]
		if !ok {
			oldExternalIDs = ""
		}
		if oldExternalIDs == "" {
			cust.Metadata["old_external_ids"] = cust.ExternalID
		} else {
			cust.Metadata["old_external_ids"] = oldExternalIDs + "," + cust.ExternalID
		}
	}

	if req.Name != nil {
		cust.Name = *req.Name
	}
	if req.Email != nil {
		cust.Email = *req.Email
	}
	if req.Contact != nil {
		cust.Contact = req.Contact
	}
	if req.BillingCurrency != nil {
		normalized := dto.NormalizeBillingCurrency(req.BillingCurrency)
		// Clients that resend the whole customer must not trip the guardrails when nothing changes.
		if lo.FromPtr(normalized) != lo.FromPtr(cust.BillingCurrency) {
			if err := s.validateBillingCurrency(ctx, cust.ID, normalized); err != nil {
				return nil, err
			}
		}
		cust.BillingCurrency = normalized
	}
	if req.ContactPersons != nil {
		cust.ContactPersons = req.ContactPersons
	}
	if req.Settings != nil {
		cust.Settings = dto.MergeSettingsOverride(cust.Settings, req.Settings)
	}

	// Update address fields
	if req.AddressLine1 != nil {
		cust.AddressLine1 = *req.AddressLine1
	}
	if req.AddressLine2 != nil {
		cust.AddressLine2 = *req.AddressLine2
	}
	if req.AddressCity != nil {
		cust.AddressCity = *req.AddressCity
	}
	if req.AddressState != nil {
		cust.AddressState = *req.AddressState
	}
	if req.AddressPostalCode != nil {
		cust.AddressPostalCode = *req.AddressPostalCode
	}
	if req.AddressCountry != nil {
		cust.AddressCountry = *req.AddressCountry
	}
	if req.Timezone != nil {
		// Historical daily buckets use the previous local midnight.
		if s.RollupConfigs != nil && types.LoadTimezone(cust.Timezone).String() != types.LoadTimezone(*req.Timezone).String() {
			if err := requireRollupRepair(ctx, s.RollupConfigs); err != nil {
				return nil, err
			}
		}
		cust.Timezone = *req.Timezone
	}
	if req.TaxTreatment != nil {
		cust.TaxTreatment = *req.TaxTreatment
	}

	// Update metadata if provided
	if req.Metadata != nil {
		cust.Metadata = req.Metadata
	}

	// Validate address fields after update
	if err := customer.ValidateAddress(cust); err != nil {
		return nil, ierr.WithError(err).
			WithHint("Invalid address information provided").
			Mark(ierr.ErrValidation)
	}

	if err := s.CustomerRepo.Update(ctx, cust); err != nil {
		// No need to wrap the error as the repository already returns properly formatted errors
		return nil, err
	}

	s.publishSystemEvent(ctx, types.WebhookEventCustomerUpdated, cust.ID)

	syncCtx, err := NewBillingEntityService(s.ServiceParams).ScopeToCustomer(ctx, cust.ID)
	if err != nil {
		s.Logger.Error(ctx, "failed to resolve billing entity, customer update not pushed to integrations",
			"error", err,
			"customer_id", cust.ID)
		return &dto.CustomerResponse{Customer: cust}, nil
	}

	// TODO: Move these async via Temporal
	s.syncCustomerUpdateToZoho(syncCtx, cust)
	s.syncCustomerUpdateToStripe(syncCtx, &before, cust)
	s.syncCustomerUpdateToRazorpay(syncCtx, cust)

	return &dto.CustomerResponse{Customer: cust}, nil
}

// syncCustomerUpdateToRazorpay pushes the updated customer to its Razorpay customer. A Razorpay failure
// never fails the update; the next registration link reports a mismatch.
func (s *customerService) syncCustomerUpdateToRazorpay(ctx context.Context, cust *customer.Customer) {
	if cust.Metadata["razorpay_customer_id"] == "" || s.IntegrationFactory == nil {
		return
	}

	razorpayIntegration, err := s.IntegrationFactory.GetRazorpayIntegration(ctx)
	if err != nil {
		s.Logger.Info(ctx, "razorpay integration unavailable, customer update not pushed to Razorpay", "customer_id", cust.ID, "error", err)
		return
	}
	if err := razorpayIntegration.CustomerSvc.UpdateCustomerInRazorpay(ctx, cust); err != nil {
		s.Logger.Error(ctx, "failed to push customer update to Razorpay", "error", err, "customer_id", cust.ID)
	}
}

// syncCustomerUpdateToStripe runs in the request rather than async: a checkout taxed against the
// Stripe customer can follow immediately. A Stripe failure never fails the update.
func (s *customerService) syncCustomerUpdateToStripe(ctx context.Context, before, after *customer.Customer) {
	if !stripeFieldsChanged(before, after) || s.IntegrationFactory == nil || s.ConnectionRepo == nil {
		return
	}

	conn, err := s.ConnectionRepo.GetByProvider(ctx, types.SecretProviderStripe)
	if ierr.IsNotFound(err) {
		return
	}
	if err != nil {
		s.Logger.Error(ctx, "failed to read the Stripe connection, customer update not pushed to Stripe",
			"error", err,
			"customer_id", after.ID)
		return
	}
	if conn == nil || !conn.IsCustomerOutboundEnabled() {
		return
	}

	stripeIntegration, err := s.IntegrationFactory.GetStripeIntegration(ctx)
	if err != nil {
		s.Logger.Error(ctx, "failed to load the Stripe integration, customer update not pushed to Stripe",
			"error", err,
			"customer_id", after.ID)
		return
	}

	if err := stripeIntegration.CustomerSvc.UpdateCustomerInStripe(ctx, after, s); err != nil {
		s.Logger.Error(ctx, "failed to push customer update to Stripe",
			"error", err,
			"customer_id", after.ID)
	}
}

// stripeFieldsChanged reports whether anything the Stripe customer mirrors was changed.
func stripeFieldsChanged(before, after *customer.Customer) bool {
	return before.Name != after.Name ||
		before.Email != after.Email ||
		before.AddressLine1 != after.AddressLine1 ||
		before.AddressLine2 != after.AddressLine2 ||
		before.AddressCity != after.AddressCity ||
		before.AddressState != after.AddressState ||
		before.AddressPostalCode != after.AddressPostalCode ||
		before.AddressCountry != after.AddressCountry
}

func (s *customerService) syncCustomerUpdateToZoho(ctx context.Context, cust *customer.Customer) {
	if s.IntegrationFactory == nil || s.ConnectionRepo == nil {
		return
	}

	conn, err := s.ConnectionRepo.GetByProvider(ctx, types.SecretProviderZohoBooks)
	if err != nil || conn == nil {
		return
	}

	integ, err := s.IntegrationFactory.GetZohoBooksIntegration(ctx)
	if err != nil || integ == nil || integ.CustomerSvc == nil {
		return
	}

	if err := integ.CustomerSvc.SyncCustomerUpdate(ctx, cust); err != nil {
		s.Logger.Error(ctx, "failed to sync customer update to Zoho Books",
			"customer_id", cust.ID,
			"error", err)
	}
}

func (s *customerService) DeleteCustomer(ctx context.Context, id string) error {
	if id == "" {
		return ierr.NewError("customer ID is required").
			WithHint("Customer ID is required").
			Mark(ierr.ErrValidation)
	}

	customer, err := s.CustomerRepo.Get(ctx, id)
	if err != nil {
		return err
	}

	if customer.Status != types.StatusPublished {
		return ierr.NewError("customer is not published").
			WithHint("Customer does not exist").
			Mark(ierr.ErrNotFound)
	}

	subscriptionFilter := types.NewSubscriptionFilter()
	subscriptionFilter.CustomerID = id
	subscriptionFilter.SubscriptionStatusNotIn = []types.SubscriptionStatus{types.SubscriptionStatusCancelled}
	subscriptionFilter.Limit = lo.ToPtr(1)
	subscriptions, err := s.SubRepo.List(ctx, subscriptionFilter)
	if err != nil {
		return err
	}

	if len(subscriptions) > 0 {
		return ierr.NewError("customer cannot be deleted due to active subscriptions").
			WithHint("Please cancel all subscriptions before deleting the customer").
			Mark(ierr.ErrInvalidOperation)
	}

	wallets, err := s.WalletRepo.GetWalletsByCustomerID(ctx, id)
	if err != nil {
		return err
	}

	if len(wallets) > 0 {
		return ierr.NewError("customer cannot be deleted due to associated wallets").
			WithHint("Customer cannot be deleted due to associated wallets").
			Mark(ierr.ErrInvalidOperation)
	}

	if err := s.CustomerRepo.Delete(ctx, customer); err != nil {
		return err
	}

	s.publishSystemEvent(ctx, types.WebhookEventCustomerDeleted, id)
	return nil
}

func (s *customerService) GetCustomerByLookupKey(ctx context.Context, lookupKey string) (*dto.CustomerResponse, error) {
	if lookupKey == "" {
		return nil, ierr.NewError("lookup key is required").
			WithHint("Lookup key is required").
			Mark(ierr.ErrValidation)
	}

	customer, err := s.CustomerRepo.GetByLookupKey(ctx, lookupKey)
	if err != nil {
		return nil, err
	}

	return &dto.CustomerResponse{Customer: customer}, nil
}

func (s *customerService) publishSystemEvent(ctx context.Context, eventName types.WebhookEventName, customerID string) {
	webhookPayload, err := json.Marshal(webhookDto.InternalCustomerEvent{
		CustomerID: customerID,
		TenantID:   types.GetTenantID(ctx),
	})

	if err != nil {
		s.Logger.Error(ctx, "failed to marshal webhook payload", "error", err)
		return
	}

	webhookEvent := &types.WebhookEvent{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SYSTEM_EVENT),
		EventName:     eventName,
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		UserID:        types.GetUserID(ctx),
		Timestamp:     clock.Now(),
		Payload:       json.RawMessage(webhookPayload),
		EntityType:    types.SystemEntityTypeCustomer,
		EntityID:      customerID,
	}
	if err := s.WebhookPublisher.PublishWebhook(ctx, webhookEvent); err != nil {
		s.Logger.Error(ctx, "failed to publish webhook event", "event_name", webhookEvent.EventName, "error", err)
	}
}

// GetUpcomingCreditGrantApplications retrieves upcoming credit grant applications for all subscriptions of a customer
// This method gets all subscriptions for the customer and then fetches upcoming credit grant applications across all of them
func (s *customerService) GetUpcomingCreditGrantApplications(ctx context.Context, customerID string) (*dto.ListCreditGrantApplicationsResponse, error) {
	// Validate customer exists
	_, err := s.CustomerRepo.Get(ctx, customerID)
	if err != nil {
		return nil, err
	}

	// Get all subscriptions for this customer
	subscriptionService := NewSubscriptionService(s.ServiceParams)
	subscriptions, err := subscriptionService.ListByCustomerID(ctx, customerID)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to get subscriptions for customer").
			WithReportableDetails(map[string]interface{}{
				"customer_id": customerID,
			}).
			Mark(ierr.ErrDatabase)
	}

	// Extract subscription IDs
	subscriptionIDs := make([]string, 0, len(subscriptions))
	for _, sub := range subscriptions {
		if sub != nil && sub.ID != "" {
			subscriptionIDs = append(subscriptionIDs, sub.ID)
		}
	}

	// If no subscriptions found, return empty response
	if len(subscriptionIDs) == 0 {
		return &dto.ListCreditGrantApplicationsResponse{
			Items: []*dto.CreditGrantApplicationResponse{},
			Pagination: types.PaginationResponse{
				Total:  0,
				Limit:  0,
				Offset: 0,
			},
		}, nil
	}

	// Get upcoming credit grant applications for all subscriptions
	req := &dto.GetUpcomingCreditGrantApplicationsRequest{
		SubscriptionIDs: subscriptionIDs,
	}

	return subscriptionService.GetUpcomingCreditGrantApplications(ctx, req)
}

func (s *customerService) handleCustomerOnboarding(ctx context.Context, customer *customer.Customer, onboardingWorkflowName string) error {
	s.Logger.Info(ctx, "handling customer onboarding",
		"customer_id", customer.ID,
		"onboarding_workflow_name", onboardingWorkflowName)

	// Get customer onboarding workflow config
	settingsService := &settingsService{
		ServiceParams: s.ServiceParams,
	}
	workflowConfig, err := GetSetting[*workflowModels.WorkflowConfig](settingsService, ctx, types.SettingKeyCustomerOnboarding)
	if err != nil {
		return err
	}

	if workflowConfig == nil {
		s.Logger.Info(ctx, "workflow config is nil, skipping customer onboarding", "customer_id", customer.ID)
		return nil
	}

	selectedActions, found := workflowConfig.ResolveOnboardingActions(onboardingWorkflowName)
	if onboardingWorkflowName != "" && !found {
		err := ierr.NewError("onboarding workflow name not found in custom_workflows").
			Mark(ierr.ErrNotFound)
		s.Logger.Error(ctx, err.Error(),
			"error", err,
			"customer_id", customer.ID,
			"onboarding_workflow_name", onboardingWorkflowName)
	}

	// If there are no actions to run, return
	if len(selectedActions) == 0 {
		s.Logger.Info(ctx, "no actions found for customer onboarding",
			"customer_id", customer.ID,
			"onboarding_workflow_name", onboardingWorkflowName)
		return nil
	}

	// Copy necessary context values
	tenantID := types.GetTenantID(ctx)
	envID := types.GetEnvironmentID(ctx)
	userID := types.GetUserID(ctx)

	s.Logger.Info(ctx, "executing customer onboarding workflow",
		"customer_id", customer.ID,
		"tenant_id", tenantID,
		"environment_id", envID,
		"user_id", userID,
		"onboarding_workflow_name", onboardingWorkflowName,
		"using_custom_workflow", onboardingWorkflowName != "" && found,
		"action_count", len(selectedActions))

	// Resolve selected actions into the workflow input; Temporal still runs WorkflowConfig.Actions
	updatedConfig := *workflowConfig
	updatedConfig.Actions = selectedActions

	input := &workflowModels.CustomerOnboardingWorkflowInput{
		CustomerID:         customer.ID,
		ExternalCustomerID: customer.ExternalID,
		TenantID:           tenantID,
		EnvironmentID:      envID,
		UserID:             userID,
		WorkflowConfig:     updatedConfig,
	}

	// Validate input
	if err := input.Validate(); err != nil {
		s.Logger.Error(ctx, "invalid workflow input for customer onboarding",
			"error", err,
			"customer_id", customer.ID)
		return ierr.WithError(err).
			WithHint("Invalid workflow input for customer onboarding").
			WithReportableDetails(map[string]interface{}{
				"customer_id": customer.ID,
			}).
			Mark(ierr.ErrValidation)
	}

	// Get global temporal service
	temporalSvc := temporalservice.GetGlobalTemporalService()
	if temporalSvc == nil {
		return ierr.NewError("temporal service not available").
			WithHint("Customer onboarding workflow requires Temporal service").
			WithReportableDetails(map[string]interface{}{
				"customer_id": customer.ID,
			}).
			Mark(ierr.ErrInternal)
	}

	// Execute workflow via Temporal
	workflowRun, err := temporalSvc.ExecuteWorkflow(
		ctx,
		types.TemporalCustomerOnboardingWorkflow,
		input,
	)
	if err != nil {
		s.Logger.Error(ctx, "failed to start customer onboarding workflow",
			"error", err,
			"customer_id", customer.ID)
		return ierr.WithError(err).
			WithHint("Failed to start customer onboarding workflow").
			WithReportableDetails(map[string]interface{}{
				"customer_id": customer.ID,
			}).
			Mark(ierr.ErrInternal)
	}

	s.Logger.Info(ctx, "customer onboarding workflow started successfully",
		"customer_id", customer.ID,
		"workflow_id", workflowRun.GetID(),
		"run_id", workflowRun.GetRunID())

	return nil
}

const savedPaymentMethodsWarning = "Payment methods saved with the previous billing entity's payment provider are not carried over; add a payment method under the new entity before the next automatic charge."

// gatewayCustomerIDMetadataKeys are the provider customer ids cached on the customer. They
// belong to the old entity's connections, so the new entity's sync must resolve or create its own.
var gatewayCustomerIDMetadataKeys = []string{
	"stripe_customer_id",
	"razorpay_customer_id",
	"chargebee_customer_id",
	"nomod_customer_id",
	"quickbooks_customer_id",
}

// ChangeBillingEntity corrects the billing entity of a customer. Its grouped-invoicing children
// and every draft invoice move with it so they finalize under the new entity; finalized, voided
// and skipped invoices keep the entity, snapshot and number they were issued with.
func (s *customerService) ChangeBillingEntity(ctx context.Context, id string, req dto.ChangeCustomerBillingEntityRequest) (*dto.ChangeCustomerBillingEntityResponse, error) {
	if id == "" {
		return nil, ierr.NewError("customer ID is required").
			WithHint("Customer ID is required").
			Mark(ierr.ErrValidation)
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}

	beService := NewBillingEntityService(s.ServiceParams)
	if err := beService.RequireEnabled(ctx); err != nil {
		return nil, err
	}

	resp := &dto.ChangeCustomerBillingEntityResponse{
		ToBillingEntityID: req.BillingEntityID,
		ChildCustomerIDs:  []string{},
		Warnings:          []string{},
	}
	var moved []*customer.Customer
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.DB.LockWithWait(txCtx, postgres.LockRequest{Key: customerBillingEntityLockKey(txCtx, id)}); err != nil {
			return err
		}

		cust, err := s.CustomerRepo.Get(txCtx, id)
		if err != nil {
			return err
		}
		if cust.Status != types.StatusPublished {
			return ierr.NewErrorf("customer %s is not active", id).
				WithHint("Only active customers can change billing entity").
				WithReportableDetails(map[string]any{"customer_id": id, "status": cust.Status}).
				Mark(ierr.ErrValidation)
		}

		target, err := beService.EntityInEnvironment(txCtx, req.BillingEntityID)
		if err != nil {
			return err
		}
		current, err := beService.EffectiveEntity(txCtx, cust)
		if err != nil {
			return err
		}
		resp.Customer = &dto.CustomerResponse{Customer: cust}
		if current != nil {
			resp.FromBillingEntityID = current.ID
		}
		if current != nil && current.ID == target.ID {
			return nil
		}

		group, err := s.billingGroupToMove(txCtx, beService, cust, target.ID)
		if err != nil {
			return err
		}
		for _, member := range group[1:] {
			if err := s.DB.LockWithWait(txCtx, postgres.LockRequest{Key: customerBillingEntityLockKey(txCtx, member.ID)}); err != nil {
				return err
			}
		}
		for _, member := range group {
			if err := s.requireNoActiveCheckout(txCtx, member.ID); err != nil {
				return err
			}
		}

		for _, member := range group {
			count, err := s.moveDraftInvoices(txCtx, member.ID, target.ID)
			if err != nil {
				return err
			}
			resp.MovedDraftInvoiceCount += count

			updated := customer.NewCustomerBuilder(member).
				WithBillingEntityID(lo.ToPtr(target.ID)).
				WithoutMetadataKeys(gatewayCustomerIDMetadataKeys...).
				Build()
			moved = append(moved, updated)
			writeCtx := activity.WithAction(txCtx, updated.ID, activity.CustomerBillingEntityChanged)
			if err := s.CustomerRepo.UpdateBillingEntity(writeCtx, updated); err != nil {
				return err
			}
			if req.ReassignTaxRates {
				if err := s.reassignTaxRates(txCtx, updated.ID, target.ID); err != nil {
					return err
				}
			}
		}

		resp.Changed = true
		resp.Customer = &dto.CustomerResponse{Customer: moved[0]}
		resp.ChildCustomerIDs = lo.Map(moved[1:], func(c *customer.Customer, _ int) string { return c.ID })
		resp.Warnings = append(resp.Warnings, savedPaymentMethodsWarning)
		return nil
	})
	if err != nil {
		return nil, err
	}

	syncService := NewIntegrationSyncService(s.ServiceParams)
	for _, member := range moved {
		s.Logger.Info(ctx, "customer billing entity changed",
			"customer_id", member.ID,
			"moved_with_customer_id", lo.Ternary(member.ID == id, "", id),
			"from_billing_entity_id", resp.FromBillingEntityID,
			"to_billing_entity_id", resp.ToBillingEntityID)
		s.publishSystemEvent(ctx, types.WebhookEventCustomerUpdated, member.ID)
		// Providers that do not create the customer on first invoice or payment need it pushed
		// to the new entity's connections now.
		if err := syncService.SyncCustomer(ctx, member.ID); err != nil {
			s.Logger.Error(ctx, "failed to sync customer to the new billing entity's connections",
				"customer_id", member.ID,
				"billing_entity_id", resp.ToBillingEntityID,
				"error", err)
		}
	}

	return resp, nil
}

func customerBillingEntityLockKey(ctx context.Context, customerID string) string {
	return fmt.Sprintf("customer_billing_entity:%s:%s:%s", types.GetTenantID(ctx), types.GetEnvironmentID(ctx), customerID)
}

// billingGroupToMove returns the customer followed by every grouped-invoicing child (direct or
// nested) not yet in the target entity, keeping the invariant that customers billed together
// share one billing entity. It rejects a customer billed through a parent outside the target,
// and a child that is also billed through another parent that would stay behind.
func (s *customerService) billingGroupToMove(ctx context.Context, beService BillingEntityService, root *customer.Customer, targetEntityID string) ([]*customer.Customer, error) {
	inTarget := func(customerID string) (bool, error) {
		c, err := s.CustomerRepo.Get(ctx, customerID)
		if err != nil {
			return false, err
		}
		entity, err := beService.EffectiveEntity(ctx, c)
		if err != nil {
			return false, err
		}
		return entity != nil && entity.ID == targetEntityID, nil
	}

	rootParents, err := s.billingParents(ctx, root.ID)
	if err != nil {
		return nil, err
	}
	parentsElsewhere := make([]string, 0)
	for _, parentID := range rootParents {
		ok, err := inTarget(parentID)
		if err != nil {
			return nil, err
		}
		if !ok {
			parentsElsewhere = append(parentsElsewhere, parentID)
		}
	}
	if len(parentsElsewhere) > 0 {
		return nil, ierr.NewErrorf("customer %s is billed through parent customers in another billing entity", root.ID).
			WithHintf("Customer is billed through %s; change the parent customer's billing entity instead", strings.Join(parentsElsewhere, ", ")).
			WithReportableDetails(map[string]any{"customer_id": root.ID, "parent_customer_ids": parentsElsewhere}).
			Mark(ierr.ErrValidation)
	}

	group := []*customer.Customer{root}
	seen := map[string]bool{root.ID: true}
	for queue := []string{root.ID}; len(queue) > 0; queue = queue[1:] {
		children, err := s.billingChildren(ctx, queue[0])
		if err != nil {
			return nil, err
		}
		for _, childID := range children {
			if seen[childID] {
				continue
			}
			seen[childID] = true
			ok, err := inTarget(childID)
			if err != nil {
				return nil, err
			}
			if ok {
				continue
			}
			child, err := s.CustomerRepo.Get(ctx, childID)
			if err != nil {
				return nil, err
			}
			group = append(group, child)
			queue = append(queue, childID)
		}
	}

	moving := lo.SliceToMap(group, func(c *customer.Customer) (string, bool) { return c.ID, true })
	conflicts := make([]string, 0)
	for _, member := range group[1:] {
		parents, err := s.billingParents(ctx, member.ID)
		if err != nil {
			return nil, err
		}
		for _, parentID := range parents {
			if moving[parentID] {
				continue
			}
			ok, err := inTarget(parentID)
			if err != nil {
				return nil, err
			}
			if !ok {
				conflicts = append(conflicts, fmt.Sprintf("%s (also billed through %s)", member.ID, parentID))
			}
		}
	}
	if len(conflicts) > 0 {
		sort.Strings(conflicts)
		return nil, ierr.NewErrorf("customer %s has children also billed through parents in another billing entity", root.ID).
			WithHintf("Moving these children would split their other billing group: %s. Unlink them or move those parents first", strings.Join(conflicts, ", ")).
			WithReportableDetails(map[string]any{"customer_id": root.ID, "conflicts": conflicts}).
			Mark(ierr.ErrValidation)
	}
	return group, nil
}

// billingParents returns the other customers that bill this customer's live subscriptions,
// through invoicing_customer_id or a grouped-invoicing parent subscription. Inherited
// subscriptions are not invoiced to the child, so they do not tie the two entities together.
func (s *customerService) billingParents(ctx context.Context, customerID string) ([]string, error) {
	owned, err := s.SubRepo.ListAll(ctx, &types.SubscriptionFilter{
		QueryFilter:        types.NewNoLimitQueryFilter(),
		CustomerID:         customerID,
		SubscriptionStatus: lo.Without(types.AllSubscriptionStatuses(), types.SubscriptionStatusCancelled),
	})
	if err != nil {
		return nil, err
	}

	parentIDs := make([]string, 0)
	parentSubIDs := make([]string, 0)
	for _, sub := range owned {
		if sub.SubscriptionType == types.SubscriptionTypeInherited {
			continue
		}
		if other := lo.FromPtr(sub.InvoicingCustomerID); other != "" {
			parentIDs = append(parentIDs, other)
		}
		if parentSub := lo.FromPtr(sub.ParentSubscriptionID); parentSub != "" {
			parentSubIDs = append(parentSubIDs, parentSub)
		}
	}
	if len(parentSubIDs) > 0 {
		parents, err := s.SubRepo.ListAll(ctx, &types.SubscriptionFilter{
			QueryFilter:        types.NewNoLimitQueryFilter(),
			SubscriptionIDs:    lo.Uniq(parentSubIDs),
			SubscriptionStatus: lo.Without(types.AllSubscriptionStatuses(), types.SubscriptionStatusCancelled),
		})
		if err != nil {
			return nil, err
		}
		parentIDs = append(parentIDs, lo.Map(parents, func(sub *subscription.Subscription, _ int) string { return sub.CustomerID })...)
	}
	return lo.Without(lo.Uniq(parentIDs), customerID), nil
}

// billingChildren returns the other customers whose live subscriptions this customer bills,
// through invoicing_customer_id or a grouped-invoicing parent subscription.
func (s *customerService) billingChildren(ctx context.Context, customerID string) ([]string, error) {
	invoiced, err := s.SubRepo.ListAll(ctx, &types.SubscriptionFilter{
		QueryFilter:          types.NewNoLimitQueryFilter(),
		InvoicingCustomerIDs: []string{customerID},
		SubscriptionStatus:   lo.Without(types.AllSubscriptionStatuses(), types.SubscriptionStatusCancelled),
	})
	if err != nil {
		return nil, err
	}
	owned, err := s.SubRepo.ListAll(ctx, &types.SubscriptionFilter{
		QueryFilter:        types.NewNoLimitQueryFilter(),
		CustomerID:         customerID,
		SubscriptionStatus: lo.Without(types.AllSubscriptionStatuses(), types.SubscriptionStatusCancelled),
	})
	if err != nil {
		return nil, err
	}
	grouped := make([]*subscription.Subscription, 0)
	if len(owned) > 0 {
		grouped, err = s.SubRepo.ListAll(ctx, &types.SubscriptionFilter{
			QueryFilter:           types.NewNoLimitQueryFilter(),
			ParentSubscriptionIDs: lo.Map(owned, func(sub *subscription.Subscription, _ int) string { return sub.ID }),
			SubscriptionStatus:    lo.Without(types.AllSubscriptionStatuses(), types.SubscriptionStatusCancelled),
		})
		if err != nil {
			return nil, err
		}
	}
	billed := lo.Reject(append(invoiced, grouped...), func(sub *subscription.Subscription, _ int) bool {
		return sub.SubscriptionType == types.SubscriptionTypeInherited
	})
	childIDs := lo.Map(billed, func(sub *subscription.Subscription, _ int) string { return sub.CustomerID })
	return lo.Without(lo.Uniq(childIDs), customerID), nil
}

// requireNoActiveCheckout blocks the move while a checkout is open: it is paid through the old
// entity's gateway and completes against invoices that would otherwise switch entity mid-flight.
func (s *customerService) requireNoActiveCheckout(ctx context.Context, customerID string) error {
	count, err := s.CheckoutSessionRepo.Count(ctx, &types.CheckoutSessionFilter{
		QueryFilter:      types.NewNoLimitQueryFilter(),
		CustomerIDs:      []string{customerID},
		CheckoutStatuses: types.ActiveCheckoutStatuses(),
	})
	if err != nil {
		return err
	}
	if count > 0 {
		return ierr.NewErrorf("customer %s has an open checkout session", customerID).
			WithHint("Wait for the customer's open checkout sessions to complete or expire, then change the billing entity").
			WithReportableDetails(map[string]any{"customer_id": customerID, "open_checkout_sessions": count}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// moveDraftInvoices re-points drafts that have not been numbered or snapshotted yet; each is
// locked and re-checked so a concurrent finalize keeps the entity it numbered under.
func (s *customerService) moveDraftInvoices(ctx context.Context, customerID, targetEntityID string) (int, error) {
	filter := types.NewNoLimitInvoiceFilter()
	filter.CustomerID = customerID
	filter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusDraft}
	drafts, err := s.InvoiceRepo.List(ctx, filter)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, d := range drafts {
		inv, err := s.InvoiceRepo.GetForUpdate(ctx, d.ID)
		if err != nil {
			return 0, err
		}
		if inv.InvoiceStatus != types.InvoiceStatusDraft || inv.BillingEntity != nil || lo.FromPtr(inv.InvoiceNumber) != "" {
			continue
		}
		if lo.FromPtr(inv.BillingEntityID) == targetEntityID {
			continue
		}
		count++
		moved := invoice.NewInvoiceBuilder(inv).WithBillingEntityID(lo.ToPtr(targetEntityID)).Build()
		if err := s.InvoiceRepo.Update(ctx, moved); err != nil {
			return 0, err
		}
	}
	return count, nil
}

func (s *customerService) reassignTaxRates(ctx context.Context, customerID, targetEntityID string) error {
	taxService := NewTaxService(s.ServiceParams)

	existingFilter := types.NewNoLimitTaxAssociationFilter()
	existingFilter.EntityType = types.TaxRateEntityTypeCustomer
	existingFilter.EntityID = customerID
	existing, err := taxService.ListTaxAssociations(ctx, existingFilter)
	if err != nil {
		return err
	}
	for _, assoc := range existing.Items {
		if err := taxService.DeleteTaxAssociation(ctx, assoc.ID); err != nil {
			return err
		}
	}

	defaultsFilter := types.NewNoLimitTaxAssociationFilter()
	defaultsFilter.EntityType = types.TaxRateEntityTypeBillingEntity
	defaultsFilter.EntityID = targetEntityID
	defaultsFilter.AutoApply = lo.ToPtr(true)
	defaults, err := taxService.ListTaxAssociations(ctx, defaultsFilter)
	if err != nil {
		return err
	}
	return taxService.LinkTaxRatesToEntity(ctx, dto.LinkTaxRateToEntityRequest{
		EntityType:              types.TaxRateEntityTypeCustomer,
		EntityID:                customerID,
		ExistingTaxAssociations: defaults.Items,
	})
}
