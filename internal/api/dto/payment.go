package dto

import (
	"context"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/domain/payment"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// CreatePaymentRequest represents a request to create a payment
type CreatePaymentRequest struct {
	IdempotencyKey    string                       `json:"idempotency_key,omitempty"`
	DestinationType   types.PaymentDestinationType `json:"destination_type" binding:"required" swaggertype:"string" enums:"INVOICE,CUSTOMER"`
	DestinationID     string                       `json:"destination_id" binding:"required"`
	PaymentMethodType types.PaymentMethodType      `json:"payment_method_type" binding:"required"`
	PaymentMethodID   string                       `json:"payment_method_id"`
	PaymentGateway    *types.PaymentGatewayType    `json:"payment_gateway,omitempty"`
	// Amount defaults to the invoice's amount remaining for invoice payments when zero or omitted.
	Amount                 decimal.Decimal        `json:"amount" swaggertype:"string"`
	Currency               string                 `json:"currency" binding:"required"`
	SuccessURL             string                 `json:"success_url,omitempty"`
	CancelURL              string                 `json:"cancel_url,omitempty"`
	Metadata               types.Metadata         `json:"metadata,omitempty"`
	ProcessPayment         bool                   `json:"process_payment" default:"true"`
	SaveCardAndMakeDefault bool                   `json:"save_card_and_make_default" default:"false"`
	GatewayOptions         *PaymentGatewayOptions `json:"gateway_options,omitempty"`
	// PaymentTrigger marks a payment Flexprice created itself; only internal callers can set it.
	PaymentTrigger string `json:"-"`
	// BankTransactionID marks a payment a confirmed bank line writes: OFFLINE, recorded SUCCEEDED when it is created
	// (the line keeps the day the money arrived) and never processed. Only bank-line confirm sets it.
	BankTransactionID *string `json:"-"`
}

// PaymentGatewayOptions holds typed, per-gateway payment options. Adding
// support for a new gateway's options means adding its struct here plus a
// Validate method on it — no other call site needs to change.
type PaymentGatewayOptions struct {
	Stripe   *StripePaymentGatewayOptions   `json:"stripe,omitempty"`
	Razorpay *RazorpayPaymentGatewayOptions `json:"razorpay,omitempty"`
}

// Validate checks that any set gateway options are compatible with the
// payment's method type and selected gateway.
func (o *PaymentGatewayOptions) Validate(paymentMethodType types.PaymentMethodType, paymentGateway *types.PaymentGatewayType) error {
	if o == nil {
		return nil
	}
	if o.Stripe != nil {
		if err := validateGatewayOptions(types.PaymentGatewayTypeStripe, paymentMethodType, paymentGateway); err != nil {
			return err
		}
	}
	if o.Razorpay != nil {
		return validateGatewayOptions(types.PaymentGatewayTypeRazorpay, paymentMethodType, paymentGateway)
	}
	return nil
}

// StripePaymentGatewayOptions carries Stripe-specific payment options.
type StripePaymentGatewayOptions struct {
	// TaxIDCollectionEnabled only applies to PAYMENT_LINK Checkout Sessions.
	TaxIDCollectionEnabled *bool `json:"tax_id_collection_enabled,omitempty"`
	// AllowPromotionCodes lets the customer enter a promotion code; nil keeps it on.
	AllowPromotionCodes *bool `json:"allow_promotion_codes,omitempty"`
}

// RazorpayPaymentGatewayOptions carries Razorpay-specific payment options.
type RazorpayPaymentGatewayOptions struct {
	// NotifyCustomer lets Razorpay SMS/email the payment link to the customer.
	NotifyCustomer bool `json:"notify_customer,omitempty"`
}

// validateGatewayOptions ensures gateway options are only used with that gateway's payment-link payments.
func validateGatewayOptions(gateway types.PaymentGatewayType, paymentMethodType types.PaymentMethodType, paymentGateway *types.PaymentGatewayType) error {
	if paymentMethodType == types.PaymentMethodTypePaymentLink && lo.FromPtr(paymentGateway) == gateway {
		return nil
	}
	return ierr.NewErrorf("gateway_options.%s only applies to %s payment-link payments", gateway, gateway).
		WithHintf("Remove gateway_options.%s, or set payment_method_type to PAYMENT_LINK and payment_gateway to %s", gateway, gateway).
		WithReportableDetails(map[string]interface{}{
			"payment_method_type": paymentMethodType,
			"payment_gateway":     paymentGateway,
		}).
		Mark(ierr.ErrValidation)
}

// UpdatePaymentRequest represents a request to update a payment
type UpdatePaymentRequest struct {
	PaymentStatus    *string `json:"payment_status,omitempty"`
	PaymentGateway   *string `json:"payment_gateway,omitempty"`
	GatewayPaymentID *string `json:"gateway_payment_id,omitempty"`
	// GatewayTrackingID is the pre-payment handle at the gateway — link, hosted page,
	// invoice or order — recorded at checkout creation so the payment can be reconciled.
	GatewayTrackingID *string          `json:"gateway_tracking_id,omitempty"`
	PaymentMethodID   *string          `json:"payment_method_id,omitempty"`
	Amount            *decimal.Decimal `json:"-"`
	Metadata          *types.Metadata  `json:"metadata,omitempty"`
	SucceededAt       *time.Time       `json:"succeeded_at,omitempty"`
	FailedAt          *time.Time       `json:"failed_at,omitempty"`
	VoidedAt          *time.Time       `json:"voided_at,omitempty"`
	RefundedAt        *time.Time       `json:"refunded_at,omitempty"`
	ErrorMessage      *string          `json:"error_message,omitempty"`
	// BankLineUndoFrom is set only by undoing a bank line's confirmation, with the status undo read the payment in: it
	// lets a bank-line payment change status and marks it undone, and the update is a conflict if the payment moved since.
	BankLineUndoFrom *types.PaymentStatus `json:"-"`
}

// RecordAttemptRequest captures the gateway's outcome for a single charge attempt.
type RecordAttemptRequest struct {
	PaymentStatus    types.PaymentStatus `json:"payment_status"`
	ErrorMessage     string              `json:"error_message,omitempty"`
	GatewayAttemptID string              `json:"gateway_attempt_id,omitempty"`
	Metadata         types.Metadata      `json:"metadata,omitempty"`
	// Details is used when the gateway can't be asked for them.
	Details *types.PaymentAttemptDetails `json:"details,omitempty"`
}

// GetPaymentRequest reads one payment. SkipGatewaySync returns it as saved, without syncing an in-flight payment from the gateway.
type GetPaymentRequest struct {
	ID              string
	SkipGatewaySync bool
}

// PaymentResponse represents a payment response
type PaymentResponse struct {
	ID string `json:"id"`
	// connection_id is the connection that took this payment; null when no gateway connection was used
	ConnectionID *string `json:"connection_id"`

	IdempotencyKey    string                       `json:"idempotency_key"`
	DestinationType   types.PaymentDestinationType `json:"destination_type"`
	DestinationID     string                       `json:"destination_id"`
	PaymentMethodType types.PaymentMethodType      `json:"payment_method_type"`
	PaymentMethodID   string                       `json:"payment_method_id"`
	Amount            decimal.Decimal              `json:"amount" swaggertype:"string"`
	Currency          string                       `json:"currency"`
	PaymentStatus     types.PaymentStatus          `json:"payment_status"`
	// SubmittedForProcessing is true while the gateway has the charge and its outcome is pending; it can't be processed again.
	SubmittedForProcessing bool                      `json:"submitted_for_processing"`
	TrackAttempts          bool                      `json:"track_attempts"`
	PaymentGateway         *string                   `json:"payment_gateway,omitempty"`
	GatewayPaymentID       *string                   `json:"gateway_payment_id,omitempty"`
	GatewayTrackingID      *string                   `json:"gateway_tracking_id,omitempty"`
	BankTransactionID      *string                   `json:"bank_transaction_id,omitempty"`
	GatewayMetadata        types.Metadata            `json:"gateway_metadata,omitempty"`
	PaymentURL             *string                   `json:"payment_url,omitempty"`
	Metadata               types.Metadata            `json:"metadata,omitempty"`
	SucceededAt            *time.Time                `json:"succeeded_at,omitempty"`
	FailedAt               *time.Time                `json:"failed_at,omitempty"`
	RefundedAt             *time.Time                `json:"refunded_at,omitempty"`
	VoidedAt               *time.Time                `json:"voided_at,omitempty"`
	ErrorMessage           *string                   `json:"error_message,omitempty"`
	Attempts               []*PaymentAttemptResponse `json:"attempts,omitempty"`
	InvoiceNumber          *string                   `json:"invoice_number,omitempty"`
	// CustomerID and CustomerName are the paying customer: the invoice's customer, or the customer paid.
	CustomerID             *string   `json:"customer_id,omitempty"`
	CustomerName           *string   `json:"customer_name,omitempty"`
	TenantID               string    `json:"tenant_id"`
	SaveCardAndMakeDefault bool      `json:"save_card_and_make_default"`
	CreatedAt              time.Time `json:"created_at"`
	UpdatedAt              time.Time `json:"updated_at"`
	CreatedBy              string    `json:"created_by"`
	UpdatedBy              string    `json:"updated_by"`
	EnvironmentID          string    `json:"environment_id"`
}

func (p *PaymentResponse) ToPayment() *payment.Payment {
	return &payment.Payment{
		ID:                p.ID,
		IdempotencyKey:    p.IdempotencyKey,
		DestinationType:   p.DestinationType,
		DestinationID:     p.DestinationID,
		PaymentMethodType: p.PaymentMethodType,
		PaymentMethodID:   p.PaymentMethodID,
		Amount:            p.Amount,
		Currency:          p.Currency,
		PaymentStatus:     p.PaymentStatus,
		TrackAttempts:     p.TrackAttempts,
		PaymentGateway:    p.PaymentGateway,
		GatewayPaymentID:  p.GatewayPaymentID,
		GatewayTrackingID: p.GatewayTrackingID,
		GatewayMetadata:   p.GatewayMetadata,
		ConnectionID:      p.ConnectionID,
		Metadata:          p.Metadata,
		SucceededAt:       p.SucceededAt,
		FailedAt:          p.FailedAt,
		RefundedAt:        p.RefundedAt,
		VoidedAt:          p.VoidedAt,
		ErrorMessage:      p.ErrorMessage,
		EnvironmentID:     p.EnvironmentID,
		BaseModel: types.BaseModel{
			TenantID:  p.TenantID,
			CreatedAt: p.CreatedAt,
			UpdatedAt: p.UpdatedAt,
			CreatedBy: p.CreatedBy,
			UpdatedBy: p.UpdatedBy,
		},
	}

}

// PaymentAttemptResponse represents a payment attempt response
type PaymentAttemptResponse struct {
	ID               string                     `json:"id"`
	PaymentID        string                     `json:"payment_id"`
	PaymentStatus    types.PaymentStatus        `json:"payment_status"`
	AttemptNumber    int                        `json:"attempt_number"`
	GatewayAttemptID *string                    `json:"gateway_attempt_id,omitempty"`
	ErrorMessage     *string                    `json:"error_message,omitempty"`
	Metadata         types.Metadata             `json:"-"`
	TenantID         string                     `json:"tenant_id"`
	CreatedAt        time.Time                  `json:"created_at"`
	UpdatedAt        time.Time                  `json:"updated_at"`
	CreatedBy        string                     `json:"created_by"`
	UpdatedBy        string                     `json:"updated_by"`
	PaymentMethod    *types.InstrumentDetails   `json:"payment_method,omitempty"`
	Error            *types.PaymentAttemptError `json:"error,omitempty"`
}

// ListPaymentsResponse represents a paginated list of payments
type ListPaymentsResponse struct {
	Items      []*PaymentResponse       `json:"items"`
	Pagination types.PaginationResponse `json:"pagination"`
}

// NewPaymentResponse creates a new payment response from a payment
func NewPaymentResponse(p *payment.Payment) *PaymentResponse {
	resp := &PaymentResponse{
		ID:                     p.ID,
		IdempotencyKey:         p.IdempotencyKey,
		DestinationType:        p.DestinationType,
		DestinationID:          p.DestinationID,
		PaymentMethodType:      p.PaymentMethodType,
		PaymentMethodID:        p.PaymentMethodID,
		Amount:                 p.Amount,
		Currency:               p.Currency,
		PaymentStatus:          p.PaymentStatus,
		SubmittedForProcessing: p.IsChargeInFlight(),
		TrackAttempts:          p.TrackAttempts,
		PaymentGateway:         p.PaymentGateway,
		GatewayPaymentID:       p.GatewayPaymentID,
		GatewayTrackingID:      p.GatewayTrackingID,
		BankTransactionID:      p.BankTransactionID,
		GatewayMetadata:        p.GatewayMetadata,
		ConnectionID:           p.ConnectionID,
		Metadata:               p.Metadata,
		SucceededAt:            p.SucceededAt,
		FailedAt:               p.FailedAt,
		RefundedAt:             p.RefundedAt,
		VoidedAt:               p.VoidedAt,
		ErrorMessage:           p.ErrorMessage,
		TenantID:               p.TenantID,
		CreatedAt:              p.CreatedAt,
		UpdatedAt:              p.UpdatedAt,
		CreatedBy:              p.CreatedBy,
		UpdatedBy:              p.UpdatedBy,
	}

	// Extract payment URL from gateway metadata for payment links
	if p.PaymentMethodType == types.PaymentMethodTypePaymentLink && p.GatewayMetadata != nil {
		if paymentURL, exists := p.GatewayMetadata["payment_url"]; exists {
			resp.PaymentURL = &paymentURL
		}
	}

	// Extract SaveCardAndMakeDefault from gateway metadata
	if p.GatewayMetadata != nil {
		if saveCardStr, exists := p.GatewayMetadata["save_card_and_make_default"]; exists {
			resp.SaveCardAndMakeDefault = saveCardStr == "true"
		}
	}

	if p.Attempts != nil {
		resp.Attempts = make([]*PaymentAttemptResponse, len(p.Attempts))
		for i, a := range p.Attempts {
			resp.Attempts[i] = NewPaymentAttemptResponse(a)
		}
	}

	return resp
}

// NewPaymentAttemptResponse creates a new payment attempt response from a payment attempt
func NewPaymentAttemptResponse(a *payment.PaymentAttempt) *PaymentAttemptResponse {
	return &PaymentAttemptResponse{
		ID:               a.ID,
		PaymentID:        a.PaymentID,
		PaymentStatus:    a.PaymentStatus,
		AttemptNumber:    a.AttemptNumber,
		GatewayAttemptID: a.GatewayAttemptID,
		ErrorMessage:     a.ErrorMessage,
		Metadata:         a.Metadata,
		TenantID:         a.TenantID,
		CreatedAt:        a.CreatedAt,
		UpdatedAt:        a.UpdatedAt,
		CreatedBy:        a.CreatedBy,
		UpdatedBy:        a.UpdatedBy,
		PaymentMethod:    a.PaymentMethod,
		Error:            a.Error,
	}
}

// ToPayment converts a create payment request to a payment
func (r *CreatePaymentRequest) ToPayment(ctx context.Context) (*payment.Payment, error) {
	// Validate currency
	if err := types.ValidateCurrencyCode(r.Currency); err != nil {
		return nil, err
	}
	if !r.Amount.Equal(types.RoundToCurrencyPrecision(r.Amount, r.Currency)) {
		return nil, ierr.NewErrorf("amount %s has more decimals than %s allows", r.Amount, strings.ToUpper(r.Currency)).
			WithHintf("Round each amount to %d decimal places", types.GetCurrencyPrecision(r.Currency)).
			Mark(ierr.ErrValidation)
	}

	if err := r.GatewayOptions.Validate(r.PaymentMethodType, r.PaymentGateway); err != nil {
		return nil, err
	}

	// Initialize gateway metadata for storing payment link related fields
	gatewayMetadata := types.Metadata{}

	// Store SuccessURL and CancelURL in gateway metadata if provided
	if r.SuccessURL != "" {
		gatewayMetadata["success_url"] = r.SuccessURL
	}
	if r.CancelURL != "" {
		gatewayMetadata["cancel_url"] = r.CancelURL
	}
	if r.SaveCardAndMakeDefault {
		gatewayMetadata["save_card_and_make_default"] = "true"
	}
	if r.GatewayOptions != nil && r.GatewayOptions.Stripe != nil && lo.FromPtr(r.GatewayOptions.Stripe.TaxIDCollectionEnabled) {
		gatewayMetadata["tax_id_collection_enabled"] = "true"
	}
	if r.GatewayOptions != nil && r.GatewayOptions.Stripe != nil && r.GatewayOptions.Stripe.AllowPromotionCodes != nil && !*r.GatewayOptions.Stripe.AllowPromotionCodes {
		gatewayMetadata["allow_promotion_codes"] = "false"
	}
	if r.GatewayOptions != nil && r.GatewayOptions.Razorpay != nil && r.GatewayOptions.Razorpay.NotifyCustomer {
		gatewayMetadata["notify_customer"] = "true"
	}

	p := &payment.Payment{
		ID:                types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PAYMENT),
		IdempotencyKey:    r.IdempotencyKey,
		DestinationType:   r.DestinationType,
		DestinationID:     r.DestinationID,
		PaymentMethodType: r.PaymentMethodType,
		PaymentMethodID:   r.PaymentMethodID,
		Amount:            r.Amount,
		Currency:          strings.ToLower(r.Currency),
		Metadata:          r.Metadata,
		GatewayMetadata:   gatewayMetadata,
		EnvironmentID:     types.GetEnvironmentID(ctx),
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	if p.Metadata[types.MetadataKeyPaymentTrigger] == types.PaymentTriggerInvoiceAutoCharge {
		delete(p.Metadata, types.MetadataKeyPaymentTrigger)
	}
	if r.PaymentTrigger != "" {
		p.Metadata = lo.Assign(p.Metadata, types.Metadata{types.MetadataKeyPaymentTrigger: r.PaymentTrigger})
	}

	// Set initial payment status. When ProcessPayment is false the payment is being
	// created by the lifecycle module before a gateway call — start as INITIATED.
	// Offline and credits payments always start as PENDING (no gateway involvement).
	if !r.ProcessPayment &&
		r.PaymentMethodType != types.PaymentMethodTypeOffline &&
		r.PaymentMethodType != types.PaymentMethodTypeCredits {
		p.PaymentStatus = types.PaymentStatusInitiated
	} else {
		p.PaymentStatus = types.PaymentStatusPending
	}

	// Handle payment gateway if provided
	if r.PaymentGateway != nil {
		p.PaymentGateway = lo.ToPtr(string(*r.PaymentGateway))
	}
	if p.SettlesByWebhook() {
		p.PaymentStatus = types.PaymentStatusInitiated
	}

	if r.PaymentMethodType == types.PaymentMethodTypeOffline {
		p.TrackAttempts = false
		p.PaymentGateway = nil
		p.GatewayPaymentID = nil
		if p.PaymentMethodID != "" {
			return nil, ierr.NewError("payment method id is not allowed for offline payment method type").
				WithHint("Do not provide payment method ID for offline or credits payment methods").
				WithReportableDetails(map[string]interface{}{
					"payment_method_type": r.PaymentMethodType,
					"payment_method_id":   r.PaymentMethodID,
				}).
				Mark(ierr.ErrValidation)
		}
	} else if r.PaymentMethodType == types.PaymentMethodTypePaymentLink {
		// For payment links, set initial status as initiated
		p.PaymentStatus = types.PaymentStatusInitiated
		p.TrackAttempts = true
		p.PaymentMethodID = ""   // Set to empty string for payment links
		p.GatewayPaymentID = nil // Should be nil for payment links initially
		if p.PaymentGateway == nil {
			return nil, ierr.NewError("payment gateway is required for payment link method type").
				WithHint("Payment gateway must be specified for payment link method type").
				WithReportableDetails(map[string]interface{}{
					"payment_method_type": r.PaymentMethodType,
				}).
				Mark(ierr.ErrValidation)
		}
	} else if r.PaymentMethodType.IsSavedMethod() {
		if r.ProcessPayment {
			if err := r.validateSavedMethodCharge(); err != nil {
				return nil, err
			}
		}
		// The saved method is resolved at charge time, so payment_method_id is optional.
		p.TrackAttempts = true
	} else if r.PaymentMethodType != types.PaymentMethodTypeCredits {
		if p.PaymentMethodID == "" {
			return nil, ierr.NewError("payment method id is required for online payment method type").
				WithHint("Payment method ID is required for online payment methods").
				WithReportableDetails(map[string]interface{}{
					"payment_method_type": r.PaymentMethodType,
				}).
				Mark(ierr.ErrValidation)
		}
		p.TrackAttempts = true
	}

	if r.BankTransactionID != nil {
		if err := r.validateBankLinePayment(); err != nil {
			return nil, err
		}
		// The money is already in the bank: the payment is recorded settled as it is created.
		p.BankTransactionID = r.BankTransactionID
		p.PaymentStatus = types.PaymentStatusSucceeded
		p.SucceededAt = lo.ToPtr(p.CreatedAt)
	}

	return p, nil
}

// validateBankLinePayment checks a bank-line payment is a recorded offline payment.
func (r *CreatePaymentRequest) validateBankLinePayment() error {
	if r.PaymentMethodType == types.PaymentMethodTypeOffline && !r.ProcessPayment {
		return nil
	}
	return ierr.NewError("a bank-line payment is a recorded offline payment").
		WithHint("Record a bank-line payment as OFFLINE and unprocessed").
		WithReportableDetails(map[string]interface{}{
			"payment_method_type": r.PaymentMethodType,
			"process_payment":     r.ProcessPayment,
		}).
		Mark(ierr.ErrValidation)
}

// AllowedMethodsPerGateway lists the saved methods each gateway can charge; an empty gateway means Stripe.
func AllowedMethodsPerGateway(gateway types.PaymentGatewayType) []types.PaymentMethodType {
	switch gateway {
	case "", types.PaymentGatewayTypeStripe:
		return []types.PaymentMethodType{types.PaymentMethodTypeCard}
	case types.PaymentGatewayTypeRazorpay:
		return []types.PaymentMethodType{types.PaymentMethodTypeCard, types.PaymentMethodTypeUPI, types.PaymentMethodTypeENACH}
	default:
		return nil
	}
}

// validateSavedMethodCharge checks the gateway for a saved-method charge.
func (r *CreatePaymentRequest) validateSavedMethodCharge() error {
	gateway := lo.FromPtr(r.PaymentGateway)
	details := map[string]interface{}{
		"payment_method_type": r.PaymentMethodType,
		"payment_gateway":     gateway,
	}

	switch {
	case !lo.Contains(AllowedMethodsPerGateway(gateway), r.PaymentMethodType):
		return ierr.NewErrorf("%s payments are not supported on this payment gateway", r.PaymentMethodType).
			WithHint("CARD supports stripe (default) and razorpay. UPI and ENACH support razorpay only").
			WithReportableDetails(details).
			Mark(ierr.ErrValidation)
	case gateway == types.PaymentGatewayTypeRazorpay && r.DestinationType != types.PaymentDestinationTypeInvoice:
		return ierr.NewError("razorpay charges require an invoice destination").
			WithHint("Set destination_type to INVOICE").
			WithReportableDetails(details).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// GetCustomerPaymentMethodsRequest represents a request to get customer payment methods
type GetCustomerPaymentMethodsRequest struct {
	CustomerID string `json:"customer_id" binding:"required"`
}

// PaymentMethodResponse represents a payment method response
type PaymentMethodResponse struct {
	ID       string                 `json:"id"`
	Type     string                 `json:"type"`
	Customer string                 `json:"customer"`
	Created  int64                  `json:"created"`
	Card     *CardDetails           `json:"card,omitempty"`
	Metadata map[string]interface{} `json:"metadata"`
}

// CardDetails represents card details in a payment method
type CardDetails struct {
	Brand       string `json:"brand"`
	Last4       string `json:"last4"`
	ExpMonth    int    `json:"exp_month"`
	ExpYear     int    `json:"exp_year"`
	Fingerprint string `json:"fingerprint"`
}

// ChargeSavedPaymentMethodRequest represents a request to charge a saved payment method
type ChargeSavedPaymentMethodRequest struct {
	CustomerID      string          `json:"customer_id" binding:"required"`
	PaymentMethodID string          `json:"payment_method_id" binding:"required"`
	Amount          decimal.Decimal `json:"amount" binding:"required"`
	Currency        string          `json:"currency" binding:"required"`
	InvoiceID       string          `json:"invoice_id,omitempty"`
	PaymentID       string          `json:"payment_id,omitempty"`
}

// PaymentIntentResponse represents a payment intent response
type PaymentIntentResponse struct {
	ID            string          `json:"id"`
	Status        string          `json:"status"`
	Amount        decimal.Decimal `json:"amount"`
	Currency      string          `json:"currency"`
	CustomerID    string          `json:"customer_id"`
	PaymentMethod string          `json:"payment_method"`
	CreatedAt     int64           `json:"created_at"`
}

// SetDefaultPaymentMethodRequest represents a request to set default payment method
type SetDefaultPaymentMethodRequest struct {
	CustomerID      string `json:"customer_id" binding:"required"`
	PaymentMethodID string `json:"payment_method_id" binding:"required"`
}

// GetDefaultPaymentMethodRequest represents a request to get default payment method
type GetDefaultPaymentMethodRequest struct {
	CustomerID string `json:"customer_id" binding:"required"`
}
