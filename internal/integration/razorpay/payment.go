package razorpay

import (
	"context"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/domain/customer"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/types/integrations"
)

// AutoChargeRequest is the input for PaymentService.AutoCharge.
type AutoChargeRequest struct {
	InvoiceID          string
	RazorpayCustomerID string
	TokenID            string          // Razorpay token ID (from GetCustomerTokens)
	Amount             decimal.Decimal // in major units (e.g. rupees)
	Currency           string          // ISO code, e.g. "INR"
	FlexPricePaymentID string          // FlexPrice payment.ID — embedded in Razorpay notes for webhook reconciliation
	Contact            string          // Customer contact number — required by Razorpay for recurring/token-based charges
	Email              string          // Customer email — sent alongside contact for Razorpay-side validation
}

// PaymentFailure is a Razorpay decline to apply to a Flexprice payment.
type PaymentFailure struct {
	RazorpayPaymentID string
	PaymentMethodID   string
	Message           string
}

// AutoChargeResult is the output of PaymentService.AutoCharge.
type AutoChargeResult struct {
	RazorpayPaymentID string // may be empty if the payment was already in-flight (AlreadySubmitted=true)
	RazorpayOrderID   string // Razorpay order_xxx — always populated when a new or existing order was resolved
	AlreadySubmitted  bool   // true = payment was previously submitted; webhook will reconcile
	Method            types.PaymentMethodType
}

// ChargeSavedTokenRequest is the input for PaymentService.ChargeSavedToken.
type ChargeSavedTokenRequest struct {
	Customer           *customer.Customer
	InvoiceID          string
	Amount             decimal.Decimal
	Currency           string
	FlexPricePaymentID string
	PreferredMethod    types.PaymentMethodType // empty = Card, UPI, then ENACH
	TokenID            string                  // charge this mandate only; empty picks the newest usable one
}

// orderPaymentsTimeout bounds the order read that finds a link's declines; a slow or failed read returns none.
const orderPaymentsTimeout = 3 * time.Second

// PaymentLinkStatus captures the fields the FlexPrice sync path needs from a
// Razorpay payment link fetch.
type PaymentLinkStatus struct {
	// Status is the Razorpay-native payment link status:
	// "created" | "partially_paid" | "paid" | "expired" | "cancelled".
	Status string
	// RazorpayPaymentID is the pay_xxx of the first captured attempt on the link
	// (empty when no attempt has been captured yet). Provided so the caller can
	// backfill gateway_payment_id and cut over to the direct payment-status path
	// on subsequent syncs.
	RazorpayPaymentID string
	// OrderID is the order behind the link; its payments include the declines the link does not list.
	OrderID string
}

// PaymentService handles Razorpay payment operations
type PaymentService struct {
	client         RazorpayClient
	customerSvc    RazorpayCustomerService
	invoiceSyncSvc *InvoiceSyncService
	locker         cache.Locker
	logger         *logger.Logger
}

// NewPaymentService creates a Razorpay payment service. locker is required.
func NewPaymentService(
	client RazorpayClient,
	customerSvc RazorpayCustomerService,
	invoiceSyncSvc *InvoiceSyncService,
	locker cache.Locker,
	logger *logger.Logger,
) *PaymentService {
	return &PaymentService{
		client:         client,
		customerSvc:    customerSvc,
		invoiceSyncSvc: invoiceSyncSvc,
		locker:         locker,
		logger:         logger,
	}
}

// CreatePaymentLink creates a Razorpay payment link
func (s *PaymentService) CreatePaymentLink(ctx context.Context, req *CreatePaymentLinkRequest, customerService interfaces.CustomerService, invoiceService interfaces.InvoiceService) (*RazorpayPaymentLinkResponse, error) {
	s.logger.Info(ctx, "creating razorpay payment link",
		"invoice_id", req.InvoiceID,
		"customer_id", req.CustomerID,
		"amount", req.Amount.String(),
		"currency", req.Currency,
	)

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

	// Check if invoice is already synced to Razorpay
	// If yes, return the Razorpay invoice payment URL from entity mapping metadata
	if s.invoiceSyncSvc != nil {
		razorpayInvoiceMapping, err := s.invoiceSyncSvc.GetExistingRazorpayMapping(ctx, req.InvoiceID)
		if err == nil && razorpayInvoiceMapping != nil {
			// Check if payment URL is stored in metadata
			if paymentURL, ok := razorpayInvoiceMapping.Metadata["razorpay_payment_url"].(string); ok && paymentURL != "" {
				razorpayInvoiceID := razorpayInvoiceMapping.ProviderEntityID

				s.logger.Info(ctx, "invoice already synced to Razorpay, returning stored payment URL",
					"flexprice_invoice_id", req.InvoiceID,
					"razorpay_invoice_id", razorpayInvoiceID,
					"payment_url", paymentURL)

				// Return the Razorpay invoice payment URL
				// Payments made through this URL will automatically be associated with the Razorpay invoice
				return &RazorpayPaymentLinkResponse{
					ID:                    razorpayInvoiceID,
					PaymentURL:            paymentURL,
					Amount:                req.Amount,
					Currency:              req.Currency,
					Status:                "created",
					PaymentID:             req.PaymentID,
					IsRazorpayInvoiceLink: true,
				}, nil
			}

			// If no payment URL in metadata, log and continue to create separate payment link
			s.logger.Debug(ctx, "invoice synced to Razorpay but no payment URL found in metadata",
				"flexprice_invoice_id", req.InvoiceID,
				"razorpay_invoice_id", razorpayInvoiceMapping.ProviderEntityID)
		}
	}

	// Continue with creating separate payment link...
	// Ensure customer is synced to Razorpay before creating payment link
	flexpriceCustomer, err := s.customerSvc.EnsureCustomerSyncedToRazorpay(ctx, req.CustomerID, customerService)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to sync customer to Razorpay").
			WithReportableDetails(map[string]interface{}{
				"customer_id": req.CustomerID,
			}).
			Mark(ierr.ErrValidation)
	}

	// Get Razorpay customer ID (should exist after sync)
	razorpayCustomerID, exists := flexpriceCustomer.Metadata["razorpay_customer_id"]
	if !exists || razorpayCustomerID == "" {
		return nil, ierr.NewError("customer does not have Razorpay customer ID after sync").
			WithHint("Failed to sync customer to Razorpay").
			WithReportableDetails(map[string]interface{}{
				"customer_id": req.CustomerID,
			}).
			Mark(ierr.ErrValidation)
	}

	// Convert amount to smallest currency unit (paise for INR, cents for USD, etc.)
	// Razorpay expects amounts in smallest currency unit
	amountInSmallestUnit := req.Amount.Mul(decimal.NewFromInt(100)).IntPart()

	notes := map[string]string{
		"flexprice_invoice_id":  req.InvoiceID,
		"flexprice_customer_id": req.CustomerID,
		"flexprice_payment_id":  req.PaymentID,
		"payment_source":        "flexprice",
	}

	invoiceNumber := DefaultInvoiceLabel
	if invoiceResp.InvoiceNumber != nil && *invoiceResp.InvoiceNumber != "" {
		invoiceNumber = *invoiceResp.InvoiceNumber
	}
	itemNames := lo.Map(invoiceResp.LineItems, func(item *dto.InvoiceLineItemResponse, _ int) string {
		return lineItemName(&item.InvoiceLineItem)
	})
	descriptionWithLineItems := linkDescription(flexpriceCustomer.Name, itemNames) + " | " + invoiceNumber

	s.logger.Info(ctx, "formatted payment description",
		"invoice_id", req.InvoiceID,
		"description", descriptionWithLineItems)

	// Build customer info object
	// Razorpay payment links require customer object with name, email, and optionally contact
	customerInfo := map[string]interface{}{
		"name": flexpriceCustomer.Name,
	}
	if flexpriceCustomer.Email != "" {
		customerInfo["email"] = flexpriceCustomer.Email
	}
	if flexpriceCustomer.Contact != nil && *flexpriceCustomer.Contact != "" {
		customerInfo["contact"] = *flexpriceCustomer.Contact
	}

	// Prepare payment link data according to Razorpay API format
	// Following the exact format from Razorpay documentation
	paymentLinkData := map[string]interface{}{
		"amount":      amountInSmallestUnit,
		"currency":    strings.ToUpper(req.Currency),
		"description": descriptionWithLineItems,
		"customer":    customerInfo,
		"notify": map[string]interface{}{
			"sms":   req.NotifyCustomer,
			"email": req.NotifyCustomer,
		},
		"reminder_enable": req.NotifyCustomer,
		"notes":           notes,
	}

	// expire_by closes the link at a known time so the session can outlive it.
	if req.ExpiresAt != nil {
		paymentLinkData["expire_by"] = clampExpireBy(*req.ExpiresAt).Unix()
	}

	// Razorpay only supports a single callback_url (unlike Stripe's success_url and cancel_url)
	// The customer will be redirected to this URL after completing OR cancelling the payment
	// Use callback_method: "get" as required by Razorpay for payment links
	if req.SuccessURL != "" {
		paymentLinkData["callback_url"] = req.SuccessURL
		paymentLinkData["callback_method"] = "get" // Only "get" is supported by Razorpay payment links
		s.logger.Info(ctx, "callback URL configured for payment link",
			"invoice_id", req.InvoiceID,
			"callback_url", req.SuccessURL)
	} else {
		s.logger.Info(ctx, "no callback URL provided - customer will not be redirected after payment",
			"invoice_id", req.InvoiceID)
	}
	// Note: CancelURL is not supported by Razorpay - callback_url is used for both success and cancel

	s.logger.Info(ctx, "creating payment link in Razorpay",
		"invoice_id", req.InvoiceID,
		"customer_id", req.CustomerID,
		"razorpay_customer_id", razorpayCustomerID,
		"amount", amountInSmallestUnit,
		"currency", req.Currency)

	// Create payment link in Razorpay using wrapper function
	razorpayPaymentLink, err := s.client.CreatePaymentLink(ctx, paymentLinkData)
	if err != nil {
		s.logger.Error(ctx, "failed to create Razorpay payment link",
			"error", err,
			"invoice_id", req.InvoiceID)
		return nil, err
	}

	// Safely extract response fields with type assertions
	paymentLinkID, ok := razorpayPaymentLink["id"].(string)
	if !ok || paymentLinkID == "" {
		s.logger.Error(ctx, "missing payment link id in Razorpay response",
			"error", err,
			"invoice_id", req.InvoiceID)
		return nil, ierr.NewError("razorpay payment link id missing in response").
			WithHint("Check Razorpay CreatePaymentLink response payload").
			Mark(ierr.ErrSystem)
	}

	paymentLinkURL, ok := razorpayPaymentLink["short_url"].(string)
	if !ok || paymentLinkURL == "" {
		s.logger.Error(ctx, "missing payment link URL in Razorpay response",
			"error", err,
			"invoice_id", req.InvoiceID,
			"payment_link_id", paymentLinkID)
		return nil, ierr.NewError("razorpay payment link URL missing in response").
			WithHint("Check Razorpay CreatePaymentLink response payload").
			Mark(ierr.ErrSystem)
	}

	status, ok := razorpayPaymentLink["status"].(string)
	if !ok {
		// Default to "created" if status is missing
		status = "created"
		s.logger.Info(ctx, "missing status in Razorpay payment link response, using default",
			"invoice_id", req.InvoiceID,
			"payment_link_id", paymentLinkID)
	}

	createdAtFloat, ok := razorpayPaymentLink["created_at"].(float64)
	var createdAt int64
	if ok {
		createdAt = int64(createdAtFloat)
	} else {
		// Fallback to current time if created_at is missing
		createdAt = clock.Now().Unix()
		s.logger.Info(ctx, "missing created_at in Razorpay payment link response, using current time",
			"invoice_id", req.InvoiceID,
			"payment_link_id", paymentLinkID)
	}

	var expiresAt *time.Time
	if expireByFloat, ok := razorpayPaymentLink["expire_by"].(float64); ok && expireByFloat > 0 {
		t := time.Unix(int64(expireByFloat), 0).UTC()
		expiresAt = &t
	}

	response := &RazorpayPaymentLinkResponse{
		ID:         paymentLinkID,
		PaymentURL: paymentLinkURL,
		Amount:     req.Amount,
		Currency:   req.Currency,
		Status:     status,
		CreatedAt:  createdAt,
		PaymentID:  req.PaymentID,
		ExpiresAt:  expiresAt,
	}

	s.logger.Info(ctx, "successfully created razorpay payment link",
		"payment_id", response.PaymentID,
		"payment_link_id", paymentLinkID,
		"payment_url", paymentLinkURL,
		"invoice_id", req.InvoiceID,
		"amount", req.Amount.String(),
		"currency", req.Currency,
	)

	return response, nil
}

// ReconcilePaymentWithInvoice updates the invoice payment status and amounts when a payment succeeds
func (s *PaymentService) ReconcilePaymentWithInvoice(ctx context.Context, paymentID string, paymentAmount decimal.Decimal, paymentService interfaces.PaymentService, invoiceService interfaces.InvoiceService) error {
	s.logger.Info(ctx, "starting payment reconciliation with invoice",
		"payment_id", paymentID,
		"payment_amount", paymentAmount.String())

	// Get the payment record
	payment, err := paymentService.GetPayment(ctx, dto.GetPaymentRequest{ID: paymentID})
	if err != nil {
		s.logger.Error(ctx, "failed to get payment record for reconciliation",
			"error", err,
			"payment_id", paymentID)
		return err
	}

	// Reconcile the invoice
	return s.reconcileInvoice(ctx, payment.DestinationID, paymentAmount, invoiceService)
}

// reconcileInvoice is the shared logic for invoice reconciliation
func (s *PaymentService) reconcileInvoice(ctx context.Context, invoiceID string, paymentAmount decimal.Decimal, invoiceService interfaces.InvoiceService) error {
	// Get the invoice
	invoiceResp, err := invoiceService.GetInvoice(ctx, invoiceID)
	if err != nil {
		s.logger.Error(ctx, "failed to get invoice for reconciliation",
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
		newPaymentStatus = types.PaymentStatusSucceeded
	} else if newAmountRemaining.IsNegative() {
		newPaymentStatus = types.PaymentStatusOverpaid
		newAmountRemaining = decimal.Zero
	} else {
		newPaymentStatus = types.PaymentStatusPending
	}

	s.logger.Info(ctx, "calculated new amounts for reconciliation",
		"invoice_id", invoiceID,
		"payment_amount", paymentAmount.String(),
		"new_amount_paid", newAmountPaid.String(),
		"new_amount_remaining", newAmountRemaining.String(),
		"new_payment_status", newPaymentStatus)

	// Update invoice
	err = invoiceService.ReconcilePaymentStatus(ctx, dto.ReconcilePaymentStatusRequest{InvoiceID: invoiceID, PaymentStatus: newPaymentStatus, Amount: &paymentAmount})
	if err != nil {
		s.logger.Error(ctx, "failed to update invoice payment status",
			"error", err,
			"invoice_id", invoiceID)
		return err
	}

	s.logger.Info(ctx, "successfully reconciled invoice",
		"invoice_id", invoiceID,
		"payment_amount", paymentAmount.String(),
		"new_payment_status", newPaymentStatus)

	return nil
}

// HandleExternalRazorpayPaymentFromWebhook handles external Razorpay payment from webhook event
// This is called when a payment.captured webhook is received without a flexprice_payment_id
func (s *PaymentService) HandleExternalRazorpayPaymentFromWebhook(
	ctx context.Context,
	payment map[string]interface{},
	paymentService interfaces.PaymentService,
	invoiceService interfaces.InvoiceService,
) error {
	razorpayPaymentID := lo.FromPtrOr(extractStringFromMap(payment, "id"), "")
	razorpayInvoiceID := lo.FromPtrOr(extractStringFromMap(payment, "invoice_id"), "")
	description := lo.FromPtrOr(extractStringFromMap(payment, "description"), "")
	orderID := lo.FromPtrOr(extractStringFromMap(payment, "order_id"), "")

	s.logger.Info(ctx, "no FlexPrice payment ID found, processing as external Razorpay payment",
		"razorpay_payment_id", razorpayPaymentID,
		"razorpay_invoice_id", razorpayInvoiceID,
		"order_id", orderID,
		"description", description,
	)

	// When payment goes through a Razorpay order (e.g. paid via invoice short-link),
	// Razorpay does NOT populate payment.invoice_id — it only puts the Razorpay invoice ID
	// in the description as "Invoice #inv_xxx". Extract it as a fallback.
	if razorpayInvoiceID == "" && strings.HasPrefix(description, "Invoice #") {
		razorpayInvoiceID = strings.TrimPrefix(description, "Invoice #")
		s.logger.Info(ctx, "extracted Razorpay invoice ID from payment description",
			"razorpay_payment_id", razorpayPaymentID,
			"razorpay_invoice_id", razorpayInvoiceID,
			"order_id", orderID,
		)
	}

	// Check if invoice ID exists (payment must be linked to an invoice)
	if razorpayInvoiceID == "" {
		s.logger.Info(ctx, "no Razorpay invoice ID found in external payment, skipping",
			"razorpay_payment_id", razorpayPaymentID,
			"order_id", orderID,
			"description", description)
		return nil
	}

	// Check if invoice sync is enabled for this connection
	conn, err := s.client.GetConnection(ctx)
	if err != nil {
		s.logger.Error(ctx, "failed to get connection for invoice sync check, skipping external payment",
			"error", err,
			"razorpay_payment_id", razorpayPaymentID)
		return nil
	}

	if !conn.IsInvoiceOutboundEnabled() {
		s.logger.Info(ctx, "invoice outbound sync disabled, skipping external payment",
			"razorpay_payment_id", razorpayPaymentID,
			"razorpay_invoice_id", razorpayInvoiceID,
			"connection_id", conn.ID)
		return nil
	}

	// Process external Razorpay payment
	if err := s.ProcessExternalRazorpayPayment(ctx, payment, razorpayInvoiceID, paymentService, invoiceService); err != nil {
		s.logger.Error(ctx, "failed to process external Razorpay payment",
			"error", err,
			"razorpay_payment_id", razorpayPaymentID,
			"razorpay_invoice_id", razorpayInvoiceID)
		return ierr.WithError(err).
			WithHint("Failed to process external payment").
			Mark(ierr.ErrSystem)
	}

	s.logger.Info(ctx, "successfully processed external Razorpay payment",
		"razorpay_payment_id", razorpayPaymentID,
		"razorpay_invoice_id", razorpayInvoiceID)
	return nil
}

// ProcessExternalRazorpayPayment processes a payment that was made directly in Razorpay (external to FlexPrice)
func (s *PaymentService) ProcessExternalRazorpayPayment(
	ctx context.Context,
	payment map[string]interface{},
	razorpayInvoiceID string,
	paymentService interfaces.PaymentService,
	invoiceService interfaces.InvoiceService,
) error {
	razorpayPaymentID := lo.FromPtrOr(extractStringFromMap(payment, "id"), "")

	s.logger.Info(ctx, "processing external Razorpay payment",
		"razorpay_payment_id", razorpayPaymentID,
		"razorpay_invoice_id", razorpayInvoiceID)

	// Step 1: Check if payment already exists (idempotency check)
	exists, err := s.PaymentExistsByGatewayPaymentID(ctx, razorpayPaymentID, paymentService)
	if err != nil {
		s.logger.Error(ctx, "failed to check if payment exists",
			"error", err,
			"razorpay_payment_id", razorpayPaymentID)
		// Continue processing on error
	} else if exists {
		s.logger.Info(ctx, "payment already exists for this Razorpay payment, skipping",
			"razorpay_payment_id", razorpayPaymentID,
			"razorpay_invoice_id", razorpayInvoiceID)
		return nil
	}

	// Step 2: Get FlexPrice invoice ID from Razorpay invoice

	flexpriceInvoiceID, err := s.invoiceSyncSvc.GetFlexPriceInvoiceID(ctx, razorpayInvoiceID)
	if err != nil {
		s.logger.Error(ctx, "failed to get FlexPrice invoice ID",
			"error", err,
			"razorpay_invoice_id", razorpayInvoiceID)
		return err
	}

	s.logger.Info(ctx, "found FlexPrice invoice for external payment",
		"razorpay_payment_id", razorpayPaymentID,
		"razorpay_invoice_id", razorpayInvoiceID,
		"flexprice_invoice_id", flexpriceInvoiceID)

	invoiceResp, err := invoiceService.GetInvoice(ctx, flexpriceInvoiceID)
	if err != nil {
		s.logger.Error(ctx, "failed to get FlexPrice invoice for external payment",
			"error", err,
			"flexprice_invoice_id", flexpriceInvoiceID)
		return err
	}
	if err := validateExternalPaymentForInvoice(payment, invoiceResp); err != nil {
		s.logger.Error(ctx, "external razorpay payment does not match flexprice invoice, not recording it",
			"error", err,
			"razorpay_payment_id", razorpayPaymentID,
			"flexprice_invoice_id", flexpriceInvoiceID)
		return err
	}

	// Step 3: Create external payment record
	err = s.createExternalPaymentRecord(ctx, payment, flexpriceInvoiceID, paymentService)
	if err != nil {
		s.logger.Error(ctx, "failed to create external payment record",
			"error", err,
			"razorpay_payment_id", razorpayPaymentID)
		return err
	}

	// Step 4: Reconcile invoice with external payment
	amount := extractAmountFromPayment(payment)
	err = s.reconcileInvoice(ctx, flexpriceInvoiceID, amount, invoiceService)
	if err != nil {
		s.logger.Error(ctx, "failed to reconcile invoice with external payment",
			"error", err,
			"invoice_id", flexpriceInvoiceID,
			"amount", amount.String())
		return err
	}

	s.logger.Info(ctx, "successfully processed external Razorpay payment",
		"razorpay_payment_id", razorpayPaymentID,
		"flexprice_invoice_id", flexpriceInvoiceID,
		"amount", amount.String())

	return nil
}

// createExternalPaymentRecord creates a payment record for an external Razorpay payment
func (s *PaymentService) createExternalPaymentRecord(
	ctx context.Context,
	payment map[string]interface{},
	invoiceID string,
	paymentService interfaces.PaymentService,
) error {
	razorpayPaymentID := lo.FromPtrOr(extractStringFromMap(payment, "id"), "")
	amount := extractAmountFromPayment(payment)
	currency := lo.FromPtrOr(extractStringFromMap(payment, "currency"), "INR")
	method := lo.FromPtrOr(extractStringFromMap(payment, "method"), "")
	email := lo.FromPtrOr(extractStringFromMap(payment, "email"), "")
	contact := lo.FromPtrOr(extractStringFromMap(payment, "contact"), "")

	s.logger.Info(ctx, "creating external payment record",
		"razorpay_payment_id", razorpayPaymentID,
		"invoice_id", invoiceID,
		"amount", amount.String(),
		"currency", currency,
		"method", method)

	// Extract payment method ID based on method type
	paymentMethodID := extractPaymentMethodID(payment, method)

	// Create payment record with all details in metadata (for traceability)
	now := clock.Now()
	gatewayType := types.PaymentGatewayTypeRazorpay
	createReq := &dto.CreatePaymentRequest{
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     invoiceID,
		PaymentMethodType: types.PaymentMethodTypeCard, // Default to card
		Amount:            amount,
		Currency:          strings.ToUpper(currency),
		PaymentGateway:    &gatewayType,
		ProcessPayment:    false, // Don't process - already succeeded in Razorpay
		PaymentMethodID:   paymentMethodID,
		Metadata: types.Metadata{
			"payment_source":      "razorpay_external",
			"razorpay_payment_id": razorpayPaymentID,
			"razorpay_method":     method,
			"webhook_event_id":    razorpayPaymentID, // For idempotency
			"succeeded_at":        now.Format(time.RFC3339),
			"customer_email":      email,
			"customer_contact":    contact,
		},
	}

	paymentResp, err := paymentService.CreatePayment(ctx, createReq)
	if err != nil {
		s.logger.Error(ctx, "failed to create external payment record",
			"error", err,
			"razorpay_payment_id", razorpayPaymentID,
			"invoice_id", invoiceID)
		return err
	}

	// Update payment to succeeded status
	// Note: We need to update because CreatePaymentRequest doesn't support setting status directly
	updateReq := dto.UpdatePaymentRequest{
		PaymentStatus:    lo.ToPtr(string(types.PaymentStatusSucceeded)),
		GatewayPaymentID: lo.ToPtr(razorpayPaymentID),
		SucceededAt:      lo.ToPtr(now),
	}

	_, err = paymentService.UpdatePayment(ctx, paymentResp.ID, updateReq)
	if err != nil {
		s.logger.Error(ctx, "failed to update external payment status",
			"error", err,
			"payment_id", paymentResp.ID,
			"razorpay_payment_id", razorpayPaymentID)
		return err
	}

	if err := paymentService.RecordAttempt(ctx, paymentResp.ID, dto.RecordAttemptRequest{
		PaymentStatus:    types.PaymentStatusSucceeded,
		GatewayAttemptID: razorpayPaymentID,
	}); err != nil {
		s.logger.Error(ctx, "failed to record external payment attempt",
			"error", err,
			"payment_id", paymentResp.ID,
			"razorpay_payment_id", razorpayPaymentID)
	}

	s.logger.Info(ctx, "successfully created external payment record",
		"payment_id", paymentResp.ID,
		"razorpay_payment_id", razorpayPaymentID,
		"invoice_id", invoiceID,
		"amount", amount.String())

	return nil
}

// PaymentExistsByGatewayPaymentID checks if a payment already exists with the given gateway payment ID
func (s *PaymentService) PaymentExistsByGatewayPaymentID(
	ctx context.Context,
	gatewayPaymentID string,
	paymentService interfaces.PaymentService,
) (bool, error) {
	if gatewayPaymentID == "" {
		return false, nil
	}

	// Create filter to query payments by gateway_payment_id
	filter := types.NewNoLimitPaymentFilter()
	limit := 1
	filter.QueryFilter.Limit = &limit
	filter.GatewayPaymentID = &gatewayPaymentID

	// Query payments
	payments, err := paymentService.ListPayments(ctx, filter)
	if err != nil {
		return false, err
	}

	// Return true if any payment exists with this gateway payment ID
	return len(payments.Items) > 0, nil
}

// validateExternalPaymentForInvoice allows a payment to settle part of an invoice, never
// nothing and never in a currency other than the invoice's.
func validateExternalPaymentForInvoice(payment map[string]interface{}, invoiceResp *dto.InvoiceResponse) error {
	amount := extractAmountFromPayment(payment)
	currency := lo.FromPtrOr(extractStringFromMap(payment, "currency"), "")
	if amount.IsPositive() && strings.EqualFold(currency, invoiceResp.Currency) {
		return nil
	}
	return ierr.NewError("razorpay payment does not match invoice").
		WithHint("The payment amount must be positive and in the invoice currency").
		WithReportableDetails(map[string]interface{}{
			"invoice_id":       invoiceResp.ID,
			"amount":           amount.String(),
			"currency":         currency,
			"invoice_currency": invoiceResp.Currency,
		}).
		Mark(ierr.ErrValidation)
}

// extractStringFromMap safely extracts a string value from map
func extractStringFromMap(data map[string]interface{}, key string) *string {
	if val, ok := data[key].(string); ok {
		return &val
	}
	return nil
}

// extractAmountFromPayment extracts and converts amount from payment data
func extractAmountFromPayment(payment map[string]interface{}) decimal.Decimal {
	// Razorpay amount is in smallest currency unit (paise)
	if amountInt, ok := payment["amount"].(int64); ok {
		return decimal.NewFromInt(amountInt).Div(decimal.NewFromInt(100))
	}
	if amountFloat, ok := payment["amount"].(float64); ok {
		return decimal.NewFromFloat(amountFloat).Div(decimal.NewFromInt(100))
	}
	return decimal.Zero
}

// extractPaymentMethodID extracts payment method ID based on method type
func extractPaymentMethodID(payment map[string]interface{}, method string) string {
	switch method {
	case "card":
		if cardID, ok := payment["card_id"].(string); ok {
			return cardID
		}
	case "upi":
		if vpa, ok := payment["vpa"].(string); ok {
			return vpa
		}
	case "wallet":
		if wallet, ok := payment["wallet"].(string); ok {
			return wallet
		}
	case "netbanking":
		if bank, ok := payment["bank"].(string); ok {
			return bank
		}
	}
	return ""
}

// selectAutoChargeToken finds the first usable token. When preferred is set only
// that method is tried; otherwise Card, UPI, then ENACH (slowest to settle).
func selectAutoChargeToken(
	tokens []*interfaces.ProviderPaymentMethod,
	preferred types.PaymentMethodType,
	amount decimal.Decimal,
) (*interfaces.ProviderPaymentMethod, bool) {
	priority := []types.PaymentMethodType{
		types.PaymentMethodTypeCard,
		types.PaymentMethodTypeUPI,
		types.PaymentMethodTypeENACH,
	}
	if preferred != "" {
		priority = []types.PaymentMethodType{preferred}
	}

	for _, method := range priority {
		if token, ok := SelectUsableToken(tokens, method, amount); ok {
			return token, true
		}
	}

	return nil, false
}

// SelectSavedToken returns the customer's Razorpay ID and a recurring token able to pay amount; token is nil when there is none.
// A tokenID limits the choice to that mandate.
func (s *PaymentService) SelectSavedToken(
	ctx context.Context,
	customerID string,
	amount decimal.Decimal,
	preferred types.PaymentMethodType,
	tokenID string,
) (razorpayCustomerID string, token *interfaces.ProviderPaymentMethod, err error) {
	razorpayCustomerID, tokens, err := s.customerSvc.ListCustomerTokens(ctx, customerID)
	if err != nil {
		return "", nil, err
	}
	if tokenID != "" {
		tokens = lo.Filter(tokens, func(t *interfaces.ProviderPaymentMethod, _ int) bool {
			return t != nil && t.GatewayMethodID == tokenID
		})
	}

	token, ok := selectAutoChargeToken(tokens, preferred, amount)
	if !ok {
		s.logger.Info(ctx, "no usable Razorpay token",
			"customer_id", customerID,
			"amount", amount.String(),
			"preferred_method", preferred,
			"tokens_inspected", len(tokens))
		return razorpayCustomerID, nil, nil
	}
	return razorpayCustomerID, token, nil
}

// ChargeSavedToken selects a confirmed token for an already-mapped Razorpay
// customer and submits AutoCharge.
func (s *PaymentService) ChargeSavedToken(
	ctx context.Context,
	req ChargeSavedTokenRequest,
) (*AutoChargeResult, bool, error) {
	if s == nil || req.Customer == nil || req.Customer.ID == "" {
		return nil, false, nil
	}

	razorpayCustomerID, token, err := s.SelectSavedToken(ctx, req.Customer.ID, req.Amount, req.PreferredMethod, req.TokenID)
	if err != nil {
		s.logger.Info(ctx, "list Razorpay tokens failed, no saved token to charge",
			"customer_id", req.Customer.ID, "error", err)
		return nil, false, nil
	}
	if token == nil {
		return nil, false, nil
	}

	var contact string
	if req.Customer.Contact != nil {
		contact = *req.Customer.Contact
	}

	result, err := s.AutoCharge(ctx, AutoChargeRequest{
		InvoiceID:          req.InvoiceID,
		RazorpayCustomerID: razorpayCustomerID,
		TokenID:            token.GatewayMethodID,
		Amount:             req.Amount,
		Currency:           req.Currency,
		FlexPricePaymentID: req.FlexPricePaymentID,
		Contact:            contact,
		Email:              req.Customer.Email,
	})
	if err != nil {
		return nil, false, err
	}
	result.Method = token.Method

	s.logger.Info(ctx, "charge saved token: submitted",
		"invoice_id", req.InvoiceID,
		"token_id", token.GatewayMethodID,
		"method", token.Method,
		"razorpay_payment_id", result.RazorpayPaymentID,
		"already_submitted", result.AlreadySubmitted,
	)

	return result, true, nil
}

// AutoCharge charges a saved mandate token off-session. Razorpay doesn't dedupe order receipts,
// so callers hold LockInvoiceCharge to keep an invoice from being charged twice.
func (s *PaymentService) AutoCharge(ctx context.Context, req AutoChargeRequest) (*AutoChargeResult, error) {
	s.logger.Info(ctx, "initiating Razorpay auto-charge",
		"invoice_id", req.InvoiceID,
		"razorpay_customer_id", req.RazorpayCustomerID,
		"amount", req.Amount.String(),
		"currency", req.Currency)

	amountPaise := toPaise(req.Amount)

	orderData := map[string]interface{}{
		"amount":          amountPaise,
		"currency":        strings.ToUpper(req.Currency),
		"payment_capture": true,
		"receipt":         req.FlexPricePaymentID,
		"notes": map[string]interface{}{
			"flexprice_invoice_id": req.InvoiceID,
			"flexprice_payment_id": req.FlexPricePaymentID,
		},
	}

	order, err := s.client.CreateOrder(ctx, orderData)
	if err != nil {
		return nil, err
	}

	orderID, ok := order["id"].(string)
	if !ok || orderID == "" {
		s.logger.Error(ctx, "Razorpay CreateOrder response missing order ID",
			"error", err,
			"invoice_id", req.InvoiceID)
		return nil, ierr.NewError("razorpay order ID missing in response").Mark(ierr.ErrInternal)
	}
	return s.submitRecurringPayment(ctx, req, orderID)
}

// submitRecurringPayment calls Razorpay's recurring payment API against orderID.
func (s *PaymentService) submitRecurringPayment(ctx context.Context, req AutoChargeRequest, orderID string) (*AutoChargeResult, error) {
	amountPaise := toPaise(req.Amount)

	paymentData := map[string]interface{}{
		"amount":      amountPaise,
		"currency":    strings.ToUpper(req.Currency),
		"order_id":    orderID,
		"customer_id": req.RazorpayCustomerID,
		"token":       req.TokenID,
		"recurring":   true,
		"description": "Auto-charge for invoice " + req.InvoiceID,
		"notes": map[string]interface{}{
			"flexprice_invoice_id": req.InvoiceID,
			"flexprice_payment_id": req.FlexPricePaymentID,
		},
	}
	// Razorpay requires a contact number for recurring/token-based charges, and
	// validates it (plus email, when present) against the stored customer_id/token.
	if req.Contact != "" {
		paymentData["contact"] = req.Contact
	}
	if req.Email != "" {
		paymentData["email"] = req.Email
	}

	payment, err := s.client.CreateRecurringPayment(ctx, paymentData)
	if err != nil {
		// If Razorpay rejects because the order is already being processed, treat as AlreadySubmitted.
		if isOrderAlreadyProcessingError(err) {
			s.logger.Info(ctx, "razorpay order already being processed, returning AlreadySubmitted",
				"invoice_id", req.InvoiceID,
				"order_id", orderID)
			return &AutoChargeResult{AlreadySubmitted: true}, nil
		}
		return nil, err
	}

	razorpayPaymentID, _ := payment["razorpay_payment_id"].(string)
	s.logger.Info(ctx, "recurring payment submitted to Razorpay",
		"invoice_id", req.InvoiceID,
		"order_id", orderID,
		"razorpay_payment_id", razorpayPaymentID)
	return &AutoChargeResult{
		RazorpayPaymentID: razorpayPaymentID,
		RazorpayOrderID:   orderID,
	}, nil
}

// isOrderAlreadyProcessingError reports whether the Razorpay error indicates the order
// already has a payment in progress ("Order already has a payment").
// We match the specific Razorpay phrase to avoid false-positives on generic
// "order ... payment" text (e.g. "payment failed for the order").
func isOrderAlreadyProcessingError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "order already")
}

const refundLockTTL = 15 * time.Minute

// MarkPaymentFailed moves a payment to FAILED with Razorpay's reason; the payment.failed webhook and the gateway sync share it.
func (s *PaymentService) MarkPaymentFailed(ctx context.Context, p *dto.PaymentResponse, failure PaymentFailure, paymentService interfaces.PaymentService) error {
	message := lo.CoalesceOrEmpty(failure.Message, "Payment failed")
	updateReq := dto.UpdatePaymentRequest{
		PaymentStatus:    lo.ToPtr(string(types.PaymentStatusFailed)),
		FailedAt:         lo.ToPtr(clock.Now()),
		ErrorMessage:     &message,
		GatewayPaymentID: &failure.RazorpayPaymentID,
		PaymentMethodID:  lo.EmptyableToPtr(failure.PaymentMethodID),
	}
	_, err := paymentService.UpdatePayment(ctx, p.ID, updateReq)
	return err
}

// Full refund when payment lands after checkout expired or failed.
func (s *PaymentService) RefundLateCapturedPayment(
	ctx context.Context,
	flexpricePaymentID string,
	razorpayPaymentID string,
	paymentService interfaces.PaymentService,
) error {
	lockKey := cache.GenerateKey(ctx, cache.PrefixRazorpayWebhookRefundLock, flexpricePaymentID)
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
			s.logger.Error(ctx, "failed to release refund lock", "payment_id", flexpricePaymentID, "error", releaseErr)
		}
	}()

	existingPayment, err := paymentService.GetPayment(ctx, dto.GetPaymentRequest{ID: flexpricePaymentID})
	if err != nil {
		return ierr.WithError(err).
			WithMessage("failed to get payment record for refund").
			WithReportableDetails(map[string]interface{}{"payment_id": flexpricePaymentID}).
			Mark(ierr.ErrInternal)
	}
	if existingPayment.PaymentStatus == types.PaymentStatusRefunded || existingPayment.PaymentStatus == types.PaymentStatusPartiallyRefunded {
		s.logger.Info(ctx, "payment already refunded, skipping", "payment_id", flexpricePaymentID, "status", existingPayment.PaymentStatus)
		return nil
	}

	if err := paymentService.RecordAttempt(ctx, flexpricePaymentID, dto.RecordAttemptRequest{
		PaymentStatus:    types.PaymentStatusSucceeded,
		GatewayAttemptID: razorpayPaymentID,
	}); err != nil {
		s.logger.Error(ctx, "failed to record late-captured payment attempt",
			"error", err,
			"payment_id", flexpricePaymentID,
			"razorpay_payment_id", razorpayPaymentID)
	}

	refundID, err := s.EnsureRefunded(ctx, razorpayPaymentID, toPaise(existingPayment.Amount))
	if err != nil {
		return ierr.WithError(err).
			WithMessage("failed to refund late-captured payment at Razorpay").
			WithReportableDetails(map[string]interface{}{
				"payment_id":          flexpricePaymentID,
				"razorpay_payment_id": razorpayPaymentID,
			}).
			Mark(ierr.ErrInternal)
	}

	// A FAILED or VOIDED payment can't move again, so only the refund is recorded.
	if existingPayment.PaymentStatus == types.PaymentStatusFailed || existingPayment.PaymentStatus == types.PaymentStatusVoided {
		if refundID == "" {
			return nil
		}
		metadata := lo.Assign(existingPayment.Metadata, types.Metadata{"razorpay_refund_id": refundID})
		if _, err := paymentService.UpdatePayment(ctx, flexpricePaymentID, dto.UpdatePaymentRequest{Metadata: &metadata}); err != nil {
			return ierr.WithError(err).
				WithMessage("refund confirmed at Razorpay but failed to record it on the FlexPrice payment").
				WithReportableDetails(map[string]interface{}{
					"payment_id":          flexpricePaymentID,
					"razorpay_payment_id": razorpayPaymentID,
					"razorpay_refund_id":  refundID,
				}).
				Mark(ierr.ErrInternal)
		}
		return nil
	}

	if existingPayment.PaymentStatus != types.PaymentStatusSucceeded && existingPayment.PaymentStatus != types.PaymentStatusOverpaid {
		if _, err := paymentService.UpdatePayment(ctx, flexpricePaymentID, dto.UpdatePaymentRequest{
			PaymentStatus:    lo.ToPtr(string(types.PaymentStatusSucceeded)),
			SucceededAt:      lo.ToPtr(clock.Now()),
			GatewayPaymentID: lo.ToPtr(razorpayPaymentID),
		}); err != nil {
			return ierr.WithError(err).
				WithMessage("refund confirmed at Razorpay but failed to record the capture on the FlexPrice payment").
				WithReportableDetails(map[string]interface{}{
					"payment_id":          flexpricePaymentID,
					"razorpay_payment_id": razorpayPaymentID,
					"razorpay_refund_id":  refundID,
				}).
				Mark(ierr.ErrInternal)
		}
	}

	updateReq := dto.UpdatePaymentRequest{
		PaymentStatus:    lo.ToPtr(string(types.PaymentStatusRefunded)),
		RefundedAt:       lo.ToPtr(clock.Now()),
		GatewayPaymentID: lo.ToPtr(razorpayPaymentID),
	}
	if refundID != "" {
		metadata := lo.Assign(existingPayment.Metadata, types.Metadata{"razorpay_refund_id": refundID})
		updateReq.Metadata = &metadata
	}
	if _, err := paymentService.UpdatePayment(ctx, flexpricePaymentID, updateReq); err != nil {
		return ierr.WithError(err).
			WithMessage("refund confirmed at Razorpay but failed to update FlexPrice payment status").
			WithReportableDetails(map[string]interface{}{
				"payment_id":         flexpricePaymentID,
				"razorpay_refund_id": refundID,
			}).
			Mark(ierr.ErrInternal)
	}

	return nil
}

// EnsureRefunded refunds what remains of amountPaise on a Razorpay payment.
func (s *PaymentService) EnsureRefunded(ctx context.Context, razorpayPaymentID string, amountPaise int64) (string, error) {
	current, err := s.client.FetchPayment(ctx, razorpayPaymentID)
	if err != nil {
		s.logger.Info(ctx, "failed to check current Razorpay refund status before submitting, proceeding anyway",
			"razorpay_payment_id", razorpayPaymentID, "error", err)
	}

	refundStatus, _ := current["refund_status"].(string)
	if refundStatus == "full" {
		s.logger.Info(ctx, "payment already fully refunded at Razorpay, skipping duplicate submission",
			"razorpay_payment_id", razorpayPaymentID)
		return "", nil
	}
	if refundStatus == "partial" {
		refunded, _ := current["amount_refunded"].(float64)
		amountPaise -= int64(refunded)
	}
	if amountPaise <= 0 {
		return "", nil
	}

	refundResp, err := s.client.RefundPayment(ctx, razorpayPaymentID, amountPaise, "")
	if err != nil {
		return "", err
	}
	refundID, _ := refundResp["id"].(string)
	return refundID, nil
}

// GetPaymentStatus fetches the current status of a Razorpay payment.
// Returns the raw Razorpay status string ("created", "authorized", "captured", "refunded", "failed") and the error description of a failed payment.
func (s *PaymentService) GetPaymentStatus(ctx context.Context, razorpayPaymentID string) (string, string, error) {
	if razorpayPaymentID == "" {
		return "", "", ierr.NewError("razorpay_payment_id is required").Mark(ierr.ErrValidation)
	}
	result, err := s.client.FetchPayment(ctx, razorpayPaymentID)
	if err != nil {
		s.logger.Error(ctx, "failed to fetch Razorpay payment status",
			"razorpay_payment_id", razorpayPaymentID,
			"error", err)
		return "", "", err
	}
	status, ok := result["status"].(string)
	if !ok || status == "" {
		return "", "", ierr.NewError("razorpay payment status missing or invalid").
			WithHint("Expected a non-empty string status in Razorpay FetchPayment response").
			WithReportableDetails(map[string]interface{}{
				"razorpay_payment_id": razorpayPaymentID,
				"status":              result["status"],
			}).
			Mark(ierr.ErrSystem)
	}
	errorDescription, _ := result["error_description"].(string)
	return status, errorDescription, nil
}

// GetPaymentLinkStatus fetches a Razorpay payment link and returns its status
// plus the first captured pay_xxx from its payments array, if any.
func (s *PaymentService) GetPaymentLinkStatus(ctx context.Context, paymentLinkID string) (*PaymentLinkStatus, error) {
	if paymentLinkID == "" {
		return nil, ierr.NewError("payment_link_id is required").Mark(ierr.ErrValidation)
	}
	result, err := s.client.FetchPaymentLink(ctx, paymentLinkID)
	if err != nil {
		s.logger.Error(ctx, "failed to fetch Razorpay payment link",
			"payment_link_id", paymentLinkID, "error", err)
		return nil, err
	}
	status, ok := result["status"].(string)
	if !ok || status == "" {
		return nil, ierr.NewError("razorpay payment link status missing or invalid").
			WithHint("Expected a non-empty string status in Razorpay FetchPaymentLink response").
			WithReportableDetails(map[string]interface{}{
				"payment_link_id": paymentLinkID,
				"status":          result["status"],
			}).
			Mark(ierr.ErrSystem)
	}
	out := &PaymentLinkStatus{Status: status}
	if payments, ok := result["payments"].([]interface{}); ok {
		for _, entry := range payments {
			pm, ok := entry.(map[string]interface{})
			if !ok {
				continue
			}
			pStatus, _ := pm["status"].(string)
			if pStatus != "captured" {
				continue
			}
			if id, ok := pm["payment_id"].(string); ok && id != "" {
				out.RazorpayPaymentID = id
				break
			}
		}
	}
	out.OrderID, _ = result["order_id"].(string)
	return out, nil
}

// FailedOrderPaymentIDs returns the declined payments on a link's order. It never fails: a slow or
// failed read returns none, since the caller only uses it to record attempts it may have missed.
func (s *PaymentService) FailedOrderPaymentIDs(ctx context.Context, orderID string) []string {
	if orderID == "" {
		return nil
	}

	orderCtx, cancel := context.WithTimeout(ctx, orderPaymentsTimeout)
	defer cancel()
	orderPayments, err := s.client.FetchOrderPayments(orderCtx, orderID)
	if err != nil {
		return nil
	}

	var failed []string
	for _, pm := range orderPayments {
		if id, _ := pm["id"].(string); id != "" && pm["status"] == "failed" {
			failed = append(failed, id)
		}
	}
	return failed
}

// InvoiceStatus is the outcome of fetching a Razorpay invoice (inv_xxx), used on
// the mandate-authorization checkout path.
type InvoiceStatus struct {
	// Status is the Razorpay-native invoice status:
	// "draft" | "issued" | "partially_paid" | "paid" | "cancelled" | "expired" | "deleted".
	Status string
	// RazorpayPaymentID is the pay_xxx recorded against the invoice, empty until paid.
	RazorpayPaymentID string
	// OrderID is the order behind the invoice; its payments include the declines.
	OrderID string
}

// GetInvoiceStatus returns a Razorpay invoice's status plus the pay_xxx it carries.
// The invoice exposes payment_id directly, so unlike orders this needs no second call.
func (s *PaymentService) GetInvoiceStatus(ctx context.Context, invoiceID string) (*InvoiceStatus, error) {
	if invoiceID == "" {
		return nil, ierr.NewError("razorpay invoice_id is required").Mark(ierr.ErrValidation)
	}
	result, err := s.client.GetInvoice(ctx, invoiceID)
	if err != nil {
		return nil, err
	}
	status, ok := result["status"].(string)
	if !ok || status == "" {
		return nil, ierr.NewError("razorpay invoice status missing or invalid").
			WithHint("Expected a non-empty string status in Razorpay GetInvoice response").
			WithReportableDetails(map[string]interface{}{
				"razorpay_invoice_id": invoiceID,
				"status":              result["status"],
			}).
			Mark(ierr.ErrSystem)
	}
	out := &InvoiceStatus{Status: status}
	if paymentID, ok := result["payment_id"].(string); ok {
		out.RazorpayPaymentID = paymentID
	}
	out.OrderID, _ = result["order_id"].(string)
	return out, nil
}

// CancelPaymentLink cancels a Razorpay payment link (plink_xxx).
func (s *PaymentService) CancelPaymentLink(ctx context.Context, paymentLinkID string) error {
	if paymentLinkID == "" {
		return ierr.NewError("payment_link_id is required").Mark(ierr.ErrValidation)
	}
	_, err := s.client.CancelPaymentLink(ctx, paymentLinkID)
	return err
}

// CancelInvoice cancels a Razorpay invoice (inv_xxx).
func (s *PaymentService) CancelInvoice(ctx context.Context, invoiceID string) error {
	if invoiceID == "" {
		return ierr.NewError("razorpay invoice_id is required").Mark(ierr.ErrValidation)
	}
	_, err := s.client.CancelInvoice(ctx, invoiceID)
	return err
}

// OrderStatus is the outcome of fetching a Razorpay order (order_xxx), used on the
// saved-token charge path when a retry never saw the payment id.
type OrderStatus struct {
	// Status is the Razorpay-native order status: "created" | "attempted" | "paid".
	Status string
	// RazorpayPaymentID is the pay_xxx of the first captured payment on the order,
	// empty when none has been captured.
	RazorpayPaymentID string
}

// GetOrderStatus returns a Razorpay order's status, and once it reports paid resolves
// the captured pay_xxx from its payments collection — the order itself carries no
// payment id, so that second call is made only when it can return something.
func (s *PaymentService) GetOrderStatus(ctx context.Context, orderID string) (*OrderStatus, error) {
	if orderID == "" {
		return nil, ierr.NewError("razorpay order_id is required").Mark(ierr.ErrValidation)
	}
	order, err := s.client.FetchOrder(ctx, orderID)
	if err != nil {
		return nil, err
	}
	status, ok := order["status"].(string)
	if !ok || status == "" {
		return nil, ierr.NewError("razorpay order status missing or invalid").
			WithHint("Expected a non-empty string status in Razorpay FetchOrder response").
			WithReportableDetails(map[string]interface{}{
				"razorpay_order_id": orderID,
				"status":            order["status"],
			}).
			Mark(ierr.ErrSystem)
	}

	out := &OrderStatus{Status: status}
	if status != string(integrations.RazorpayOrderStatusPaid) {
		return out, nil
	}

	// Best effort: the status is the answer we need, the payment id only a trace. A
	// failure here must not discard a known-paid outcome.
	payments, err := s.client.FetchOrderPayments(ctx, orderID)
	if err != nil {
		s.logger.Error(ctx, "failed to resolve pay_xxx for paid Razorpay order",
			"order_id", orderID, "error", err)
		return out, nil
	}
	for _, pm := range payments {
		if pStatus, _ := pm["status"].(string); pStatus != string(integrations.RazorpayPaymentStatusCaptured) {
			continue
		}
		if id, ok := pm["id"].(string); ok && id != "" {
			out.RazorpayPaymentID = id
			break
		}
	}
	return out, nil
}
