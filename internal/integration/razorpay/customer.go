package razorpay

import (
	"context"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
)

// RazorpayCustomerService defines the interface for Razorpay customer operations
type RazorpayCustomerService interface {
	EnsureCustomerSyncedToRazorpay(ctx context.Context, customerID string, customerService interfaces.CustomerService) (*customer.Customer, error)
	SyncCustomerToRazorpay(ctx context.Context, flexpriceCustomer *customer.Customer) (string, error)
	GetRazorpayCustomerID(ctx context.Context, customerID string) (string, error)
	UpdateRazorpayCustomerNotes(ctx context.Context, razorpayCustomerID string, notes map[string]interface{}) error
	ListCustomerTokens(ctx context.Context, customerID string) (razorpayCustomerID string, tokens []*interfaces.ProviderPaymentMethod, err error)
	SaveSetupLink(ctx context.Context, customerID, linkID string) error
	GetSetupLink(ctx context.Context, customerID string) (*interfaces.SetupLinkResponse, error)
	CancelSetupLink(ctx context.Context, customerID string) (*interfaces.SetupLinkResponse, error)
	UpdateCustomerInRazorpay(ctx context.Context, c *customer.Customer) error
	VerifyLinkCustomer(ctx context.Context, c *customer.Customer) (string, error)
}

// CustomerService handles Razorpay customer operations
type CustomerService struct {
	client                       RazorpayClient
	customerRepo                 customer.Repository
	entityIntegrationMappingRepo entityintegrationmapping.Repository
	logger                       *logger.Logger
}

// NewCustomerService creates a new Razorpay customer service
func NewCustomerService(
	client RazorpayClient,
	customerRepo customer.Repository,
	entityIntegrationMappingRepo entityintegrationmapping.Repository,
	logger *logger.Logger,
) RazorpayCustomerService {
	return &CustomerService{
		client:                       client,
		customerRepo:                 customerRepo,
		entityIntegrationMappingRepo: entityIntegrationMappingRepo,
		logger:                       logger,
	}
}

// EnsureCustomerSyncedToRazorpay ensures a customer is synced to Razorpay
func (s *CustomerService) EnsureCustomerSyncedToRazorpay(ctx context.Context, customerID string, customerService interfaces.CustomerService) (*customer.Customer, error) {
	// Get FlexPrice customer
	customerResp, err := customerService.GetCustomer(ctx, customerID)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to get customer").
			WithReportableDetails(map[string]interface{}{
				"customer_id": customerID,
			}).
			Mark(ierr.ErrNotFound)
	}
	flexpriceCustomer := customerResp.Customer

	// Check if customer already has Razorpay ID in metadata
	if razorpayID, exists := flexpriceCustomer.Metadata["razorpay_customer_id"]; exists && razorpayID != "" {
		s.logger.Info(ctx, "customer already synced to Razorpay",
			"customer_id", customerID,
			"razorpay_customer_id", razorpayID)
		return flexpriceCustomer, nil
	}

	// Check if customer is synced via integration mapping table
	if s.entityIntegrationMappingRepo != nil {
		conn, err := s.client.GetConnection(ctx)
		if err != nil {
			return nil, err
		}

		filter := &types.EntityIntegrationMappingFilter{
			EntityID:      customerID,
			EntityType:    types.IntegrationEntityTypeCustomer,
			ProviderTypes: []string{string(types.SecretProviderRazorpay)},
			ConnectionID:  conn.ID,
		}

		existingMappings, err := s.entityIntegrationMappingRepo.List(ctx, filter)
		if err == nil && existingMappings != nil && len(existingMappings) > 0 {
			existingMapping := existingMappings[0]
			s.logger.Info(ctx, "customer already mapped to Razorpay via integration mapping",
				"customer_id", customerID,
				"razorpay_customer_id", existingMapping.ProviderEntityID)

			// Update customer metadata with Razorpay ID for faster future lookups
			updateReq := dto.UpdateCustomerRequest{
				Metadata: s.mergeCustomerMetadata(flexpriceCustomer.Metadata, map[string]string{
					"razorpay_customer_id": existingMapping.ProviderEntityID,
				}),
			}
			updatedCustomerResp, err := customerService.UpdateCustomer(ctx, flexpriceCustomer.ID, updateReq)
			if err != nil {
				s.logger.Info(ctx, "failed to update customer metadata with Razorpay customer ID",
					"customer_id", customerID,
					"error", err)
				// Return original customer info if update fails
				return flexpriceCustomer, nil
			}
			return updatedCustomerResp.Customer, nil
		}
	}

	// Customer is not synced, create in Razorpay
	s.logger.Info(ctx, "customer not synced to Razorpay, creating in Razorpay",
		"customer_id", customerID)
	err = s.CreateCustomerInRazorpay(ctx, customerID, customerService)
	if err != nil {
		return nil, err
	}

	// Get updated customer after sync
	updatedCustomerResp, err := customerService.GetCustomer(ctx, customerID)
	if err != nil {
		return nil, err
	}

	return updatedCustomerResp.Customer, nil
}

// CreateCustomerInRazorpay creates a customer in Razorpay and updates our customer with Razorpay ID
func (s *CustomerService) CreateCustomerInRazorpay(ctx context.Context, customerID string, customerService interfaces.CustomerService) error {
	// Get FlexPrice customer
	customerResp, err := customerService.GetCustomer(ctx, customerID)
	if err != nil {
		return err
	}
	flexpriceCustomer := customerResp.Customer

	// Check if customer already has Razorpay ID
	if razorpayID, exists := flexpriceCustomer.Metadata["razorpay_customer_id"]; exists && razorpayID != "" {
		return ierr.NewError("customer already has Razorpay ID").
			WithHint("Customer is already synced with Razorpay").
			Mark(ierr.ErrAlreadyExists)
	}

	// Create customer in Razorpay
	razorpayCustomerID, err := s.SyncCustomerToRazorpay(ctx, flexpriceCustomer)
	if err != nil {
		return ierr.WithError(err).
			WithHint("Failed to sync customer to Razorpay").
			WithReportableDetails(map[string]interface{}{
				"customer_id": customerID,
			}).
			Mark(ierr.ErrSystem)
	}

	// Update our customer with Razorpay ID
	updateReq := dto.UpdateCustomerRequest{
		Metadata: s.mergeCustomerMetadata(flexpriceCustomer.Metadata, map[string]string{
			"razorpay_customer_id": razorpayCustomerID,
		}),
	}

	_, err = customerService.UpdateCustomer(ctx, flexpriceCustomer.ID, updateReq)
	if err != nil {
		return err
	}

	return nil
}

// SyncCustomerToRazorpay creates a customer in Razorpay and stores the mapping
func (s *CustomerService) SyncCustomerToRazorpay(ctx context.Context, flexpriceCustomer *customer.Customer) (string, error) {
	conn, err := s.client.GetConnection(ctx)
	if err != nil {
		return "", err
	}

	// Prepare customer data for Razorpay
	customerData := map[string]interface{}{
		"name": flexpriceCustomer.Name,
	}

	// Add email if available
	if flexpriceCustomer.Email != "" {
		customerData["email"] = flexpriceCustomer.Email
	}

	// Add contact if available (required by Razorpay for recurring/mandate registration)
	if flexpriceCustomer.Contact != nil && *flexpriceCustomer.Contact != "" {
		customerData["contact"] = *flexpriceCustomer.Contact
	}

	// Add notes with FlexPrice customer ID
	customerData["notes"] = map[string]interface{}{
		"flexprice_customer_id": flexpriceCustomer.ID,
		"environment_id":        types.GetEnvironmentID(ctx),
	}

	s.logger.Info(ctx, "creating customer in Razorpay",
		"customer_id", flexpriceCustomer.ID)

	razorpayCustomer, err := s.client.CreateCustomer(ctx, customerData)
	if err != nil {
		s.logger.Error(ctx, "failed to create customer in Razorpay",
			"error", err,
			"customer_id", flexpriceCustomer.ID)
		return "", err
	}

	// Safely extract customer ID from response
	rawID, ok := razorpayCustomer["id"].(string)
	if !ok || rawID == "" {
		s.logger.Error(ctx, "missing Razorpay customer id in response",
			"error", err,
			"customer_id", flexpriceCustomer.ID)
		return "", ierr.NewError("razorpay customer id missing in response").
			WithHint("Check Razorpay CreateCustomer response payload").
			Mark(ierr.ErrSystem)
	}
	razorpayCustomerID := rawID

	s.logger.Info(ctx, "created customer in Razorpay",
		"customer_id", flexpriceCustomer.ID,
		"razorpay_customer_id", razorpayCustomerID)

	// Store mapping in entity_integration_mapping
	mapping := &entityintegrationmapping.EntityIntegrationMapping{
		ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ENTITY_INTEGRATION_MAPPING),
		EntityID:         flexpriceCustomer.ID,
		EntityType:       types.IntegrationEntityTypeCustomer,
		ProviderType:     string(types.SecretProviderRazorpay),
		ProviderEntityID: razorpayCustomerID,
		Metadata: map[string]interface{}{
			"created_via":          "flexprice_to_provider",
			"razorpay_customer_id": razorpayCustomerID,
			"synced_at":            clock.Now().Format(time.RFC3339),
		},
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
		ConnectionID:  lo.ToPtr(conn.ID),
	}

	err = s.entityIntegrationMappingRepo.Create(ctx, mapping)
	if err != nil {
		s.logger.Error(ctx, "failed to store Razorpay customer mapping",
			"error", err,
			"customer_id", flexpriceCustomer.ID,
			"razorpay_customer_id", razorpayCustomerID)
		// Don't fail the entire operation if mapping storage fails
		// The customer was created successfully in Razorpay
	} else {
		s.logger.Info(ctx, "stored Razorpay customer mapping",
			"customer_id", flexpriceCustomer.ID,
			"razorpay_customer_id", razorpayCustomerID)
	}

	return razorpayCustomerID, nil
}

// GetRazorpayCustomerID retrieves the Razorpay customer ID for a FlexPrice customer
func (s *CustomerService) GetRazorpayCustomerID(ctx context.Context, customerID string) (string, error) {
	conn, err := s.client.GetConnection(ctx)
	if err != nil {
		return "", err
	}

	filter := &types.EntityIntegrationMappingFilter{
		EntityID:      customerID,
		EntityType:    types.IntegrationEntityTypeCustomer,
		ProviderTypes: []string{string(types.SecretProviderRazorpay)},
		ConnectionID:  conn.ID,
	}

	mappings, err := s.entityIntegrationMappingRepo.List(ctx, filter)
	if err != nil {
		return "", ierr.WithError(err).
			WithHint("Failed to get Razorpay customer mapping").
			Mark(ierr.ErrSystem)
	}

	if len(mappings) == 0 {
		return "", ierr.NewError("customer not found in Razorpay").
			WithHint("Customer has not been synced to Razorpay").
			Mark(ierr.ErrNotFound)
	}

	return mappings[0].ProviderEntityID, nil
}

// ListCustomerTokens resolves the Razorpay customer ID and returns
// tokens normalized to ProviderPaymentMethod.
func (s *CustomerService) ListCustomerTokens(
	ctx context.Context,
	customerID string,
) (string, []*interfaces.ProviderPaymentMethod, error) {
	razorpayCustomerID, err := s.GetRazorpayCustomerID(ctx, customerID)
	if err != nil {
		return "", nil, err
	}

	rawTokens, err := s.client.GetCustomerTokens(ctx, razorpayCustomerID)
	if err != nil {
		return "", nil, err
	}

	tokens := lo.FilterMap(rawTokens, func(raw map[string]interface{}, _ int) (*interfaces.ProviderPaymentMethod, bool) {
		pm, normErr := NormalizeRazorpayToken(raw)
		return pm, normErr == nil && pm != nil
	})

	return razorpayCustomerID, tokens, nil
}

// mergeCustomerMetadata merges new metadata with existing customer metadata
func (s *CustomerService) mergeCustomerMetadata(existingMetadata map[string]string, newMetadata map[string]string) map[string]string {
	merged := make(map[string]string)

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

func (s *CustomerService) UpdateRazorpayCustomerNotes(ctx context.Context, razorpayCustomerID string, notes map[string]interface{}) error {
	if razorpayCustomerID == "" {
		return ierr.NewError("razorpay customer id is required").
			WithHint("Provide a valid Razorpay customer ID").
			Mark(ierr.ErrValidation)
	}
	_, err := s.client.UpdateCustomer(ctx, razorpayCustomerID, map[string]interface{}{
		"notes": notes,
	})
	return err
}

// SaveSetupLink records the customer's new registration link and cancels the one it replaces.
// If the record can't be saved, the new link is cancelled so no untracked link stays open.
func (s *CustomerService) SaveSetupLink(ctx context.Context, customerID, linkID string) error {
	mapping, err := s.setupLinkMapping(ctx, customerID)
	if err != nil && !ierr.IsNotFound(err) {
		s.cancelSetupLink(ctx, linkID)
		return err
	}

	previousLinkID := ""
	if mapping != nil {
		previousLinkID = mapping.ProviderEntityID
		mapping.ProviderEntityID = linkID
		err = s.entityIntegrationMappingRepo.Update(ctx, mapping)
	} else {
		err = s.createSetupLinkMapping(ctx, customerID, linkID)
	}
	if err != nil {
		s.cancelSetupLink(ctx, linkID)
		return err
	}

	if previousLinkID != "" {
		s.cancelSetupLink(ctx, previousLinkID)
	}
	return nil
}

func (s *CustomerService) createSetupLinkMapping(ctx context.Context, customerID, linkID string) error {
	conn, err := s.client.GetConnection(ctx)
	if err != nil {
		return err
	}

	return s.entityIntegrationMappingRepo.Create(ctx, &entityintegrationmapping.EntityIntegrationMapping{
		ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ENTITY_INTEGRATION_MAPPING),
		EntityID:         customerID,
		EntityType:       types.IntegrationEntityTypePaymentMethodSetup,
		ProviderType:     string(types.SecretProviderRazorpay),
		ProviderEntityID: linkID,
		EnvironmentID:    types.GetEnvironmentID(ctx),
		BaseModel:        types.GetDefaultBaseModel(ctx),
		ConnectionID:     lo.ToPtr(conn.ID),
	})
}

// cancelSetupLink is best effort: a link that was already completed, expired or cancelled can't be cancelled.
// It outlives the request so a dropped client still leaves no stray link.
func (s *CustomerService) cancelSetupLink(ctx context.Context, linkID string) {
	if _, err := s.client.CancelInvoice(context.WithoutCancel(ctx), linkID); err != nil {
		s.logger.Info(ctx, "razorpay setup link not cancelled", "link_id", linkID, "error", err)
	}
}

// GetSetupLink returns the live state of the customer's latest registration link.
func (s *CustomerService) GetSetupLink(ctx context.Context, customerID string) (*interfaces.SetupLinkResponse, error) {
	mapping, err := s.setupLinkMapping(ctx, customerID)
	if err != nil {
		return nil, err
	}

	raw, err := s.client.GetInvoice(ctx, mapping.ProviderEntityID)
	if err != nil {
		return nil, err
	}
	link, err := utils.ToStruct[AuthorizationLinkResponse](raw)
	if err != nil {
		return nil, err
	}
	return link.toSetupLink(), nil
}

// CancelSetupLink cancels the customer's latest registration link.
func (s *CustomerService) CancelSetupLink(ctx context.Context, customerID string) (*interfaces.SetupLinkResponse, error) {
	mapping, err := s.setupLinkMapping(ctx, customerID)
	if err != nil {
		return nil, err
	}

	link, err := s.client.CancelInvoice(ctx, mapping.ProviderEntityID)
	if err != nil {
		return nil, err
	}
	return link.toSetupLink(), nil
}

func (s *CustomerService) setupLinkMapping(ctx context.Context, customerID string) (*entityintegrationmapping.EntityIntegrationMapping, error) {
	conn, err := s.client.GetConnection(ctx)
	if err != nil {
		return nil, err
	}

	mappings, err := s.entityIntegrationMappingRepo.List(ctx, &types.EntityIntegrationMappingFilter{
		EntityID:      customerID,
		EntityType:    types.IntegrationEntityTypePaymentMethodSetup,
		ProviderTypes: []string{string(types.SecretProviderRazorpay)},
		ConnectionID:  conn.ID,
	})
	if err != nil {
		return nil, err
	}
	if len(mappings) == 0 {
		return nil, ierr.NewError("no mandate setup link for this customer").
			WithHint("Create a setup intent for the customer first").
			WithReportableDetails(map[string]interface{}{"customer_id": customerID}).
			Mark(ierr.ErrNotFound)
	}
	return mappings[0], nil
}

// UpdateCustomerInRazorpay copies the customer's name, email and phone to its Razorpay customer.
func (s *CustomerService) UpdateCustomerInRazorpay(ctx context.Context, c *customer.Customer) error {
	razorpayCustomerID, err := s.GetRazorpayCustomerID(ctx, c.ID)
	if err != nil {
		return err
	}

	_, err = s.client.UpdateCustomer(ctx, razorpayCustomerID, map[string]interface{}{
		"name":    c.Name,
		"email":   c.Email,
		"contact": lo.FromPtr(c.Contact),
	})
	return err
}

// VerifyLinkCustomer returns the customer's Razorpay customer ID, refusing one whose email or phone differs:
// Razorpay picks a registration link's customer by email and phone, so the link would land on another customer.
func (s *CustomerService) VerifyLinkCustomer(ctx context.Context, c *customer.Customer) (string, error) {
	razorpayCustomerID, err := s.GetRazorpayCustomerID(ctx, c.ID)
	if err != nil {
		return "", err
	}

	current, err := s.client.FetchCustomer(ctx, razorpayCustomerID)
	if err != nil {
		return "", err
	}
	// Razorpay stores emails lowercased.
	email, _ := current["email"].(string)
	if strings.EqualFold(email, c.Email) && current["contact"] == lo.FromPtr(c.Contact) {
		return razorpayCustomerID, nil
	}
	return "", errLinkCustomerMismatch(c.ID, razorpayCustomerID)
}

func errLinkCustomerMismatch(customerID, razorpayCustomerID string) error {
	return ierr.NewError("customer's email or phone doesn't match their Razorpay customer").
		WithHint("Update the customer's email and phone to sync them to Razorpay, then try again. If another Razorpay customer already has them, resolve it in the Razorpay dashboard.").
		WithReportableDetails(map[string]interface{}{"customer_id": customerID, "razorpay_customer_id": razorpayCustomerID}).
		Mark(ierr.ErrValidation)
}
