package stripe

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stripe/stripe-go/v82"
	"github.com/stripe/stripe-go/v82/webhook"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/payment"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/idempotency"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
)

const refundLockTTL = 15 * time.Minute

// PaymentService handles Stripe payment operations
type PaymentService struct {
	client         *Client
	customerSvc    *CustomerService
	invoiceSyncSvc *InvoiceSyncService
	priceSyncSvc   *stripePriceSyncService
	invoiceRepo    invoice.Repository
	paymentRepo    payment.Repository
	locker         cache.Locker
	logger         *logger.Logger
}

// buildSyncedLineItems builds one Checkout line item per line item, referencing its
// synced Stripe Product when linked to a Price, else an ad-hoc item; nil falls back.
func (s *PaymentService) buildSyncedLineItems(ctx context.Context, invoiceResp *dto.InvoiceResponse, currency string) ([]*stripe.CheckoutSessionCreateLineItemParams, error) {
	var priced []*dto.InvoiceLineItemResponse
	for _, li := range invoiceResp.LineItems {
		if !li.Amount.IsZero() && li.PriceID != nil {
			priced = append(priced, li)
		}
	}
	if len(priced) == 0 {
		return nil, nil
	}

	// Dedupe by PriceID before syncing — two line items can share a Price (e.g. base
	// charge + usage overage) and would otherwise create two Stripe Products for one.
	uniquePrices := lo.UniqBy(priced, func(li *dto.InvoiceLineItemResponse) string { return *li.PriceID })
	syncItems := make([]priceSyncItem, 0, len(uniquePrices))
	for _, li := range uniquePrices {
		priceID := *li.PriceID
		syncItems = append(syncItems, priceSyncItem{
			PriceID:     priceID,
			DisplayName: lo.FromPtrOr(li.DisplayName, priceID),
		})
	}

	productIDs, err := s.priceSyncSvc.EnsureBulkProductsSynced(ctx, syncItems)
	if err != nil {
		return nil, err
	}

	lineItems := make([]*stripe.CheckoutSessionCreateLineItemParams, 0, len(invoiceResp.LineItems))
	for _, li := range invoiceResp.LineItems {
		if li.Amount.IsZero() {
			continue
		}
		priceData := &stripe.CheckoutSessionCreateLineItemPriceDataParams{
			Currency:   stripe.String(currency),
			UnitAmount: stripe.Int64(types.ToSmallestUnit(li.Amount, currency)),
		}
		if li.PriceID != nil {
			priceData.Product = stripe.String(productIDs[*li.PriceID])
		} else {
			priceData.ProductData = &stripe.CheckoutSessionCreateLineItemPriceDataProductDataParams{
				Name: stripe.String(lo.FromPtrOr(li.DisplayName, "Item")),
			}
		}
		lineItems = append(lineItems, &stripe.CheckoutSessionCreateLineItemParams{PriceData: priceData, Quantity: stripe.Int64(1)})
	}

	return lineItems, nil
}

// stripeCheckoutMaxLineItems is the most line items Checkout accepts in payment mode.
const stripeCheckoutMaxLineItems = 100

// itemizedCheckoutLineItems returns lineItems when they charge exactly amountSmallestUnit,
// adding the invoice's tax as its own line when it is exclusive of the line amounts.
// Otherwise it returns nil and the caller charges one ad-hoc line: Checkout collects the
// sum of the lines, and the webhook only settles a session that charged the payment.
func itemizedCheckoutLineItems(
	lineItems []*stripe.CheckoutSessionCreateLineItemParams,
	totalTax decimal.Decimal,
	amountSmallestUnit int64,
	currency string,
) []*stripe.CheckoutSessionCreateLineItemParams {
	if len(lineItems) == 0 {
		return nil
	}

	linesTotal := checkoutLineItemsTotal(lineItems)
	taxSmallestUnit := types.ToSmallestUnit(totalTax, currency)
	switch {
	case linesTotal == amountSmallestUnit:
	case taxSmallestUnit > 0 && linesTotal+taxSmallestUnit == amountSmallestUnit:
		lineItems = append(lineItems, &stripe.CheckoutSessionCreateLineItemParams{
			PriceData: &stripe.CheckoutSessionCreateLineItemPriceDataParams{
				Currency:    stripe.String(currency),
				UnitAmount:  stripe.Int64(taxSmallestUnit),
				ProductData: &stripe.CheckoutSessionCreateLineItemPriceDataProductDataParams{Name: stripe.String("Tax")},
			},
			Quantity: stripe.Int64(1),
		})
	default:
		return nil
	}

	if len(lineItems) > stripeCheckoutMaxLineItems {
		return nil
	}
	return lineItems
}

// checkoutLineItemsTotal is the smallest-unit amount Checkout charges for lineItems.
func checkoutLineItemsTotal(lineItems []*stripe.CheckoutSessionCreateLineItemParams) int64 {
	var total int64
	for _, li := range lineItems {
		total += *li.PriceData.UnitAmount * *li.Quantity
	}
	return total
}

const checkoutDiscountMetadataKey = "stripe_checkout_discounts"

// stripeCheckoutDiscountEntry is one entry in the JSON array stored under
// Invoice.Metadata[checkoutDiscountMetadataKey].
type stripeCheckoutDiscountEntry struct {
	StripeCouponID string    `json:"stripe_coupon_id"`
	Name           string    `json:"name"`
	AmountOff      int64     `json:"amount_off,omitempty"`
	PercentOff     float64   `json:"percent_off,omitempty"`
	PromotionCode  string    `json:"promotion_code,omitempty"`
	AppliedAt      time.Time `json:"applied_at"`
}

// computeCheckoutDiscount checks the captured session total against the payment it settles.
// A shortfall is accepted only when Stripe recorded a discount on the session that covers it;
// any other amount or currency mismatch is an error, and the payment must stay unsettled.
func computeCheckoutDiscount(session *stripe.CheckoutSession, requestedAmount decimal.Decimal, requestedCurrency string) (decimal.Decimal, string, error) {
	capturedCurrency := string(session.Currency)
	if types.GatewayAmountMatches(session.AmountTotal, capturedCurrency, requestedAmount, requestedCurrency) {
		return decimal.Zero, "", nil
	}

	recordedDiscount := checkoutRecordedDiscount(session)
	discountCoversShortfall := len(session.Discounts) > 0 && recordedDiscount > 0 &&
		types.GatewayAmountMatches(session.AmountTotal+recordedDiscount, capturedCurrency, requestedAmount, requestedCurrency)
	if !discountCoversShortfall {
		return decimal.Zero, "", ierr.NewError("checkout session total does not match the payment").
			WithHint("The captured amount or currency differs from the payment and no discount on the session accounts for it").
			WithReportableDetails(map[string]interface{}{
				"requested_amount":   requestedAmount.String(),
				"requested_currency": requestedCurrency,
				"captured_amount":    session.AmountTotal,
				"captured_currency":  capturedCurrency,
				"recorded_discount":  recordedDiscount,
			}).
			Mark(ierr.ErrValidation)
	}

	entries := make([]stripeCheckoutDiscountEntry, 0, len(session.Discounts))
	for _, d := range session.Discounts {
		if d == nil {
			continue
		}
		entries = append(entries, newStripeCheckoutDiscountEntry(d))
	}

	metadataBytes, err := json.Marshal(entries)
	if err != nil {
		return decimal.Zero, "", ierr.WithError(err).
			WithHint("Failed to encode checkout discount metadata").
			Mark(ierr.ErrInternal)
	}
	return types.FromSmallestUnit(recordedDiscount, capturedCurrency), string(metadataBytes), nil
}

func checkoutRecordedDiscount(session *stripe.CheckoutSession) int64 {
	if session.TotalDetails == nil {
		return 0
	}
	return session.TotalDetails.AmountDiscount
}

func newStripeCheckoutDiscountEntry(d *stripe.CheckoutSessionDiscount) stripeCheckoutDiscountEntry {
	entry := stripeCheckoutDiscountEntry{AppliedAt: clock.Now()}
	if d.Coupon != nil {
		entry.StripeCouponID = d.Coupon.ID
		entry.Name = d.Coupon.Name
		entry.AmountOff = d.Coupon.AmountOff
		entry.PercentOff = d.Coupon.PercentOff
	}
	if d.PromotionCode != nil {
		entry.PromotionCode = d.PromotionCode.Code
	}
	return entry
}

// NewPaymentService creates a new Stripe payment service
func NewPaymentService(
	client *Client,
	customerSvc *CustomerService,
	invoiceSyncSvc *InvoiceSyncService,
	priceSyncSvc *stripePriceSyncService,
	invoiceRepo invoice.Repository,
	paymentRepo payment.Repository,
	locker cache.Locker,
	logger *logger.Logger,
) *PaymentService {
	return &PaymentService{
		client:         client,
		customerSvc:    customerSvc,
		invoiceSyncSvc: invoiceSyncSvc,
		priceSyncSvc:   priceSyncSvc,
		invoiceRepo:    invoiceRepo,
		paymentRepo:    paymentRepo,
		locker:         locker,
		logger:         logger,
	}
}

// reservedStripeMetadataKeys are metadata keys FlexPrice sets itself and relies
// on when a Stripe webhook comes back: they identify which payment, invoice and
// environment the Stripe object belongs to. Caller-supplied metadata must never
// set them, or a webhook would be reconciled against the wrong record.
var reservedStripeMetadataKeys = map[string]struct{}{
	"flexprice_payment_id":  {},
	"flexprice_invoice_id":  {},
	"flexprice_customer_id": {},
	"stripe_invoice_id":     {},
	"environment_id":        {},
	"customer_id":           {},
	"payment_source":        {},
	"payment_type":          {},
	// The setup-intent success webhook makes the payment method the customer's
	// default when this is "true", so it must come from req.SetDefault only.
	"set_default": {},
	// Internal connection fields, previously filtered by the callers.
	"connection_id":   {},
	"connection_name": {},
}

func isReservedStripeMetadataKey(key string) bool {
	_, reserved := reservedStripeMetadataKeys[key]
	return reserved
}

// mergeCallerMetadata copies caller-supplied metadata over the trusted block,
// skipping the keys FlexPrice sets itself. Both Stripe call sites that accept
// caller metadata go through here so the filtering cannot be dropped from one
// of them alone.
func mergeCallerMetadata(trusted map[string]string, caller types.Metadata) map[string]string {
	if trusted == nil {
		trusted = map[string]string{}
	}
	for k, v := range caller {
		if isReservedStripeMetadataKey(k) {
			continue
		}
		trusted[k] = v
	}
	return trusted
}

// CreatePaymentLink creates a Stripe checkout session for payment
func (s *PaymentService) CreatePaymentLink(ctx context.Context, req *CreateStripePaymentLinkRequest, customerService interfaces.CustomerService, invoiceService interfaces.InvoiceService) (*StripePaymentLinkResponse, error) {
	s.logger.Info(ctx, "creating stripe payment link",
		"invoice_id", req.InvoiceID,
		"customer_id", req.CustomerID,
		"amount", req.Amount.String(),
		"currency", req.Currency,
	)

	conn, err := s.client.GetConnection(ctx)
	if err != nil {
		return nil, err
	}
	stripeClient, _, err := s.client.buildStripeClient(conn)
	if err != nil {
		return nil, err
	}

	// Validate invoice and check payment eligibility
	invoiceResp, err := invoiceService.GetInvoice(ctx, req.InvoiceID)
	if err != nil {
		return nil, ierr.NewError("failed to get invoice").
			WithHint("Invoice not found").
			WithReportableDetails(map[string]interface{}{
				"invoice_id": req.InvoiceID,
			}).
			Mark(ierr.ErrNotFound)
	}

	// Validate invoice payment status
	if invoiceResp.PaymentStatus == types.PaymentStatusSucceeded {
		return nil, ierr.NewError("invoice is already paid").
			WithHint("Cannot create payment link for an already paid invoice").
			WithReportableDetails(map[string]interface{}{
				"invoice_id":     req.InvoiceID,
				"payment_status": invoiceResp.PaymentStatus,
			}).
			Mark(ierr.ErrValidation)
	}

	if invoiceResp.InvoiceStatus == types.InvoiceStatusVoided {
		return nil, ierr.NewError("invoice is voided").
			WithHint("Cannot create payment link for a voided invoice").
			WithReportableDetails(map[string]interface{}{
				"invoice_id":     req.InvoiceID,
				"invoice_status": invoiceResp.InvoiceStatus,
			}).
			Mark(ierr.ErrValidation)
	}

	// Validate payment amount against invoice remaining balance
	if req.Amount.GreaterThan(invoiceResp.AmountRemaining) {
		return nil, ierr.NewError("payment amount exceeds invoice remaining balance").
			WithHint("Payment amount cannot be greater than the remaining balance on the invoice").
			WithReportableDetails(map[string]interface{}{
				"invoice_id":        req.InvoiceID,
				"payment_amount":    req.Amount.String(),
				"invoice_remaining": invoiceResp.AmountRemaining.String(),
				"invoice_total":     invoiceResp.AmountDue.String(),
				"invoice_paid":      invoiceResp.AmountPaid.String(),
			}).
			Mark(ierr.ErrValidation)
	}

	// Validate currency matches invoice currency
	if req.Currency != invoiceResp.Currency {
		return nil, ierr.NewError("payment currency does not match invoice currency").
			WithHint("Payment currency must match the invoice currency").
			WithReportableDetails(map[string]interface{}{
				"invoice_id":       req.InvoiceID,
				"payment_currency": req.Currency,
				"invoice_currency": invoiceResp.Currency,
			}).
			Mark(ierr.ErrValidation)
	}

	// Ensure customer is synced to Stripe before creating payment link
	customerResp, err := s.customerSvc.EnsureCustomerSyncedToStripe(ctx, req.CustomerID, customerService)
	if err != nil {
		return nil, err
	}
	stripeCustomerID := customerResp.Customer.Metadata[stripeCustomerIDMetadataKey]

	// Not always cents — e.g. JPY has no decimal places.
	amountSmallestUnit := types.ToSmallestUnit(req.Amount, req.Currency)

	// Build comprehensive product name with all information
	productName := fmt.Sprintf("%s", customerResp.Customer.Name)

	// Build detailed description with all invoice information
	var descriptionParts []string

	// Add invoice information
	invoiceInfo := fmt.Sprintf("Invoice: %s", lo.FromPtrOr(invoiceResp.InvoiceNumber, req.InvoiceID))
	descriptionParts = append(descriptionParts, invoiceInfo)

	// Add invoice total
	totalInfo := fmt.Sprintf("Invoice Total: %s %s", invoiceResp.Total.String(), invoiceResp.Currency)
	descriptionParts = append(descriptionParts, totalInfo)

	// Add items details
	if len(invoiceResp.LineItems) > 0 {
		var itemDetails []string
		for _, lineItem := range invoiceResp.LineItems {
			if lineItem.Amount.IsZero() {
				continue // Skip zero-amount items
			}

			var entityType string
			var itemName string

			// Determine entity type and name using enums
			if lineItem.EntityType != nil {
				switch *lineItem.EntityType {
				case string(types.InvoiceLineItemEntityTypePlan):
					entityType = "Plan"
					itemName = lo.FromPtrOr(lineItem.DisplayName, "")
					if itemName == "" {
						itemName = lo.FromPtrOr(lineItem.PlanDisplayName, "Plan")
					}
				case string(types.InvoiceLineItemEntityTypeAddon):
					entityType = "Add-on"
					itemName = lo.FromPtrOr(lineItem.DisplayName, "Add-on")
				default:
					entityType = "Item"
					itemName = lo.FromPtrOr(lineItem.DisplayName, "Service")
				}
			}
			// Format as "Entity: Name ($Amount)"
			itemDetail := fmt.Sprintf("%s: %s ($%s)", entityType, itemName, lineItem.Amount.String())
			itemDetails = append(itemDetails, itemDetail)
		}

		if len(itemDetails) > 0 {
			descriptionParts = append(descriptionParts, itemDetails...)
		}
	}

	// Join all parts with separators for better readability
	productDescription := strings.Join(descriptionParts, " • ")

	// Real product line items only apply to full payments — Stripe's hosted checkout
	// has no partial-payment concept, so a partial amount stays ad-hoc.
	var lineItems []*stripe.CheckoutSessionCreateLineItemParams
	if conn.IsPriceOutboundEnabled() && req.Amount.Equal(invoiceResp.AmountRemaining) {
		lineItems, err = s.buildSyncedLineItems(ctx, invoiceResp, req.Currency)
		if err != nil {
			return nil, err
		}
		lineItems = itemizedCheckoutLineItems(lineItems, invoiceResp.TotalTax, amountSmallestUnit, req.Currency)
	}
	s.logger.Info(ctx, "resolved payment link line items", "invoice_id", req.InvoiceID, "synced", len(lineItems) > 0)
	if len(lineItems) == 0 {
		lineItems = []*stripe.CheckoutSessionCreateLineItemParams{
			{
				PriceData: &stripe.CheckoutSessionCreateLineItemPriceDataParams{
					Currency: stripe.String(req.Currency),
					ProductData: &stripe.CheckoutSessionCreateLineItemPriceDataProductDataParams{
						Name:        stripe.String(productName),
						Description: stripe.String(productDescription),
					},
					UnitAmount: stripe.Int64(amountSmallestUnit),
				},
				Quantity: stripe.Int64(1),
			},
		}
	}

	// Build metadata for the session
	metadata := map[string]string{
		"flexprice_invoice_id": req.InvoiceID,
		"customer_id":          req.CustomerID,
		"payment_source":       "flexprice",
		"payment_type":         "checkout",
		"flexprice_payment_id": req.PaymentID,
	}

	// Try to get Stripe invoice ID for attachment tracking
	if stripeInvoiceID, err := s.invoiceSyncSvc.GetStripeInvoiceID(ctx, req.InvoiceID); err == nil && stripeInvoiceID != "" {
		metadata["stripe_invoice_id"] = stripeInvoiceID
		s.logger.Info(ctx, "payment link will be tracked for Stripe invoice attachment",
			"flexprice_invoice_id", req.InvoiceID,
			"stripe_invoice_id", stripeInvoiceID)
	} else {
		s.logger.Debug(ctx, "no Stripe invoice found for payment link",
			"flexprice_invoice_id", req.InvoiceID,
			"error", err)
	}

	// Add custom metadata if provided. Reserved keys are skipped rather than
	// overwritten: flexprice_payment_id is the anchor the payment_intent webhook
	// uses to correlate the Stripe payment back to ours, and req.Metadata carries
	// caller-supplied values straight from the create-payment request. Letting a
	// caller set it would point the webhook at a different payment.
	metadata = mergeCallerMetadata(metadata, req.Metadata)

	// Provide default URLs if not provided
	successURL := req.SuccessURL
	if successURL == "" {
		successURL = "https://admin.flexprice.io/"
	}

	cancelURL := req.CancelURL
	if cancelURL == "" {
		cancelURL = "https://admin.flexprice.io/"
	}

	// Create checkout session parameters
	params := &stripe.CheckoutSessionCreateParams{
		LineItems:           lineItems,
		Mode:                stripe.String("payment"),
		AllowPromotionCodes: stripe.Bool(req.AllowPromotionCodes),
		SuccessURL:          stripe.String(successURL),
		CancelURL:           stripe.String(cancelURL),
		Metadata:            metadata,
		Customer:            stripe.String(stripeCustomerID),
		PaymentIntentData: &stripe.CheckoutSessionCreatePaymentIntentDataParams{
			Metadata: metadata,
		},
	}

	if req.SaveCard {
		params.PaymentIntentData = &stripe.CheckoutSessionCreatePaymentIntentDataParams{
			SetupFutureUsage: stripe.String("off_session"),
			Metadata:         metadata,
		}
		s.logger.Info(ctx, "payment link configured to save card",
			"invoice_id", req.InvoiceID,
			"customer_id", req.CustomerID,
		)
	} else {
		s.logger.Info(ctx, "payment link configured for one-time payment only",
			"invoice_id", req.InvoiceID,
			"customer_id", req.CustomerID,
		)
	}

	if req.TaxIDCollectionEnabled {
		params.TaxIDCollection = &stripe.CheckoutSessionCreateTaxIDCollectionParams{
			Enabled: stripe.Bool(true),
		}
	}

	if req.ExpiresAt != nil {
		params.ExpiresAt = stripe.Int64(req.ExpiresAt.Unix())
	}

	// Create the checkout session
	session, err := stripeClient.V1CheckoutSessions.Create(ctx, params)
	if err != nil {
		s.logger.Error(ctx, "failed to create Stripe checkout session",
			"error", err,
			"invoice_id", req.InvoiceID)
		return nil, ierr.NewError("failed to create payment link").
			WithHint("Unable to create Stripe checkout session").
			WithReportableDetails(map[string]interface{}{
				"invoice_id": req.InvoiceID,
				"error":      err.Error(),
			}).
			Mark(ierr.ErrSystem)
	}

	response := &StripePaymentLinkResponse{
		ID:         session.ID,
		PaymentURL: session.URL,
		PaymentIntentID: func() string {
			if session.PaymentIntent != nil {
				return session.PaymentIntent.ID
			}
			return ""
		}(),
		Amount:    req.Amount,
		Currency:  req.Currency,
		Status:    string(session.Status),
		CreatedAt: session.Created,
		PaymentID: "", // Payment ID will be set by the calling code
	}
	if session.ExpiresAt > 0 {
		response.ExpiresAt = lo.ToPtr(time.Unix(session.ExpiresAt, 0).UTC())
	}

	s.logger.Info(ctx, "successfully created stripe payment link",
		"payment_id", response.PaymentID,
		"session_id", session.ID,
		"payment_url", session.URL,
		"invoice_id", req.InvoiceID,
		"amount", req.Amount.String(),
		"currency", req.Currency,
	)

	return response, nil
}

// ChargeSavedPaymentMethod charges a customer using their saved payment method
func (s *PaymentService) ChargeSavedPaymentMethod(ctx context.Context, req *ChargeSavedPaymentMethodRequest, customerService interfaces.CustomerService, invoiceService interfaces.InvoiceService) (*PaymentIntentResponse, error) {
	// Get Stripe client
	stripeClient, _, err := s.client.GetStripeClient(ctx)
	if err != nil {
		return nil, err
	}

	// Ensure customer is synced to Stripe before charging saved payment method
	customerResp, err := s.customerSvc.EnsureCustomerSyncedToStripe(ctx, req.CustomerID, customerService)
	if err != nil {
		return nil, err
	}
	stripeCustomerID := customerResp.Customer.Metadata[stripeCustomerIDMetadataKey]

	// Get invoice to validate payment amount
	invoiceResp, err := invoiceService.GetInvoice(ctx, req.InvoiceID)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to get invoice for payment validation").
			WithReportableDetails(map[string]interface{}{
				"invoice_id": req.InvoiceID,
			}).
			Mark(ierr.ErrNotFound)
	}
	// Validate payment amount against invoice remaining balance
	if req.Amount.GreaterThan(invoiceResp.AmountRemaining) {
		return nil, ierr.NewError("payment amount exceeds invoice remaining balance").
			WithHint("Payment amount cannot be greater than the remaining balance on the invoice").
			WithReportableDetails(map[string]interface{}{
				"invoice_id":        invoiceResp.ID,
				"payment_amount":    req.Amount.String(),
				"invoice_remaining": invoiceResp.AmountRemaining.String(),
				"invoice_total":     invoiceResp.AmountDue.String(),
				"invoice_paid":      invoiceResp.AmountPaid.String(),
			}).
			Mark(ierr.ErrValidation)
	}

	// Create PaymentIntent with saved payment method
	amountInCents := types.ToSmallestUnit(req.Amount, req.Currency)
	params := &stripe.PaymentIntentCreateParams{
		Amount:        stripe.Int64(amountInCents),
		Currency:      stripe.String(req.Currency),
		Customer:      stripe.String(stripeCustomerID),
		PaymentMethod: stripe.String(req.PaymentMethodID),
		OffSession:    stripe.Bool(true), // Important: indicates off-session payment
		Confirm:       stripe.Bool(true), // Confirm immediately
		Metadata: map[string]string{
			"flexprice_customer_id": req.CustomerID,
			"environment_id":        types.GetEnvironmentID(ctx),
			"invoice_id":            req.InvoiceID,
			"payment_source":        "flexprice", // KEY DIFFERENTIATOR
			"payment_type":          "charge",
			"flexprice_payment_id":  req.PaymentID,
		},
	}

	// Try to get Stripe invoice ID for later attachment
	stripeInvoiceID, err := s.invoiceSyncSvc.GetStripeInvoiceID(ctx, req.InvoiceID)
	if err != nil {
		s.logger.Debug(ctx, "no Stripe invoice found, creating standalone payment",
			"flexprice_invoice_id", req.InvoiceID,
			"error", err)
		stripeInvoiceID = "" // Clear any partial value
	} else {
		s.logger.Info(ctx, "will attach payment to Stripe invoice after successful payment",
			"flexprice_invoice_id", req.InvoiceID,
			"stripe_invoice_id", stripeInvoiceID,
			"payment_method_id", req.PaymentMethodID)
		// Add to metadata for tracking
		params.Metadata["stripe_invoice_id"] = stripeInvoiceID
	}

	// A failed charge leaves the payment FAILED, which is terminal, so a key per payment
	// only ever dedupes a repeat of the same attempt, never a genuine retry.
	if req.PaymentID != "" {
		params.SetIdempotencyKey(chargeIdempotencyKey(ctx, req.PaymentID))
	}

	paymentIntent, err := stripeClient.V1PaymentIntents.Create(ctx, params)
	if err != nil {
		// Handle specific error cases
		if stripeErr, ok := err.(*stripe.Error); ok {
			switch stripeErr.Code {
			case stripe.ErrorCodeAuthenticationRequired:
				// Payment requires authentication - customer needs to return to complete
				return nil, ierr.NewError("payment requires authentication").
					WithHint("Customer must return to complete payment authentication").
					WithReportableDetails(map[string]interface{}{
						"customer_id":       req.CustomerID,
						"payment_method_id": req.PaymentMethodID,
						"stripe_error_code": stripeErr.Code,
						"payment_intent_id": stripeErr.PaymentIntent.ID,
					}).
					Mark(ierr.ErrInvalidOperation)
			case stripe.ErrorCodeCardDeclined:
				// Card was declined
				return nil, ierr.NewError("payment method declined").
					WithHint("The saved payment method was declined").
					WithReportableDetails(map[string]interface{}{
						"customer_id":       req.CustomerID,
						"payment_method_id": req.PaymentMethodID,
						"stripe_error_code": stripeErr.Code,
					}).
					Mark(ierr.ErrInvalidOperation)
			}
		}

		s.logger.Error(ctx, "failed to create PaymentIntent with saved payment method",
			"error", err,
			"customer_id", req.CustomerID,
			"payment_method_id", req.PaymentMethodID,
			"amount", req.Amount.String(),
		)
		return nil, ierr.NewError("failed to charge saved payment method").
			WithHint("Unable to process payment with saved payment method").
			WithReportableDetails(map[string]interface{}{
				"customer_id":       req.CustomerID,
				"payment_method_id": req.PaymentMethodID,
				"error":             err.Error(),
			}).
			Mark(ierr.ErrSystem)
	}

	// If payment succeeded and we have a Stripe invoice, attach the payment to the invoice
	if paymentIntent.Status == stripe.PaymentIntentStatusSucceeded && stripeInvoiceID != "" {
		if err := s.AttachPaymentToStripeInvoice(ctx, stripeClient, paymentIntent.ID, stripeInvoiceID); err != nil {
			s.logger.Error(ctx, "failed to attach payment to Stripe invoice",
				"error", err,
				"payment_intent_id", paymentIntent.ID,
				"stripe_invoice_id", stripeInvoiceID)
			// Don't fail the whole payment, just log the error
			// The payment was successful, attachment is a bonus feature
		}
	}

	response := &PaymentIntentResponse{
		ID:            paymentIntent.ID,
		Status:        string(paymentIntent.Status),
		Amount:        req.Amount,
		Currency:      req.Currency,
		CustomerID:    stripeCustomerID,
		PaymentMethod: req.PaymentMethodID,
		CreatedAt:     paymentIntent.Created,
	}

	s.logger.Info(ctx, "successfully charged saved payment method",
		"payment_intent_id", paymentIntent.ID,
		"customer_id", req.CustomerID,
		"payment_method_id", req.PaymentMethodID,
		"amount", req.Amount.String(),
		"status", paymentIntent.Status,
		"stripe_invoice_id", stripeInvoiceID,
		"attached_to_invoice", stripeInvoiceID != "",
	)

	return response, nil
}

// GetPaymentStatus gets the payment status from Stripe checkout session
func (s *PaymentService) GetPaymentStatus(ctx context.Context, sessionID string, environmentID string) (*dto.PaymentStatusResponse, error) {
	// Get Stripe client
	stripeClient, _, err := s.client.GetStripeClient(ctx)
	if err != nil {
		return nil, err
	}

	// Get the checkout session with expanded fields
	params := &stripe.CheckoutSessionRetrieveParams{
		Expand: []*string{
			stripe.String("payment_intent"),
			stripe.String("line_items"),
			stripe.String("customer"),
		},
	}
	session, err := stripeClient.V1CheckoutSessions.Retrieve(ctx, sessionID, params)
	if err != nil {
		s.logger.Error(ctx, "failed to get Stripe checkout session",
			"error", err,
			"session_id", sessionID)
		return nil, ierr.NewError("failed to get payment status").
			WithHint("Unable to retrieve Stripe checkout session").
			WithReportableDetails(map[string]interface{}{
				"session_id": sessionID,
				"error":      err.Error(),
			}).
			Mark(ierr.ErrSystem)
	}

	// Log session details for debugging
	s.logger.Debug(ctx, "retrieved Stripe checkout session",
		"session_id", session.ID,
		"status", session.Status,
		"has_payment_intent", session.PaymentIntent != nil,
		"has_line_items", session.LineItems != nil,
		"line_items_count", func() int {
			if session.LineItems != nil {
				return len(session.LineItems.Data)
			}
			return 0
		}(),
		"has_customer", session.Customer != nil,
	)

	// Get payment intent if available
	var paymentIntentID string
	var paymentStatus string
	var amount decimal.Decimal
	var currency string
	var paymentMethodID string

	// First try to get data from payment intent
	if session.PaymentIntent != nil {
		paymentIntentID = session.PaymentIntent.ID
		paymentStatus = string(session.PaymentIntent.Status)
		if session.PaymentIntent.Amount > 0 {
			amount = types.FromSmallestUnit(session.PaymentIntent.Amount, string(session.PaymentIntent.Currency))
		}
		if session.PaymentIntent.Currency != "" {
			currency = string(session.PaymentIntent.Currency)
		}

		// Get payment method ID from payment intent
		if paymentIntentID != "" {
			paymentIntent, err := stripeClient.V1PaymentIntents.Retrieve(ctx, paymentIntentID, nil)
			if err != nil {
				s.logger.Info(context.Background(), "failed to get payment intent details",
					"error", err,
					"payment_intent_id", paymentIntentID)
				// Don't fail the entire request if we can't get payment intent details
			} else {
				// Get the payment method ID from the payment intent
				if paymentIntent.PaymentMethod != nil {
					paymentMethodID = paymentIntent.PaymentMethod.ID
				}
			}
		}
	}

	// If payment intent data is incomplete, try to get from session
	if paymentStatus == "" {
		paymentStatus = string(session.Status)
	}

	// If amount is still 0, try to get from line items
	if amount.IsZero() && session.LineItems != nil && len(session.LineItems.Data) > 0 {
		item := session.LineItems.Data[0]
		if item.AmountTotal > 0 {
			amount = types.FromSmallestUnit(item.AmountTotal, string(item.Currency))
		}
		if item.Currency != "" && currency == "" {
			currency = string(item.Currency)
		}
	}

	// If currency is still empty, try to get from session metadata or default
	if currency == "" {
		// Check if currency is in metadata
		if session.Metadata != nil {
			if curr, exists := session.Metadata["currency"]; exists {
				currency = curr
			}
		}
		// Default to USD if still empty
		if currency == "" {
			currency = "usd"
		}
	}

	// Log extracted values for debugging
	s.logger.Debug(ctx, "extracted payment status values",
		"session_id", session.ID,
		"payment_intent_id", paymentIntentID,
		"status", paymentStatus,
		"amount", amount.String(),
		"currency", currency,
		"customer_id", func() string {
			if session.Customer != nil {
				return session.Customer.ID
			}
			return ""
		}(),
	)

	return &dto.PaymentStatusResponse{
		SessionID:       session.ID,
		PaymentIntentID: paymentIntentID,
		PaymentMethodID: paymentMethodID,
		Status:          paymentStatus,
		Amount:          amount,
		Currency:        currency,
		CustomerID: func() string {
			if session.Customer != nil {
				return session.Customer.ID
			}
			return ""
		}(),
		CreatedAt: session.Created,
		ExpiresAt: session.ExpiresAt,
		Metadata:  session.Metadata,
	}, nil
}

// GetPaymentStatusByPaymentIntent gets payment status directly from a payment intent ID
func (s *PaymentService) GetPaymentStatusByPaymentIntent(ctx context.Context, paymentIntentID string, environmentID string) (*dto.PaymentStatusResponse, error) {
	// Get Stripe client
	stripeClient, _, err := s.client.GetStripeClient(ctx)
	if err != nil {
		return nil, err
	}

	// Get the payment intent with expanded fields
	params := &stripe.PaymentIntentRetrieveParams{
		Expand: []*string{
			stripe.String("payment_method"),
			stripe.String("customer"),
		},
	}
	paymentIntent, err := stripeClient.V1PaymentIntents.Retrieve(ctx, paymentIntentID, params)
	if err != nil {
		s.logger.Error(ctx, "failed to get Stripe payment intent",
			"error", err,
			"payment_intent_id", paymentIntentID)
		return nil, ierr.NewError("failed to get payment status").
			WithHint("Unable to retrieve Stripe payment intent").
			WithReportableDetails(map[string]interface{}{
				"payment_intent_id": paymentIntentID,
				"error":             err.Error(),
			}).
			Mark(ierr.ErrSystem)
	}

	// Log payment intent details for debugging
	s.logger.Debug(ctx, "retrieved Stripe payment intent",
		"payment_intent_id", paymentIntent.ID,
		"status", paymentIntent.Status,
		"has_payment_method", paymentIntent.PaymentMethod != nil,
		"has_customer", paymentIntent.Customer != nil,
	)

	// Extract payment method ID
	var paymentMethodID string
	if paymentIntent.PaymentMethod != nil {
		paymentMethodID = paymentIntent.PaymentMethod.ID
	}

	// Convert amount from cents to decimal
	var amount decimal.Decimal
	if paymentIntent.Amount > 0 {
		amount = types.FromSmallestUnit(paymentIntent.Amount, string(paymentIntent.Currency))
	}

	// Get currency
	currency := string(paymentIntent.Currency)
	if currency == "" {
		currency = "usd" // Default to USD
	}

	// Log extracted values for debugging
	s.logger.Debug(ctx, "extracted payment intent status values",
		"payment_intent_id", paymentIntent.ID,
		"status", string(paymentIntent.Status),
		"amount", amount.String(),
		"currency", currency,
		"payment_method_id", paymentMethodID,
		"customer_id", func() string {
			if paymentIntent.Customer != nil {
				return paymentIntent.Customer.ID
			}
			return ""
		}(),
	)

	return &dto.PaymentStatusResponse{
		SessionID:       "", // No session ID for direct payment intent
		PaymentIntentID: paymentIntent.ID,
		PaymentMethodID: paymentMethodID,
		Status:          string(paymentIntent.Status),
		Amount:          amount,
		Currency:        currency,
		CustomerID: func() string {
			if paymentIntent.Customer != nil {
				return paymentIntent.Customer.ID
			}
			return ""
		}(),
		CreatedAt: paymentIntent.Created,
		ExpiresAt: 0, // Payment intents don't have expires_at
		Metadata:  paymentIntent.Metadata,
	}, nil
}

// GetPaymentIntent gets a payment intent from Stripe
func (s *PaymentService) GetPaymentIntent(ctx context.Context, paymentIntentID string) (*stripe.PaymentIntent, error) {
	// Get Stripe client
	stripeClient, _, err := s.client.GetStripeClient(ctx)
	if err != nil {
		return nil, err
	}

	// Get the payment intent with expanded fields
	params := &stripe.PaymentIntentRetrieveParams{}
	params.AddExpand("invoice")
	params.AddExpand("payment_method")
	params.AddExpand("customer")
	paymentIntent, err := stripeClient.V1PaymentIntents.Retrieve(ctx, paymentIntentID, params)
	if err != nil {
		s.logger.Error(ctx, "failed to get Stripe payment intent",
			"error", err,
			"payment_intent_id", paymentIntentID)
		return nil, ierr.NewError("failed to get payment intent").
			WithHint("Unable to retrieve Stripe payment intent").
			WithReportableDetails(map[string]interface{}{
				"payment_intent_id": paymentIntentID,
				"error":             err.Error(),
			}).
			Mark(ierr.ErrSystem)
	}

	return paymentIntent, nil
}

// ParseWebhookEvent parses a Stripe webhook event with signature verification
func (s *PaymentService) ParseWebhookEvent(payload []byte, signature string, webhookSecret string) (*stripe.Event, error) {
	// Verify the webhook signature, ignoring API version mismatch
	options := webhook.ConstructEventOptions{
		IgnoreAPIVersionMismatch: true,
	}
	event, err := webhook.ConstructEventWithOptions(payload, signature, webhookSecret, options)
	if err != nil {
		// Log the error using structured logging
		s.logger.Error(context.Background(), "Stripe webhook verification failed", "error", err)
		return nil, ierr.NewError("failed to verify webhook signature").
			WithHint("Invalid webhook signature or payload").
			Mark(ierr.ErrValidation)
	}
	return &event, nil
}

// GetCustomerPaymentMethods retrieves saved payment methods for a customer
func (s *PaymentService) GetCustomerPaymentMethods(ctx context.Context, req *dto.GetCustomerPaymentMethodsRequest, customerService interfaces.CustomerService) ([]*dto.PaymentMethodResponse, error) {
	// Get Stripe client
	stripeClient, _, err := s.client.GetStripeClient(ctx)
	if err != nil {
		return nil, err
	}

	// Get our customer to find Stripe customer ID
	stripeCustomerID, err := s.customerSvc.GetStripeCustomerID(ctx, req.CustomerID, customerService)
	if err != nil {
		if ierr.IsNotFound(err) {
			// No Stripe customer means no saved payment methods
			s.logger.Info(ctx, "customer not synced to Stripe, no saved payment methods",
				"customer_id", req.CustomerID,
			)
			return []*dto.PaymentMethodResponse{}, nil
		}
		return nil, err
	}

	s.logger.Info(ctx, "retrieving payment methods for stripe customer",
		"customer_id", req.CustomerID,
		"stripe_customer_id", stripeCustomerID,
	)

	// List payment methods for the customer
	params := &stripe.PaymentMethodListParams{
		Customer: stripe.String(stripeCustomerID),
		Type:     stripe.String("card"),
	}

	paymentMethods := stripeClient.V1PaymentMethods.List(ctx, params)
	var responses []*dto.PaymentMethodResponse

	for pm, err := range paymentMethods {
		if err != nil {
			s.logger.Error(ctx, "failed to list payment methods",
				"error", err,
				"customer_id", req.CustomerID,
				"stripe_customer_id", stripeCustomerID)
			break
		}

		response := &dto.PaymentMethodResponse{
			ID:       pm.ID,
			Type:     string(pm.Type),
			Customer: pm.Customer.ID,
			Created:  pm.Created,
			Metadata: make(map[string]interface{}),
		}

		// Convert metadata from map[string]string to map[string]interface{}
		for k, v := range pm.Metadata {
			response.Metadata[k] = v
		}

		if pm.Card != nil {
			response.Card = &dto.CardDetails{
				Brand:       string(pm.Card.Brand),
				Last4:       pm.Card.Last4,
				ExpMonth:    int(pm.Card.ExpMonth),
				ExpYear:     int(pm.Card.ExpYear),
				Fingerprint: pm.Card.Fingerprint,
			}
		}

		responses = append(responses, response)
	}

	if len(responses) == 0 {
		s.logger.Info(ctx, "no payment methods found for customer",
			"customer_id", req.CustomerID,
			"stripe_customer_id", stripeCustomerID)
		return responses, nil // Return empty list instead of error
	}

	s.logger.Info(ctx, "successfully retrieved payment methods",
		"customer_id", req.CustomerID,
		"stripe_customer_id", stripeCustomerID,
		"payment_methods_count", len(responses),
	)

	return responses, nil
}

// SetDefaultPaymentMethod sets a payment method as default in Stripe
func (s *PaymentService) SetDefaultPaymentMethod(ctx context.Context, customerID, paymentMethodID string, customerService interfaces.CustomerService) error {
	// Get Stripe client
	stripeClient, _, err := s.client.GetStripeClient(ctx)
	if err != nil {
		return err
	}

	// Get our customer to find Stripe customer ID
	stripeCustomerID, err := s.customerSvc.GetStripeCustomerID(ctx, customerID, customerService)
	if err != nil {
		return err
	}

	s.logger.Info(ctx, "setting default payment method in Stripe",
		"customer_id", customerID,
		"stripe_customer_id", stripeCustomerID,
		"payment_method_id", paymentMethodID,
	)

	// Update customer's default payment method in Stripe
	params := &stripe.CustomerUpdateParams{
		InvoiceSettings: &stripe.CustomerUpdateInvoiceSettingsParams{
			DefaultPaymentMethod: stripe.String(paymentMethodID),
		},
	}

	_, err = stripeClient.V1Customers.Update(ctx, stripeCustomerID, params)
	if err != nil {
		s.logger.Error(ctx, "failed to set default payment method in Stripe",
			"error", err,
			"customer_id", customerID,
			"stripe_customer_id", stripeCustomerID,
			"payment_method_id", paymentMethodID,
		)
		return ierr.NewError("failed to set default payment method").
			WithHint("Could not update default payment method in Stripe").
			WithReportableDetails(map[string]interface{}{
				"customer_id":       customerID,
				"payment_method_id": paymentMethodID,
			}).
			Mark(ierr.ErrSystem)
	}

	s.logger.Info(ctx, "successfully set default payment method in Stripe",
		"customer_id", customerID,
		"stripe_customer_id", stripeCustomerID,
		"payment_method_id", paymentMethodID,
	)

	return nil
}

// HasSavedPaymentMethods checks if a customer has any saved payment methods
func (s *PaymentService) HasSavedPaymentMethods(ctx context.Context, customerID string, customerService interfaces.CustomerService) (bool, error) {
	req := &dto.GetCustomerPaymentMethodsRequest{
		CustomerID: customerID,
	}

	paymentMethods, err := s.GetCustomerPaymentMethods(ctx, req, customerService)
	if err != nil {
		return false, err
	}

	return len(paymentMethods) > 0, nil
}

// ReconcilePaymentWithInvoice updates the invoice payment status and amounts when a payment succeeds
func (s *PaymentService) ReconcilePaymentWithInvoice(ctx context.Context, paymentID string, paymentAmount decimal.Decimal, paymentService interfaces.PaymentService, invoiceService interfaces.InvoiceService) error {
	s.logger.Info(ctx, "starting payment reconciliation with invoice",
		"payment_id", paymentID,
		"payment_amount", paymentAmount.String(),
	)

	// Get the payment record
	payment, err := paymentService.GetPayment(ctx, dto.GetPaymentRequest{ID: paymentID})
	if err != nil {
		s.logger.Error(ctx, "failed to get payment record for reconciliation",
			"error", err,
			"payment_id", paymentID,
		)
		return err
	}

	s.logger.Info(ctx, "got payment record for reconciliation",
		"payment_id", paymentID,
		"invoice_id", payment.DestinationID,
		"payment_amount", payment.Amount.String(),
	)

	// Get the invoice
	invoiceResp, err := invoiceService.GetInvoice(ctx, payment.DestinationID)
	if err != nil {
		s.logger.Error(ctx, "failed to get invoice for payment reconciliation",
			"error", err,
			"payment_id", paymentID,
			"invoice_id", payment.DestinationID,
		)
		return ierr.WithError(err).
			WithHint("Failed to get invoice for payment reconciliation").
			WithReportableDetails(map[string]interface{}{
				"payment_id": paymentID,
				"invoice_id": payment.DestinationID,
			}).
			Mark(ierr.ErrSystem)
	}

	s.logger.Info(ctx, "got invoice for reconciliation",
		"payment_id", paymentID,
		"invoice_id", payment.DestinationID,
		"invoice_amount_due", invoiceResp.AmountDue.String(),
		"invoice_amount_paid", invoiceResp.AmountPaid.String(),
		"invoice_amount_remaining", invoiceResp.AmountRemaining.String(),
		"invoice_payment_status", invoiceResp.PaymentStatus,
		"invoice_status", invoiceResp.InvoiceStatus,
	)

	// Calculate new amounts
	newAmountPaid := invoiceResp.AmountPaid.Add(paymentAmount)
	newAmountRemaining := invoiceResp.AmountDue.Sub(newAmountPaid)

	// Determine payment status
	var newPaymentStatus types.PaymentStatus
	if newAmountRemaining.IsZero() {
		newPaymentStatus = types.PaymentStatusSucceeded
	} else if newAmountRemaining.IsNegative() {
		// Invoice is overpaid
		newPaymentStatus = types.PaymentStatusOverpaid
		// For overpaid invoices, amount_remaining should be 0
		newAmountRemaining = decimal.Zero
	} else {
		newPaymentStatus = types.PaymentStatusPending
	}

	s.logger.Info(ctx, "calculated new amounts for reconciliation",
		"payment_id", paymentID,
		"invoice_id", payment.DestinationID,
		"payment_amount", paymentAmount.String(),
		"new_amount_paid", newAmountPaid.String(),
		"new_amount_remaining", newAmountRemaining.String(),
		"new_payment_status", newPaymentStatus,
	)

	// Update invoice payment status and amounts using reconciliation method
	s.logger.Info(ctx, "calling invoice reconciliation",
		"payment_id", paymentID,
		"invoice_id", payment.DestinationID,
		"payment_amount", paymentAmount.String(),
		"new_payment_status", newPaymentStatus,
	)

	err = invoiceService.ReconcilePaymentStatus(ctx, dto.ReconcilePaymentStatusRequest{InvoiceID: payment.DestinationID, PaymentStatus: newPaymentStatus, Amount: &paymentAmount})
	if err != nil {
		s.logger.Error(ctx, "failed to update invoice payment status during reconciliation",
			"error", err,
			"payment_id", paymentID,
			"invoice_id", payment.DestinationID,
			"payment_amount", paymentAmount.String(),
			"new_payment_status", newPaymentStatus,
		)
		return ierr.WithError(err).
			WithHint("Failed to update invoice payment status").
			WithReportableDetails(map[string]interface{}{
				"payment_id":         paymentID,
				"invoice_id":         payment.DestinationID,
				"payment_amount":     paymentAmount.String(),
				"new_payment_status": newPaymentStatus,
			}).
			Mark(ierr.ErrSystem)
	}

	s.logger.Info(ctx, "successfully reconciled payment with invoice",
		"payment_id", paymentID,
		"invoice_id", payment.DestinationID,
		"payment_amount", paymentAmount.String(),
		"new_payment_status", newPaymentStatus,
		"new_amount_paid", newAmountPaid.String(),
		"new_amount_remaining", newAmountRemaining.String(),
	)

	return nil
}

// AttachPaymentToStripeInvoice attaches a successful PaymentIntent to a Stripe invoice
func (s *PaymentService) AttachPaymentToStripeInvoice(ctx context.Context, stripeClient *stripe.Client, paymentIntentID, stripeInvoiceID string) error {
	s.logger.Info(ctx, "attaching payment to Stripe invoice",
		"payment_intent_id", paymentIntentID,
		"stripe_invoice_id", stripeInvoiceID)

	// Use the invoice.AttachPayment method as per Stripe documentation
	attachParams := &stripe.InvoiceAttachPaymentParams{
		PaymentIntent: stripe.String(paymentIntentID),
	}

	_, err := stripeClient.V1Invoices.AttachPayment(ctx, stripeInvoiceID, attachParams)
	if err != nil {
		return ierr.NewError("failed to attach payment to Stripe invoice").
			WithHint("Payment succeeded but couldn't be attached to invoice").
			WithReportableDetails(map[string]interface{}{
				"stripe_invoice_id": stripeInvoiceID,
				"payment_intent_id": paymentIntentID,
				"error":             err.Error(),
			}).
			Mark(ierr.ErrSystem)
	}

	s.logger.Info(ctx, "successfully attached payment to Stripe invoice",
		"payment_intent_id", paymentIntentID,
		"stripe_invoice_id", stripeInvoiceID)

	return nil
}

// PaymentExistsByGatewayPaymentID checks if a non-failed payment already exists with the given gateway payment ID
func (s *PaymentService) PaymentExistsByGatewayPaymentID(ctx context.Context, gatewayPaymentID string) (bool, error) {
	if gatewayPaymentID == "" {
		return false, nil
	}

	filter := types.NewNoLimitPaymentFilter()
	filter.GatewayPaymentID = &gatewayPaymentID

	payments, err := s.paymentRepo.List(ctx, filter)
	if err != nil {
		return false, err
	}

	// Check if any payment has matching gateway_payment_id
	for _, p := range payments {
		if p.GatewayPaymentID != nil && *p.GatewayPaymentID == gatewayPaymentID && p.PaymentStatus != types.PaymentStatusFailed {
			return true, nil
		}
	}

	return false, nil
}

// SetupIntent creates a Setup Intent with Stripe for saving payment methods
func (s *PaymentService) SetupIntent(ctx context.Context, customerID string, req *dto.CreateSetupIntentRequest, customerService interfaces.CustomerService) (*dto.SetupIntentResponse, error) {
	s.logger.Info(ctx, "creating stripe setup intent",
		"customer_id", customerID,
		"usage", req.Usage,
		"payment_method_types", req.PaymentMethodTypes,
	)

	// Get Stripe client
	stripeClient, _, err := s.client.GetStripeClient(ctx)
	if err != nil {
		return nil, err
	}

	// Ensure customer is synced to Stripe before creating setup intent
	customerResp, err := s.customerSvc.EnsureCustomerSyncedToStripe(ctx, customerID, customerService)
	if err != nil {
		return nil, err
	}
	stripeCustomerID := customerResp.Customer.Metadata[stripeCustomerIDMetadataKey]

	// Set default values
	usage := req.Usage
	if usage == "" {
		usage = "off_session" // Default as per Stripe documentation
	}

	paymentMethodTypes := req.PaymentMethodTypes
	// If no payment method types specified, let Stripe use its defaults (supports all available types)

	// Use user-provided URLs directly (no defaults)
	successURL := req.SuccessURL
	cancelURL := req.CancelURL

	// Build metadata for the setup intent
	metadata := map[string]string{
		"customer_id":    customerID,
		"environment_id": types.GetEnvironmentID(ctx),
		"usage":          usage,
	}

	// Add custom metadata if provided, keeping the keys FlexPrice sets itself
	// authoritative (this also covers the internal connection fields).
	metadata = mergeCallerMetadata(metadata, req.Metadata)

	// Add set_default flag to metadata if requested
	if req.SetDefault {
		metadata["set_default"] = "true"
		s.logger.Info(ctx, "setup intent will be set as default when succeeded",
			"customer_id", customerID,
			"set_default", "true",
			"metadata", metadata)
	}

	// Create Setup Intent first
	setupIntentParams := &stripe.SetupIntentCreateParams{
		Customer: stripe.String(stripeCustomerID),
		Usage:    stripe.String(usage),
		Metadata: metadata,
	}

	// Add payment method types if specified (if empty, Stripe will use all available types)
	if len(paymentMethodTypes) > 0 {
		for _, pmType := range paymentMethodTypes {
			setupIntentParams.PaymentMethodTypes = append(setupIntentParams.PaymentMethodTypes, stripe.String(pmType))
		}
	}

	setupIntent, err := stripeClient.V1SetupIntents.Create(ctx, setupIntentParams)
	if err != nil {
		s.logger.Error(ctx, "failed to create Stripe setup intent",
			"error", err,
			"customer_id", customerID)
		return nil, ierr.NewError("failed to create setup intent").
			WithHint("Unable to create Stripe setup intent").
			WithReportableDetails(map[string]interface{}{
				"customer_id": customerID,
				"error":       err.Error(),
			}).
			Mark(ierr.ErrSystem)
	}

	s.logger.Info(ctx, "created stripe setup intent",
		"setup_intent_id", setupIntent.ID,
		"customer_id", customerID,
		"usage", usage,
	)

	// Create Checkout Session in setup mode
	checkoutParams := &stripe.CheckoutSessionCreateParams{
		Mode:       stripe.String("setup"),
		Customer:   stripe.String(stripeCustomerID),
		Currency:   stripe.String("usd"), // Required by Stripe even for setup mode
		SuccessURL: stripe.String(successURL),
		CancelURL:  stripe.String(cancelURL),
		Metadata:   metadata,
	}

	// Add payment method types if specified (if empty, Stripe will use all available types)
	if len(paymentMethodTypes) > 0 {
		var pmTypes []*string
		for _, pmType := range paymentMethodTypes {
			pmTypes = append(pmTypes, stripe.String(pmType))
		}
		checkoutParams.PaymentMethodTypes = pmTypes
	}

	// Link the setup intent to the checkout session
	checkoutParams.SetupIntentData = &stripe.CheckoutSessionCreateSetupIntentDataParams{
		Metadata: metadata,
	}

	checkoutSession, err := stripeClient.V1CheckoutSessions.Create(ctx, checkoutParams)
	if err != nil {
		s.logger.Error(ctx, "failed to create Stripe checkout session for setup intent",
			"error", err,
			"setup_intent_id", setupIntent.ID,
			"customer_id", customerID)
		return nil, ierr.NewError("failed to create setup intent checkout session").
			WithHint("Unable to create Stripe checkout session").
			WithReportableDetails(map[string]interface{}{
				"setup_intent_id": setupIntent.ID,
				"customer_id":     customerID,
				"error":           err.Error(),
			}).
			Mark(ierr.ErrSystem)
	}

	response := &dto.SetupIntentResponse{
		SetupIntentID:     setupIntent.ID,
		CheckoutSessionID: checkoutSession.ID,
		CheckoutURL:       checkoutSession.URL,
		ClientSecret:      setupIntent.ClientSecret,
		Status:            string(setupIntent.Status),
		Usage:             usage,
		CustomerID:        customerID,
		CreatedAt:         setupIntent.Created,
		ExpiresAt:         checkoutSession.ExpiresAt,
	}

	s.logger.Info(ctx, "successfully created stripe setup intent with checkout session",
		"setup_intent_id", setupIntent.ID,
		"checkout_session_id", checkoutSession.ID,
		"checkout_url", checkoutSession.URL,
		"customer_id", customerID,
		"usage", usage,
	)

	return response, nil
}

// ListCustomerPaymentMethods lists only the successfully saved payment methods for a customer
func (s *PaymentService) ListCustomerPaymentMethods(ctx context.Context, customerID string, req *dto.ListPaymentMethodsRequest, customerService interfaces.CustomerService) (*dto.MultiProviderPaymentMethodsResponse, error) {
	response := &dto.MultiProviderPaymentMethodsResponse{}

	stripePaymentMethods, err := s.listStripeCustomerPaymentMethods(ctx, customerID, req, customerService)
	if err != nil {
		s.logger.Error(ctx, "failed to get Stripe payment methods", "error", err, "customer_id", customerID)
		return nil, err
	}
	response.Stripe = stripePaymentMethods.Data

	return response, nil
}

// listStripeCustomerPaymentMethods lists only successfully saved payment methods using Stripe's Customer.ListPaymentMethods
func (s *PaymentService) listStripeCustomerPaymentMethods(ctx context.Context, customerID string, req *dto.ListPaymentMethodsRequest, customerService interfaces.CustomerService) (*dto.ListSetupIntentsResponse, error) {
	s.logger.Info(ctx, "listing stripe customer payment methods",
		"customer_id", customerID,
		"limit", req.Limit,
	)

	// Get Stripe client
	stripeClient, _, err := s.client.GetStripeClient(ctx)
	if err != nil {
		return nil, err
	}

	// Ensure customer is synced to Stripe
	customerResp, err := s.customerSvc.EnsureCustomerSyncedToStripe(ctx, customerID, customerService)
	if err != nil {
		return nil, err
	}
	stripeCustomerID := customerResp.Customer.Metadata[stripeCustomerIDMetadataKey]

	// Get customer's default payment method ID
	var defaultPaymentMethodID string
	customer, err := stripeClient.V1Customers.Retrieve(ctx, stripeCustomerID, nil)
	if err == nil && customer.InvoiceSettings != nil && customer.InvoiceSettings.DefaultPaymentMethod != nil {
		defaultPaymentMethodID = customer.InvoiceSettings.DefaultPaymentMethod.ID
		s.logger.Info(ctx, "found default payment method for customer",
			"customer_id", customerID,
			"default_payment_method_id", defaultPaymentMethodID)
	}

	// Set default limit if not provided
	limit := req.Limit
	if limit <= 0 {
		limit = 10 // Default limit
	}
	if limit > 100 {
		limit = 100 // Max limit
	}

	// Build Stripe API parameters for listing payment methods
	params := &stripe.PaymentMethodListParams{
		Customer: stripe.String(stripeCustomerID),
		// No Type restriction - list ALL payment method types (card, us_bank_account, sepa_debit, etc.)
	}
	params.Limit = stripe.Int64(int64(limit))

	// Add pagination parameters
	if req.StartingAfter != "" {
		params.StartingAfter = stripe.String(req.StartingAfter)
	}
	if req.EndingBefore != "" {
		params.EndingBefore = stripe.String(req.EndingBefore)
	}

	// List Payment Methods from Stripe (only successfully saved ones)
	paymentMethodsList := stripeClient.V1PaymentMethods.List(ctx, params)

	var setupIntents []dto.SetupIntentListItem
	var hasMore bool
	var totalCount int

	// Iterate through the payment methods
	for pm, err := range paymentMethodsList {
		if err != nil {
			s.logger.Error(ctx, "failed to list payment methods",
				"error", err,
				"customer_id", customerID,
				"stripe_customer_id", stripeCustomerID)
			return nil, ierr.NewError("failed to list payment methods").
				WithHint("Unable to retrieve payment methods from Stripe").
				WithReportableDetails(map[string]interface{}{
					"customer_id": customerID,
					"error":       err.Error(),
				}).
				Mark(ierr.ErrSystem)
		}

		// Convert to SetupIntentListItem format
		setupIntentItem := dto.SetupIntentListItem{
			ID:                   pm.ID,
			Status:               "succeeded",   // Payment methods are only returned if they're successfully saved
			Usage:                "off_session", // Default usage for saved payment methods
			CustomerID:           customerID,
			PaymentMethodID:      pm.ID,
			PaymentMethodDetails: s.convertPaymentMethodToResponse(pm),
			IsDefault:            pm.ID == defaultPaymentMethodID,
			CreatedAt:            pm.Created,
		}

		setupIntents = append(setupIntents, setupIntentItem)
		totalCount++
	}

	// Check if there are more results
	if len(setupIntents) == limit {
		hasMore = true
	}

	response := &dto.ListSetupIntentsResponse{
		Data:       setupIntents,
		HasMore:    hasMore,
		TotalCount: totalCount,
	}

	s.logger.Info(ctx, "successfully listed stripe customer payment methods",
		"customer_id", customerID,
		"stripe_customer_id", stripeCustomerID,
		"payment_methods_count", len(setupIntents),
		"has_more", hasMore,
	)

	return response, nil
}

// convertPaymentMethodToResponse converts a Stripe PaymentMethod to our PaymentMethodResponse format
func (s *PaymentService) convertPaymentMethodToResponse(pm *stripe.PaymentMethod) *dto.PaymentMethodResponse {
	response := &dto.PaymentMethodResponse{
		ID:       pm.ID,
		Type:     string(pm.Type),
		Customer: pm.Customer.ID,
		Created:  pm.Created,
		Metadata: make(map[string]interface{}),
	}

	// Convert metadata from map[string]string to map[string]interface{}
	for k, v := range pm.Metadata {
		response.Metadata[k] = v
	}

	if pm.Card != nil {
		response.Card = &dto.CardDetails{
			Brand:       string(pm.Card.Brand),
			Last4:       pm.Card.Last4,
			ExpMonth:    int(pm.Card.ExpMonth),
			ExpYear:     int(pm.Card.ExpYear),
			Fingerprint: pm.Card.Fingerprint,
		}
	}

	return response
}

// GetPaymentMethodDetails retrieves payment method details from Stripe
func (s *PaymentService) GetPaymentMethodDetails(ctx context.Context, paymentMethodID string) (*dto.PaymentMethodResponse, error) {
	stripeClient, _, err := s.client.GetStripeClient(ctx)
	if err != nil {
		return nil, err
	}

	paymentMethod, err := stripeClient.V1PaymentMethods.Retrieve(ctx, paymentMethodID, nil)
	if err != nil {
		return nil, ierr.NewError("failed to retrieve payment method").
			WithHint("Unable to get payment method from Stripe").
			WithReportableDetails(map[string]interface{}{
				"payment_method_id": paymentMethodID,
				"error":             err.Error(),
			}).
			Mark(ierr.ErrSystem)
	}

	return s.convertPaymentMethodToResponse(paymentMethod), nil
}

// HandleExternalStripePaymentFromWebhook handles external Stripe payment from webhook event
func (s *PaymentService) HandleExternalStripePaymentFromWebhook(ctx context.Context, paymentIntent *stripe.PaymentIntent, webhookRawData []byte, paymentService interfaces.PaymentService, invoiceService interfaces.InvoiceService) error {
	s.logger.Info(ctx, "no FlexPrice payment ID found, processing as external Stripe payment",
		"payment_intent_id", paymentIntent.ID,
		"metadata", paymentIntent.Metadata)

	// Check if invoice sync is enabled for this connection
	conn, err := s.client.connectionRepo.GetByProvider(ctx, types.SecretProviderStripe)
	if err != nil {
		s.logger.Error(ctx, "failed to get connection for invoice sync check, skipping external payment",
			"error", err,
			"payment_intent_id", paymentIntent.ID)
		return nil
	}

	if !conn.IsInvoiceOutboundEnabled() {
		s.logger.Info(ctx, "invoice outbound sync disabled, skipping external payment",
			"payment_intent_id", paymentIntent.ID,
			"connection_id", conn.ID)
		return nil
	}

	// Parse the raw webhook data to get the invoice ID
	var webhookData struct {
		Invoice string `json:"invoice"`
	}
	err = json.Unmarshal(webhookRawData, &webhookData)
	if err != nil {
		s.logger.Error(ctx, "failed to parse webhook data for invoice ID", "error", err)
		return ierr.WithError(err).Mark(ierr.ErrValidation)
	}

	stripeInvoiceID := webhookData.Invoice
	if stripeInvoiceID == "" {
		s.logger.Info(ctx, "no Stripe invoice ID found in external payment",
			"payment_intent_id", paymentIntent.ID)
		return nil
	}

	s.logger.Info(ctx, "found Stripe invoice ID from webhook data",
		"payment_intent_id", paymentIntent.ID,
		"stripe_invoice_id", stripeInvoiceID)

	// Process external Stripe payment
	if err := s.ProcessExternalStripePayment(ctx, paymentIntent, stripeInvoiceID, paymentService, invoiceService); err != nil {
		s.logger.Error(ctx, "failed to process external Stripe payment",
			"error", err,
			"payment_intent_id", paymentIntent.ID,
			"stripe_invoice_id", stripeInvoiceID)
		return ierr.WithError(err).
			WithHint("Failed to process external payment").
			Mark(ierr.ErrSystem)
	}

	s.logger.Info(ctx, "successfully processed external Stripe payment",
		"payment_intent_id", paymentIntent.ID,
		"stripe_invoice_id", stripeInvoiceID)
	return nil
}

// IsFlexPriceInvoicePaid reports whether the FlexPrice invoice is already fully settled.
func (s *PaymentService) IsFlexPriceInvoicePaid(ctx context.Context, invoiceID string) (bool, error) {
	inv, err := s.invoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return false, err
	}
	return inv.PaymentStatus == types.PaymentStatusSucceeded ||
		inv.PaymentStatus == types.PaymentStatusOverpaid, nil
}

// ProcessExternalStripePayment processes a payment that was made directly in Stripe (external to FlexPrice)
func (s *PaymentService) ProcessExternalStripePayment(ctx context.Context, paymentIntent *stripe.PaymentIntent, stripeInvoiceID string, paymentService interfaces.PaymentService, invoiceService interfaces.InvoiceService) error {
	// Get FlexPrice invoice ID from Stripe invoice
	flexpriceInvoiceID, err := s.invoiceSyncSvc.GetFlexPriceInvoiceID(ctx, stripeInvoiceID)
	if err != nil {
		s.logger.Error(ctx, "failed to get FlexPrice invoice ID",
			"error", err,
			"stripe_invoice_id", stripeInvoiceID)
		return err
	}

	// Stripe collected money on an invoice that was already settled elsewhere, so it needs a manual refund.
	paid, err := s.IsFlexPriceInvoicePaid(ctx, flexpriceInvoiceID)
	if err != nil {
		return err
	}
	if paid {
		return ierr.NewError("stripe collected a payment on an invoice already settled in flexprice").
			WithHint("Refund the Stripe payment or reconcile the invoice manually").
			WithReportableDetails(map[string]interface{}{
				"invoice_id":        flexpriceInvoiceID,
				"stripe_invoice_id": stripeInvoiceID,
				"payment_intent_id": paymentIntent.ID,
				"amount":            paymentIntent.Amount,
				"currency":          paymentIntent.Currency,
			}).
			Mark(ierr.ErrInvalidOperation)
	}

	completed, err := s.completeHostedInvoicePayment(ctx, paymentIntent, flexpriceInvoiceID, stripeInvoiceID, paymentService)
	if err != nil {
		return err
	}
	if !completed {
		err = s.CreateExternalPaymentRecord(ctx, paymentIntent, flexpriceInvoiceID, types.PaymentStatusSucceeded, "", paymentService)
	}
	if err != nil {
		s.logger.Error(ctx, "failed to create external payment record",
			"error", err,
			"payment_intent_id", paymentIntent.ID)
		return err
	}

	// Reconcile invoice with external payment
	amount := types.FromSmallestUnit(paymentIntent.Amount, string(paymentIntent.Currency))
	err = s.reconcileInvoiceWithExternalPayment(ctx, flexpriceInvoiceID, amount, invoiceService)
	if err != nil {
		s.logger.Error(ctx, "failed to reconcile invoice with external payment",
			"error", err,
			"invoice_id", flexpriceInvoiceID,
			"payment_amount", amount)
		return err
	}

	return nil
}

// ReconcileStripeInvoicePaidWithoutPaymentIntent marks the invoice paid when Stripe settled it without a payment intent.
// It checks the FlexPrice invoice before calling Stripe, so the common already-paid case costs no API calls.
func (s *PaymentService) ReconcileStripeInvoicePaidWithoutPaymentIntent(ctx context.Context, stripeInvoiceID string, invoiceService interfaces.InvoiceService) error {
	flexpriceInvoiceID, err := s.invoiceSyncSvc.GetFlexPriceInvoiceID(ctx, stripeInvoiceID)
	if ierr.IsNotFound(err) {
		s.logger.Info(ctx, "no FlexPrice invoice for paid Stripe invoice, skipping",
			"stripe_invoice_id", stripeInvoiceID)
		return nil
	}
	if err != nil {
		return err
	}

	inv, err := s.invoiceRepo.Get(ctx, flexpriceInvoiceID)
	if err != nil {
		return err
	}
	if inv.PaymentStatus == types.PaymentStatusSucceeded || inv.PaymentStatus == types.PaymentStatusOverpaid {
		return nil
	}

	// A payment intent is reconciled by invoice_payment.paid, so only settle here when none exists.
	settled, err := s.hasSettledInvoicePaymentIntent(ctx, stripeInvoiceID)
	if err != nil {
		return err
	}
	if settled {
		return nil
	}

	return s.reconcileInvoiceWithExternalPayment(ctx, flexpriceInvoiceID, inv.AmountRemaining, invoiceService)
}

// GetStripeInvoicePaymentIntentID returns the invoice's payment intent in the given status, or "".
func (s *PaymentService) GetStripeInvoicePaymentIntentID(ctx context.Context, stripeInvoiceID, status string) (string, error) {
	stripeClient, _, err := s.client.GetStripeClient(ctx)
	if err != nil {
		return "", err
	}

	params := &stripe.InvoicePaymentListParams{Invoice: stripe.String(stripeInvoiceID), Status: stripe.String(status)}
	for invoicePayment, err := range stripeClient.V1InvoicePayments.List(ctx, params) {
		if err != nil {
			return "", ierr.WithError(err).
				WithHint("Unable to list invoice payments from Stripe").
				Mark(ierr.ErrSystem)
		}
		if invoicePayment.Payment != nil && invoicePayment.Payment.PaymentIntent != nil {
			return invoicePayment.Payment.PaymentIntent.ID, nil
		}
	}
	return "", nil
}

// hasSettledInvoicePaymentIntent reports whether any payment intent on the Stripe invoice succeeded or is processing.
func (s *PaymentService) hasSettledInvoicePaymentIntent(ctx context.Context, stripeInvoiceID string) (bool, error) {
	stripeClient, _, err := s.client.GetStripeClient(ctx)
	if err != nil {
		return false, err
	}

	params := &stripe.InvoicePaymentListParams{Invoice: stripe.String(stripeInvoiceID)}
	for invoicePayment, err := range stripeClient.V1InvoicePayments.List(ctx, params) {
		if err != nil {
			return false, ierr.WithError(err).
				WithHint("Unable to list invoice payments from Stripe").
				Mark(ierr.ErrSystem)
		}
		if invoicePayment.Payment == nil || invoicePayment.Payment.PaymentIntent == nil {
			continue
		}
		paymentIntent, err := s.GetPaymentIntent(ctx, invoicePayment.Payment.PaymentIntent.ID)
		if err != nil {
			return false, err
		}
		if paymentIntent.Status == stripe.PaymentIntentStatusSucceeded || paymentIntent.Status == stripe.PaymentIntentStatusProcessing {
			return true, nil
		}
	}
	return false, nil
}

// completeHostedInvoicePayment settles the pending hosted invoice page payment, if there is one.
func (s *PaymentService) completeHostedInvoicePayment(ctx context.Context, paymentIntent *stripe.PaymentIntent, invoiceID string, stripeInvoiceID string, paymentService interfaces.PaymentService) (bool, error) {
	filter := types.NewNoLimitPaymentFilter()
	filter.DestinationType = lo.ToPtr(string(types.PaymentDestinationTypeInvoice))
	filter.DestinationID = lo.ToPtr(invoiceID)
	filter.PaymentMethodType = lo.ToPtr(string(types.PaymentMethodTypePaymentLink))
	filter.PaymentStatus = lo.ToPtr(string(types.PaymentStatusPending))
	filter.PaymentGateway = lo.ToPtr(string(types.PaymentGatewayTypeStripe))
	payments, err := paymentService.ListPayments(ctx, filter)
	if err != nil {
		return false, err
	}

	pending, found := lo.Find(payments.Items, func(p *dto.PaymentResponse) bool {
		return p.GatewayMetadata[types.GatewayMetadataKeyStripeInvoiceID] == stripeInvoiceID
	})
	if !found {
		return false, nil
	}

	updateReq := dto.UpdatePaymentRequest{
		PaymentStatus:    lo.ToPtr(string(types.PaymentStatusSucceeded)),
		GatewayPaymentID: lo.ToPtr(paymentIntent.ID),
		SucceededAt:      lo.ToPtr(clock.Now()),
	}
	if paymentIntent.PaymentMethod != nil {
		updateReq.PaymentMethodID = lo.ToPtr(paymentIntent.PaymentMethod.ID)
	}
	if _, err := paymentService.UpdatePayment(ctx, pending.ID, updateReq); err != nil {
		return false, err
	}

	s.logger.Info(ctx, "completed hosted invoice page payment",
		"payment_id", pending.ID, "invoice_id", invoiceID, "stripe_invoice_id", stripeInvoiceID, "payment_intent_id", paymentIntent.ID)
	return true, nil
}

// CreateExternalPaymentRecord creates a payment record in the given status for an external Stripe payment
func (s *PaymentService) CreateExternalPaymentRecord(ctx context.Context, paymentIntent *stripe.PaymentIntent, invoiceID string, status types.PaymentStatus, eventID string, paymentService interfaces.PaymentService) error {
	// Convert amount from cents to decimal
	amount := types.FromSmallestUnit(paymentIntent.Amount, string(paymentIntent.Currency))

	// Create payment record
	gatewayType := types.PaymentGatewayTypeStripe
	createReq := &dto.CreatePaymentRequest{
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     invoiceID,
		PaymentMethodType: types.PaymentMethodTypeCard, // Mark as card payment
		Amount:            amount,
		Currency:          strings.ToUpper(string(paymentIntent.Currency)),
		PaymentGateway:    &gatewayType,
		ProcessPayment:    false, // Don't process - already succeeded in Stripe
		Metadata: types.Metadata{
			"payment_source":        "stripe_external",
			"stripe_payment_intent": paymentIntent.ID,
			"webhook_event_id":      paymentIntent.ID, // For idempotency
		},
	}

	// Add customer ID if available
	if paymentIntent.Customer != nil {
		createReq.Metadata["stripe_customer_id"] = paymentIntent.Customer.ID
	}

	if paymentIntent.LatestCharge != nil {
		createReq.Metadata["stripe_charge_id"] = paymentIntent.LatestCharge.ID
	}

	if status == types.PaymentStatusFailed {
		createReq.IdempotencyKey = "stripe_failed_" + eventID
	}

	// Add Stripe payment method ID (required for CARD payments)
	if paymentIntent.PaymentMethod != nil {
		createReq.PaymentMethodID = paymentIntent.PaymentMethod.ID
	}

	paymentResp, err := paymentService.CreatePayment(ctx, createReq)
	if err != nil {
		s.logger.Error(ctx, "failed to create external payment record",
			"error", err,
			"payment_intent_id", paymentIntent.ID,
			"invoice_id", invoiceID)
		return err
	}

	// Update payment to the final status with all Stripe details (same as regular Stripe charge)
	now := clock.Now()
	updateReq := dto.UpdatePaymentRequest{
		PaymentStatus:    lo.ToPtr(string(status)),
		GatewayPaymentID: lo.ToPtr(paymentIntent.ID),
		PaymentGateway:   lo.ToPtr(string(types.PaymentGatewayTypeStripe)),
	}
	if status == types.PaymentStatusFailed {
		errorMsg := "Payment failed"
		if paymentIntent.LastPaymentError != nil && paymentIntent.LastPaymentError.Msg != "" {
			errorMsg = paymentIntent.LastPaymentError.Msg
		}
		updateReq.FailedAt = lo.ToPtr(now)
		updateReq.ErrorMessage = lo.ToPtr(errorMsg)
	} else {
		updateReq.SucceededAt = lo.ToPtr(now)
	}

	// Add payment method ID if available
	if paymentIntent.PaymentMethod != nil {
		updateReq.PaymentMethodID = lo.ToPtr(paymentIntent.PaymentMethod.ID)
	}

	_, err = paymentService.UpdatePayment(ctx, paymentResp.ID, updateReq)
	if err != nil {
		s.logger.Error(ctx, "failed to update external payment status",
			"error", err,
			"payment_id", paymentResp.ID,
			"payment_intent_id", paymentIntent.ID)
		return err
	}

	s.logger.Info(ctx, "successfully created external payment record",
		"payment_id", paymentResp.ID,
		"payment_status", status,
		"payment_intent_id", paymentIntent.ID,
		"invoice_id", invoiceID,
		"amount", amount)

	return nil
}

// reconcileInvoiceWithExternalPayment reconciles an invoice with an external payment
func (s *PaymentService) reconcileInvoiceWithExternalPayment(ctx context.Context, invoiceID string, paymentAmount decimal.Decimal, invoiceService interfaces.InvoiceService) error {
	// Get invoice to calculate new payment status
	invoiceResp, err := invoiceService.GetInvoice(ctx, invoiceID)
	if err != nil {
		s.logger.Error(ctx, "failed to get invoice for external payment reconciliation",
			"error", err,
			"invoice_id", invoiceID)
		return err
	}

	// Calculate new amounts
	newAmountPaid := invoiceResp.AmountPaid.Add(paymentAmount)
	newAmountRemaining := invoiceResp.AmountDue.Sub(newAmountPaid)

	// Determine payment status
	var newPaymentStatus types.PaymentStatus
	if newAmountRemaining.IsZero() {
		newPaymentStatus = types.PaymentStatusSucceeded // Fully paid
	} else if newAmountRemaining.IsNegative() {
		newPaymentStatus = types.PaymentStatusOverpaid // Overpaid
	} else {
		newPaymentStatus = types.PaymentStatusPending // Partial payment
	}

	s.logger.Info(ctx, "calculated payment status for external payment",
		"invoice_id", invoiceID,
		"payment_amount", paymentAmount,
		"current_amount_paid", invoiceResp.AmountPaid,
		"new_amount_paid", newAmountPaid,
		"amount_due", invoiceResp.AmountDue,
		"new_amount_remaining", newAmountRemaining,
		"new_payment_status", newPaymentStatus)

	// Use the existing ReconcilePaymentStatus method with calculated status
	err = invoiceService.ReconcilePaymentStatus(ctx, dto.ReconcilePaymentStatusRequest{InvoiceID: invoiceID, PaymentStatus: newPaymentStatus, Amount: &paymentAmount})
	if err != nil {
		s.logger.Error(ctx, "failed to update invoice payment status",
			"error", err,
			"invoice_id", invoiceID,
			"payment_amount", paymentAmount,
			"payment_status", newPaymentStatus)
		return err
	}

	s.logger.Info(ctx, "successfully reconciled invoice with external payment",
		"invoice_id", invoiceID,
		"payment_amount", paymentAmount,
		"payment_status", newPaymentStatus)

	return nil
}

// VerifyWebhookSignature verifies a Stripe webhook signature
func (s *PaymentService) VerifyWebhookSignature(payload []byte, signature string, webhookSecret string) error {
	_, err := webhook.ConstructEvent(payload, signature, webhookSecret)
	if err != nil {
		s.logger.Error(context.Background(), "Stripe webhook verification failed", "error", err)
		return ierr.NewError("failed to verify webhook signature").
			WithHint("Invalid webhook signature or payload").
			Mark(ierr.ErrValidation)
	}
	return nil
}

func paymentIntentCustomerID(paymentIntent *stripe.PaymentIntent) string {
	if paymentIntent == nil || paymentIntent.Customer == nil {
		return ""
	}

	return paymentIntent.Customer.ID
}

// HandleFlexPriceCheckoutPayment handles payment intents from FlexPrice checkout sessions
// paymentIntent is optional and can be nil
func (s *PaymentService) HandleFlexPriceCheckoutPayment(
	ctx context.Context,
	session *stripe.CheckoutSession,
	paymentIntent *stripe.PaymentIntent,
	payment *dto.PaymentResponse,
	customerService interfaces.CustomerService,
	invoiceService interfaces.InvoiceService,
	paymentService interfaces.PaymentService,
) error {
	s.logger.Info(ctx, "processing FlexPrice checkout payment",
		"flexprice_payment_id", payment.ID,
		"has_payment_intent", paymentIntent != nil)

	discountAmount, discountMetadataJSON, err := computeCheckoutDiscount(session, payment.Amount, payment.Currency)
	if err != nil {
		s.logger.Error(ctx, "checkout session does not match payment, leaving payment unsettled for review",
			"error", err,
			"payment_id", payment.ID,
			"checkout_session_id", session.ID,
			"requested_amount", payment.Amount.String(),
			"requested_currency", payment.Currency,
			"captured_amount", session.AmountTotal,
			"captured_currency", session.Currency)
		return err
	}
	hasDiscount := discountAmount.IsPositive()
	settledAmount := payment.Amount.Sub(discountAmount)

	paymentStatus := string(types.PaymentStatusSucceeded)
	updateReq := dto.UpdatePaymentRequest{
		PaymentStatus: &paymentStatus,
	}
	if hasDiscount {
		updateReq.Amount = &settledAmount
	}

	// If payment intent exists, extract payment method and gateway payment ID
	if paymentIntent != nil {
		s.logger.Info(ctx, "processing with payment intent",
			"payment_intent_id", paymentIntent.ID,
			"amount", paymentIntent.Amount,
			"currency", paymentIntent.Currency)

		updateReq.GatewayPaymentID = &paymentIntent.ID

		// Extract payment method ID from payment intent
		if paymentIntent.PaymentMethod != nil {
			paymentMethodID := paymentIntent.PaymentMethod.ID
			updateReq.PaymentMethodID = &paymentMethodID

			s.logger.Info(ctx, "extracted payment method from payment intent",
				"payment_intent_id", paymentIntent.ID,
				"payment_method_id", paymentMethodID)

			// Set payment method as default if save_card_and_make_default was requested
			if payment.GatewayMetadata != nil {
				if saveCard, exists := payment.GatewayMetadata["save_card_and_make_default"]; exists && saveCard == "true" {
					// Get customer ID from invoice
					invoiceResp, err := invoiceService.GetInvoice(ctx, payment.DestinationID)
					if err != nil {
						s.logger.Error(ctx, "failed to get invoice for customer ID",
							"error", err,
							"payment_id", payment.ID,
							"invoice_id", payment.DestinationID)
					} else {
						s.logger.Info(ctx, "setting payment method as default for customer",
							"payment_id", payment.ID,
							"customer_id", invoiceResp.CustomerID,
							"payment_method_id", paymentMethodID)

						err := s.SetDefaultPaymentMethod(ctx, invoiceResp.CustomerID, paymentMethodID, customerService)
						if err != nil {
							s.logger.Error(ctx, "failed to set default payment method",
								"error", err,
								"payment_id", payment.ID,
								"customer_id", invoiceResp.CustomerID,
								"payment_method_id", paymentMethodID,
								"payment_intent_customer_id", paymentIntentCustomerID(paymentIntent))
						} else {
							s.logger.Info(ctx, "successfully set default payment method",
								"payment_id", payment.ID,
								"customer_id", invoiceResp.CustomerID,
								"payment_method_id", paymentMethodID)
						}
					}
				}
			}
		}
	}

	_, err = paymentService.UpdatePayment(ctx, payment.ID, updateReq)
	if err != nil {
		s.logger.Error(ctx, "failed to update payment record",
			"error", err,
			"payment_id", payment.ID,
			"new_status", paymentStatus)
		return ierr.WithError(err).
			WithHint("Failed to update payment record").
			Mark(ierr.ErrSystem)
	}

	s.logger.Info(ctx, "successfully updated payment record",
		"payment_id", payment.ID,
		"new_status", paymentStatus)

	attemptReq := dto.RecordAttemptRequest{PaymentStatus: types.PaymentStatusSucceeded}
	if paymentIntent != nil {
		attemptReq.GatewayAttemptID = paymentIntent.ID
	}
	if err := paymentService.RecordAttempt(ctx, payment.ID, attemptReq); err != nil {
		s.logger.Error(ctx, "failed to record succeeded attempt", "error", err, "payment_id", payment.ID)
	}

	if hasDiscount {
		applyDiscountReq := dto.ApplyExternalInvoiceDiscountRequest{
			DiscountAmount: discountAmount,
			MetadataKey:    checkoutDiscountMetadataKey,
			MetadataJSON:   discountMetadataJSON,
		}
		if err := invoiceService.ApplyExternalInvoiceDiscount(ctx, payment.DestinationID, applyDiscountReq); err != nil {
			s.logger.Error(ctx, "failed to apply external invoice discount", "error", err, "payment_id", payment.ID)
			return err
		}
	}

	err = s.ReconcilePaymentWithInvoice(ctx, payment.ID, settledAmount, paymentService, invoiceService)
	if err != nil {
		s.logger.Error(ctx, "failed to reconcile payment with invoice",
			"error", err,
			"payment_id", payment.ID,
			"amount", settledAmount.String())
		// Don't fail the entire webhook processing
	} else {
		s.logger.Info(ctx, "successfully reconciled payment with invoice",
			"payment_id", payment.ID,
			"amount", settledAmount.String())
	}

	// Only attach to Stripe invoice and reconcile if we have a payment intent
	if paymentIntent != nil {
		s.AttachPaymentToStripeInvoiceAndReconcile(ctx, payment, paymentIntent, paymentService, invoiceService)
	} else {
		s.logger.Info(ctx, "no payment intent available, skipping Stripe invoice attachment and reconciliation",
			"payment_id", payment.ID)
	}

	return nil
}

// AttachPaymentToStripeInvoiceAndReconcile attaches payment to Stripe invoice and reconciles with FlexPrice invoice
func (s *PaymentService) AttachPaymentToStripeInvoiceAndReconcile(
	ctx context.Context,
	payment *dto.PaymentResponse,
	paymentIntent *stripe.PaymentIntent,
	paymentService interfaces.PaymentService,
	invoiceService interfaces.InvoiceService,
) {
	// Find Stripe invoice ID using invoice sync service
	stripeInvoiceID, err := s.invoiceSyncSvc.GetStripeInvoiceID(ctx, payment.DestinationID)
	if err != nil {
		s.logger.Debug(ctx, "no Stripe invoice found for FlexPrice invoice, skipping attachment",
			"flexprice_invoice_id", payment.DestinationID,
			"payment_id", payment.ID,
			"error", err)
	}

	s.logger.Info(ctx, "attempting to attach payment to Stripe invoice",
		"payment_id", payment.ID,
		"payment_intent_id", paymentIntent.ID,
		"stripe_invoice_id", stripeInvoiceID)

	// Get Stripe client
	stripeClient, _, err := s.client.GetStripeClient(ctx)
	if err != nil {
		s.logger.Error(ctx, "failed to get Stripe client for invoice attachment",
			"error", err,
			"payment_id", payment.ID)
		return
	}

	if stripeInvoiceID != "" {
		err = s.AttachPaymentToStripeInvoice(ctx, stripeClient, paymentIntent.ID, stripeInvoiceID)
	} else {
		s.logger.Info(context.Background(), "no Stripe invoice ID found, skipping Stripe invoice attachment",
			"payment_intent_id", paymentIntent.ID,
			"stripe_invoice_id", stripeInvoiceID)
		err = nil
	}

	if err != nil {
		s.logger.Error(ctx, "failed to attach payment to Stripe invoice",
			"error", err,
			"payment_id", payment.ID,
			"payment_intent_id", paymentIntent.ID,
			"stripe_invoice_id", stripeInvoiceID)
		// Don't fail the entire webhook processing
	} else {
		s.logger.Info(ctx, "successfully attached payment to Stripe invoice",
			"payment_id", payment.ID,
			"payment_intent_id", paymentIntent.ID,
			"stripe_invoice_id", stripeInvoiceID)
	}
}

// RefundLateCapturedPayment refunds a payment that settled after its checkout session
// expired — Stripe's 30-minute minimum session expiry outlives FlexPrice's own TTL, so
// the invoice/payment are already archived and there's nothing to deliver the money to.
func (s *PaymentService) RefundLateCapturedPayment(
	ctx context.Context,
	flexpricePaymentID string,
	stripePaymentIntentID string,
	paymentService interfaces.PaymentService,
) error {
	lockKey := cache.GenerateKey(ctx, cache.PrefixStripeWebhookRefundLock, flexpricePaymentID)
	lock, err := s.locker.AcquireLock(ctx, lockKey, refundLockTTL)
	if err != nil {
		return ierr.WithError(err).
			WithMessage("failed to acquire refund lock").
			WithReportableDetails(map[string]interface{}{"payment_id": flexpricePaymentID}).
			Mark(ierr.ErrInternal)
	}
	if !lock.AcquiredSuccessfully() {
		s.logger.Info(ctx, "refund already in progress for this payment, skipping", "payment_id", flexpricePaymentID)
		return nil
	}
	defer func() {
		if releaseErr := lock.Release(ctx); releaseErr != nil {
			s.logger.Error(ctx, "failed to release refund lock", "error", releaseErr, "payment_id", flexpricePaymentID)
		}
	}()

	existingPayment, err := paymentService.GetPayment(ctx, dto.GetPaymentRequest{ID: flexpricePaymentID})
	if err != nil {
		return ierr.WithError(err).
			WithMessage("failed to get payment record for refund").
			WithReportableDetails(map[string]interface{}{"payment_id": flexpricePaymentID}).
			Mark(ierr.ErrInternal)
	}
	if existingPayment.PaymentStatus == types.PaymentStatusRefunded ||
		existingPayment.PaymentStatus == types.PaymentStatusPartiallyRefunded {
		s.logger.Info(ctx, "payment already refunded, skipping",
			"payment_id", flexpricePaymentID, "status", existingPayment.PaymentStatus)
		return nil
	}

	if err := paymentService.RecordAttempt(ctx, flexpricePaymentID, dto.RecordAttemptRequest{
		PaymentStatus:    types.PaymentStatusSucceeded,
		GatewayAttemptID: stripePaymentIntentID,
	}); err != nil {
		s.logger.Error(ctx, "failed to record late-captured payment attempt",
			"error", err,
			"payment_id", flexpricePaymentID,
			"stripe_payment_intent_id", stripePaymentIntentID)
	}

	refundID, err := s.ensureRefunded(ctx, stripePaymentIntentID, flexpricePaymentID)
	if err != nil {
		return ierr.WithError(err).
			WithMessage("failed to refund late-captured payment at Stripe").
			WithReportableDetails(map[string]interface{}{
				"payment_id":               flexpricePaymentID,
				"stripe_payment_intent_id": stripePaymentIntentID,
			}).
			Mark(ierr.ErrInternal)
	}

	if err := s.recordLateCaptureRefund(ctx, existingPayment, stripePaymentIntentID, refundID, paymentService); err != nil {
		return ierr.WithError(err).
			WithMessage("refund confirmed at Stripe but failed to update FlexPrice payment status").
			WithReportableDetails(map[string]interface{}{
				"payment_id":       flexpricePaymentID,
				"stripe_refund_id": refundID,
			}).
			Mark(ierr.ErrInternal)
	}

	s.logger.Info(ctx, "refunded late-captured stripe payment",
		"payment_id", flexpricePaymentID,
		"stripe_payment_intent_id", stripePaymentIntentID,
		"stripe_refund_id", refundID)
	return nil
}

// recordLateCaptureRefund marks the payment REFUNDED, settling it first when still unsettled
// (the lifecycle only refunds from a settled status). FAILED/VOIDED only get the refund reference.
func (s *PaymentService) recordLateCaptureRefund(
	ctx context.Context,
	existingPayment *dto.PaymentResponse,
	stripePaymentIntentID string,
	refundID string,
	paymentService interfaces.PaymentService,
) error {
	now := clock.Now()
	metadata := existingPayment.Metadata
	if refundID != "" {
		metadata = lo.Assign(existingPayment.Metadata, types.Metadata{"stripe_refund_id": refundID})
	}

	switch existingPayment.PaymentStatus {
	case types.PaymentStatusInitiated, types.PaymentStatusPending, types.PaymentStatusProcessing:
		if _, err := paymentService.UpdatePayment(ctx, existingPayment.ID, dto.UpdatePaymentRequest{
			PaymentStatus:    lo.ToPtr(string(types.PaymentStatusSucceeded)),
			SucceededAt:      lo.ToPtr(now),
			GatewayPaymentID: lo.ToPtr(stripePaymentIntentID),
		}); err != nil {
			return err
		}
	case types.PaymentStatusFailed, types.PaymentStatusVoided:
		s.logger.Info(ctx, "late-captured payment is in a final status, recording refund reference only",
			"payment_id", existingPayment.ID, "status", existingPayment.PaymentStatus)
		_, err := paymentService.UpdatePayment(ctx, existingPayment.ID, dto.UpdatePaymentRequest{
			GatewayPaymentID: lo.ToPtr(stripePaymentIntentID),
			Metadata:         &metadata,
		})
		return err
	}

	_, err := paymentService.UpdatePayment(ctx, existingPayment.ID, dto.UpdatePaymentRequest{
		PaymentStatus:    lo.ToPtr(string(types.PaymentStatusRefunded)),
		RefundedAt:       lo.ToPtr(now),
		GatewayPaymentID: lo.ToPtr(stripePaymentIntentID),
		Metadata:         &metadata,
	})
	return err
}

// ensureRefunded submits a full refund to Stripe unless the PaymentIntent is already
// fully refunded. Returns the Stripe refund ID, empty when already refunded.
func (s *PaymentService) ensureRefunded(ctx context.Context, paymentIntentID string, flexpricePaymentID string) (string, error) {
	stripeClient, _, err := s.client.GetStripeClient(ctx)
	if err != nil {
		return "", ierr.WithError(err).
			WithMessage("failed to get Stripe client for refund").
			Mark(ierr.ErrInternal)
	}

	// The idempotency key only lasts 24h, so this check covers later redeliveries.
	// latest_charge must be expanded — unexpanded it carries only the ID.
	params := &stripe.PaymentIntentRetrieveParams{
		Expand: []*string{stripe.String("latest_charge")},
	}
	if pi, err := stripeClient.V1PaymentIntents.Retrieve(ctx, paymentIntentID, params); err != nil {
		s.logger.Info(ctx, "failed to read stripe payment intent before refunding, proceeding anyway",
			"stripe_payment_intent_id", paymentIntentID, "error", err)
	} else if pi.LatestCharge != nil && pi.LatestCharge.Refunded {
		s.logger.Info(ctx, "stripe payment intent is already fully refunded, skipping duplicate submission",
			"stripe_payment_intent_id", paymentIntentID)
		return "", nil
	}

	refundParams := &stripe.RefundCreateParams{
		PaymentIntent: stripe.String(paymentIntentID),
	}
	refundParams.SetIdempotencyKey(refundIdempotencyKey(ctx, flexpricePaymentID))

	refund, err := stripeClient.V1Refunds.Create(ctx, refundParams)
	if err != nil {
		return "", err
	}
	return refund.ID, nil
}

func chargeIdempotencyKey(ctx context.Context, paymentID string) string {
	return idempotency.NewGenerator().GenerateKey(idempotency.ScopePayment, map[string]interface{}{
		"payment_id":     paymentID,
		"tenant_id":      types.GetTenantID(ctx),
		"environment_id": types.GetEnvironmentID(ctx),
	})
}

func refundIdempotencyKey(ctx context.Context, paymentID string) string {
	return idempotency.NewGenerator().GenerateKey(idempotency.ScopeRefund, map[string]interface{}{
		"payment_id":     paymentID,
		"tenant_id":      types.GetTenantID(ctx),
		"environment_id": types.GetEnvironmentID(ctx),
	})
}
