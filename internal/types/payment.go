package types

import (
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/samber/lo"
)

// PaymentStatus represents the status of a payment
type PaymentStatus string

const (
	PaymentStatusInitiated         PaymentStatus = "INITIATED"
	PaymentStatusPending           PaymentStatus = "PENDING"
	PaymentStatusProcessing        PaymentStatus = "PROCESSING"
	PaymentStatusSucceeded         PaymentStatus = "SUCCEEDED"
	PaymentStatusOverpaid          PaymentStatus = "OVERPAID"
	PaymentStatusFailed            PaymentStatus = "FAILED"
	PaymentStatusRefunded          PaymentStatus = "REFUNDED"
	PaymentStatusPartiallyRefunded PaymentStatus = "PARTIALLY_REFUNDED"
	PaymentStatusVoided            PaymentStatus = "VOIDED"
)

func (s PaymentStatus) String() string {
	return string(s)
}

// IsTerminal returns true if no further lifecycle transitions are valid.
// VOIDED, REFUNDED, and FAILED are terminal. SUCCEEDED is not — AUTH payments
// can still transition from SUCCEEDED to VOIDED or REFUNDED.
func (s PaymentStatus) IsTerminal() bool {
	return s == PaymentStatusVoided || s == PaymentStatusRefunded || s == PaymentStatusFailed
}

// IsCollectable reports whether an invoice can still be charged without risking a duplicate payment.
func (s PaymentStatus) IsCollectable() bool {
	return s == PaymentStatusPending || s == PaymentStatusFailed
}

// SettlesInvoice reports whether an invoice in this payment status is fully paid.
func (s PaymentStatus) SettlesInvoice() bool {
	return s == PaymentStatusSucceeded || s == PaymentStatusOverpaid
}

// IsSettled reports whether an invoice in this status has nothing left to pay. Refunded invoices
// count, because a refund returns money that was already paid.
func (s PaymentStatus) IsSettled() bool {
	switch s {
	case PaymentStatusSucceeded, PaymentStatusOverpaid, PaymentStatusRefunded, PaymentStatusPartiallyRefunded:
		return true
	default:
		return false
	}
}

// BlocksDraftChanges reports whether a payment is underway or has already paid part of a draft invoice.
func (s PaymentStatus) BlocksDraftChanges() bool {
	return s == PaymentStatusPending || s == PaymentStatusProcessing || s == PaymentStatusSucceeded
}

// RecordsCollectedMoney reports whether an invoice in this status has received money,
// whether or not some of it has since been returned.
func (s PaymentStatus) RecordsCollectedMoney() bool {
	switch s {
	case PaymentStatusSucceeded, PaymentStatusOverpaid, PaymentStatusRefunded, PaymentStatusPartiallyRefunded:
		return true
	default:
		return false
	}
}

// IsDeletable reports whether a payment in this status may be deleted.
// Statuses that record settled or in-flight money movement are not deletable:
// removing one hides it from reconciliation while the money it records still
// moved. Such payments should be voided or refunded instead, which preserves
// the record.
//
// PENDING is excluded because it means the gateway has accepted the payment and
// the outcome is still to come; deleting one discards the record of a live
// gateway transaction. Only INITIATED (never sent to a gateway) and FAILED
// (sent, and definitively did not charge) can be deleted.
func (s PaymentStatus) IsDeletable() bool {
	switch s {
	case PaymentStatusInitiated, PaymentStatusFailed:
		return true
	default:
		return false
	}
}

// paymentStatusTransitions lists the statuses each status may move to via the
// public update API. Self-transitions are allowed so that an update which
// resends the current status is a no-op rather than an error. Terminal statuses
// (see IsTerminal) have no outgoing transitions except SUCCEEDED, which is not
// terminal because AUTH payments can still be voided or refunded. A pending link
// nobody paid is voided when its invoice is.
var paymentStatusTransitions = map[PaymentStatus][]PaymentStatus{
	// INITIATED reaches SUCCEEDED and OVERPAID directly because payments created
	// with ProcessPayment=false (external gateways, backfills, checkout
	// finalisation) stay INITIATED until the integration records the gateway's
	// outcome in a single update.
	PaymentStatusInitiated: {
		PaymentStatusInitiated,
		PaymentStatusPending,
		PaymentStatusProcessing,
		PaymentStatusSucceeded,
		PaymentStatusOverpaid,
		PaymentStatusFailed,
	},
	PaymentStatusPending: {
		PaymentStatusPending,
		PaymentStatusProcessing,
		PaymentStatusSucceeded,
		PaymentStatusOverpaid,
		PaymentStatusFailed,
		PaymentStatusVoided,
	},
	PaymentStatusProcessing: {
		PaymentStatusProcessing,
		PaymentStatusSucceeded,
		PaymentStatusOverpaid,
		PaymentStatusFailed,
	},
	PaymentStatusSucceeded: {
		PaymentStatusSucceeded,
		PaymentStatusOverpaid,
		PaymentStatusRefunded,
		PaymentStatusPartiallyRefunded,
		PaymentStatusVoided,
	},
	PaymentStatusOverpaid: {
		PaymentStatusOverpaid,
		PaymentStatusRefunded,
		PaymentStatusPartiallyRefunded,
	},
	PaymentStatusPartiallyRefunded: {
		PaymentStatusPartiallyRefunded,
		PaymentStatusRefunded,
	},
	PaymentStatusFailed:   {PaymentStatusFailed},
	PaymentStatusRefunded: {PaymentStatusRefunded},
	PaymentStatusVoided:   {PaymentStatusVoided},
}

// ValidateTransitionTo reports whether a payment may move from s to target.
// Without this, the update API accepts any status for any payment, which lets a
// caller drive a payment to SUCCEEDED with no gateway involvement.
func (s PaymentStatus) ValidateTransitionTo(target PaymentStatus) error {
	if err := target.Validate(); err != nil {
		return err
	}

	allowed, ok := paymentStatusTransitions[s]
	if !ok {
		return ierr.NewError("invalid current payment status").
			WithHintf("Payment is in an unrecognised status: %s", s).
			Mark(ierr.ErrValidation)
	}

	if lo.Contains(allowed, target) {
		return nil
	}

	return ierr.NewError("invalid payment status transition").
		WithHintf("Payment status cannot change from %s to %s", s, target).
		WithReportableDetails(map[string]any{
			"current_status":   s,
			"allowed_statuses": allowed,
		}).
		Mark(ierr.ErrValidation)
}

func (s PaymentStatus) Validate() error {
	allowed := []PaymentStatus{
		PaymentStatusInitiated,
		PaymentStatusPending,
		PaymentStatusProcessing,
		PaymentStatusSucceeded,
		PaymentStatusOverpaid,
		PaymentStatusFailed,
		PaymentStatusRefunded,
		PaymentStatusPartiallyRefunded,
		PaymentStatusVoided,
	}
	if !lo.Contains(allowed, s) {
		return ierr.NewError("invalid payment status").
			WithHint("Please provide a valid payment status").
			WithReportableDetails(map[string]any{
				"allowed": allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// PaymentMethodType represents the type of payment method
type PaymentMethodType string

const (
	PaymentMethodTypeCard        PaymentMethodType = "CARD"
	PaymentMethodTypeACH         PaymentMethodType = "ACH"
	PaymentMethodTypeOffline     PaymentMethodType = "OFFLINE"
	PaymentMethodTypeCredits     PaymentMethodType = "CREDITS"
	PaymentMethodTypePaymentLink PaymentMethodType = "PAYMENT_LINK"
	PaymentMethodTypeUPI         PaymentMethodType = "UPI"
	PaymentMethodTypeENACH       PaymentMethodType = "ENACH"
)

func (s PaymentMethodType) String() string {
	return string(s)
}

// IsSavedMethod reports whether a charge of this type debits the customer's saved card or mandate.
func (s PaymentMethodType) IsSavedMethod() bool {
	return s == PaymentMethodTypeCard || s == PaymentMethodTypeUPI || s == PaymentMethodTypeENACH
}

// IsGatewayRefundable reports whether the original payment can be returned through its gateway.
func (s PaymentMethodType) IsGatewayRefundable() bool {
	return s.IsSavedMethod() || s == PaymentMethodTypePaymentLink
}

func (s PaymentMethodType) Validate() error {
	allowed := []PaymentMethodType{
		PaymentMethodTypeCard,
		PaymentMethodTypeACH,
		PaymentMethodTypeOffline,
		PaymentMethodTypeCredits,
		PaymentMethodTypePaymentLink,
		PaymentMethodTypeUPI,
		PaymentMethodTypeENACH,
	}
	if !lo.Contains(allowed, s) {
		return ierr.NewError("invalid payment method type").
			WithHint("Please provide a valid payment method type").
			WithReportableDetails(map[string]any{
				"allowed": allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// PaymentDestinationType represents the type of payment destination
type PaymentDestinationType string

const (
	PaymentDestinationTypeInvoice PaymentDestinationType = "INVOICE"
	// PaymentDestinationTypeCustomer is used when the payment's purpose is to tokenize
	// a payment method for a customer (auth charge that is voided after the token is saved).
	PaymentDestinationTypeCustomer PaymentDestinationType = "CUSTOMER"
)

func (s PaymentDestinationType) String() string {
	return string(s)
}

func (s PaymentDestinationType) Validate() error {
	allowed := []PaymentDestinationType{
		PaymentDestinationTypeInvoice,
		PaymentDestinationTypeCustomer,
	}
	if !lo.Contains(allowed, s) {
		return ierr.NewError("invalid payment destination type").
			WithHint("Please provide a valid payment destination type").
			WithReportableDetails(map[string]any{
				"allowed": allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// PaymentFilter represents the filter for listing payments
type PaymentFilter struct {
	*QueryFilter
	*TimeRangeFilter

	PaymentIDs        []string `form:"payment_ids"`
	DestinationType   *string  `form:"destination_type"`
	DestinationID     *string  `form:"destination_id"`
	DestinationIDs    []string `form:"destination_ids"`
	PaymentMethodType *string  `form:"payment_method_type"`
	PaymentStatus     *string  `form:"payment_status"`
	PaymentGateway    *string  `form:"payment_gateway"`
	Currency          *string  `form:"currency"`
	GatewayPaymentID  *string  `form:"gateway_payment_id"`
	GatewayTrackingID *string  `form:"gateway_tracking_id"` // For filtering by gateway tracking ID
	// BankTransactionID keeps the payments a confirmed bank statement line wrote.
	BankTransactionID *string `form:"bank_transaction_id"`

	// UpdatedAtGTE bounds updated_at, which every lifecycle change bumps.
	UpdatedAtGTE *time.Time `form:"updated_at_gte"`

	// PaymentStatuses matches any of these statuses; internal only.
	PaymentStatuses []PaymentStatus `form:"-" json:"-"`
	// BankTransactionIDs keeps the payments any of these bank lines wrote; internal only.
	BankTransactionIDs []string `form:"-" json:"-"`
}

// NewNoLimitPaymentFilter creates a new payment filter with no limit
func NewNoLimitPaymentFilter() *PaymentFilter {
	return &PaymentFilter{
		QueryFilter: NewNoLimitQueryFilter(),
	}
}

// Validate validates the payment filter
func (f *PaymentFilter) Validate() error {
	if f == nil {
		return nil
	}

	if err := f.QueryFilter.Validate(); err != nil {
		return err
	}

	if err := f.TimeRangeFilter.Validate(); err != nil {
		return err
	}

	return nil
}

// GetLimit implements BaseFilter interface
func (f *PaymentFilter) GetLimit() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetLimit()
	}
	return f.QueryFilter.GetLimit()
}

// GetOffset implements BaseFilter interface
func (f *PaymentFilter) GetOffset() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOffset()
	}
	return f.QueryFilter.GetOffset()
}

// GetSort implements BaseFilter interface
func (f *PaymentFilter) GetSort() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetSort()
	}
	return f.QueryFilter.GetSort()
}

func (f *PaymentFilter) GetOrder() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOrder()
	}
	return f.QueryFilter.GetOrder()
}

func (f *PaymentFilter) GetStatus() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetStatus()
	}
	return f.QueryFilter.GetStatus()
}

func (f *PaymentFilter) GetExpand() Expand {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetExpand()
	}
	return f.QueryFilter.GetExpand()
}

// IsUnlimited returns true if the filter has no limit
func (f *PaymentFilter) IsUnlimited() bool {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().IsUnlimited()
	}
	return f.QueryFilter.IsUnlimited()
}

type PaymentMethodProvider string

const (
	PaymentMethodProviderStripe PaymentMethodProvider = "stripe"
)

type RecurringPaymentStatus string

const (
	RecurringPaymentStatusPending   RecurringPaymentStatus = "PENDING"
	RecurringPaymentStatusActive    RecurringPaymentStatus = "ACTIVE"
	RecurringPaymentStatusPaused    RecurringPaymentStatus = "PAUSED"
	RecurringPaymentStatusRejected  RecurringPaymentStatus = "REJECTED"
	RecurringPaymentStatusCancelled RecurringPaymentStatus = "CANCELLED"
	RecurringPaymentStatusExpired   RecurringPaymentStatus = "EXPIRED"
	RecurringPaymentStatusUnknown   RecurringPaymentStatus = "UNKNOWN"
)

// IsRejectedOrCancelled identifies mandates whose status takes precedence over expiry.
func (s RecurringPaymentStatus) IsRejectedOrCancelled() bool {
	return s == RecurringPaymentStatusRejected || s == RecurringPaymentStatusCancelled
}

func (s RecurringPaymentStatus) String() string {
	return string(s)
}

// PaymentMethodStatus represents the lifecycle status of a saved payment method
type PaymentMethodStatus string

const (
	PaymentMethodStatusActive   PaymentMethodStatus = "ACTIVE"
	PaymentMethodStatusInactive PaymentMethodStatus = "INACTIVE"
	PaymentMethodStatusExpired  PaymentMethodStatus = "EXPIRED"
)

func (s PaymentMethodStatus) String() string {
	return string(s)
}

func (s PaymentMethodStatus) Validate() error {
	allowed := []PaymentMethodStatus{
		PaymentMethodStatusActive,
		PaymentMethodStatusInactive,
		PaymentMethodStatusExpired,
	}
	if !lo.Contains(allowed, s) {
		return ierr.NewError("invalid payment method status").
			WithHint("Please provide a valid payment method status").
			WithReportableDetails(map[string]any{
				"allowed": allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// PaymentMethodFilter represents the filter for listing payment methods
type PaymentMethodFilter struct {
	*QueryFilter
	*TimeRangeFilter

	CustomerID          *string `form:"customer_id"`
	Gateway             *string `form:"gateway"`
	GatewayMethodID     *string `form:"gateway_method_id"`
	Type                *string `form:"type"`
	PaymentMethodStatus *string `form:"payment_method_status"`
	IsDefault           *bool   `form:"is_default"`
}

func NewNoLimitPaymentMethodFilter() *PaymentMethodFilter {
	return &PaymentMethodFilter{
		QueryFilter: NewNoLimitQueryFilter(),
	}
}

func (f *PaymentMethodFilter) Validate() error {
	if f == nil {
		return nil
	}
	if err := f.QueryFilter.Validate(); err != nil {
		return err
	}
	if f.PaymentMethodStatus != nil {
		if err := PaymentMethodStatus(*f.PaymentMethodStatus).Validate(); err != nil {
			return err
		}
	}
	if f.Type != nil {
		if err := PaymentMethodType(*f.Type).Validate(); err != nil {
			return err
		}
	}
	return nil
}

func (f *PaymentMethodFilter) GetLimit() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetLimit()
	}
	return f.QueryFilter.GetLimit()
}

func (f *PaymentMethodFilter) GetOffset() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOffset()
	}
	return f.QueryFilter.GetOffset()
}

func (f *PaymentMethodFilter) GetSort() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetSort()
	}
	return f.QueryFilter.GetSort()
}

func (f *PaymentMethodFilter) GetOrder() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOrder()
	}
	return f.QueryFilter.GetOrder()
}

func (f *PaymentMethodFilter) GetStatus() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetStatus()
	}
	return f.QueryFilter.GetStatus()
}

func (f *PaymentMethodFilter) GetExpand() Expand {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetExpand()
	}
	return f.QueryFilter.GetExpand()
}

func (f *PaymentMethodFilter) IsUnlimited() bool {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().IsUnlimited()
	}
	return f.QueryFilter.IsUnlimited()
}

// InvoicePaymentFailureReason is why a payment of an invoice did not succeed.
type InvoicePaymentFailureReason string

const (
	InvoicePaymentFailureReasonPaymentMethodUnavailable InvoicePaymentFailureReason = "payment_method_unavailable"
	InvoicePaymentFailureReasonProviderError            InvoicePaymentFailureReason = "provider_error"
	InvoicePaymentFailureReasonDeclined                 InvoicePaymentFailureReason = "declined"
)

// PaymentAttemptMethod is how the customer paid on one gateway attempt.
type PaymentAttemptMethod string

const (
	PaymentAttemptMethodCard         PaymentAttemptMethod = "CARD"
	PaymentAttemptMethodUPI          PaymentAttemptMethod = "UPI"
	PaymentAttemptMethodNetBanking   PaymentAttemptMethod = "NETBANKING"
	PaymentAttemptMethodWallet       PaymentAttemptMethod = "WALLET"
	PaymentAttemptMethodEMI          PaymentAttemptMethod = "EMI"
	PaymentAttemptMethodPayLater     PaymentAttemptMethod = "PAYLATER"
	PaymentAttemptMethodBankTransfer PaymentAttemptMethod = "BANK_TRANSFER"
	PaymentAttemptMethodOther        PaymentAttemptMethod = "OTHER"
)

// CardDetails is the displayable part of a card, shared by attempts, saved methods and mandates.
type CardDetails struct {
	Brand       string `json:"brand,omitempty"`
	Last4       string `json:"last4,omitempty"`
	Issuer      string `json:"issuer,omitempty"`
	Funding     string `json:"funding,omitempty"` // credit, debit or prepaid
	ExpMonth    int    `json:"exp_month,omitempty"`
	ExpYear     int    `json:"exp_year,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
}

// UPIDetails is the displayable part of a UPI handle.
type UPIDetails struct {
	VPA string `json:"vpa,omitempty"`
}

// BankDetails is the displayable part of a bank account or netbanking bank.
type BankDetails struct {
	Bank        string `json:"bank,omitempty"`
	IFSC        string `json:"ifsc,omitempty"`
	Last4       string `json:"last4,omitempty"`
	AccountType string `json:"account_type,omitempty"`
	AuthType    string `json:"auth_type,omitempty"`
}

// WalletDetails is the wallet used on an attempt.
type WalletDetails struct {
	Provider string `json:"provider,omitempty"`
}

// InstrumentDetails is the instrument used on one attempt, in a gateway-neutral shape.
type InstrumentDetails struct {
	Type   PaymentAttemptMethod `json:"type"`
	Card   *CardDetails         `json:"card,omitempty"`
	Bank   *BankDetails         `json:"bank,omitempty"`
	Wallet *WalletDetails       `json:"wallet,omitempty"`
}

// PaymentAttemptError is the gateway's reason for a failed attempt.
type PaymentAttemptError struct {
	Code   string `json:"code,omitempty"`
	Source string `json:"source,omitempty"`
	Step   string `json:"step,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// PaymentAttemptDetails is what the gateway reports about one attempt.
type PaymentAttemptDetails struct {
	PaymentMethod *InstrumentDetails   `json:"payment_method,omitempty"`
	Error         *PaymentAttemptError `json:"error,omitempty"`
}
