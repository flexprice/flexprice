package chargebee

import (
	"context"
	"math"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/chargebee/chargebee-go/v3/enum"
	chargebeeInvoice "github.com/chargebee/chargebee-go/v3/models/invoice"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/price"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
)

// ChargebeeInvoiceService defines the interface for Chargebee invoice operations
type ChargebeeInvoiceService interface {
	CreateInvoice(ctx context.Context, req *InvoiceCreateRequest) (*InvoiceResponse, error)
	RetrieveInvoice(ctx context.Context, invoiceID string) (*InvoiceResponse, error)
	SyncInvoiceToChargebee(ctx context.Context, req ChargebeeInvoiceSyncRequest) (*ChargebeeInvoiceSyncResponse, error)
	LinkInvoiceMapping(ctx context.Context, invoiceID, chargebeeInvoiceID string) error
	GetFlexPriceInvoiceIDByChargebeeInvoiceID(ctx context.Context, chargebeeInvoiceID string) (string, error)
	GetExistingChargebeeMapping(ctx context.Context, invoiceID string) (*entityintegrationmapping.EntityIntegrationMapping, error)
	GetInvoicePDFURL(ctx context.Context, flexpriceInvoiceID string) (string, error)
	ProcessChargebeePaymentFromWebhook(ctx context.Context, req ChargebeeWebhookPaymentRequest) error
}

// InvoiceServiceParams holds dependencies for InvoiceService
type InvoiceServiceParams struct {
	Client                       ChargebeeClient
	CustomerSvc                  ChargebeeCustomerService
	InvoiceRepo                  invoice.Repository
	PaymentRepo                  payment.Repository
	PriceRepo                    price.Repository
	PlanSyncSvc                  ChargebeePlanSyncService
	EntityIntegrationMappingRepo entityintegrationmapping.Repository
	PaymentService               interfaces.PaymentService
	Logger                       *logger.Logger
}

// InvoiceService handles Chargebee invoice operations
type InvoiceService struct {
	InvoiceServiceParams
}

// NewInvoiceService creates a new Chargebee invoice service
func NewInvoiceService(params InvoiceServiceParams) ChargebeeInvoiceService {
	return &InvoiceService{
		InvoiceServiceParams: params,
	}
}

// ChargebeeInvoiceSyncRequest represents a request to sync an invoice to Chargebee
type ChargebeeInvoiceSyncRequest struct {
	InvoiceID string `json:"invoice_id" validate:"required"`
}

// ChargebeeWebhookPaymentRequest represents a settled Chargebee payment to record
// against a FlexPrice invoice.
type ChargebeeWebhookPaymentRequest struct {
	FlexpriceInvoiceID     string          `json:"flexprice_invoice_id" validate:"required"`
	ChargebeeTransactionID string          `json:"chargebee_transaction_id" validate:"required"`
	ChargebeeInvoiceID     string          `json:"chargebee_invoice_id"`
	Amount                 decimal.Decimal `json:"amount"`
	Currency               string          `json:"currency"`
	PaymentMethod          string          `json:"payment_method"`
}

// ChargebeeInvoiceSyncResponse represents the response from syncing an invoice to Chargebee
type ChargebeeInvoiceSyncResponse struct {
	ChargebeeInvoiceID string `json:"chargebee_invoice_id"`
	Status             string `json:"status"`
	Total              int64  `json:"total"`
	AmountDue          int64  `json:"amount_due"`
	CurrencyCode       string `json:"currency_code"`
}

// CreateInvoice creates a new invoice in Chargebee using charge items
func (s *InvoiceService) CreateInvoice(ctx context.Context, req *InvoiceCreateRequest) (*InvoiceResponse, error) {
	s.Logger.Info(ctx, "creating invoice in Chargebee",
		"customer_id", req.CustomerID,
		"auto_collection", req.AutoCollection,
		"line_items_count", len(req.LineItems))

	// Prepare request params
	createParams := &chargebeeInvoice.CreateForChargeItemsAndChargesRequestParams{
		CustomerId:     req.CustomerID,
		AutoCollection: enum.AutoCollection(req.AutoCollection),
	}

	// Add item prices (line items)
	if len(req.LineItems) > 0 {
		itemPrices := make([]*chargebeeInvoice.CreateForChargeItemsAndChargesItemPriceParams, 0, len(req.LineItems))
		for _, item := range req.LineItems {
			if item.Quantity > math.MaxInt32 || item.Quantity < math.MinInt32 {
				return nil, ierr.NewError("line item quantity exceeds Chargebee's supported range").
					WithHint("Quantity must fit in a 32-bit integer for Chargebee").
					Mark(ierr.ErrValidation)
			}
			itemPrice := &chargebeeInvoice.CreateForChargeItemsAndChargesItemPriceParams{
				ItemPriceId: item.ItemPriceID,
				Quantity:    lo.ToPtr(int32(item.Quantity)),
			}

			if item.UnitAmount > 0 {
				itemPrice.UnitPrice = lo.ToPtr(item.UnitAmount)
			}

			if item.DateFrom != nil {
				itemPrice.DateFrom = lo.ToPtr(item.DateFrom.Unix())
			}

			if item.DateTo != nil {
				itemPrice.DateTo = lo.ToPtr(item.DateTo.Unix())
			}

			itemPrices = append(itemPrices, itemPrice)
		}
		createParams.ItemPrices = itemPrices
	}

	// Add optional dates
	if req.Date != nil {
		createParams.InvoiceDate = lo.ToPtr(req.Date.Unix())
	}

	// Create invoice using client wrapper
	result, err := s.Client.CreateInvoice(ctx, createParams)
	if err != nil {
		s.Logger.Error(ctx, "failed to create invoice in Chargebee",
			"customer_id", req.CustomerID,
			"error", err)
		return nil, ierr.NewError("failed to create invoice in Chargebee").
			WithReportableDetails(map[string]interface{}{
				"error":       err.Error(),
				"customer_id": req.CustomerID,
			}).
			WithHint("Check Chargebee API credentials and invoice data").
			Mark(ierr.ErrValidation)
	}

	invoiceData := result.Invoice

	s.Logger.Info(ctx, "successfully created invoice in Chargebee",
		"invoice_id", invoiceData.Id,
		"customer_id", invoiceData.CustomerId,
		"status", invoiceData.Status,
		"total", invoiceData.Total)

	// Convert to our DTO format
	invoiceResponse := &InvoiceResponse{
		ID:              invoiceData.Id,
		CustomerID:      invoiceData.CustomerId,
		Status:          string(invoiceData.Status),
		AutoCollection:  req.AutoCollection, // Use the request value since API doesn't return it
		Total:           invoiceData.Total,
		AmountDue:       invoiceData.AmountDue,
		AmountPaid:      invoiceData.AmountPaid,
		CurrencyCode:    invoiceData.CurrencyCode,
		Date:            time.Unix(invoiceData.Date, 0),
		CreatedAt:       time.Unix(invoiceData.GeneratedAt, 0), // Use GeneratedAt as CreatedAt
		UpdatedAt:       time.Unix(invoiceData.UpdatedAt, 0),
		ResourceVersion: invoiceData.ResourceVersion,
	}

	if invoiceData.DueDate > 0 {
		dueDate := time.Unix(invoiceData.DueDate, 0)
		invoiceResponse.DueDate = &dueDate
	}

	// Convert line items if present
	if len(invoiceData.LineItems) > 0 {
		lineItems := make([]InvoiceLineItemResponse, 0, len(invoiceData.LineItems))
		for _, item := range invoiceData.LineItems {
			lineItem := InvoiceLineItemResponse{
				ID:          item.Id,
				ItemPriceID: item.EntityId, // EntityId contains the item price ID
				EntityType:  string(item.EntityType),
				Quantity:    int(item.Quantity),
				UnitAmount:  item.UnitAmount,
				Amount:      item.Amount,
				Description: item.Description,
				DateFrom:    time.Unix(item.DateFrom, 0),
				DateTo:      time.Unix(item.DateTo, 0),
			}
			lineItems = append(lineItems, lineItem)
		}
		invoiceResponse.LineItems = lineItems
	}

	return invoiceResponse, nil
}

// SyncInvoiceToChargebee syncs a FlexPrice invoice to Chargebee
func (s *InvoiceService) SyncInvoiceToChargebee(
	ctx context.Context,
	req ChargebeeInvoiceSyncRequest,
) (*ChargebeeInvoiceSyncResponse, error) {
	s.Logger.Info(ctx, "starting Chargebee invoice sync",
		"invoice_id", req.InvoiceID)

	// Step 1: Check if Chargebee connection exists
	if !s.Client.HasChargebeeConnection(ctx) {
		return nil, ierr.NewError("Chargebee connection not available").
			WithHint("Chargebee integration must be configured for invoice sync").
			Mark(ierr.ErrNotFound)
	}

	// Step 2: Get FlexPrice invoice
	flexInvoice, err := s.InvoiceRepo.Get(ctx, req.InvoiceID)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to get FlexPrice invoice").
			Mark(ierr.ErrDatabase)
	}

	// Step 3: Check if invoice is already synced to avoid duplicates
	existingMapping, err := s.GetExistingChargebeeMapping(ctx, req.InvoiceID)
	if err != nil && !ierr.IsNotFound(err) {
		return nil, err
	}

	var chargebeeInvoiceID string
	if existingMapping != nil {
		chargebeeInvoiceID = existingMapping.ProviderEntityID
		s.Logger.Info(ctx, "invoice already synced to Chargebee",
			"invoice_id", req.InvoiceID,
			"chargebee_invoice_id", chargebeeInvoiceID)

		s.syncChargebeeInvoiceNumber(ctx, flexInvoice, chargebeeInvoiceID)

		// Fetch existing invoice details and return
		invoiceResp, err := s.RetrieveInvoice(ctx, chargebeeInvoiceID)
		if err != nil {
			return nil, err
		}
		return &ChargebeeInvoiceSyncResponse{
			ChargebeeInvoiceID: invoiceResp.ID,
			Status:             invoiceResp.Status,
			Total:              invoiceResp.Total,
			AmountDue:          invoiceResp.AmountDue,
			CurrencyCode:       invoiceResp.CurrencyCode,
		}, nil
	}

	// Step 4: Ensure customer is synced to Chargebee
	flexpriceCustomer, err := s.CustomerSvc.EnsureCustomerSyncedToChargebee(ctx, flexInvoice.CustomerID)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to sync customer to Chargebee").
			Mark(ierr.ErrInternal)
	}

	chargebeeCustomerID := flexpriceCustomer.Metadata["chargebee_customer_id"]
	if chargebeeCustomerID == "" {
		// Try to get from entity mapping if not in metadata
		chargebeeCustomerID, err = s.CustomerSvc.GetChargebeeCustomerID(ctx, flexInvoice.CustomerID)
		if err != nil {
			return nil, ierr.WithError(err).
				WithHint("Failed to get Chargebee customer ID").
				Mark(ierr.ErrInternal)
		}
	}

	s.Logger.Info(ctx, "customer synced to Chargebee",
		"customer_id", flexInvoice.CustomerID,
		"chargebee_customer_id", chargebeeCustomerID)

	// Step 5: Check if customer has payment method and set auto_collection accordingly
	hasPaymentMethod, err := s.customerHasPaymentMethod(ctx, chargebeeCustomerID)
	if err != nil {
		s.Logger.Info(context.Background(), "failed to check customer payment method, defaulting to auto_collection off",
			"error", err,
			"chargebee_customer_id", chargebeeCustomerID)
		hasPaymentMethod = false
	}

	autoCollection := "off"
	if hasPaymentMethod {
		autoCollection = "on"
	}

	s.Logger.Info(ctx, "determined auto_collection setting",
		"chargebee_customer_id", chargebeeCustomerID,
		"has_payment_method", hasPaymentMethod,
		"auto_collection", autoCollection)

	// Step 6: Build line items with Chargebee item price IDs
	lineItems, err := s.buildLineItems(ctx, flexInvoice)
	if err != nil {
		return nil, err
	}

	if len(lineItems) == 0 {
		return nil, ierr.NewError("invoice has no line items").
			WithHint("Cannot create Chargebee invoice without line items").
			Mark(ierr.ErrValidation)
	}

	// Step 7: Create invoice in Chargebee
	invoiceReq := &InvoiceCreateRequest{
		CustomerID:     chargebeeCustomerID,
		AutoCollection: autoCollection,
		LineItems:      lineItems,
	}

	// Set invoice date if available (use FinalizedAt or CreatedAt)
	if flexInvoice.FinalizedAt != nil {
		invoiceReq.Date = flexInvoice.FinalizedAt
	} else {
		// Use CreatedAt as fallback
		createdAt := flexInvoice.CreatedAt
		invoiceReq.Date = &createdAt
	}

	chargebeeInvoice, err := s.CreateInvoice(ctx, invoiceReq)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to create invoice in Chargebee").
			Mark(ierr.ErrInternal)
	}

	chargebeeInvoiceID = chargebeeInvoice.ID
	s.Logger.Info(ctx, "successfully created invoice in Chargebee",
		"invoice_id", req.InvoiceID,
		"chargebee_invoice_id", chargebeeInvoiceID)

	// Step 8: Create entity integration mapping
	if err := s.LinkInvoiceMapping(ctx, req.InvoiceID, chargebeeInvoiceID); err != nil {
		s.Logger.Error(ctx, "failed to create invoice mapping",
			"error", err,
			"invoice_id", req.InvoiceID,
			"chargebee_invoice_id", chargebeeInvoiceID)
		// Don't fail the sync, just log the error
	}

	// Step 9: Build and return response
	return &ChargebeeInvoiceSyncResponse{
		ChargebeeInvoiceID: chargebeeInvoice.ID,
		Status:             chargebeeInvoice.Status,
		Total:              chargebeeInvoice.Total,
		AmountDue:          chargebeeInvoice.AmountDue,
		CurrencyCode:       chargebeeInvoice.CurrencyCode,
	}, nil
}

// buildLineItems converts FlexPrice line items to Chargebee format
// Maps FlexPrice price IDs to Chargebee item price IDs using entity mapping
func (s *InvoiceService) buildLineItems(ctx context.Context, flexInvoice *invoice.Invoice) ([]InvoiceLineItem, error) {
	lineItems := make([]InvoiceLineItem, 0)

	for _, item := range flexInvoice.LineItems {
		// Skip zero-amount items
		if item.Amount.IsZero() {
			s.Logger.Debug(ctx, "skipping zero-amount line item",
				"invoice_id", flexInvoice.ID,
				"line_item_id", item.ID)
			continue
		}

		// All-or-nothing: non-zero line items must have a valid price mapping.
		if item.PriceID == nil || *item.PriceID == "" {
			return nil, ierr.NewError("invoice line item has no price ID").
				WithHint("Non-zero invoice line items must include a valid price ID for Chargebee sync").
				WithReportableDetails(map[string]interface{}{
					"invoice_id":   flexInvoice.ID,
					"line_item_id": item.ID,
				}).
				Mark(ierr.ErrValidation)
		}

		// Get Chargebee item price ID AND check if it's tiered
		chargebeeItemPriceID, isTiered, err := s.getOrCreateChargebeeItemPriceIDAndCheckTiered(ctx, *item.PriceID)
		if err != nil {
			return nil, ierr.WithError(err).
				WithHint("Failed to resolve Chargebee item price for invoice line item; aborting sync to avoid partial invoice").
				WithReportableDetails(map[string]interface{}{
					"invoice_id":   flexInvoice.ID,
					"line_item_id": item.ID,
					"price_id":     *item.PriceID,
				}).
				Mark(ierr.ErrInternal)
		}

		lineItem := InvoiceLineItem{
			ItemPriceID: chargebeeItemPriceID,
		}

		// CRITICAL: Different handling based on pricing model
		if isTiered {
			// For tiered/volume/stairstep pricing: Send ONLY quantity, let Chargebee calculate
			// NOTE: Chargebee's calculation may differ slightly due to tier precision rounding
			lineItem.Quantity = int(item.Quantity.IntPart())
			// DO NOT set UnitAmount - Chargebee will reject it
			s.Logger.Debug(ctx, "tiered price line item - using quantity only",
				"item_price_id", chargebeeItemPriceID,
				"quantity", lineItem.Quantity,
				"flexprice_amount", item.Amount.String())
		} else {
			// For flat_fee/per_unit/package pricing: Use Quantity=1 + exact amount for precision
			// This ensures exact amount matching with FlexPrice's calculation
			lineItem.Quantity = 1
			lineItem.UnitAmount = convertAmountToSmallestUnit(item.Amount.InexactFloat64(), flexInvoice.Currency)
			s.Logger.Debug(ctx, "non-tiered price line item - using exact amount",
				"item_price_id", chargebeeItemPriceID,
				"quantity", 1,
				"unit_amount", lineItem.UnitAmount,
				"flexprice_amount", item.Amount.String())
		}

		// Add description if available (use DisplayName or PlanDisplayName)
		if item.DisplayName != nil && *item.DisplayName != "" {
			lineItem.Description = *item.DisplayName
		} else if item.PlanDisplayName != nil && *item.PlanDisplayName != "" {
			lineItem.Description = *item.PlanDisplayName
		}

		// Add date range if available
		if item.PeriodStart != nil {
			lineItem.DateFrom = item.PeriodStart
		}
		if item.PeriodEnd != nil {
			lineItem.DateTo = item.PeriodEnd
		}

		lineItems = append(lineItems, lineItem)
	}

	return lineItems, nil
}

// getOrCreateChargebeeItemPriceIDAndCheckTiered retrieves a mapped Chargebee item price ID,
// or creates one on-the-fly when mapping is missing (e.g. prices created before Chargebee setup).
func (s *InvoiceService) getOrCreateChargebeeItemPriceIDAndCheckTiered(ctx context.Context, flexPriceID string) (string, bool, error) {
	itemPriceID, isTiered, err := s.getChargebeeItemPriceIDAndCheckTiered(ctx, flexPriceID)
	if err == nil {
		return itemPriceID, isTiered, nil
	}
	if !ierr.IsNotFound(err) {
		return "", false, err
	}

	s.Logger.Info(ctx, "Chargebee item price mapping missing, creating on-the-fly",
		"flexprice_price_id", flexPriceID)

	if createErr := s.createChargebeeItemPriceForPrice(ctx, flexPriceID); createErr != nil {
		return "", false, createErr
	}

	return s.getChargebeeItemPriceIDAndCheckTiered(ctx, flexPriceID)
}

func (s *InvoiceService) createChargebeeItemPriceForPrice(ctx context.Context, flexPriceID string) error {
	if s.PriceRepo == nil {
		return ierr.NewError("price repository not available").
			WithHint("Unable to create Chargebee item price mapping").
			Mark(ierr.ErrInternal)
	}
	if s.PlanSyncSvc == nil {
		return ierr.NewError("chargebee plan sync service not available").
			WithHint("Unable to create Chargebee item price mapping").
			Mark(ierr.ErrInternal)
	}

	p, err := s.PriceRepo.Get(ctx, flexPriceID)
	if err != nil {
		return ierr.WithError(err).
			WithHint("Failed to get FlexPrice price for Chargebee item price creation").
			Mark(ierr.ErrDatabase)
	}

	syntheticPlan := &plan.Plan{
		ID:          p.EntityID,
		Name:        p.DisplayName,
		Description: p.Description,
	}
	if syntheticPlan.Name == "" {
		syntheticPlan.Name = p.ID
	}

	if err := s.PlanSyncSvc.SyncPlanToChargebee(ctx, syntheticPlan, []*price.Price{p}); err != nil {
		return ierr.WithError(err).
			WithHint("Failed to create missing Chargebee item price mapping via plan sync").
			Mark(ierr.ErrInternal)
	}

	return nil
}

// getChargebeeItemPriceIDAndCheckTiered retrieves the Chargebee item price ID and checks if it uses tiered pricing
func (s *InvoiceService) getChargebeeItemPriceIDAndCheckTiered(ctx context.Context, flexPriceID string) (string, bool, error) {
	if flexPriceID == "" {
		return "", false, ierr.NewError("price ID is required").
			WithHint("Line item must have a price ID").
			Mark(ierr.ErrValidation)
	}

	// Query entity mapping table for price ID
	conn, err := s.Client.GetConnection(ctx)
	if err != nil {
		return "", false, err
	}

	filter := types.NewEntityIntegrationMappingFilter()
	filter.EntityID = flexPriceID
	filter.EntityType = types.IntegrationEntityTypeItemPrice
	filter.ProviderTypes = []string{string(types.SecretProviderChargebee)}
	filter.ConnectionID = conn.ID

	mappings, err := s.EntityIntegrationMappingRepo.List(ctx, filter)
	if err != nil {
		return "", false, ierr.WithError(err).
			WithHint("Failed to get Chargebee item price mapping").
			Mark(ierr.ErrDatabase)
	}

	if len(mappings) == 0 {
		return "", false, ierr.NewError("Chargebee item price not found for FlexPrice price").
			WithHint("Price must be synced to Chargebee before creating invoice").
			WithReportableDetails(map[string]interface{}{
				"flexprice_price_id": flexPriceID,
			}).
			Mark(ierr.ErrNotFound)
	}

	chargebeeItemPriceID := mappings[0].ProviderEntityID

	// Fetch the item price from Chargebee to check its pricing model
	result, err := s.Client.RetrieveItemPrice(ctx, chargebeeItemPriceID)
	if err != nil {
		s.Logger.Info(ctx, "failed to retrieve item price from Chargebee, assuming flat_fee",
			"item_price_id", chargebeeItemPriceID,
			"error", err)
		// Fallback: assume flat_fee if we can't fetch
		return chargebeeItemPriceID, false, nil
	}

	pricingModel := string(result.ItemPrice.PricingModel)
	isTiered := pricingModel == "tiered" || pricingModel == "volume" || pricingModel == "stairstep"

	s.Logger.Debug(ctx, "retrieved pricing model for item price",
		"item_price_id", chargebeeItemPriceID,
		"pricing_model", pricingModel,
		"is_tiered", isTiered)

	return chargebeeItemPriceID, isTiered, nil
}

func (s *InvoiceService) GetExistingChargebeeMapping(ctx context.Context, invoiceID string) (*entityintegrationmapping.EntityIntegrationMapping, error) {
	conn, err := s.Client.GetConnection(ctx)
	if err != nil {
		return nil, err
	}

	filter := types.NewEntityIntegrationMappingFilter()
	filter.EntityID = invoiceID
	filter.EntityType = types.IntegrationEntityTypeInvoice
	filter.ProviderTypes = []string{string(types.SecretProviderChargebee)}
	filter.ConnectionID = conn.ID

	mappings, err := s.EntityIntegrationMappingRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	if len(mappings) == 0 {
		return nil, ierr.NewError("invoice mapping not found").
			Mark(ierr.ErrNotFound)
	}

	return mappings[0], nil
}

// LinkInvoiceMapping records which Chargebee invoice a Flexprice invoice corresponds
// to. Idempotent: a second call for an already-mapped invoice is a no-op, so the
// itemised sync and a hosted checkout completing can both call it safely.
func (s *InvoiceService) LinkInvoiceMapping(ctx context.Context, invoiceID, chargebeeInvoiceID string) error {
	if invoiceID == "" || chargebeeInvoiceID == "" {
		return nil
	}

	existing, err := s.GetExistingChargebeeMapping(ctx, invoiceID)
	if err != nil && !ierr.IsNotFound(err) {
		return err
	}

	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return ierr.WithError(err).
			WithHint("Failed to get invoice for Chargebee mapping").
			Mark(ierr.ErrDatabase)
	}

	if existing != nil {
		if existing.ProviderEntityID != chargebeeInvoiceID {
			s.Logger.Info(ctx, "invoice already mapped to a different chargebee invoice, leaving it",
				"invoice_id", invoiceID,
				"mapped_chargebee_invoice_id", existing.ProviderEntityID,
				"incoming_chargebee_invoice_id", chargebeeInvoiceID)
		}
		// The mapping is the truth, not the incoming id.
		s.syncChargebeeInvoiceNumber(ctx, inv, existing.ProviderEntityID)
		return nil
	}

	conn, err := s.Client.GetConnection(ctx)
	if err != nil {
		return err
	}

	mapping := &entityintegrationmapping.EntityIntegrationMapping{
		ID:               types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ENTITY_INTEGRATION_MAPPING),
		EntityType:       types.IntegrationEntityTypeInvoice,
		EntityID:         invoiceID,
		ProviderType:     string(types.SecretProviderChargebee),
		ProviderEntityID: chargebeeInvoiceID,
		EnvironmentID:    inv.EnvironmentID,
		BaseModel:        types.GetDefaultBaseModel(ctx),
		ConnectionID:     lo.ToPtr(conn.ID),
	}
	mapping.TenantID = inv.TenantID

	if err := s.EntityIntegrationMappingRepo.Create(ctx, mapping); err != nil {
		return ierr.WithError(err).
			WithHint("Failed to create invoice mapping").
			Mark(ierr.ErrDatabase)
	}

	s.Logger.Info(ctx, "linked flexprice invoice to chargebee invoice",
		"invoice_id", invoiceID,
		"chargebee_invoice_id", chargebeeInvoiceID)

	s.syncChargebeeInvoiceNumber(ctx, inv, chargebeeInvoiceID)
	return nil
}

// syncChargebeeInvoiceNumber is the best-effort wrapper the linking path uses: a
// number that cannot be adopted (the unique index rejects it, say) must not make
// the mapping itself look like it failed.
func (s *InvoiceService) syncChargebeeInvoiceNumber(ctx context.Context, flex *invoice.Invoice, chargebeeInvoiceID string) {
	if err := s.writeChargebeeInvoiceMetadata(ctx, flex, chargebeeInvoiceID); err != nil {
		s.Logger.Error(ctx, "failed to adopt chargebee invoice number",
			"error", err,
			"invoice_id", flex.ID,
			"chargebee_invoice_id", chargebeeInvoiceID)
	}
}

func (s *InvoiceService) writeChargebeeInvoiceMetadata(ctx context.Context, flex *invoice.Invoice, chargebeeInvoiceID string) error {
	if flex == nil || chargebeeInvoiceID == "" {
		return nil
	}
	if lo.FromPtr(flex.InvoiceNumber) == chargebeeInvoiceID &&
		flex.Metadata["chargebee_invoice_id"] == chargebeeInvoiceID {
		return nil
	}

	if flex.Metadata == nil {
		flex.Metadata = types.Metadata{}
	}
	if current := lo.FromPtr(flex.InvoiceNumber); current != "" && current != chargebeeInvoiceID {
		if _, kept := flex.Metadata["flexprice_invoice_number"]; !kept {
			flex.Metadata["flexprice_invoice_number"] = current
		}
	}

	flex.InvoiceNumber = lo.ToPtr(chargebeeInvoiceID)
	flex.Metadata["chargebee_invoice_id"] = chargebeeInvoiceID
	return s.InvoiceRepo.Update(ctx, flex)
}

// GetInvoicePDFURL mints a signed link to Chargebee's rendering of a Flexprice
// invoice. Links expire in an hour, so they are minted per request.
func (s *InvoiceService) GetInvoicePDFURL(ctx context.Context, flexpriceInvoiceID string) (string, error) {
	mapping, err := s.GetExistingChargebeeMapping(ctx, flexpriceInvoiceID)
	if err != nil {
		return "", err
	}

	download, err := s.Client.RetrieveInvoicePDF(ctx, mapping.ProviderEntityID)
	if err != nil {
		return "", err
	}

	s.Logger.Info(ctx, "minted chargebee invoice pdf link",
		"invoice_id", flexpriceInvoiceID,
		"chargebee_invoice_id", mapping.ProviderEntityID,
		"valid_till", download.ValidTill)
	return download.DownloadUrl, nil
}

// customerHasPaymentMethod checks if a Chargebee customer has a payment method
func (s *InvoiceService) customerHasPaymentMethod(ctx context.Context, chargebeeCustomerID string) (bool, error) {
	customer, err := s.Client.RetrieveCustomer(ctx, chargebeeCustomerID)
	if err != nil {
		return false, ierr.WithError(err).
			WithHint("Failed to retrieve customer from Chargebee").
			Mark(ierr.ErrInternal)
	}

	// Check if customer has a primary payment source or payment method
	hasPaymentMethod := customer.PrimaryPaymentSourceId != "" || customer.PaymentMethod != nil

	return hasPaymentMethod, nil
}

// RetrieveInvoice retrieves an invoice from Chargebee
func (s *InvoiceService) RetrieveInvoice(ctx context.Context, invoiceID string) (*InvoiceResponse, error) {
	s.Logger.Info(ctx, "retrieving invoice from Chargebee",
		"invoice_id", invoiceID)

	// Retrieve invoice using client wrapper
	result, err := s.Client.RetrieveInvoice(ctx, invoiceID, &chargebeeInvoice.RetrieveRequestParams{})
	if err != nil {
		s.Logger.Error(ctx, "failed to retrieve invoice from Chargebee",
			"invoice_id", invoiceID,
			"error", err)
		return nil, ierr.NewError("failed to retrieve invoice from Chargebee").
			WithReportableDetails(map[string]interface{}{
				"error":      err.Error(),
				"invoice_id": invoiceID,
			}).
			WithHint("Check if invoice exists in Chargebee").
			Mark(ierr.ErrNotFound)
	}

	invoiceData := result.Invoice

	s.Logger.Info(ctx, "successfully retrieved invoice from Chargebee",
		"invoice_id", invoiceData.Id,
		"customer_id", invoiceData.CustomerId)

	// Convert to our DTO format
	invoiceResponse := &InvoiceResponse{
		ID:              invoiceData.Id,
		CustomerID:      invoiceData.CustomerId,
		Status:          string(invoiceData.Status),
		AutoCollection:  "", // Not available in invoice object
		Total:           invoiceData.Total,
		AmountDue:       invoiceData.AmountDue,
		AmountPaid:      invoiceData.AmountPaid,
		CurrencyCode:    invoiceData.CurrencyCode,
		Date:            time.Unix(invoiceData.Date, 0),
		CreatedAt:       time.Unix(invoiceData.GeneratedAt, 0), // Use GeneratedAt as CreatedAt
		UpdatedAt:       time.Unix(invoiceData.UpdatedAt, 0),
		ResourceVersion: invoiceData.ResourceVersion,
	}

	if invoiceData.DueDate > 0 {
		dueDate := time.Unix(invoiceData.DueDate, 0)
		invoiceResponse.DueDate = &dueDate
	}

	// Convert line items if present
	if len(invoiceData.LineItems) > 0 {
		lineItems := make([]InvoiceLineItemResponse, 0, len(invoiceData.LineItems))
		for _, item := range invoiceData.LineItems {
			lineItem := InvoiceLineItemResponse{
				ID:          item.Id,
				ItemPriceID: item.EntityId, // EntityId contains the item price ID
				EntityType:  string(item.EntityType),
				Quantity:    int(item.Quantity),
				UnitAmount:  item.UnitAmount,
				Amount:      item.Amount,
				Description: item.Description,
				DateFrom:    time.Unix(item.DateFrom, 0),
				DateTo:      time.Unix(item.DateTo, 0),
			}
			lineItems = append(lineItems, lineItem)
		}
		invoiceResponse.LineItems = lineItems
	}

	return invoiceResponse, nil
}

// ReconcileInvoicePayment reconciles an invoice payment when a payment succeeds in Chargebee
// This is called from the webhook handler after a payment_succeeded event
// This method replicates the logic from invoiceService.ReconcilePaymentStatus but uses repositories directly
func (s *InvoiceService) ReconcileInvoicePayment(ctx context.Context, invoiceID string, paymentAmount decimal.Decimal) error {
	s.Logger.Info(ctx, "starting payment reconciliation with invoice",
		"invoice_id", invoiceID,
		"payment_amount", paymentAmount.String())

	// Get the invoice using repository
	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		s.Logger.Error(ctx, "failed to get invoice for reconciliation",
			"error", err,
			"invoice_id", invoiceID)
		return err
	}

	// Calculate new amounts (matching ReconcilePaymentStatus logic)
	newAmountPaid := inv.AmountPaid.Add(paymentAmount)

	// Determine payment status based on amounts
	var newPaymentStatus types.PaymentStatus
	var newAmountRemaining decimal.Decimal

	// Check if invoice is overpaid
	if newAmountPaid.GreaterThan(inv.AmountDue) {
		newPaymentStatus = types.PaymentStatusOverpaid
		// For overpaid invoices, amount_remaining is always 0
		newAmountRemaining = decimal.Zero
	} else if newAmountPaid.Equal(inv.AmountDue) {
		newPaymentStatus = types.PaymentStatusSucceeded
		newAmountRemaining = decimal.Zero
	} else {
		newPaymentStatus = types.PaymentStatusPending
		newAmountRemaining = inv.AmountDue.Sub(newAmountPaid)
	}

	s.Logger.Info(ctx, "calculated new amounts for reconciliation",
		"invoice_id", invoiceID,
		"payment_amount", paymentAmount.String(),
		"new_amount_paid", newAmountPaid.String(),
		"new_amount_remaining", newAmountRemaining.String(),
		"new_payment_status", newPaymentStatus)

	// Update invoice using repository
	inv.AmountPaid = newAmountPaid
	inv.AmountRemaining = newAmountRemaining
	inv.PaymentStatus = newPaymentStatus

	// Set PaidAt timestamp if payment succeeded or overpaid (and not already set)
	if (newPaymentStatus == types.PaymentStatusSucceeded || newPaymentStatus == types.PaymentStatusOverpaid) && inv.PaidAt == nil {
		now := clock.Now()
		inv.PaidAt = &now
	}

	err = s.InvoiceRepo.Update(ctx, inv)
	if err != nil {
		s.Logger.Error(ctx, "failed to update invoice payment status",
			"error", err,
			"invoice_id", invoiceID)
		return err
	}

	s.Logger.Info(ctx, "successfully reconciled invoice",
		"invoice_id", invoiceID,
		"payment_amount", paymentAmount.String(),
		"new_payment_status", newPaymentStatus)

	return nil
}

// GetFlexPriceInvoiceIDByChargebeeInvoiceID retrieves the FlexPrice invoice ID from entity mapping
func (s *InvoiceService) GetFlexPriceInvoiceIDByChargebeeInvoiceID(ctx context.Context, chargebeeInvoiceID string) (string, error) {
	conn, err := s.Client.GetConnection(ctx)
	if err != nil {
		return "", err
	}

	filter := types.NewEntityIntegrationMappingFilter()
	filter.ProviderEntityIDs = []string{chargebeeInvoiceID}
	filter.ProviderTypes = []string{string(types.SecretProviderChargebee)}
	filter.ConnectionID = conn.ID
	filter.EntityType = types.IntegrationEntityTypeInvoice

	mappings, err := s.EntityIntegrationMappingRepo.List(ctx, filter)
	if err != nil {
		return "", ierr.WithError(err).
			WithHint("Failed to get FlexPrice invoice mapping").
			Mark(ierr.ErrDatabase)
	}

	if len(mappings) == 0 {
		return "", ierr.NewError("FlexPrice invoice not found for Chargebee invoice").
			WithHint("Chargebee invoice not synced to FlexPrice").
			WithReportableDetails(map[string]interface{}{
				"chargebee_invoice_id": chargebeeInvoiceID,
			}).
			Mark(ierr.ErrNotFound)
	}

	return mappings[0].EntityID, nil
}

// ProcessChargebeePaymentFromWebhook processes a Chargebee payment and creates a FlexPrice payment record
func (s *InvoiceService) ProcessChargebeePaymentFromWebhook(
	ctx context.Context,
	req ChargebeeWebhookPaymentRequest,
) error {
	s.Logger.Info(ctx, "processing Chargebee payment from webhook",
		"flexprice_invoice_id", req.FlexpriceInvoiceID,
		"chargebee_invoice_id", req.ChargebeeInvoiceID,
		"chargebee_transaction_id", req.ChargebeeTransactionID,
		"amount", req.Amount.String(),
		"currency", req.Currency)

	// Step 1: Check if payment already exists (idempotency check)
	// This prevents duplicate payment records when Chargebee retries webhooks
	exists, err := s.PaymentExistsByGatewayPaymentID(ctx, req.ChargebeeTransactionID)
	if err != nil {
		s.Logger.Error(ctx, "failed to check if payment exists by gateway payment ID",
			"error", err,
			"chargebee_transaction_id", req.ChargebeeTransactionID)
		// Continue processing on error - fail-safe behavior
	} else if exists {
		s.Logger.Info(ctx, "payment already exists for this Chargebee transaction, skipping",
			"chargebee_transaction_id", req.ChargebeeTransactionID,
			"chargebee_invoice_id", req.ChargebeeInvoiceID,
			"flexprice_invoice_id", req.FlexpriceInvoiceID)
		return nil
	}

	// Step 2: Get FlexPrice invoice using repository
	inv, err := s.InvoiceRepo.Get(ctx, req.FlexpriceInvoiceID)
	if err != nil {
		s.Logger.Error(ctx, "failed to get FlexPrice invoice",
			"error", err,
			"flexprice_invoice_id", req.FlexpriceInvoiceID)
		return ierr.WithError(err).
			WithHint("Failed to get FlexPrice invoice").
			Mark(ierr.ErrDatabase)
	}

	// Step 3: Check if invoice is already succeeded (secondary check)
	if inv.PaymentStatus == types.PaymentStatusSucceeded {
		s.Logger.Info(ctx, "invoice already succeeded, skipping duplicate payment",
			"flexprice_invoice_id", req.FlexpriceInvoiceID,
			"chargebee_invoice_id", req.ChargebeeInvoiceID)
		return nil
	}

	if err := validateWebhookPaymentForInvoice(req, inv); err != nil {
		s.Logger.Error(ctx, "chargebee payment does not match flexprice invoice, not recording it",
			"error", err,
			"flexprice_invoice_id", req.FlexpriceInvoiceID,
			"chargebee_transaction_id", req.ChargebeeTransactionID,
			"amount", req.Amount.String(),
			"currency", req.Currency,
			"invoice_currency", inv.Currency)
		return err
	}

	// Step 3: Create payment record in FlexPrice
	now := clock.Now()
	methodType, mapped := paymentMethodTypeFor(enum.PaymentMethod(req.PaymentMethod))
	if !mapped {
		methodType = types.PaymentMethodTypeCard
		s.Logger.Info(ctx, "unmapped chargebee payment method, recording as card",
			"chargebee_payment_method", req.PaymentMethod,
			"chargebee_transaction_id", req.ChargebeeTransactionID)
	}

	createPaymentReq := dto.CreatePaymentRequest{
		IdempotencyKey:    req.ChargebeeTransactionID, // Use transaction ID as idempotency key to prevent duplicates
		Amount:            req.Amount,
		Currency:          req.Currency,
		PaymentMethodType: methodType,
		PaymentGateway:    lo.ToPtr(types.PaymentGatewayTypeChargebee),
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     req.FlexpriceInvoiceID,
		ProcessPayment:    false, // Already processed by Chargebee
		Metadata: types.Metadata{
			"chargebee_transaction_id": req.ChargebeeTransactionID,
			"chargebee_invoice_id":     req.ChargebeeInvoiceID,
			"payment_method":           req.PaymentMethod,
			"source":                   "chargebee_webhook",
		},
	}

	paymentObj, err := s.PaymentService.CreatePayment(ctx, &createPaymentReq)
	if err == nil {
		// Chargebee has already captured it, so the payment is recorded as succeeded.
		paymentObj, err = s.PaymentService.UpdatePayment(ctx, paymentObj.ID, dto.UpdatePaymentRequest{
			PaymentStatus:    lo.ToPtr(string(types.PaymentStatusSucceeded)),
			GatewayPaymentID: &req.ChargebeeTransactionID,
			SucceededAt:      &now,
		})
	}
	if err != nil {
		s.Logger.Error(ctx, "failed to create payment record",
			"error", err,
			"flexprice_invoice_id", req.FlexpriceInvoiceID,
			"chargebee_transaction_id", req.ChargebeeTransactionID)
		return ierr.WithError(err).
			WithHint("Failed to create payment record").
			Mark(ierr.ErrDatabase)
	}

	s.Logger.Info(ctx, "created payment record",
		"payment_id", paymentObj.ID,
		"flexprice_invoice_id", req.FlexpriceInvoiceID,
		"chargebee_transaction_id", req.ChargebeeTransactionID,
		"amount", req.Amount.String())

	// Step 4: Reconcile invoice
	err = s.ReconcileInvoicePayment(ctx, req.FlexpriceInvoiceID, req.Amount)
	if err != nil {
		s.Logger.Error(ctx, "failed to reconcile payment with invoice",
			"error", err,
			"flexprice_invoice_id", req.FlexpriceInvoiceID,
			"amount", req.Amount.String())
		return ierr.WithError(err).
			WithHint("Failed to reconcile invoice payment").
			Mark(ierr.ErrDatabase)
	}

	s.Logger.Info(ctx, "successfully processed Chargebee payment",
		"payment_id", paymentObj.ID,
		"flexprice_invoice_id", req.FlexpriceInvoiceID,
		"chargebee_transaction_id", req.ChargebeeTransactionID)

	return nil
}

// validateWebhookPaymentForInvoice allows a payment to settle part of an invoice, never
// nothing and never in a currency other than the invoice's.
func validateWebhookPaymentForInvoice(req ChargebeeWebhookPaymentRequest, inv *invoice.Invoice) error {
	if req.Amount.IsPositive() && strings.EqualFold(req.Currency, inv.Currency) {
		return nil
	}
	return ierr.NewError("chargebee payment does not match invoice").
		WithHint("The payment amount must be positive and in the invoice currency").
		WithReportableDetails(map[string]interface{}{
			"invoice_id":       inv.ID,
			"amount":           req.Amount.String(),
			"currency":         req.Currency,
			"invoice_currency": inv.Currency,
		}).
		Mark(ierr.ErrValidation)
}

// PaymentExistsByGatewayPaymentID checks if a payment already exists with the given gateway payment ID
// This is used for idempotency checks to prevent duplicate payment records from webhook retries
func (s *InvoiceService) PaymentExistsByGatewayPaymentID(
	ctx context.Context,
	gatewayPaymentID string,
) (bool, error) {
	if gatewayPaymentID == "" {
		return false, nil
	}

	// Create filter to query payments by gateway_payment_id
	filter := types.NewNoLimitPaymentFilter()
	limit := 1
	filter.QueryFilter.Limit = &limit
	filter.GatewayPaymentID = &gatewayPaymentID

	// Query payments using repository
	payments, err := s.PaymentRepo.List(ctx, filter)
	if err != nil {
		return false, err
	}

	// Return true if any payment exists with this gateway payment ID
	return len(payments) > 0, nil
}
