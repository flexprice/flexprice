package stripe

import (
	"context"
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"
	"github.com/stripe/stripe-go/v82"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
)

const (
	stripeCustomerIDMetadataKey = "stripe_customer_id"

	// customerSyncLockTTL bounds the lock held while creating a Stripe customer.
	customerSyncLockTTL = 30 * time.Second
	// While another caller holds the lock we retry taking it rather than creating a second
	// Stripe customer. Giving up falls back to the Stripe idempotency key.
	customerSyncLockRetryInterval = 250 * time.Millisecond
	customerSyncLockAttempts      = 6
)

// CustomerService handles Stripe customer operations
type CustomerService struct {
	client                       *Client
	customerRepo                 customer.Repository
	entityIntegrationMappingRepo entityintegrationmapping.Repository
	locker                       cache.Locker
	logger                       *logger.Logger
}

// NewCustomerService creates a new Stripe customer service. A nil locker disables
// serialization of first-time customer sync.
func NewCustomerService(
	client *Client,
	customerRepo customer.Repository,
	entityIntegrationMappingRepo entityintegrationmapping.Repository,
	locker cache.Locker,
	logger *logger.Logger,
) *CustomerService {
	return &CustomerService{
		client:                       client,
		customerRepo:                 customerRepo,
		entityIntegrationMappingRepo: entityIntegrationMappingRepo,
		locker:                       locker,
		logger:                       logger,
	}
}

// EnsureCustomerSyncedToStripe checks if customer is synced to Stripe and syncs if needed
func (s *CustomerService) EnsureCustomerSyncedToStripe(ctx context.Context, customerID string, customerService interfaces.CustomerService) (*dto.CustomerResponse, error) {
	ourCustomerResp, err := customerService.GetCustomer(ctx, customerID)
	if err != nil {
		return nil, err
	}
	if synced := s.existingStripeLink(ctx, ourCustomerResp, customerService); synced != nil {
		return synced, nil
	}

	if lock := s.acquireCustomerSyncLock(ctx, customerID); lock != nil {
		defer func() {
			if releaseErr := lock.Release(ctx); releaseErr != nil {
				s.logger.Error(ctx, "failed to release stripe customer sync lock",
					"error", releaseErr,
					"customer_id", customerID)
			}
		}()

		if refreshed, refreshErr := customerService.GetCustomer(ctx, customerID); refreshErr == nil &&
			refreshed != nil && refreshed.Customer != nil {
			if stripeID := refreshed.Customer.Metadata[stripeCustomerIDMetadataKey]; stripeID != "" {
				s.logger.Info(ctx, "customer was synced to Stripe by a concurrent caller",
					"customer_id", customerID,
					"stripe_customer_id", stripeID)
				return refreshed, nil
			}
		}
	}

	s.logger.Info(ctx, "customer not synced to Stripe, creating in Stripe",
		"customer_id", customerID)
	updatedCustomerResp, err := s.CreateCustomerInStripe(ctx, ourCustomerResp.Customer, customerService)
	if err != nil {
		return nil, err
	}

	return updatedCustomerResp, nil
}

// GetStripeCustomerID resolves the Stripe customer without creating one; ErrNotFound if
// the customer was never synced.
func (s *CustomerService) GetStripeCustomerID(ctx context.Context, customerID string, customerService interfaces.CustomerService) (string, error) {
	if s == nil || customerService == nil {
		return "", ierr.NewError("stripe customer service is not configured").
			Mark(ierr.ErrInternal)
	}

	ourCustomerResp, err := customerService.GetCustomer(ctx, customerID)
	if err != nil {
		return "", err
	}
	if ourCustomerResp == nil || ourCustomerResp.Customer == nil {
		return "", ierr.NewError("customer not found").
			WithReportableDetails(map[string]interface{}{"customer_id": customerID}).
			Mark(ierr.ErrNotFound)
	}

	if linked := s.existingStripeLink(ctx, ourCustomerResp, customerService); linked != nil && linked.Customer != nil {
		if stripeID := linked.Customer.Metadata[stripeCustomerIDMetadataKey]; stripeID != "" {
			return stripeID, nil
		}
	}

	return "", ierr.NewError("customer not synced to Stripe").
		WithHint("Please sync customer to Stripe first").
		WithReportableDetails(map[string]interface{}{
			"flexprice_customer_id": customerID,
		}).
		Mark(ierr.ErrNotFound)
}

// RetrieveStripeCustomer fetches the Stripe customer, or ErrNotFound if never synced.
func (s *CustomerService) RetrieveStripeCustomer(ctx context.Context, customerID string, customerService interfaces.CustomerService) (*stripe.Customer, error) {
	if s == nil || s.client == nil {
		return nil, ierr.NewError("stripe client is not configured").
			Mark(ierr.ErrInternal)
	}

	stripeCustomerID, err := s.GetStripeCustomerID(ctx, customerID, customerService)
	if err != nil {
		return nil, err
	}

	stripeClient, _, err := s.client.GetStripeClient(ctx)
	if err != nil {
		return nil, err
	}

	return stripeClient.V1Customers.Retrieve(ctx, stripeCustomerID, nil)
}

func (s *CustomerService) HasDefaultPaymentMethod(ctx context.Context, customerID string, customerService interfaces.CustomerService) (bool, error) {
	customer, err := s.RetrieveStripeCustomer(ctx, customerID, customerService)
	if err != nil {
		return false, err
	}
	return defaultPaymentMethodID(customer) != "", nil
}

// existingStripeLink returns the customer when it is already linked to a Stripe customer,
// either through metadata or through the integration mapping (which is backfilled into
// metadata), and nil when the customer still needs to be created in Stripe.
//
// The connection's mapping wins over metadata only when the metadata ID is mapped to
// another connection: after a billing-entity move the metadata caches the new entity's
// Stripe customer, while an old invoice is still paid in the issuing entity's account.
// An unmapped metadata ID is an operator override and is kept.
func (s *CustomerService) existingStripeLink(
	ctx context.Context,
	ourCustomerResp *dto.CustomerResponse,
	customerService interfaces.CustomerService,
) *dto.CustomerResponse {
	if ourCustomerResp == nil || ourCustomerResp.Customer == nil {
		return nil
	}
	ourCustomer := ourCustomerResp.Customer
	metadataID := ourCustomer.Metadata[stripeCustomerIDMetadataKey]

	mappedID, connectionID := s.connectionStripeCustomerID(ctx, ourCustomer.ID)
	switch {
	case mappedID == "" && metadataID == "":
		return nil
	case mappedID == "" || mappedID == metadataID:
		s.logger.Info(ctx, "customer already synced to Stripe",
			"customer_id", ourCustomer.ID,
			"stripe_customer_id", metadataID,
		)
		return ourCustomerResp
	case metadataID != "" && !s.mappedToOtherConnection(ctx, ourCustomer.ID, metadataID, connectionID):
		s.logger.Info(ctx, "customer already synced to Stripe",
			"customer_id", ourCustomer.ID,
			"stripe_customer_id", metadataID,
		)
		return ourCustomerResp
	case metadataID != "":
		s.logger.Info(ctx, "using this connection's Stripe customer instead of the one cached in metadata",
			"customer_id", ourCustomer.ID,
			"stripe_customer_id", mappedID)
		ourCustomer.Metadata = s.mergeCustomerMetadata(ourCustomer.Metadata, map[string]string{
			stripeCustomerIDMetadataKey: mappedID,
		})
		return ourCustomerResp
	}

	s.logger.Info(ctx, "customer already mapped to Stripe via integration mapping",
		"customer_id", ourCustomer.ID,
		"stripe_customer_id", mappedID)

	// Update customer metadata with Stripe ID for faster future lookups
	updateReq := dto.UpdateCustomerRequest{
		Metadata: s.mergeCustomerMetadata(ourCustomer.Metadata, map[string]string{
			stripeCustomerIDMetadataKey: mappedID,
		}),
	}
	updatedCustomerResp, err := customerService.UpdateCustomer(ctx, ourCustomer.ID, updateReq)
	if err != nil {
		s.logger.Info(ctx, "failed to update customer metadata with Stripe ID",
			"customer_id", ourCustomer.ID,
			"error", err)
		// The mapping still proves the link; carry the id in memory so callers see it.
		ourCustomer.Metadata = updateReq.Metadata
		return ourCustomerResp
	}

	return updatedCustomerResp
}

// connectionStripeCustomerID returns the Stripe customer mapped to the customer on the
// connection in ctx and that connection's ID, or "" when there is none.
func (s *CustomerService) connectionStripeCustomerID(ctx context.Context, customerID string) (string, string) {
	if s.entityIntegrationMappingRepo == nil {
		return "", ""
	}

	conn, err := s.client.GetConnection(ctx)
	if err != nil {
		return "", ""
	}

	mappings := s.stripeCustomerMappings(ctx, &types.EntityIntegrationMappingFilter{
		EntityID:     customerID,
		ConnectionID: conn.ID,
	}, 1)
	if len(mappings) == 0 {
		return "", conn.ID
	}
	return mappings[0].ProviderEntityID, conn.ID
}

// mappedToOtherConnection reports whether stripeCustomerID is mapped to the customer on a
// connection other than connectionID.
func (s *CustomerService) mappedToOtherConnection(ctx context.Context, customerID, stripeCustomerID, connectionID string) bool {
	mappings := s.stripeCustomerMappings(ctx, &types.EntityIntegrationMappingFilter{
		EntityID:          customerID,
		ProviderEntityIDs: []string{stripeCustomerID},
	}, 0)
	return lo.SomeBy(mappings, func(m *entityintegrationmapping.EntityIntegrationMapping) bool {
		other := lo.FromPtr(m.ConnectionID)
		return other != "" && other != connectionID
	})
}

func (s *CustomerService) stripeCustomerMappings(ctx context.Context, filter *types.EntityIntegrationMappingFilter, limit int) []*entityintegrationmapping.EntityIntegrationMapping {
	filter.QueryFilter = types.NewNoLimitPublishedQueryFilter()
	if limit > 0 {
		filter.QueryFilter.Limit = lo.ToPtr(limit)
	}
	filter.EntityType = types.IntegrationEntityTypeCustomer
	filter.ProviderTypes = []string{string(types.SecretProviderStripe)}

	mappings, err := s.entityIntegrationMappingRepo.List(ctx, filter)
	if err != nil {
		return nil
	}
	return mappings
}

func (s *CustomerService) acquireCustomerSyncLock(ctx context.Context, customerID string) cache.Lock {
	lockKey := cache.GenerateKey(ctx, cache.PrefixStripeCustomerSyncLock, customerID)

	lock, err := cache.AcquireLockWithRetry(
		ctx, s.locker, lockKey,
		customerSyncLockTTL, customerSyncLockAttempts, customerSyncLockRetryInterval,
	)

	switch {
	case err != nil:
		// Fail open: a cache outage must not block payment flows.
		s.logger.Error(ctx, "failed to acquire stripe customer sync lock, proceeding without it",
			"error", err,
			"customer_id", customerID)
		return nil
	case lock == nil:
		return nil
	case !lock.AcquiredSuccessfully():
		s.logger.Info(ctx, "timed out waiting for the stripe customer sync lock, proceeding",
			"customer_id", customerID)
		return nil
	}

	return lock
}

// customerCreateIdempotencyKey makes concurrent Stripe customer creations for the same
// FlexPrice customer collapse onto a single Stripe customer.
func customerCreateIdempotencyKey(ctx context.Context, customerID string) string {
	return fmt.Sprintf("stripe:customer:create:%s:%s:%s",
		types.GetTenantID(ctx), types.GetEnvironmentID(ctx), customerID)
}

// CreateCustomerInStripe creates a customer in Stripe and updates our customer with Stripe ID
func (s *CustomerService) CreateCustomerInStripe(ctx context.Context, ourCustomer *customer.Customer, customerService interfaces.CustomerService) (*dto.CustomerResponse, error) {
	conn, err := s.client.GetConnection(ctx)
	if err != nil {
		return dto.EmptyCustomerResponse(), err
	}
	stripeClient, _, err := s.client.buildStripeClient(conn)
	if err != nil {
		return dto.EmptyCustomerResponse(), err
	}

	// Check if customer already has Stripe ID
	if stripeID, exists := ourCustomer.Metadata["stripe_customer_id"]; exists && stripeID != "" {
		return dto.EmptyCustomerResponse(), ierr.NewError("customer already has Stripe ID").
			WithHint("Customer is already synced with Stripe").
			Mark(ierr.ErrAlreadyExists)
	}

	// Create customer in Stripe
	params := &stripe.CustomerCreateParams{
		Name:  stripe.String(ourCustomer.Name),
		Email: stripe.String(ourCustomer.Email),
		Metadata: map[string]string{
			"flexprice_customer_id": ourCustomer.ID,
			"flexprice_environment": ourCustomer.EnvironmentID,
			"external_id":           ourCustomer.ExternalID,
		},
	}
	params.SetIdempotencyKey(customerCreateIdempotencyKey(ctx, ourCustomer.ID))

	// Add address if available
	if hasAddress(ourCustomer) {
		params.Address = stripeAddressParams(ourCustomer)
	}

	stripeCustomer, err := stripeClient.V1Customers.Create(ctx, params)
	if err != nil {
		return dto.EmptyCustomerResponse(), ierr.NewError("failed to create customer in Stripe").
			WithHint("Stripe API error").
			Mark(ierr.ErrHTTPClient)
	}

	// Update our customer with Stripe ID
	ourCustomer.Metadata = s.mergeCustomerMetadata(ourCustomer.Metadata, map[string]string{
		stripeCustomerIDMetadataKey: stripeCustomer.ID,
	})

	updatedCustomerResp, err := customerService.UpdateCustomer(ctx, ourCustomer.ID, dto.UpdateCustomerRequest{
		Metadata: ourCustomer.Metadata,
	})
	if err != nil {
		return dto.EmptyCustomerResponse(), err
	}
	// Create entity mapping if repository is available
	if s.entityIntegrationMappingRepo != nil {
		mapping := &entityintegrationmapping.EntityIntegrationMapping{
			ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ENTITY_INTEGRATION_MAPPING),
			EntityID:         ourCustomer.ID,
			EntityType:       types.IntegrationEntityTypeCustomer,
			ProviderType:     string(types.SecretProviderStripe),
			ProviderEntityID: stripeCustomer.ID,
			Metadata: map[string]interface{}{
				"created_via":           "flexprice_to_provider",
				"stripe_customer_email": ourCustomer.Email,
				"stripe_customer_name":  ourCustomer.Name,
				"synced_at":             clock.Now().Format(time.RFC3339),
			},
			EnvironmentID: types.GetEnvironmentID(ctx),
			ConnectionID:  lo.ToPtr(conn.ID),
			BaseModel:     types.GetDefaultBaseModel(ctx),
		}

		err = s.entityIntegrationMappingRepo.Create(ctx, mapping)
		if err != nil {
			s.logger.Info(ctx, "failed to create entity mapping for customer",
				"error", err,
				"customer_id", ourCustomer.ID,
				"stripe_customer_id", stripeCustomer.ID)
			// Don't fail the entire operation if entity mapping creation fails
		}
	}

	return updatedCustomerResp, nil
}

// CreateCustomerFromStripe creates a customer in our system from Stripe webhook data
func (s *CustomerService) CreateCustomerFromStripe(ctx context.Context, stripeCustomer *stripe.Customer, environmentID string, customerService interfaces.CustomerService) error {
	externalID := stripeCustomer.ID

	// Step 1: Check by flexprice_customer_id, if exists just return
	if flexpriceID, exists := stripeCustomer.Metadata["flexprice_customer_id"]; exists && flexpriceID != "" {
		existing, err := customerService.GetCustomer(ctx, flexpriceID)
		if err == nil && existing != nil {
			s.logger.Info(ctx, "FlexPrice customer already exists, skipping creation",
				"flexprice_customer_id", flexpriceID,
				"stripe_customer_id", stripeCustomer.ID)
			return nil
		}
	}

	// Step 2: Check by flexprice_lookup_key
	if lookupKey, exists := stripeCustomer.Metadata["flexprice_lookup_key"]; exists && lookupKey != "" {
		externalID = lookupKey
		existing, err := customerService.GetCustomerByLookupKey(ctx, lookupKey)
		if err == nil && existing != nil {
			return s.linkExistingCustomerToStripe(ctx, existing.Customer, stripeCustomer)
		}
	}

	// Step 3: Create new customer
	createReq := dto.CreateCustomerRequest{
		ExternalID: externalID,
		Name:       lo.CoalesceOrEmpty(stripeCustomer.Name, stripeCustomer.Email),
		Email:      stripeCustomer.Email,
		Metadata: map[string]string{
			stripeCustomerIDMetadataKey: stripeCustomer.ID,
		},
	}

	// Add address if available
	if stripeCustomer.Address != nil {
		createReq.AddressLine1 = stripeCustomer.Address.Line1
		createReq.AddressLine2 = stripeCustomer.Address.Line2
		createReq.AddressCity = stripeCustomer.Address.City
		createReq.AddressState = stripeCustomer.Address.State
		createReq.AddressPostalCode = stripeCustomer.Address.PostalCode
		createReq.AddressCountry = stripeCustomer.Address.Country
	}

	customerResp, err := customerService.CreateCustomer(ctx, createReq)
	if ierr.IsAlreadyExists(err) {
		// A repeat delivery: finish linking the customer an earlier delivery created.
		existing, lookupErr := customerService.GetCustomerByLookupKey(ctx, externalID)
		if lookupErr != nil || existing == nil {
			return err
		}
		return s.linkExistingCustomerToStripe(ctx, existing.Customer, stripeCustomer)
	}
	if err != nil {
		return err
	}

	return s.createStripeCustomerMapping(ctx, customerResp.ID, stripeCustomer)
}

// linkExistingCustomerToStripe maps an existing FlexPrice customer to the Stripe customer unless already mapped.
func (s *CustomerService) linkExistingCustomerToStripe(ctx context.Context, existing *customer.Customer, stripeCustomer *stripe.Customer) error {
	if !existing.InBillingEntity(types.GetBillingEntityID(ctx)) {
		s.logger.Info(ctx, "lookup key matches a customer of another billing entity, skipping link",
			"flexprice_customer_id", existing.ID,
			"stripe_customer_id", stripeCustomer.ID)
		return nil
	}
	conn, err := s.client.GetConnection(ctx)
	if err != nil {
		return err
	}

	// Any customer may hold the mapping: the external ID can have moved to another customer since the import.
	filter := &types.EntityIntegrationMappingFilter{
		QueryFilter:       types.NewNoLimitPublishedQueryFilter(),
		EntityType:        types.IntegrationEntityTypeCustomer,
		ProviderTypes:     []string{string(types.SecretProviderStripe)},
		ProviderEntityIDs: []string{stripeCustomer.ID},
		ConnectionID:      conn.ID,
	}

	existingMapping, err := s.entityIntegrationMappingRepo.List(ctx, filter)
	if err != nil {
		return err
	}
	if len(existingMapping) > 0 {
		s.logger.Info(ctx, "Stripe customer is already mapped, skipping creation",
			"flexprice_customer_id", existingMapping[0].EntityID,
			"stripe_customer_id", stripeCustomer.ID)
		return nil
	}

	return s.createStripeCustomerMapping(ctx, existing.ID, stripeCustomer)
}

// createStripeCustomerMapping treats a mapping that already exists for the customer as done.
func (s *CustomerService) createStripeCustomerMapping(ctx context.Context, customerID string, stripeCustomer *stripe.Customer) error {
	err := s.createEntityIntegrationMapping(ctx, customerID, stripeCustomer)
	if ierr.IsAlreadyExists(err) {
		return nil
	}
	return err
}

// GetDefaultPaymentMethod gets the default payment method for a customer
func (s *CustomerService) GetDefaultPaymentMethod(ctx context.Context, customerID string, customerService interfaces.CustomerService) (*dto.PaymentMethodResponse, error) {
	customer, err := s.RetrieveStripeCustomer(ctx, customerID, customerService)
	if err != nil {
		return nil, err
	}

	defaultPMID := defaultPaymentMethodID(customer)
	if defaultPMID == "" {
		return nil, ierr.NewError("no default payment method").
			WithHint("Customer does not have a default payment method set in Stripe").
			WithReportableDetails(map[string]interface{}{
				"customer_id": customerID,
			}).
			Mark(ierr.ErrNotFound)
	}

	stripeClient, _, err := s.client.GetStripeClient(ctx)
	if err != nil {
		return nil, err
	}

	// Get the payment method details
	paymentMethod, err := stripeClient.V1PaymentMethods.Retrieve(ctx, defaultPMID, nil)
	if err != nil {
		s.logger.Error(ctx, "failed to get default payment method from Stripe",
			"error", err,
			"customer_id", customerID,
			"payment_method_id", defaultPMID,
		)
		return nil, ierr.NewError("failed to get payment method").
			WithHint("Could not retrieve payment method details from Stripe").
			Mark(ierr.ErrSystem)
	}

	// Convert to our DTO format
	response := &dto.PaymentMethodResponse{
		ID:       paymentMethod.ID,
		Type:     string(paymentMethod.Type),
		Customer: paymentMethod.Customer.ID,
		Created:  paymentMethod.Created,
		Metadata: make(map[string]interface{}),
	}

	// Convert metadata
	for k, v := range paymentMethod.Metadata {
		response.Metadata[k] = v
	}

	// Add card details if it's a card
	if paymentMethod.Type == stripe.PaymentMethodTypeCard && paymentMethod.Card != nil {
		response.Card = &dto.CardDetails{
			Brand:       string(paymentMethod.Card.Brand),
			Last4:       paymentMethod.Card.Last4,
			ExpMonth:    int(paymentMethod.Card.ExpMonth),
			ExpYear:     int(paymentMethod.Card.ExpYear),
			Fingerprint: paymentMethod.Card.Fingerprint,
		}
	}

	s.logger.Info(ctx, "successfully retrieved default payment method",
		"customer_id", customerID,
		"stripe_customer_id", customer.ID,
		"payment_method_id", defaultPMID,
	)

	return response, nil
}

// mergeCustomerMetadata merges new metadata with existing customer metadata
func (s *CustomerService) mergeCustomerMetadata(existingMetadata map[string]string, newMetadata map[string]string) map[string]string {
	merged := make(map[string]string)
	if existingMetadata == nil {
		existingMetadata = make(map[string]string)
	}
	if newMetadata == nil {
		newMetadata = make(map[string]string)
	}

	// Copy existing metadata
	for k, v := range existingMetadata {
		merged[k] = v
	}

	// Add/override with new metadata
	for k, v := range newMetadata {
		merged[k] = v
	}

	return merged
}

// createEntityIntegrationMapping creates an entity integration mapping for a customer
func (s *CustomerService) createEntityIntegrationMapping(ctx context.Context, customerID string, stripeCustomer *stripe.Customer) error {
	if s.entityIntegrationMappingRepo == nil {
		return nil
	}

	conn, err := s.client.GetConnection(ctx)
	if err != nil {
		return err
	}

	mapping := &entityintegrationmapping.EntityIntegrationMapping{
		ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ENTITY_INTEGRATION_MAPPING),
		EntityID:         customerID,
		EntityType:       types.IntegrationEntityTypeCustomer,
		ProviderType:     string(types.SecretProviderStripe),
		ProviderEntityID: stripeCustomer.ID,
		Metadata: map[string]interface{}{
			"created_via":           "provider_to_flexprice",
			"stripe_customer_email": stripeCustomer.Email,
			"stripe_customer_name":  stripeCustomer.Name,
			"synced_at":             clock.Now().Format(time.RFC3339),
		},
		EnvironmentID: types.GetEnvironmentID(ctx),
		ConnectionID:  lo.ToPtr(conn.ID),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}

	err = s.entityIntegrationMappingRepo.Create(ctx, mapping)
	if err != nil {
		s.logger.Info(ctx, "failed to create entity mapping for customer",
			"error", err,
			"customer_id", customerID,
			"stripe_customer_id", stripeCustomer.ID)
		return err
	}

	s.logger.Info(ctx, "Created entity integration mapping",
		"flexprice_customer_id", customerID,
		"stripe_customer_id", stripeCustomer.ID)

	return nil
}

// findStripeCustomerByEmail finds a Stripe customer by email
func (s *CustomerService) findStripeCustomerByEmail(ctx context.Context, email string) (*stripe.Customer, error) {
	stripeClient, _, err := s.client.GetStripeClient(ctx)
	if err != nil {
		return nil, err
	}

	// Search for customer by email
	params := &stripe.CustomerSearchParams{}
	params.Query = "email:'" + email + "'"
	params.Limit = stripe.Int64(1)

	iter := stripeClient.V1Customers.Search(ctx, params)
	for customer, err := range iter {
		if err != nil {
			return nil, err
		}
		return customer, nil
	}

	return nil, ierr.NewError("customer not found").Mark(ierr.ErrNotFound)
}

// SyncCustomerToStripe syncs a customer to Stripe
func (s *CustomerService) SyncCustomerToStripe(ctx context.Context, customer *customer.Customer, customerService interfaces.CustomerService) (string, map[string]interface{}, error) {
	// Check if customer with same email already exists in Stripe
	if customer.Email != "" {
		existingStripeCustomer, err := s.findStripeCustomerByEmail(ctx, customer.Email)
		if err == nil && existingStripeCustomer != nil {
			s.logger.Info(ctx, "customer with same email already exists in Stripe",
				"customer_id", customer.ID,
				"email", customer.Email,
				"stripe_customer_id", existingStripeCustomer.ID)
			return existingStripeCustomer.ID, map[string]interface{}{
				"stripe_customer_email": customer.Email,
				"sync_direction":        "flexprice_to_provider",
				"created_via":           "api",
				"found_existing":        true,
			}, nil
		}
	}

	// Create customer in Stripe
	updatedCustomerResp, err := s.CreateCustomerInStripe(ctx, customer, customerService)
	if err != nil {
		return "", nil, err
	}

	stripeID := updatedCustomerResp.Customer.Metadata[stripeCustomerIDMetadataKey]
	if stripeID == "" {
		return "", nil, ierr.NewError("failed to get Stripe customer ID").
			WithHint("Stripe customer ID not found in metadata").
			Mark(ierr.ErrInternal)
	}

	return stripeID, map[string]interface{}{
		"stripe_customer_email": customer.Email,
		"stripe_customer_name":  customer.Name,
		"sync_direction":        "flexprice_to_provider",
		"created_via":           "api",
		"synced_at":             clock.Now().Format(time.RFC3339),
	}, nil
}

// UpdateStripeCustomerMetadata updates the Stripe customer metadata with FlexPrice information
func (s *CustomerService) UpdateStripeCustomerMetadata(ctx context.Context, stripeCustomerID string, cust *customer.Customer) error {
	// Get Stripe client
	stripeClient, _, err := s.client.GetStripeClient(ctx)
	if err != nil {
		return err
	}

	// Create update parameters
	params := &stripe.CustomerUpdateParams{}
	params.AddMetadata("flexprice_customer_id", cust.ID)
	params.AddMetadata("flexprice_environment", cust.EnvironmentID)
	params.AddMetadata("external_id", cust.ExternalID)

	// Update the Stripe customer
	_, err = stripeClient.V1Customers.Update(ctx, stripeCustomerID, params)
	if err != nil {
		s.logger.Error(ctx, "failed to update Stripe customer metadata",
			"stripe_customer_id", stripeCustomerID,
			"flexprice_customer_id", cust.ID,
			"error", err)
		return ierr.WithError(err).
			WithHint("Failed to update Stripe customer metadata").
			Mark(ierr.ErrInternal)
	}

	s.logger.Info(ctx, "successfully updated Stripe customer metadata",
		"stripe_customer_id", stripeCustomerID,
		"flexprice_customer_id", cust.ID)

	return nil
}

// UpdateCustomerInStripe pushes the customer's name, email and address to its linked Stripe
// customer. A customer never linked to Stripe is skipped.
func (s *CustomerService) UpdateCustomerInStripe(ctx context.Context, cust *customer.Customer, customerService interfaces.CustomerService) error {
	stripeCustomerID, err := s.GetStripeCustomerID(ctx, cust.ID, customerService)
	if ierr.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}

	stripeClient, _, err := s.client.GetStripeClient(ctx)
	if err != nil {
		return err
	}

	_, err = stripeClient.V1Customers.Update(ctx, stripeCustomerID, customerUpdateParams(cust))
	if err != nil {
		return ierr.WithError(err).
			WithHint("Failed to update the customer in Stripe").
			WithReportableDetails(map[string]any{
				"customer_id":        cust.ID,
				"stripe_customer_id": stripeCustomerID,
			}).
			Mark(ierr.ErrHTTPClient)
	}

	return nil
}

// customerUpdateParams carries the address only when one is set, so a customer with none
// does not have Stripe's cleared.
func customerUpdateParams(cust *customer.Customer) *stripe.CustomerUpdateParams {
	params := &stripe.CustomerUpdateParams{
		Name:  stripe.String(cust.Name),
		Email: stripe.String(cust.Email),
	}

	if hasAddress(cust) {
		params.Address = stripeAddressParams(cust)
	}

	return params
}

func hasAddress(cust *customer.Customer) bool {
	return cust.AddressLine1 != "" ||
		cust.AddressLine2 != "" ||
		cust.AddressCity != "" ||
		cust.AddressState != "" ||
		cust.AddressPostalCode != "" ||
		cust.AddressCountry != ""
}

func stripeAddressParams(cust *customer.Customer) *stripe.AddressParams {
	return &stripe.AddressParams{
		Line1:      stripe.String(cust.AddressLine1),
		Line2:      stripe.String(cust.AddressLine2),
		City:       stripe.String(cust.AddressCity),
		State:      stripe.String(cust.AddressState),
		PostalCode: stripe.String(cust.AddressPostalCode),
		Country:    stripe.String(cust.AddressCountry),
	}
}

// defaultPaymentMethodID is a nil-safe read of a Stripe customer's default payment
// method; every level of the nesting can be nil until something sets it.
func defaultPaymentMethodID(cust *stripe.Customer) string {
	if cust == nil || cust.InvoiceSettings == nil || cust.InvoiceSettings.DefaultPaymentMethod == nil {
		return ""
	}
	return cust.InvoiceSettings.DefaultPaymentMethod.ID
}
