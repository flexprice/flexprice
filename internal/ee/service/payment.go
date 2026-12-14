package service

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"

	"github.com/flexprice/flexprice/internal/activity"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/payment"
	"github.com/flexprice/flexprice/internal/domain/wallet"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/idempotency"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/metrics"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/types/integrations"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

// PaymentService defines the interface for payment operations
// paymentCheckoutMarker is the GatewayMetadata key set on payments created for a checkout.
const paymentCheckoutMarker = "checkout"

// attemptDetailsTimeout bounds the gateway lookup for an attempt's details; the attempt is saved without them on timeout.
const attemptDetailsTimeout = 3 * time.Second

const (
	linkVoidReasonInvoiceVoided = "invoice_voided"
	linkVoidReasonInvoicePaid   = "invoice_paid"
)

type PaymentService = interfaces.PaymentService

type paymentService struct {
	ServiceParams
	idempGen *idempotency.Generator
}

// NewPaymentService creates a new payment service
func NewPaymentService(params ServiceParams) PaymentService {
	return &paymentService{
		ServiceParams: params,
		idempGen:      idempotency.NewGenerator(),
	}
}

// CreatePayment creates a new payment
func (s *paymentService) CreatePayment(ctx context.Context, req *dto.CreatePaymentRequest) (*dto.PaymentResponse, error) {
	p, err := req.ToPayment(ctx)
	if err != nil {
		return nil, err // Already using ierr in the DTO
	}

	allowedDestinations := []types.PaymentDestinationType{
		types.PaymentDestinationTypeInvoice,
		types.PaymentDestinationTypeCustomer,
	}
	if !lo.Contains(allowedDestinations, p.DestinationType) {
		return nil, ierr.NewError("invalid destination type").
			WithHint("Only invoice and auth destination types are supported").
			WithReportableDetails(map[string]interface{}{
				"allowed": allowedDestinations,
			}).
			Mark(ierr.ErrValidation)
	}

	// For INVOICE destination, validate the invoice and its payment eligibility.
	// For CUSTOMER destination validate the customer exists.
	var invoice *invoice.Invoice
	switch p.DestinationType {
	case types.PaymentDestinationTypeInvoice:
		invoice, err = s.InvoiceRepo.Get(ctx, p.DestinationID)
		if err != nil {
			return nil, ierr.WithError(err).
				WithHint("Failed to validate invoice").
				WithReportableDetails(map[string]interface{}{
					"invoice_id": p.DestinationID,
				}).
				Mark(ierr.ErrValidation)
		}
		if p.Amount.IsZero() {
			p.Amount = invoice.AmountRemaining
			req.Amount = invoice.AmountRemaining
		}

		// validate the invoice payment eligibility
		if err := s.validateInvoicePaymentEligibility(ctx, invoice, req); err != nil {
			return nil, err
		}
	case types.PaymentDestinationTypeCustomer:
		if _, err := s.CustomerRepo.Get(ctx, p.DestinationID); err != nil {
			return nil, ierr.WithError(err).
				WithHint("Failed to validate customer").
				WithReportableDetails(map[string]interface{}{
					"customer_id": p.DestinationID,
				}).
				Mark(ierr.ErrValidation)
		}
	}

	// Offline and credit payments need no gateway, so they skip the billing entity's connection check.
	if p.PaymentMethodType != types.PaymentMethodTypeOffline && p.PaymentMethodType != types.PaymentMethodTypeCredits {
		// An invoice is paid through the gateway of the entity that issued it, which differs
		// from the customer's after a billing entity change.
		beService := NewBillingEntityService(s.ServiceParams)
		if invoice != nil {
			ctx, err = beService.ScopeToInvoice(ctx, invoice.ID)
		} else {
			ctx, err = beService.ScopeToCustomer(ctx, p.DestinationID)
		}
		if err != nil {
			return nil, err
		}
		var provider types.SecretProvider
		switch {
		case req.PaymentGateway != nil:
			provider = types.SecretProvider(*req.PaymentGateway)
		case p.PaymentMethodType == types.PaymentMethodTypeCard && req.ProcessPayment:
			// Card payments without a gateway are charged through Stripe; recorded ones (Zoho, QuickBooks) need none.
			provider = types.SecretProviderStripe
		}
		if provider != "" {
			if err := requireProviderConnected(ctx, s.ServiceParams, provider); err != nil {
				return nil, err
			}
		}
	}

	// Check if payment link already exists for this invoice
	// If invoice was synced to gateway and has a payment URL, return it immediately
	// No payment record is created here - the webhook will create it when payment is made
	// For Moyasar, if no existing URL is found, return an error that invoice needs to be synced
	// Skip this check for external payments (coming from webhooks) as they need to create actual payment records
	isExternalPayment := req.Metadata != nil && req.Metadata["external_payment"] == "true"
	if p.PaymentMethodType == types.PaymentMethodTypePaymentLink && req.PaymentGateway != nil && *req.PaymentGateway == types.PaymentGatewayTypeMoyasar && !isExternalPayment {
		response := s.getExistingPaymentLinkResponse(ctx, invoice, p, *req.PaymentGateway)
		if response != nil {
			return response, nil
		}
		// If no existing URL found, invoice is not synced to Moyasar
		return nil, ierr.NewError("invoice is not synced to Moyasar").
			WithHint("Invoice must be synced to Moyasar before creating a payment link. Please sync the invoice first.").
			WithReportableDetails(map[string]interface{}{
				"invoice_id": invoice.ID,
				"gateway":    types.PaymentGatewayTypeMoyasar,
			}).
			Mark(ierr.ErrValidation)
	}

	if invoice != nil && p.PaymentMethodType == types.PaymentMethodTypePaymentLink && lo.CoalesceOrEmpty(lo.FromPtr(req.PaymentGateway), types.PaymentGatewayTypeStripe) == types.PaymentGatewayTypeStripe && !isExternalPayment {
		if err := s.requireStripeHostedInvoicePage(ctx, invoice, p); err != nil {
			return nil, err
		}
	}

	// select the wallet for the payment in case of credits payment where wallet id is not provided
	if p.PaymentMethodType == types.PaymentMethodTypeCredits {
		if p.PaymentMethodID == "" {
			selectedWallet, err := s.selectWalletForPayment(ctx, invoice, req)
			if err != nil {
				return nil, err
			}

			p.PaymentMethodID = selectedWallet.ID

			// Add wallet information to metadata
			if p.Metadata == nil {
				p.Metadata = types.Metadata{}
			}
			p.Metadata["wallet_type"] = string(selectedWallet.WalletType)
			p.Metadata["wallet_id"] = selectedWallet.ID
		} else {
			selectedWallet, err := s.WalletRepo.GetWalletByID(ctx, p.PaymentMethodID)
			if err != nil {
				return nil, err
			}

			if selectedWallet.WalletType != types.WalletTypePostPaid {
				return nil, ierr.NewError("credits require a postpaid wallet").
					WithHintf(
						"Wallet '%s' is %s but invoice payments require POST_PAID. ",
						selectedWallet.ID,
						selectedWallet.WalletType,
					).
					WithReportableDetails(map[string]interface{}{
						"payment_method_id":    p.PaymentMethodID,
						"wallet_id":            selectedWallet.ID,
						"wallet_type":          string(selectedWallet.WalletType),
						"expected_wallet_type": "POST_PAID",
					}).
					Mark(ierr.ErrValidation)

			}
		}
	}

	// Handle payment link creation
	if p.PaymentMethodType == types.PaymentMethodTypePaymentLink {
		// For payment links, we don't create the payment link immediately
		// The payment link will be created when the payment is processed
		// Just set the payment gateway information
		if req.PaymentGateway != nil {
			p.PaymentGateway = lo.ToPtr(string(*req.PaymentGateway))
		}
	}

	// Auto-generated key includes payment_method_type, payment_method_id, and
	// payment_gateway so distinct intents don't collapse into one row: switching
	// method (card → link), swapping the underlying card (pm_1 → pm_2), or
	// changing gateway all produce distinct keys. payment_method_id also
	// captures gateway implicitly, since each method belongs to a single gateway
	// — this matters for subscription card charges where the caller doesn't set
	// payment_gateway (gets resolved later in ProcessPayment). Callers can pass
	// their own IdempotencyKey to opt out (installments, etc).
	// Card and UPI invoice charges are guarded by the per-invoice charge lock, so each request is its own payment.
	if p.IdempotencyKey == "" && req.ProcessPayment && p.DestinationType == types.PaymentDestinationTypeInvoice &&
		p.PaymentMethodType.IsSavedMethod() {
		p.IdempotencyKey = p.ID
	}
	if p.IdempotencyKey == "" {
		p.IdempotencyKey = s.idempGen.GenerateKey(idempotency.ScopePayment, map[string]interface{}{
			"invoice_id":          p.DestinationID,
			"amount":              p.Amount,
			"currency":            p.Currency,
			"payment_method_type": p.PaymentMethodType,
			"payment_method_id":   p.PaymentMethodID,
			"payment_gateway":     lo.FromPtr(p.PaymentGateway),
		})
	}

	if err := p.Validate(); err != nil {
		return nil, err
	}

	connectionID, err := s.gatewayConnectionID(ctx, p)
	if err != nil {
		return nil, err
	}
	p.ConnectionID = connectionID

	if err := s.PaymentRepo.Create(ctx, p); err != nil {
		// A concurrent request inserted this key: return theirs. Only on a key conflict (another violation re-fetched by
		// key would be a misleading 404), and never for a bank line, whose keys are fresh per confirmation and whose
		// caller applies the payment it gets back: returning another payment would apply that one twice.
		if payment.IsIdempotencyKeyConflict(err) && p.BankTransactionID == nil {
			existing, fetchErr := s.PaymentRepo.GetByIdempotencyKey(ctx, p.IdempotencyKey)
			if fetchErr != nil {
				// The row is gone or unreadable — report the original conflict
				// rather than the lookup miss, which would misdescribe the cause.
				return nil, err
			}
			return dto.NewPaymentResponse(existing), nil
		}
		return nil, err
	}

	s.recordPaymentSaved(ctx, p, "")

	if req.ProcessPayment {
		paymentProcessor := NewPaymentProcessorService(s.ServiceParams)
		// Not a loop var; synchronous reassignment, no closure/goroutine.
		p, err = paymentProcessor.ProcessPayment(ctx, p.ID) // nosemgrep: trailofbits.go.invalid-usage-of-modified-variable.invalid-usage-of-modified-variable
		if err != nil {
			return nil, ierr.WithError(err).
				WithHint("Failed to process payment").
				WithReportableDetails(map[string]interface{}{
					"payment_id": p.ID,
				}).
				Mark(ierr.ErrInvalidOperation)
		}
	}

	return dto.NewPaymentResponse(p), nil
}

func (s *paymentService) validateInvoicePaymentEligibility(ctx context.Context, invoice *invoice.Invoice, p *dto.CreatePaymentRequest) error {
	// A gated draft already has a live payment link; a second payment here would double-charge
	// and settle the invoice outside FinalizeInvoice, leaving it finalized with no number.
	invSvc := NewInvoiceService(s.ServiceParams).(*invoiceService)
	gatedSession, _, err := invSvc.isInvoiceGatedOnCheckout(ctx, invoice, "")
	if err != nil {
		return err
	}
	if gatedSession != nil {
		return errInvoiceCheckoutGated(invoice.ID, "pay")
	}

	// A payment a gateway already collected (process_payment false) is still recorded; ProcessPayment checks it if it
	// is charged later.
	if p.ProcessPayment {
		// Paying a draft in full finalizes it outside FinalizeInvoice, the one path that
		// takes the deletion gate, so it would seal usage the deletion is about to remove.
		gatedDeletion, err := invSvc.isInvoiceGatedOnEventDeletion(ctx, invoice)
		if err != nil {
			return err
		}
		if gatedDeletion != nil {
			return errInvoiceEventDeletionGated(invoice.ID, gatedDeletion.RequestID)
		}

		if err := invSvc.requireFreshDraft(ctx, invoice); err != nil {
			return err
		}
	}

	// invoice validations
	if invoice.PaymentStatus == types.PaymentStatusSucceeded {
		return errInvoicePaid(invoice.ID)
	}

	if invoice.InvoiceStatus == types.InvoiceStatusVoided {
		return errInvoiceVoided(invoice.ID)
	}

	// A cross-currency draft is only payable after it converts at finalize.
	if invoice.InvoiceStatus == types.InvoiceStatusDraft && invoice.FxConversion == nil {
		cust, err := s.CustomerRepo.Get(ctx, invoice.CustomerID)
		if err != nil {
			return err
		}
		if cust.BillingCurrency != nil && *cust.BillingCurrency != "" &&
			!types.IsMatchingCurrency(*cust.BillingCurrency, invoice.Currency) {
			return ierr.NewError("invoice must be finalized before payment").
				WithHintf("Finalize the invoice first; it will be issued in %s.", strings.ToUpper(*cust.BillingCurrency)).
				WithReportableDetails(map[string]interface{}{
					"invoice_currency": invoice.Currency,
					"billing_currency": *cust.BillingCurrency,
				}).
				Mark(ierr.ErrValidation)
		}
	}

	if !types.IsMatchingCurrency(invoice.Currency, p.Currency) {
		return ierr.NewError("invoice currency does not match payment currency").
			WithHint("Payment currency must match invoice currency").
			WithReportableDetails(map[string]interface{}{
				"invoice_currency": invoice.Currency,
				"payment_currency": p.Currency,
			}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

// getExistingPaymentLinkResponse checks if the invoice already has a payment link URL stored in metadata
// for the given gateway. If found, returns a payment response with the URL without creating a payment record.
// The actual payment record will be created by the webhook when payment is made.
// Returns nil if no existing URL is found.
func (s *paymentService) getExistingPaymentLinkResponse(ctx context.Context, invoice *invoice.Invoice, p *payment.Payment, gateway types.PaymentGatewayType) *dto.PaymentResponse {
	if invoice.Metadata == nil {
		return nil
	}

	var existingURL string
	var metadataKey string

	// Switch case for different gateways
	switch gateway {
	case types.PaymentGatewayTypeMoyasar:
		metadataKey = "moyasar_invoice_url"
		if url, exists := invoice.Metadata[metadataKey]; exists && url != "" {
			existingURL = url
		}
	default:
		// For other gateways, return nil (not implemented yet)
		return nil
	}

	if existingURL == "" {
		return nil
	}

	s.Logger.Info(ctx, "found existing payment link URL, returning it without creating payment record",
		"invoice_id", invoice.ID,
		"gateway", gateway,
		"payment_url_present", true)

	// Create a minimal payment object in memory (not persisted) just for the response
	// The actual payment record will be created by the webhook when payment is made
	minimalPayment := &payment.Payment{
		DestinationType:   p.DestinationType,
		DestinationID:     p.DestinationID,
		PaymentMethodType: p.PaymentMethodType,
		Amount:            p.Amount,
		Currency:          p.Currency,
		PaymentStatus:     types.PaymentStatusPending,
		PaymentGateway:    lo.ToPtr(string(gateway)),
		GatewayMetadata: types.Metadata{
			"payment_url": existingURL,
			"gateway":     string(gateway),
		},
		EnvironmentID: types.GetEnvironmentID(ctx),
	}

	// Return response with payment URL (will be extracted from gateway_metadata)
	return dto.NewPaymentResponse(minimalPayment)
}

func (s *paymentService) selectWalletForPayment(ctx context.Context, invoice *invoice.Invoice, p *dto.CreatePaymentRequest) (*wallet.Wallet, error) {
	// Use the wallet payment service to find a suitable wallet
	walletPaymentService := NewWalletPaymentService(s.ServiceParams)

	// Use default options (only postpaid wallets can be used for payments)
	options := DefaultWalletPaymentOptions()
	options.AdditionalMetadata = p.Metadata
	options.MaxWalletsToUse = 1 // Only need one wallet for this payment

	// Get wallets suitable for payment
	wallets, err := walletPaymentService.GetWalletsForPayment(ctx, invoice.CustomerID, p.Currency, options)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to find customer wallets").
			WithReportableDetails(map[string]interface{}{
				"customer_id": invoice.CustomerID,
			}).
			Mark(ierr.ErrDatabase)
	}

	if len(wallets) == 0 || len(wallets) > 1 {
		return nil, ierr.NewError("no wallets found for customer").
			WithHint("Customer must have at least one wallet to use credits").
			WithReportableDetails(map[string]interface{}{
				"customer_id": invoice.CustomerID,
			}).
			Mark(ierr.ErrNotFound)
	}

	// Find first wallet with sufficient balance
	var selectedWallet *wallet.Wallet
	for _, w := range wallets {
		if w.Balance.GreaterThanOrEqual(p.Amount) {
			selectedWallet = w
			break
		}
	}

	if selectedWallet == nil {
		return nil, ierr.NewError("no wallet with sufficient balance found").
			WithHint("Customer does not have an active wallet with sufficient balance").
			WithReportableDetails(map[string]interface{}{
				"customer_id": invoice.CustomerID,
				"amount":      p.Amount,
				"currency":    p.Currency,
			}).
			Mark(ierr.ErrInvalidOperation)
	}

	return selectedWallet, nil
}

// GetPayment gets a payment by ID
func (s *paymentService) GetPayment(ctx context.Context, req dto.GetPaymentRequest) (*dto.PaymentResponse, error) {
	if req.ID == "" {
		return nil, ierr.NewError("payment_id is required").
			WithHint("Payment ID is required").
			Mark(ierr.ErrValidation)
	}

	p, err := s.PaymentRepo.Get(ctx, req.ID)
	if err != nil {
		return nil, err
	}

	if !req.SkipGatewaySync {
		// Best-effort gateway sync for in-flight payments; errors are logged inside and suppressed here
		// Not a loop var; synchronous reassignment, no closure/goroutine.
		p, err = s.syncPaymentStatusFromGateway(ctx, p) // nosemgrep: trailofbits.go.invalid-usage-of-modified-variable.invalid-usage-of-modified-variable
		if err != nil {
			s.Logger.Error(ctx, "failed to sync payment status from gateway", "payment_id", p.ID, "error", err)
		}
	}

	return s.paymentResponse(ctx, p)
}

// paymentResponse converts p and adds its invoice number and customer.
func (s *paymentService) paymentResponse(ctx context.Context, p *payment.Payment) (*dto.PaymentResponse, error) {
	responses, err := s.paymentResponses(ctx, []*payment.Payment{p})
	if err != nil {
		return nil, err
	}
	return responses[0], nil
}

// paymentResponses converts the payments and adds each one's invoice number and customer (the invoice's customer, or
// the customer it pays), with one read per kind for the whole page.
func (s *paymentService) paymentResponses(ctx context.Context, payments []*payment.Payment) ([]*dto.PaymentResponse, error) {
	var invoiceIDs []string
	for _, p := range payments {
		if p.DestinationType == types.PaymentDestinationTypeInvoice {
			invoiceIDs = append(invoiceIDs, p.DestinationID)
		}
	}

	invoiceNumbers := map[string]*string{}
	customerByDestination := map[string]string{}
	if len(invoiceIDs) > 0 {
		invoices, err := s.InvoiceRepo.List(ctx, &types.InvoiceFilter{QueryFilter: types.NewNoLimitQueryFilter(), InvoiceIDs: lo.Uniq(invoiceIDs)})
		if err != nil {
			return nil, err
		}
		for _, inv := range invoices {
			invoiceNumbers[inv.ID] = inv.InvoiceNumber
			customerByDestination[inv.ID] = inv.CustomerID
		}
	}

	customerIDs := make([]string, len(payments))
	for i, p := range payments {
		if p.DestinationType == types.PaymentDestinationTypeCustomer {
			customerIDs[i] = p.DestinationID
			continue
		}
		customerIDs[i] = customerByDestination[p.DestinationID]
	}
	customerNames := map[string]string{}
	if ids := lo.Uniq(lo.Compact(customerIDs)); len(ids) > 0 {
		filter := types.NewNoLimitCustomerFilter()
		filter.CustomerIDs = ids
		customers, err := s.CustomerRepo.ListAll(ctx, filter)
		if err != nil {
			return nil, err
		}
		for _, c := range customers {
			customerNames[c.ID] = c.Name
		}
	}

	responses := make([]*dto.PaymentResponse, len(payments))
	for i, p := range payments {
		response := dto.NewPaymentResponse(p)
		if p.DestinationType == types.PaymentDestinationTypeInvoice {
			response.InvoiceNumber = invoiceNumbers[p.DestinationID]
		}
		response.CustomerID = lo.EmptyableToPtr(customerIDs[i])
		response.CustomerName = lo.EmptyableToPtr(customerNames[customerIDs[i]])
		responses[i] = response
	}
	return responses, nil
}

// recordPaymentSaved is what follows a stored payment create (from "") or update: the transition metric and the
// payment webhooks, which the publisher holds until the transaction commits.
func (s *paymentService) recordPaymentSaved(ctx context.Context, p *payment.Payment, from types.PaymentStatus) {
	s.recordPaymentTransition(ctx, p, from)
	if from != "" {
		s.publishSystemEvent(ctx, types.WebhookEventPaymentUpdated, p.ID)
	}
}

// recordPaymentTransition runs after every saved payment create (from "") or status change:
// it records the metric and publishes payment.created, payment.success or payment.failed (plus invoice.payment.failed).
func (s *paymentService) recordPaymentTransition(ctx context.Context, p *payment.Payment, from types.PaymentStatus) {
	if p.PaymentStatus == from {
		return
	}
	metrics.RecordCounter(ctx, metrics.PaymentTransitions, 1,
		metrics.L(metrics.KeyProvider, paymentProviderLabel(p)),
		metrics.L(metrics.KeyMethodType, lo.Ternary(p.PaymentMethodType.Validate() == nil, string(p.PaymentMethodType), "other")),
		metrics.L(metrics.KeyStatus, string(p.PaymentStatus)),
		metrics.L(metrics.KeyCheckout, lo.Ternary(p.GatewayMetadata[paymentCheckoutMarker] == "true", "true", "false")),
	)
	switch {
	case from == "":
		s.publishSystemEvent(ctx, types.WebhookEventPaymentCreated, p.ID)
	case p.PaymentStatus == types.PaymentStatusSucceeded:
		s.publishSystemEvent(ctx, types.WebhookEventPaymentSuccess, p.ID)
	case p.PaymentStatus == types.PaymentStatusFailed:
		s.publishSystemEvent(ctx, types.WebhookEventPaymentFailed, p.ID)
		s.publishInvoicePaymentFailed(ctx, p)
	}
}

// paymentProviderLabel bounds the gateway label: payment requests do not validate the gateway, so unknown values become "other".
func paymentProviderLabel(p *payment.Payment) string {
	switch {
	case p.PaymentGateway == nil:
		return "none"
	case types.PaymentGatewayType(*p.PaymentGateway).Validate() != nil:
		return "other"
	default:
		return *p.PaymentGateway
	}
}

// paymentStatusAction maps a payment status to its declared activity action; pending and processing stay "updated".
func paymentStatusAction(status types.PaymentStatus) activity.Action {
	switch status {
	case types.PaymentStatusSucceeded, types.PaymentStatusOverpaid:
		return activity.PaymentSucceeded
	case types.PaymentStatusFailed:
		return activity.PaymentFailed
	case types.PaymentStatusRefunded, types.PaymentStatusPartiallyRefunded:
		return activity.PaymentRefunded
	case types.PaymentStatusVoided:
		return activity.PaymentVoided
	}
	return ""
}

// withPaymentStatusAction declares the action for a payment that moved from before to after.
func withPaymentStatusAction(ctx context.Context, id string, before, after types.PaymentStatus) context.Context {
	if before == after {
		return ctx
	}
	if action := paymentStatusAction(after); action != "" {
		return activity.WithAction(ctx, id, action)
	}
	return ctx
}

// UpdatePayment updates a payment
func (s *paymentService) UpdatePayment(ctx context.Context, id string, req dto.UpdatePaymentRequest) (*dto.PaymentResponse, error) {
	if id == "" {
		return nil, ierr.NewError("payment_id is required").
			WithHint("Payment ID is required").
			Mark(ierr.ErrValidation)
	}

	p, err := s.PaymentRepo.Get(ctx, id)
	if err != nil {
		return nil, err // Repository already using ierr
	}

	// Status observed before any mutation. The write below is conditioned on it
	// so the lifecycle check and the update apply as one atomic step.
	observedStatus := p.PaymentStatus

	// Undo read the payment without a lock: a refund or void since then refuses the undo.
	if req.BankLineUndoFrom != nil && observedStatus != *req.BankLineUndoFrom {
		return nil, ierr.NewError("payment changed since it was read").
			WithHint("This payment changed meanwhile; reload it and try again").
			WithReportableDetails(map[string]interface{}{
				"payment_id":     id,
				"read_status":    *req.BankLineUndoFrom,
				"current_status": observedStatus,
			}).
			Mark(ierr.ErrVersionConflict)
	}

	if req.PaymentStatus != nil {
		// Payment status must follow the lifecycle: without this check the update
		// API would accept any status for any payment, including settling one
		// without the gateway ever being involved.
		target := types.PaymentStatus(*req.PaymentStatus)
		if target != p.PaymentStatus && p.BankTransactionID != nil && req.BankLineUndoFrom == nil {
			return nil, errBankLinePayment(p)
		}
		if err := p.PaymentStatus.ValidateTransitionTo(target); err != nil {
			return nil, err
		}
		// Voiding here does not cancel the gateway charge, and its capture could no longer settle the payment.
		if target == types.PaymentStatusVoided && p.IsChargeInFlight() {
			return nil, ierr.NewError("payment charge is in progress at the gateway").
				WithHint("This payment cannot be voided until the gateway reports its outcome").
				Mark(ierr.ErrInvalidOperation)
		}
		if target == types.PaymentStatusVoided && observedStatus != target && p.PaymentMethodType == types.PaymentMethodTypePaymentLink {
			// The link closed below must be the one the voided payment keeps.
			if req.GatewayTrackingID != nil || req.PaymentGateway != nil {
				return nil, ierr.NewError("cannot change the gateway while voiding a payment").
					WithHint("Void the payment and change its gateway details in separate requests").
					WithReportableDetails(map[string]interface{}{
						"payment_id": id,
					}).
					Mark(ierr.ErrValidation)
			}
			session, err := NewCheckoutSessionService(s.ServiceParams).GetByPaymentID(ctx, p.ID)
			if err != nil {
				return nil, err
			}
			if session != nil && !session.CheckoutStatus.IsTerminal() {
				return nil, ierr.NewError("payment belongs to an open checkout session").
					WithHint("This payment ends with its checkout session").
					WithReportableDetails(map[string]interface{}{
						"payment_id": id,
						"session_id": session.ID,
					}).
					Mark(ierr.ErrInvalidOperation)
			}
			// A voided payment's link must not stay payable at the gateway.
			if !s.closeProviderLink(ctx, p.DestinationID, p) {
				return nil, ierr.NewError("payment link could not be closed at the gateway").
					WithHint("This payment cannot be voided while its payment link can still be paid").
					WithReportableDetails(map[string]interface{}{
						"payment_id": id,
					}).
					Mark(ierr.ErrInvalidOperation)
			}
		}
		p.PaymentStatus = target
	}
	if req.PaymentGateway != nil {
		if lo.FromPtr(p.PaymentGateway) != *req.PaymentGateway {
			p.ConnectionID = nil
		}
		p.PaymentGateway = req.PaymentGateway
		if p.ConnectionID == nil {
			gatewayCtx, err := NewBillingEntityService(s.ServiceParams).ScopeToPayment(ctx, p)
			if err != nil {
				return nil, err
			}
			p.ConnectionID, err = s.gatewayConnectionID(gatewayCtx, p)
			if err != nil {
				return nil, err
			}
		}
	}
	if req.GatewayPaymentID != nil {
		p.GatewayPaymentID = req.GatewayPaymentID
		// Confirm the gateway accepted the payment: INITIATED → PENDING
		if p.PaymentStatus == types.PaymentStatusInitiated {
			p.PaymentStatus = types.PaymentStatusPending
		}
	}
	if req.GatewayTrackingID != nil {
		p.GatewayTrackingID = req.GatewayTrackingID
		// A tracking handle means the gateway has something payable for this record,
		// even on the paths where no payment id exists until the customer acts.
		if p.PaymentStatus == types.PaymentStatusInitiated {
			p.PaymentStatus = types.PaymentStatusPending
		}
	}
	if req.PaymentMethodID != nil {
		p.PaymentMethodID = *req.PaymentMethodID
	}
	if req.Amount != nil {
		// Once settled, an amount correction must go through a refund/credit note, not this.
		if observedStatus != types.PaymentStatusInitiated && observedStatus != types.PaymentStatusPending &&
			observedStatus != types.PaymentStatusProcessing {
			return nil, ierr.NewError("cannot correct amount on a payment that has already settled").
				WithHint("Amount corrections are only allowed while a payment is initiated, pending, or processing").
				WithReportableDetails(map[string]interface{}{
					"payment_id":     id,
					"current_status": observedStatus,
				}).
				Mark(ierr.ErrValidation)
		}
		p.Amount = *req.Amount
	}
	if req.SucceededAt != nil {
		p.SucceededAt = req.SucceededAt
	}
	if req.FailedAt != nil {
		p.FailedAt = req.FailedAt
	}
	if req.VoidedAt != nil {
		p.VoidedAt = req.VoidedAt
	}
	if req.RefundedAt != nil {
		p.RefundedAt = req.RefundedAt
	}
	if req.ErrorMessage != nil {
		p.ErrorMessage = req.ErrorMessage
	}
	if req.Metadata != nil {
		p.Metadata = bankLineMetadata(p, *req.Metadata)
	}
	if req.BankLineUndoFrom != nil {
		// Leaves the payment out of the line's payments, so a later confirmation of the line starts afresh.
		p.Metadata = lo.Assign(p.Metadata, types.Metadata{types.PaymentMetadataBankTransactionUndone: "true"})
	}

	// Conditioned on the status observed before any mutation, whether or not
	// this request changed it. The write persists the whole payment including
	// PaymentStatus, so an update that only touches other fields would still
	// write back the status it read and could revert a concurrent transition.
	ctx = withPaymentStatusAction(ctx, p.ID, observedStatus, p.PaymentStatus)
	if err := s.PaymentRepo.UpdateWithExpectedStatus(ctx, p, observedStatus); err != nil {
		return nil, err // Repository already using ierr
	}
	s.recordPaymentSaved(ctx, p, observedStatus)
	if p.PaymentStatus != observedStatus {
		PostPaymentJournal(ctx, s.ServiceParams, p.ID)
	}

	return dto.NewPaymentResponse(p), nil
}

// gatewayAttemptDetails asks the payment's gateway how the attempt was paid; it returns nil when the gateway can't say.
func (s *paymentService) gatewayAttemptDetails(ctx context.Context, p *payment.Payment, gatewayAttemptID string) *types.PaymentAttemptDetails {
	if gatewayAttemptID == "" || p.PaymentGateway == nil || s.IntegrationFactory == nil {
		return nil
	}
	gatewayCtx, err := NewBillingEntityService(s.ServiceParams).ScopeToPayment(ctx, p)
	if err != nil {
		s.Logger.Error(ctx, "failed to scope payment for attempt details", "error", err, "payment_id", p.ID)
		return nil
	}
	provider, err := s.IntegrationFactory.GetPaymentMethodProvider(gatewayCtx, types.PaymentGatewayType(*p.PaymentGateway), NewCustomerService(s.ServiceParams))
	if err != nil {
		if !ierr.IsNotImplemented(err) {
			s.Logger.Error(ctx, "failed to get payment method provider for attempt details", "error", err, "payment_id", p.ID)
		}
		return nil
	}
	detailsCtx, cancel := context.WithTimeout(gatewayCtx, attemptDetailsTimeout)
	defer cancel()
	details, err := provider.GetAttemptDetails(detailsCtx, gatewayAttemptID)
	if err != nil {
		if !ierr.IsNotImplemented(err) {
			s.Logger.Error(ctx, "failed to fetch attempt details from gateway", "error", err, "payment_id", p.ID, "gateway_attempt_id", gatewayAttemptID)
		}
		return nil
	}
	return details
}

// publishAttemptEvent sends payment.attempt.failed or payment.attempt.succeeded for an attempt.
func (s *paymentService) publishAttemptEvent(ctx context.Context, paymentID, attemptID string, status types.PaymentStatus) {
	if status != types.PaymentStatusFailed && status != types.PaymentStatusSucceeded {
		return
	}
	webhookPayload, err := json.Marshal(webhookDto.InternalPaymentEvent{
		PaymentID: paymentID,
		TenantID:  types.GetTenantID(ctx),
		AttemptID: attemptID,
	})
	if err != nil {
		s.Logger.Error(ctx, "failed to marshal payment attempt webhook payload", "error", err, "payment_id", paymentID)
		return
	}
	if err := s.WebhookPublisher.PublishWebhook(ctx, &types.WebhookEvent{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SYSTEM_EVENT),
		EventName:     lo.Ternary(status == types.PaymentStatusFailed, types.WebhookEventPaymentAttemptFailed, types.WebhookEventPaymentAttemptSucceeded),
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		UserID:        types.GetUserID(ctx),
		Timestamp:     clock.Now(),
		Payload:       json.RawMessage(webhookPayload),
		EntityType:    types.SystemEntityTypePayment,
		EntityID:      paymentID,
	}); err != nil {
		s.Logger.Error(ctx, "failed to publish payment attempt webhook", "error", err, "payment_id", paymentID)
	}
}

// publishInvoicePaymentFailed sends invoice.payment.failed for a payment of an invoice that just failed.
func (s *paymentService) publishInvoicePaymentFailed(ctx context.Context, p *payment.Payment) {
	autoCharge := p.Metadata[types.MetadataKeyPaymentTrigger] == types.PaymentTriggerInvoiceAutoCharge
	if p.DestinationType != types.PaymentDestinationTypeInvoice || p.PaymentGateway == nil || (lo.FromPtr(p.GatewayPaymentID) == "" && !autoCharge) {
		return
	}
	// Without a gateway payment ID the gateway rejected the charge before creating it.
	NewInvoiceService(s.ServiceParams).PublishInvoicePaymentFailed(ctx, webhookDto.InternalInvoicePaymentFailedEvent{
		InvoiceID:           p.DestinationID,
		Provider:            types.SecretProvider(lo.FromPtr(p.PaymentGateway)),
		Reason:              lo.Ternary(lo.FromPtr(p.GatewayPaymentID) == "", types.InvoicePaymentFailureReasonProviderError, types.InvoicePaymentFailureReasonDeclined),
		PaymentID:           p.ID,
		Error:               lo.FromPtr(p.ErrorMessage),
		IsAutoChargeAttempt: autoCharge,
	})
}

// RecordAttempt appends a PaymentAttempt carrying the gateway's outcome for one charge
// attempt, without touching the parent payment's status. A per-attempt outcome is the
// gateway's verdict on one try, not our decision about the payment as a whole.
func (s *paymentService) RecordAttempt(ctx context.Context, paymentID string, req dto.RecordAttemptRequest) error {
	if paymentID == "" {
		return ierr.NewError("payment_id is required").
			WithHint("Payment ID is required").
			Mark(ierr.ErrValidation)
	}

	p, err := s.PaymentRepo.Get(ctx, paymentID)
	if err != nil {
		return err
	}

	if !p.TrackAttempts {
		return nil
	}

	attempts, err := s.PaymentRepo.ListAttempts(ctx, paymentID)
	if err != nil {
		return err
	}

	if existing, found := lo.Find(attempts, func(a *payment.PaymentAttempt) bool {
		return req.GatewayAttemptID != "" && lo.FromPtr(a.GatewayAttemptID) == req.GatewayAttemptID
	}); found {
		if existing.PaymentStatus == req.PaymentStatus {
			return nil
		}
		if existing.PaymentStatus == types.PaymentStatusSucceeded {
			return ierr.NewError("a succeeded payment attempt cannot change status").
				WithHintf("Attempt %s already succeeded at the gateway", req.GatewayAttemptID).
				WithReportableDetails(map[string]any{"attempt_id": existing.ID, "requested_status": req.PaymentStatus}).
				Mark(ierr.ErrValidation)
		}
		existing.PaymentStatus = req.PaymentStatus
		existing.Metadata = lo.Assign(existing.Metadata, req.Metadata)
		if details := lo.CoalesceOrEmpty(s.gatewayAttemptDetails(ctx, p, req.GatewayAttemptID), req.Details); details != nil {
			existing.PaymentMethod, existing.Error = details.PaymentMethod, details.Error
		}
		if err := s.PaymentRepo.UpdateAttempt(ctx, existing); err != nil {
			return err
		}
		s.publishAttemptEvent(ctx, paymentID, existing.ID, req.PaymentStatus)
		return nil
	}

	attemptNumber := 1
	if len(attempts) > 0 {
		attemptNumber = lo.MaxBy(attempts, func(a, b *payment.PaymentAttempt) bool { return a.AttemptNumber > b.AttemptNumber }).AttemptNumber + 1
	}

	details := lo.FromPtr(lo.CoalesceOrEmpty(s.gatewayAttemptDetails(ctx, p, req.GatewayAttemptID), req.Details))

	attempt := &payment.PaymentAttempt{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PAYMENT_ATTEMPT),
		PaymentID:     paymentID,
		AttemptNumber: attemptNumber,
		PaymentStatus: req.PaymentStatus,
		PaymentMethod: details.PaymentMethod,
		Error:         details.Error,
		Metadata:      req.Metadata,
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}
	if req.ErrorMessage != "" {
		attempt.ErrorMessage = lo.ToPtr(req.ErrorMessage)
	}
	if req.GatewayAttemptID != "" {
		attempt.GatewayAttemptID = lo.ToPtr(req.GatewayAttemptID)
	}

	if err := attempt.Validate(); err != nil {
		return err
	}

	if err := s.PaymentRepo.CreateAttempt(ctx, attempt); err != nil {
		return err
	}
	metrics.RecordCounter(ctx, metrics.PaymentAttempts, 1, metrics.L(metrics.KeyProvider, paymentProviderLabel(p)), metrics.L(metrics.KeyStatus, string(req.PaymentStatus)))

	s.Logger.Info(ctx, "recorded payment attempt",
		"payment_id", paymentID,
		"attempt_number", attemptNumber,
		"attempt_status", req.PaymentStatus,
		"gateway_attempt_id", req.GatewayAttemptID,
	)

	s.publishAttemptEvent(ctx, paymentID, attempt.ID, req.PaymentStatus)
	return nil
}

func (s *paymentService) GetAttempt(ctx context.Context, attemptID string) (*dto.PaymentAttemptResponse, error) {
	attempt, err := s.PaymentRepo.GetAttempt(types.WithForceWriter(ctx), attemptID)
	if err != nil {
		return nil, err
	}
	return dto.NewPaymentAttemptResponse(attempt), nil
}

// ListPayments lists payments based on filter
func (s *paymentService) ListPayments(ctx context.Context, filter *types.PaymentFilter) (*dto.ListPaymentsResponse, error) {
	if filter == nil {
		filter = &types.PaymentFilter{
			QueryFilter: types.NewDefaultQueryFilter(),
		}
	}

	payments, err := s.PaymentRepo.List(ctx, filter)
	if err != nil {
		return nil, err // Repository already using ierr
	}

	count, err := s.PaymentRepo.Count(ctx, filter)
	if err != nil {
		return nil, err // Repository already using ierr
	}

	items, err := s.paymentResponses(ctx, payments)
	if err != nil {
		return nil, err
	}

	return &dto.ListPaymentsResponse{
		Items: items,
		Pagination: types.NewPaginationResponse(
			count,
			filter.GetLimit(),
			filter.GetOffset(),
		),
	}, nil
}

// DeletePayment deletes a payment
func (s *paymentService) DeletePayment(ctx context.Context, id string) error {
	if id == "" {
		return ierr.NewError("payment_id is required").
			WithHint("Payment ID is required").
			Mark(ierr.ErrValidation)
	}

	p, err := s.PaymentRepo.Get(ctx, id)
	if err != nil {
		return err // Repository already using ierr
	}
	if p.BankTransactionID != nil {
		return errBankLinePayment(p)
	}

	// Payments that represent settled money movement must not be deletable:
	// deleting one removes it from reconciliation views while the money it
	// records still moved. Void or refund such a payment instead, which keeps
	// the record and its audit trail intact.
	if !p.PaymentStatus.IsDeletable() {
		return ierr.NewError("payment cannot be deleted in its current status").
			WithHintf("A payment in status %s cannot be deleted. Void or refund it instead.", p.PaymentStatus).
			WithReportableDetails(map[string]any{
				"payment_id":     id,
				"payment_status": p.PaymentStatus,
			}).
			Mark(ierr.ErrValidation)
	}

	// Conditioned on the status the deletability check was made against, so a
	// payment that becomes non-deletable between the read and the write is not
	// deleted on the strength of a stale check.
	return s.PaymentRepo.DeleteWithExpectedStatus(ctx, id, p.PaymentStatus) // Repository already using ierr
}

// bankLineMetadata is a metadata edit with the bank-line undo marker kept as it was: only undoing the line sets it.
func bankLineMetadata(p *payment.Payment, edited types.Metadata) types.Metadata {
	if p.BankTransactionID == nil {
		return edited
	}
	kept := lo.OmitByKeys(edited, []string{types.PaymentMetadataBankTransactionUndone})
	if marker, ok := p.Metadata[types.PaymentMetadataBankTransactionUndone]; ok {
		if kept == nil {
			kept = types.Metadata{}
		}
		kept[types.PaymentMetadataBankTransactionUndone] = marker
	}
	return kept
}

// errBankLinePayment refuses a status change or delete on a payment a confirmed bank line wrote: only undoing the line
// keeps the line and the invoice consistent.
func errBankLinePayment(p *payment.Payment) error {
	return ierr.NewError("this payment came from a bank line").
		WithHint("This payment came from a bank line; undo the bank line instead.").
		WithReportableDetails(map[string]any{"payment_id": p.ID, "bank_transaction_id": lo.FromPtr(p.BankTransactionID)}).
		Mark(ierr.ErrVersionConflict)
}

func (s *paymentService) publishSystemEvent(ctx context.Context, eventName types.WebhookEventName, paymentID string) {
	webhookPayload, err := json.Marshal(webhookDto.InternalPaymentEvent{
		PaymentID: paymentID,
		TenantID:  types.GetTenantID(ctx),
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
		EntityType:    types.SystemEntityTypePayment,
		EntityID:      paymentID,
	}
	if err := s.WebhookPublisher.PublishWebhook(ctx, webhookEvent); err != nil {
		s.Logger.Error(ctx, "failed to publish webhook event", "event_name", webhookEvent.EventName, "error", err)
	}
}

// GetPaymentByGatewayTrackingID retrieves a payment by its gateway tracking ID and gateway type
func (s *paymentService) GetPaymentByGatewayTrackingID(ctx context.Context, gatewayTrackingID, gateway string) (*dto.PaymentResponse, error) {
	s.Logger.Info(ctx, "getting payment by gateway tracking ID",
		"gateway_tracking_id", gatewayTrackingID,
		"gateway", gateway)

	// Use List API with filters
	filter := &types.PaymentFilter{
		QueryFilter: &types.QueryFilter{
			Limit: lo.ToPtr(1),
		},
		GatewayTrackingID: &gatewayTrackingID,
		PaymentGateway:    &gateway,
	}

	payments, err := s.PaymentRepo.List(ctx, filter)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to get payment by gateway tracking ID").
			WithReportableDetails(map[string]interface{}{
				"gateway_tracking_id": gatewayTrackingID,
				"gateway":             gateway,
			}).
			Mark(ierr.ErrDatabase)
	}

	if len(payments) == 0 {
		return nil, nil
	}

	return dto.NewPaymentResponse(payments[0]), nil
}

// PaymentExistsByGatewayPaymentID checks if a payment exists with the given gateway payment ID
func (s *paymentService) PaymentExistsByGatewayPaymentID(ctx context.Context, gatewayPaymentID string) (bool, error) {
	s.Logger.Debug(ctx, "checking if payment exists by gateway payment ID",
		"gateway_payment_id", gatewayPaymentID)

	// Use List API with filters
	filter := &types.PaymentFilter{
		QueryFilter: &types.QueryFilter{
			Limit: lo.ToPtr(1),
		},
		GatewayPaymentID: &gatewayPaymentID,
	}

	count, err := s.PaymentRepo.Count(ctx, filter)
	if err != nil {
		return false, ierr.WithError(err).
			WithHint("Failed to check if payment exists").
			WithReportableDetails(map[string]interface{}{
				"gateway_payment_id": gatewayPaymentID,
			}).
			Mark(ierr.ErrDatabase)
	}

	return count > 0, nil
}

// TODO: extract into a GatewayStatusSyncer when supporting more gateways or throttling
func (s *paymentService) syncPaymentStatusFromGateway(ctx context.Context, p *payment.Payment) (*payment.Payment, error) {
	if p.PaymentStatus != types.PaymentStatusPending && p.PaymentStatus != types.PaymentStatusProcessing {
		return p, nil
	}
	if p.PaymentGateway == nil {
		return p, nil
	}
	if s.IntegrationFactory == nil {
		return p, nil
	}

	gatewayPaymentID := lo.FromPtr(p.GatewayPaymentID)
	gatewayTrackingID := lo.FromPtr(p.GatewayTrackingID)
	gateway := types.PaymentGatewayType(*p.PaymentGateway)

	gatewayCtx, err := NewBillingEntityService(s.ServiceParams).ScopeToPayment(ctx, p)
	if err != nil {
		return p, err
	}

	var newStatus types.PaymentStatus
	var backfillGatewayPaymentID, gatewayError string

	if gatewayPaymentID != "" {
		switch gateway {
		case types.PaymentGatewayTypeStripe:
			newStatus, err = s.fetchStripePaymentStatus(gatewayCtx, gatewayPaymentID)
		case types.PaymentGatewayTypeRazorpay:
			newStatus, gatewayError, err = s.fetchRazorpayPaymentStatus(gatewayCtx, gatewayPaymentID)
		case types.PaymentGatewayTypeMoyasar:
			newStatus, err = s.fetchMoyasarPaymentStatus(gatewayCtx, gatewayPaymentID)
		default:
			return p, nil
		}
	} else if gatewayTrackingID != "" {
		switch gateway {
		case types.PaymentGatewayTypeRazorpay:
			newStatus, backfillGatewayPaymentID, err = s.fetchRazorpayPaymentLinkStatus(gatewayCtx, gatewayTrackingID)
		default:
			return p, nil
		}
	}

	if err != nil {
		s.Logger.Error(ctx,
			"failed to fetch payment status from gateway",
			"payment_id", p.ID,
			"gateway", gateway,
			"gateway_payment_id", gatewayPaymentID,
			"gateway_tracking_id", gatewayTrackingID,
			"error", err,
		)
		return p, err
	}

	return s.applyGatewayPaymentStatus(ctx, p, newStatus, backfillGatewayPaymentID, gatewayError)
}

func (s *paymentService) applyGatewayPaymentStatus(ctx context.Context, p *payment.Payment, newStatus types.PaymentStatus, backfillGatewayPaymentID, gatewayError string) (*payment.Payment, error) {
	if newStatus == "" || newStatus == p.PaymentStatus {
		return p, nil
	}

	s.Logger.Info(ctx, "gateway status differs from DB, applying transition",
		"payment_id", p.ID,
		"gateway", lo.FromPtr(p.PaymentGateway),
		"db_status", p.PaymentStatus,
		"new_status", newStatus,
	)

	now := clock.Now()
	updateReq := dto.UpdatePaymentRequest{
		PaymentStatus: lo.ToPtr(string(newStatus)),
	}
	if backfillGatewayPaymentID != "" {
		updateReq.GatewayPaymentID = lo.ToPtr(backfillGatewayPaymentID)
	}
	switch newStatus {
	case types.PaymentStatusSucceeded:
		updateReq.SucceededAt = lo.ToPtr(now)
	case types.PaymentStatusFailed:
		updateReq.FailedAt = lo.ToPtr(now)
		updateReq.ErrorMessage = lo.EmptyableToPtr(gatewayError)
	}

	updatedPayment, err := s.UpdatePayment(ctx, p.ID, updateReq)
	if err != nil {
		s.Logger.Error(ctx, "failed to update payment status from gateway sync",
			"payment_id", p.ID, "new_status", newStatus, "error", err)
		return p, err
	}

	attemptID := lo.CoalesceOrEmpty(backfillGatewayPaymentID, lo.FromPtr(p.GatewayPaymentID))
	if attemptID != "" && (newStatus == types.PaymentStatusSucceeded || newStatus == types.PaymentStatusFailed) {
		if err := s.RecordAttempt(ctx, p.ID, dto.RecordAttemptRequest{
			PaymentStatus:    newStatus,
			ErrorMessage:     gatewayError,
			GatewayAttemptID: attemptID,
		}); err != nil {
			s.Logger.Error(ctx, "failed to record attempt from gateway sync",
				"error", err, "payment_id", p.ID, "gateway_attempt_id", attemptID)
		}
	}

	if newStatus == types.PaymentStatusSucceeded && p.DestinationType == types.PaymentDestinationTypeInvoice {
		invoiceSvc := NewInvoiceService(s.ServiceParams)
		if err := invoiceSvc.ReconcilePaymentStatus(ctx, dto.ReconcilePaymentStatusRequest{InvoiceID: p.DestinationID, PaymentStatus: types.PaymentStatusSucceeded, Amount: &p.Amount}); err != nil {
			s.Logger.Error(ctx, "failed to reconcile invoice after gateway sync",
				"payment_id", p.ID, "invoice_id", p.DestinationID, "error", err)
		}
	}

	return updatedPayment.ToPayment(), err
}

func (s *paymentService) fetchStripePaymentStatus(ctx context.Context, gatewayPaymentID string) (types.PaymentStatus, error) {
	stripeIntegration, err := s.IntegrationFactory.GetStripeIntegration(ctx)
	if err != nil {
		return "", err
	}
	resp, err := stripeIntegration.PaymentSvc.GetPaymentStatusByPaymentIntent(ctx, gatewayPaymentID, "")
	if err != nil {
		return "", err
	}
	return integrations.StripePaymentStatus(resp.Status).ToFlexpricePaymentStatus()
}

func (s *paymentService) fetchRazorpayPaymentStatus(ctx context.Context, gatewayPaymentID string) (types.PaymentStatus, string, error) {
	razorpayIntegration, err := s.IntegrationFactory.GetRazorpayIntegration(ctx)
	if err != nil {
		return "", "", err
	}
	rawStatus, gatewayError, err := razorpayIntegration.PaymentSvc.GetPaymentStatus(ctx, gatewayPaymentID)
	if err != nil {
		return "", "", err
	}
	status, err := integrations.RazorpayPaymentStatus(rawStatus).ToFlexpricePaymentStatus()
	return status, gatewayError, err
}

// fetchRazorpayPaymentLinkStatus reconciles a payment record against a Razorpay
// payment link when the direct pay_xxx isn't known yet. When the link exposes a
// captured pay_xxx it is returned as backfillGatewayPaymentID for the caller to persist.
func (s *paymentService) fetchRazorpayPaymentLinkStatus(
	ctx context.Context,
	paymentLinkID string,
) (types.PaymentStatus, string, error) {
	razorpayIntegration, err := s.IntegrationFactory.GetRazorpayIntegration(ctx)
	if err != nil {
		return "", "", err
	}

	linkStatus, err := razorpayIntegration.PaymentSvc.GetPaymentLinkStatus(ctx, paymentLinkID)
	if err != nil {
		return "", "", err
	}

	fpPaymentStatus, err := integrations.RazorpayPaymentLinkStatus(linkStatus.Status).ToFlexpricePaymentStatus()
	if err != nil {
		return "", "", err
	}
	return fpPaymentStatus, linkStatus.RazorpayPaymentID, nil
}

func (s *paymentService) fetchMoyasarPaymentStatus(ctx context.Context, gatewayPaymentID string) (types.PaymentStatus, error) {
	moyasarIntegration, err := s.IntegrationFactory.GetMoyasarIntegration(ctx)
	if err != nil {
		return "", err
	}
	resp, err := moyasarIntegration.PaymentSvc.GetPaymentStatus(ctx, gatewayPaymentID)
	if err != nil {
		return "", err
	}
	return integrations.MoyasarPaymentStatus(resp.Status).ToFlexpricePaymentStatus()
}

// gatewayConnectionID is the payment's connection, else its gateway's connection in scope; nil when there is none.
func (s *paymentService) gatewayConnectionID(ctx context.Context, p *payment.Payment) (*string, error) {
	if p.ConnectionID != nil || lo.FromPtr(p.PaymentGateway) == "" {
		return p.ConnectionID, nil
	}
	conn, err := s.ConnectionRepo.GetByProvider(ctx, types.SecretProvider(*p.PaymentGateway))
	if ierr.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return lo.ToPtr(conn.ID), nil
}

// CreatePaymentForCheckout creates a minimal INITIATED payment record for a checkout
// session directly via repo, without gateway calls or lifecycle processing.
// TODO: migrate to full payment lifecycle method when payment lifecycle service is released
func (s *paymentService) CreatePaymentForCheckout(ctx context.Context, req *dto.CreateCheckoutPaymentRequest) (*dto.PaymentResponse, error) {
	if req == nil || req.Invoice == nil {
		return nil, ierr.NewError("request and invoice are required").
			Mark(ierr.ErrValidation)
	}
	ctx, err := NewBillingEntityService(s.ServiceParams).ScopeToInvoice(ctx, req.Invoice.ID)
	if err != nil {
		return nil, err
	}
	if err := requireProviderConnected(ctx, s.ServiceParams, types.SecretProvider(req.Gateway)); err != nil {
		return nil, err
	}

	gatewayStr := string(req.Gateway)
	p := &payment.Payment{
		ID:                types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PAYMENT),
		DestinationType:   types.PaymentDestinationTypeInvoice,
		DestinationID:     req.Invoice.ID,
		PaymentMethodType: types.PaymentMethodTypePaymentLink,
		PaymentGateway:    &gatewayStr,
		Amount:            req.Invoice.AmountDue,
		Currency:          req.Invoice.Currency,
		PaymentStatus:     types.PaymentStatusInitiated,
		TrackAttempts:     true, // gateway declines are recorded as attempts, leaving the payment open for a retry
		GatewayMetadata:   types.Metadata{paymentCheckoutMarker: "true"},
		EnvironmentID:     types.GetEnvironmentID(ctx),
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}

	p.IdempotencyKey = s.idempGen.GenerateKey(idempotency.ScopePayment, map[string]interface{}{
		"checkout_invoice_id": req.Invoice.ID,
		"gateway":             req.Gateway,
	})

	if err := p.Validate(); err != nil {
		return nil, err
	}

	connectionID, err := s.gatewayConnectionID(ctx, p)
	if err != nil {
		return nil, err
	}
	p.ConnectionID = connectionID

	if err := s.PaymentRepo.Create(ctx, p); err != nil {
		return nil, err
	}
	s.recordPaymentTransition(ctx, p, "")
	return dto.NewPaymentResponse(p), nil
}

func (s *paymentService) ListPaymentIntegrations(ctx context.Context, customerID string) (*dto.IntegrationsResponse, error) {
	if _, err := s.CustomerRepo.Get(ctx, customerID); err != nil {
		return nil, err
	}
	return listPaymentIntegrations(ctx, s.ServiceParams, customerID)
}

func (s *paymentService) ListPaymentMethods(ctx context.Context, customerID string, req *dto.ListSavedPaymentMethodsRequest) (*dto.SavedPaymentMethodsResponse, error) {
	if customerID == "" {
		return nil, ierr.NewError("customer_id is required").
			WithHint("Specify the customer whose payment methods to list").
			Mark(ierr.ErrValidation)
	}
	if _, err := s.CustomerRepo.Get(ctx, customerID); err != nil {
		return nil, err
	}
	ctx, err := NewBillingEntityService(s.ServiceParams).ScopeToCustomer(ctx, customerID)
	if err != nil {
		return nil, err
	}

	var requested []types.PaymentGatewayType
	if req != nil {
		requested = req.Providers
	}
	gateways, err := s.methodManagementProviders(ctx, customerID, requested)
	if err != nil {
		return nil, err
	}

	resp := &dto.SavedPaymentMethodsResponse{
		Providers: make([]*dto.ProviderSavedPaymentMethods, 0, len(gateways)),
	}
	for _, gw := range gateways {
		resp.Providers = append(resp.Providers, s.readSavedMethods(ctx, customerID, gw))
	}
	return resp, nil
}

func (s *paymentService) methodManagementProviders(
	ctx context.Context,
	customerID string,
	requested []types.PaymentGatewayType,
) ([]types.PaymentGatewayType, error) {
	resolver := NewPaymentProviderResolver(s.ServiceParams)

	if len(requested) > 0 {
		out := make([]types.PaymentGatewayType, 0, len(requested))
		for _, gw := range lo.Uniq(requested) {
			resolved, err := resolver.ResolveProvider(ctx, customerID, types.IntegrationCapabilityListPaymentMethods, gw)
			if err != nil {
				return nil, err
			}
			out = append(out, resolved)
		}
		return out, nil
	}

	providers, err := resolver.ListProviders(ctx, customerID)
	if err != nil {
		return nil, err
	}
	capable := lo.Filter(providers, func(p ProviderCapabilities, _ int) bool {
		return lo.ContainsBy(p.Capabilities, func(c types.IntegrationCapability) bool {
			return c.Type == types.IntegrationCapabilityListPaymentMethods
		})
	})
	return lo.Map(capable, func(p ProviderCapabilities, _ int) types.PaymentGatewayType {
		return p.Gateway
	}), nil
}

func (s *paymentService) readSavedMethods(
	ctx context.Context,
	customerID string,
	gw types.PaymentGatewayType,
) *dto.ProviderSavedPaymentMethods {
	group := &dto.ProviderSavedPaymentMethods{
		Provider: gw,
		Items:    []*dto.SavedPaymentMethod{},
	}

	provider, err := s.IntegrationFactory.GetPaymentMethodProvider(ctx, gw, NewCustomerService(s.ServiceParams))
	if err != nil {
		s.Logger.Error(ctx, "payment method provider unavailable",
			"error", err, "customer_id", customerID, "provider", gw)
		group.Error = &dto.ProviderError{Message: "This payment provider is currently unavailable"}
		return group
	}

	methods, err := provider.ListSavedMethods(ctx, customerID)
	if err != nil {
		s.Logger.Error(ctx, "failed to list saved payment methods",
			"error", err, "customer_id", customerID, "provider", gw)
		group.Error = &dto.ProviderError{Message: "Could not read saved payment methods from this provider"}
		return group
	}

	autoCharge := lo.Contains(gatewayCapabilities[gw], types.IntegrationCapabilityAutoCharge)
	for _, m := range methods {
		group.Items = append(group.Items, toSavedPaymentMethod(m, gw, autoCharge))
	}
	return group
}

func toSavedPaymentMethod(
	m interfaces.ProviderPaymentMethod,
	gw types.PaymentGatewayType,
	providerAutoCharges bool,
) *dto.SavedPaymentMethod {
	status := types.PaymentMethodStatusInactive
	if m.Active {
		status = types.PaymentMethodStatusActive
	}

	out := &dto.SavedPaymentMethod{
		ID:                  m.GatewayMethodID,
		Provider:            gw,
		Type:                m.Method,
		Status:              status,
		IsDefault:           m.IsDefault,
		CanAutoCharge:       m.Active && providerAutoCharges && hasLiveMandate(m, gw),
		InstantlyChargeable: m.Active && m.InstantlyChargeable,
	}

	out.Card, out.UPI, out.BankAccount = m.Card, m.UPI, m.BankAccount

	if m.Recurring != nil {
		out.Recurring = &dto.SavedRecurringPaymentDetails{
			Status:             m.Recurring.Status,
			AutoChargeableTill: m.Recurring.AutoChargeableTill,
			MaxAmount:          m.Recurring.MaxAmount,
		}
	}
	return out
}

// hasLiveMandate reports whether the method's recurring mandate permits an
// off-session charge. Razorpay can only auto-charge through a mandate.
func hasLiveMandate(m interfaces.ProviderPaymentMethod, gw types.PaymentGatewayType) bool {
	if m.Recurring == nil {
		return gw != types.PaymentGatewayTypeRazorpay
	}
	return m.Recurring.Status == types.RecurringPaymentStatusActive
}

func (s *paymentService) GetOrCreateInvoicePaymentLink(ctx context.Context, req *dto.CreatePaymentRequest) (*dto.PaymentResponse, error) {
	inv, err := s.InvoiceRepo.Get(ctx, req.DestinationID)
	if err != nil {
		return nil, err
	}
	if inv.InvoiceStatus == types.InvoiceStatusVoided {
		return nil, errInvoiceVoided(inv.ID)
	}

	// A live link for this invoice is reusable: without this a second tap creates a
	// second full-amount link, and two links can both be paid.
	if existing, err := s.livePaymentLink(ctx, req.DestinationID, lo.FromPtr(req.PaymentGateway)); err != nil {
		return nil, err
	} else if existing != nil {
		return existing, nil
	}

	return s.CreatePayment(ctx, req)
}

func errInvoiceVoided(invoiceID string) error {
	return ierr.NewError("invoice is voided").
		WithHint("Cannot create payment for a voided invoice").
		WithReportableDetails(map[string]interface{}{
			"invoice_id": invoiceID,
		}).
		Mark(ierr.ErrValidation)
}

func errInvoicePaid(invoiceID string) error {
	return ierr.NewError("invoice is already paid").
		WithHint("Cannot create payment for an already paid invoice").
		WithReportableDetails(map[string]interface{}{
			"invoice_id": invoiceID,
		}).
		Mark(ierr.ErrValidation)
}

// VoidOpenPaymentLinks closes the unpaid payment links on a voided or paid invoice and voids their
// payments, once the caller's transaction commits. A link that was paid or could not be closed keeps its
// payment for the gateway webhook; links owned by a checkout session are left to that session.
func (s *paymentService) VoidOpenPaymentLinks(ctx context.Context, invoiceID, reason string) {
	runCtx := types.WithoutDBTransaction(ctx)
	run := func() {
		filter := types.NewNoLimitPaymentFilter()
		filter.DestinationType = lo.ToPtr(string(types.PaymentDestinationTypeInvoice))
		filter.DestinationID = lo.ToPtr(invoiceID)
		filter.PaymentMethodType = lo.ToPtr(string(types.PaymentMethodTypePaymentLink))
		filter.PaymentStatus = lo.ToPtr(string(types.PaymentStatusPending))
		open, err := s.PaymentRepo.List(runCtx, filter)
		if err != nil {
			s.Logger.Error(runCtx, "failed to list payment links to close",
				"error", err, "invoice_id", invoiceID, "reason", reason)
			return
		}

		checkoutSvc := NewCheckoutSessionService(s.ServiceParams)
		for _, p := range open {
			session, err := checkoutSvc.GetByPaymentID(runCtx, p.ID)
			if err != nil {
				s.Logger.Error(runCtx, "failed to look up checkout session for payment link",
					"error", err, "invoice_id", invoiceID, "payment_id", p.ID)
				continue
			}
			if session != nil {
				continue
			}
			// UpdatePayment closes the link first; a link it could not close keeps its payment.
			_, err = s.UpdatePayment(runCtx, p.ID, dto.UpdatePaymentRequest{
				PaymentStatus: lo.ToPtr(string(types.PaymentStatusVoided)),
				VoidedAt:      lo.ToPtr(clock.Now()),
				Metadata:      lo.ToPtr(lo.Assign(p.Metadata, types.Metadata{"void_reason": reason})),
			})
			if err != nil && !ierr.IsInvalidOperation(err) {
				s.Logger.Error(runCtx, "failed to void payment link",
					"error", err, "invoice_id", invoiceID, "payment_id", p.ID, "reason", reason)
			}
		}
	}
	if !types.RegisterPostCommit(ctx, run) {
		run()
	}
}

// stripeInvoiceSyncEnabled reports whether the Stripe connection in scope pushes invoices to Stripe.
func stripeInvoiceSyncEnabled(ctx context.Context, connectionRepo connection.Repository) (bool, error) {
	conn, err := connectionRepo.GetByProvider(ctx, types.SecretProviderStripe)
	if ierr.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return conn != nil && conn.IsInvoiceOutboundEnabled(), nil
}

// requireStripeHostedInvoicePage makes a Stripe payment link on an invoice synced to Stripe use its
// hosted invoice page; without invoice sync the link stays a Checkout Session.
func (s *paymentService) requireStripeHostedInvoicePage(ctx context.Context, inv *invoice.Invoice, p *payment.Payment) error {
	if inv.InvoiceStatus != types.InvoiceStatusFinalized {
		return nil
	}
	scopedCtx, err := NewBillingEntityService(s.ServiceParams).ScopeToInvoice(ctx, inv.ID)
	if err != nil {
		return err
	}
	syncOn, err := stripeInvoiceSyncEnabled(scopedCtx, s.ConnectionRepo)
	if err != nil || !syncOn {
		return err
	}

	if inv.Metadata[types.InvoiceMetadataKeyStripeHostedInvoiceURL] == "" {
		return ierr.NewError("invoice is still syncing to Stripe").
			WithHint("This invoice is being synced to Stripe. Please try again in some time.").
			WithReportableDetails(map[string]any{"invoice_id": inv.ID}).
			Mark(ierr.ErrValidation)
	}

	if !shouldUseStripeHostedInvoicePage(p, inv) {
		return ierr.NewError("invoice must be paid in full on Stripe").
			WithHint("This invoice can only be paid in full.").
			WithReportableDetails(map[string]any{"invoice_id": inv.ID, "amount": p.Amount.String(), "amount_remaining": inv.AmountRemaining.String()}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

// closeProviderLink closes the gateway-hosted link and reports whether it is closed and unpaid, so
// its payment can be voided. A link never created at the gateway counts as closed. Failures are logged.
func (s *paymentService) closeProviderLink(ctx context.Context, invoiceID string, p *payment.Payment) bool {
	if lo.FromPtr(p.GatewayTrackingID) == "" {
		return true
	}
	gateway := lo.FromPtr(p.PaymentGateway)
	checkoutProvider, ok := types.CheckoutProviderFromGateway(types.PaymentGatewayType(gateway))
	if !ok {
		s.Logger.Info(ctx, "payment link cannot be expired on this gateway, leaving it open",
			"invoice_id", invoiceID, "payment_id", p.ID, "gateway", gateway)
		return false
	}
	resp, err := s.expireOnGateway(ctx, invoiceID, p, checkoutProvider)
	switch {
	case err == nil && resp != nil && resp.AlreadyPaid:
		s.Logger.Info(ctx, "payment link was paid before it could be closed, leaving it to the gateway webhook",
			"invoice_id", invoiceID, "payment_id", p.ID, "gateway", gateway)
	case err == nil:
		return true
	case ierr.IsNotImplemented(err):
		s.Logger.Info(ctx, "gateway cannot expire payment links",
			"invoice_id", invoiceID, "payment_id", p.ID, "gateway", gateway)
	default:
		s.Logger.Error(ctx, "failed to expire payment link on gateway",
			"error", err, "invoice_id", invoiceID, "payment_id", p.ID, "gateway", gateway)
	}
	return false
}

func (s *paymentService) expireOnGateway(ctx context.Context, invoiceID string, p *payment.Payment, checkoutProvider types.CheckoutPaymentProvider) (*interfaces.ExpirePaymentLinkResponse, error) {
	gatewayCtx, err := NewBillingEntityService(s.ServiceParams).ScopeToPayment(ctx, p)
	if err != nil {
		return nil, err
	}
	provider, err := s.IntegrationFactory.GetCheckoutProvider(
		gatewayCtx, checkoutProvider, NewCustomerService(s.ServiceParams), NewInvoiceService(s.ServiceParams))
	if err != nil {
		return nil, err
	}
	return provider.ExpirePaymentLink(gatewayCtx, interfaces.ExpirePaymentLinkRequest{
		GatewayTrackingID: lo.FromPtr(p.GatewayTrackingID),
		InvoiceID:         invoiceID,
	})
}

// livePaymentLink returns the payment for an unexpired link already issued for this
// invoice on this gateway, or nil when there is none to reuse. A link whose payment
// carries no URL is not reusable — there would be nothing to send the customer to.
func (s *paymentService) livePaymentLink(
	ctx context.Context,
	invoiceID string,
	gateway types.PaymentGatewayType,
) (*dto.PaymentResponse, error) {
	filter := types.NewNoLimitPaymentFilter()
	filter.DestinationType = lo.ToPtr(string(types.PaymentDestinationTypeInvoice))
	filter.DestinationID = lo.ToPtr(invoiceID)
	filter.PaymentMethodType = lo.ToPtr(string(types.PaymentMethodTypePaymentLink))
	filter.PaymentStatus = lo.ToPtr(string(types.PaymentStatusPending))
	filter.PaymentGateway = lo.ToPtr(string(gateway))
	filter.Limit = lo.ToPtr(1)

	payments, err := s.ListPayments(ctx, filter)
	if err != nil {
		return nil, err
	}
	if payments == nil || len(payments.Items) == 0 {
		return nil, nil
	}

	latest := payments.Items[0]
	if paymentActionFrom(latest) == nil {
		return nil, nil
	}
	return latest, nil
}

func paymentActionFrom(payResp *dto.PaymentResponse) *types.PaymentAction {
	if payResp.GatewayMetadata == nil {
		return nil
	}
	url := payResp.GatewayMetadata["payment_url"]
	if url == "" {
		return nil
	}
	return &types.PaymentAction{Type: types.PaymentActionTypePaymentLink, URL: url}
}
