package types

import (
	"strings"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/validator"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// InvoiceLineItemEntityType is the type of the source of a invoice line item
// It is optional and can be used to differentiate between plan and addon line items
type InvoiceLineItemEntityType string

const (
	InvoiceLineItemEntityTypePlan         InvoiceLineItemEntityType = "plan"
	InvoiceLineItemEntityTypeAddon        InvoiceLineItemEntityType = "addon"
	InvoiceLineItemEntityTypeSubscription InvoiceLineItemEntityType = "subscription"
	InvoiceLineItemEntityTypeCommitment   InvoiceLineItemEntityType = "commitment"
)

// InvoiceLineItemMetadataKey represents well-known metadata keys on invoice line items.
type InvoiceLineItemMetadataKey = string

const (
	// InvoiceLineItemMetadataKeyChildCustomerID is the customer name of the child subscription
	// in a grouped-invoicing scenario.
	InvoiceLineItemMetadataKeyChildCustomerID InvoiceLineItemMetadataKey = "child_customer_id"
)

// InvoiceMetadataKey represents well-known metadata keys on invoices.
type InvoiceMetadataKey = string

const (
	// InvoiceMetadataKeyCollapsedInvoiceDisplayName is the customer-facing label to use when a
	// collector clubs the invoice lines into a single amount due item.
	InvoiceMetadataKeyCollapsedInvoiceDisplayName InvoiceMetadataKey = "collapsed_invoice_display_name"
	InvoiceMetadataKeyStripeHostedInvoiceURL      InvoiceMetadataKey = "stripe_hosted_invoice_url"
	InvoiceMetadataKeyStripeInvoiceID             InvoiceMetadataKey = "stripe_invoice_id"

	// The purchased-credit keys bind an invoice to the pending wallet transaction it pays
	// for. Only the server writes them; paying an invoice that carries them grants credits.
	InvoiceMetadataKeyWalletTransactionID InvoiceMetadataKey = "wallet_transaction_id"
	InvoiceMetadataKeyWalletID            InvoiceMetadataKey = "wallet_id"
	InvoiceMetadataKeyCreditsAmount       InvoiceMetadataKey = "credits_amount"
)

// IsServerOwnedInvoiceMetadataKey reports whether key may only be written by the server,
// never taken from a client's invoice metadata.
func IsServerOwnedInvoiceMetadataKey(key string) bool {
	switch key {
	case InvoiceMetadataKeyWalletTransactionID, InvoiceMetadataKeyWalletID, InvoiceMetadataKeyCreditsAmount:
		return true
	}
	return false
}

// WithServerOwnedInvoiceMetadata returns requested with every server-owned key replaced by
// its value in stored, or removed when stored has none.
func WithServerOwnedInvoiceMetadata(requested, stored Metadata) Metadata {
	merged := make(Metadata, len(requested))
	for key, value := range requested {
		if IsServerOwnedInvoiceMetadataKey(key) {
			continue
		}
		merged[key] = value
	}

	for key, value := range stored {
		if IsServerOwnedInvoiceMetadataKey(key) {
			merged[key] = value
		}
	}
	return merged
}

func CollapsedInvoiceDisplayName(md Metadata) string {
	if md == nil {
		return ""
	}
	return strings.TrimSpace(md[InvoiceMetadataKeyCollapsedInvoiceDisplayName])
}

func WithCollapsedInvoiceDisplayName(md Metadata, name string) Metadata {
	name = strings.TrimSpace(name)
	if name == "" {
		return md
	}
	if md == nil {
		md = Metadata{}
	}
	md[InvoiceMetadataKeyCollapsedInvoiceDisplayName] = name
	return md
}

// InvoiceCadence defines when an invoice is generated relative to the billing period
// ARREAR: Invoice generated at the end of the billing period (after service delivery)
// ADVANCE: Invoice generated at the beginning of the billing period (before service delivery)
type InvoiceCadence string

const (
	// InvoiceCadenceArrear raises an invoice at the end of each billing period (in arrears)
	InvoiceCadenceArrear InvoiceCadence = "ARREAR"
	// InvoiceCadenceAdvance raises an invoice at the beginning of each billing period (in advance)
	InvoiceCadenceAdvance InvoiceCadence = "ADVANCE"
)

func (c InvoiceCadence) String() string {
	return string(c)
}

func (c InvoiceCadence) Validate() error {
	allowed := []InvoiceCadence{
		InvoiceCadenceArrear,
		InvoiceCadenceAdvance,
	}

	if c != "" && !lo.Contains(allowed, c) {
		return ierr.NewError("invalid invoice cadence").
			WithHint("Please provide a valid invoice cadence").
			WithReportableDetails(map[string]any{
				"allowed": allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// InvoiceFlowType represents the type of invoice flow for payment behavior handling
type InvoiceFlowType string

const (
	// InvoiceFlowSubscriptionCreation represents subscription creation flow - applies full payment behavior logic
	InvoiceFlowSubscriptionCreation InvoiceFlowType = "subscription_creation"
	// InvoiceFlowRenewal represents renewal/periodic billing flow - always creates invoices, marks as pending on failure
	InvoiceFlowRenewal InvoiceFlowType = "renewal"
	// InvoiceFlowManual represents manual invoice creation flow - default behavior
	InvoiceFlowManual InvoiceFlowType = "manual"
	// InvoiceFlowCancel represents subscription cancellation flow - uses subscription's payment method and behavior but doesn't error on manual+renewal
	InvoiceFlowCancel InvoiceFlowType = "cancel"
)

func (f InvoiceFlowType) String() string {
	return string(f)
}

func (f InvoiceFlowType) Validate() error {
	allowed := []InvoiceFlowType{
		InvoiceFlowSubscriptionCreation,
		InvoiceFlowRenewal,
		InvoiceFlowManual,
		InvoiceFlowCancel,
	}

	if f != "" && !lo.Contains(allowed, f) {
		return ierr.NewError("invalid invoice flow type").
			WithHint("Please provide a valid invoice flow type").
			WithReportableDetails(map[string]any{
				"allowed": allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// InvoiceType categorizes the purpose and nature of the invoice
type InvoiceType string

const (
	// InvoiceTypeSubscription indicates invoice is for recurring subscription charges
	InvoiceTypeSubscription InvoiceType = "SUBSCRIPTION"
	// InvoiceTypeOneOff indicates invoice is for one-time charges or usage-based billing
	InvoiceTypeOneOff InvoiceType = "ONE_OFF"
	// InvoiceTypeCredit indicates invoice is for credit adjustments or refunds
	InvoiceTypeCredit InvoiceType = "CREDIT"
)

func (t InvoiceType) String() string {
	return string(t)
}

func (t InvoiceType) Validate() error {
	allowed := []InvoiceType{
		InvoiceTypeSubscription,
		InvoiceTypeOneOff,
		InvoiceTypeCredit,
	}

	if t != "" && !lo.Contains(allowed, t) {
		return ierr.NewError("invalid invoice type").
			WithHint("Please provide a valid invoice type").
			WithReportableDetails(map[string]any{
				"allowed": allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// InvoiceStatus represents the current state of an invoice in its lifecycle
type InvoiceStatus string

const (
	// InvoiceStatusDraft indicates invoice is in draft state and can be modified or deleted
	InvoiceStatusDraft InvoiceStatus = "DRAFT"
	// InvoiceStatusFinalized indicates invoice is finalized, immutable, and ready for payment
	InvoiceStatusFinalized InvoiceStatus = "FINALIZED"
	// InvoiceStatusVoided indicates invoice has been voided and is no longer valid for payment
	InvoiceStatusVoided InvoiceStatus = "VOIDED"
	// InvoiceStatusSkipped indicates a zero-dollar draft; no invoice number, no finalization, no vendor sync, no payment
	InvoiceStatusSkipped InvoiceStatus = "SKIPPED"
)

func (s InvoiceStatus) String() string {
	return string(s)
}

func (s InvoiceStatus) Validate() error {
	allowed := []InvoiceStatus{
		InvoiceStatusDraft,
		InvoiceStatusFinalized,
		InvoiceStatusVoided,
		InvoiceStatusSkipped,
	}

	if s != "" && !lo.Contains(allowed, s) {
		return ierr.NewError("invalid invoice status").
			WithHint("Please provide a valid invoice status").
			WithReportableDetails(map[string]any{
				"allowed": allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// InvoiceSourceType is immutable provenance: how the invoice came into being.
type InvoiceSourceType string

const (
	// InvoiceSourceTypeCheckout lets the invoice guards skip the session lookup for
	// everything a checkout did not create.
	InvoiceSourceTypeCheckout InvoiceSourceType = "checkout"
)

func (s InvoiceSourceType) String() string { return string(s) }

func (s InvoiceSourceType) Validate() error {
	allowed := []InvoiceSourceType{InvoiceSourceTypeCheckout}
	if s != "" && !lo.Contains(allowed, s) {
		return ierr.NewError("invalid invoice source type").
			WithHint("Allowed values: checkout").
			WithReportableDetails(map[string]any{"allowed_values": allowed}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

// InvoiceBillingReason indicates why an invoice was generated. It drives diverging
// behavior throughout the compute → finalize → payment pipeline — see each constant
// for which flows it affects.
type InvoiceBillingReason string

const (
	// InvoiceBillingReasonSubscriptionCreate is the initial invoice at subscription
	// activation for non-trial subscriptions.
	// Flow: CreateSubscription → CreateSubscriptionInvoice (InvoiceFlowSubscriptionCreation)
	// Compute: advance charges for current_period_start → current_period_end (ReferencePointPeriodStart)
	// Zero-dollar: marked SKIPPED — no charge, no sync, no invoice number.
	// Side-effect: activates subscription when paid or if no payment is needed.
	InvoiceBillingReasonSubscriptionCreate InvoiceBillingReason = "SUBSCRIPTION_CREATE"

	// InvoiceBillingReasonSubscriptionCycle is generated at the end of each billing period.
	// Flow: ProcessBillingDue → renewal workflow
	// Compute: arrear usage charges for closing period + advance charges for next period (ReferencePointPeriodEnd)
	// Zero-dollar: marked SKIPPED.
	InvoiceBillingReasonSubscriptionCycle InvoiceBillingReason = "SUBSCRIPTION_CYCLE"

	// InvoiceBillingReasonSubscriptionUpdate is generated when a subscription changes
	// mid-period (plan upgrade/downgrade, quantity change) or when
	// OpeningInvoiceAdjustmentAmount is provided at creation.
	// Flow: ChangeSubscription, or CreateSubscription with adjustment amount
	// Compute: proration credits/charges (ReferencePointPeriodStart)
	// Zero-dollar: marked SKIPPED.
	// Side-effect: activates INCOMPLETE subscription when paid.
	InvoiceBillingReasonSubscriptionUpdate InvoiceBillingReason = "SUBSCRIPTION_UPDATE"

	// InvoiceBillingReasonSubscriptionTrialEnd is the first real invoice when a trialing
	// subscription converts to paid at trial end.
	// Flow: ProcessTrialEndDue → processSubscriptionTrialEnd (InvoiceFlowRenewal)
	// Compute: advance charges from trial_end → trial_end + billing_period (ReferencePointPeriodStart).
	//          Billing anchor is reset to trial_end so the first paid period is full-length.
	// Zero-dollar: marked SKIPPED; subscription is activated immediately without payment.
	// Side-effect: activates subscription when paid.
	InvoiceBillingReasonSubscriptionTrialEnd InvoiceBillingReason = "SUBSCRIPTION_TRIAL_END"

	// InvoiceBillingReasonSubscriptionTrialStart is a $0 preview invoice created the moment
	// a trialing subscription is activated. It mirrors the first paid invoice's line items
	// (same advance charges) but all amounts are forced to zero.
	//
	// Purpose:
	//   - Gives customers visibility into what they will be charged when the trial ends.
	//   - For send_invoice: stays PENDING so it syncs to downstream integrations (Stripe,
	//     Paddle) and their checkout / card-capture flow is triggered. Paddle has no other
	//     mechanism to save a payment method outside of a $0 checkout transaction.
	//   - For charge_automatically: marked SUCCEEDED immediately — payment method is on
	//     file and there is nothing to charge.
	//
	// Flow: CreateSubscription (trialing path) → CreateSubscriptionInvoice (InvoiceFlowSubscriptionCreation)
	// Compute: advance charges for current_period_start → current_period_end = trial_start → trial_end
	//          (ReferencePointPeriodStart); all line item amounts zeroed before writing.
	// Zero-dollar: NOT skipped — intentionally $0, must be finalized and visible in listings.
	// Side-effect: none — subscription stays TRIALING regardless of payment status.
	InvoiceBillingReasonSubscriptionTrialStart InvoiceBillingReason = "SUBSCRIPTION_TRIAL_START"

	// InvoiceBillingReasonProration is generated for proration credits or charges when a
	// subscription changes mid-period (cancellation, plan change, quantity adjustment).
	// Flow: ChangeSubscription proration path
	// Zero-dollar: marked SKIPPED.
	InvoiceBillingReasonProration InvoiceBillingReason = "PRORATION"

	// InvoiceBillingReasonManual is for invoices created directly by an administrator
	// outside of any automated subscription lifecycle.
	// Flow: manual invoice creation API
	// Zero-dollar: marked SKIPPED.
	InvoiceBillingReasonManual InvoiceBillingReason = "MANUAL"

	// InvoiceBillingReasonAutoInvoiceThreshold is generated mid-period when cumulative usage for the
	// current billing period crosses the subscription's auto_invoice_threshold.
	// Flow: AutoInvoiceThresholdBillingWorkflow (5-min schedule) → ProcessAutoInvoiceThresholdBilling service method
	// Compute: arrear usage charges for current_period_start → now (ReferencePointPeriodEnd)
	// Zero-dollar: marked SKIPPED; current_period_start still advances to avoid re-checking.
	// Side-effect: advances current_period_start to the invoice's period_end after finalization.
	InvoiceBillingReasonAutoInvoiceThreshold InvoiceBillingReason = "AUTO_INVOICE_THRESHOLD"

	// InvoiceBillingReasonWalletAutoTopup is generated when a wallet balance drops
	// below the auto-topup threshold and invoiced top-up is enabled.
	InvoiceBillingReasonWalletAutoTopup InvoiceBillingReason = "WALLET_AUTO_TOPUP"

	// InvoiceBillingReasonSubscriptionPaused records a period, or part of one, during which the
	// subscription was paused. It has no line items, is never computed and is always SKIPPED.
	// No longer created; kept for invoices raised by immediate pauses before single-invoice billing.
	InvoiceBillingReasonSubscriptionPaused InvoiceBillingReason = "SUBSCRIPTION_PAUSED"

	// InvoiceBillingReasonSubscriptionResume is the first invoice after a paused subscription resumes.
	// Compute: advance charges from the resume time to the next billing date (ReferencePointPeriodStart).
	// No longer created; kept for invoices raised by resumes before single-invoice billing.
	InvoiceBillingReasonSubscriptionResume InvoiceBillingReason = "SUBSCRIPTION_RESUME"

	// InvoiceBillingReasonBillingTerms is an invoice that carries only billing-term instalments (separate delivery).
	InvoiceBillingReasonBillingTerms InvoiceBillingReason = "BILLING_TERMS"

	// InvoiceBillingReasonCommitmentTermination bills what terminating a commitment owes: its cancellation fee, its
	// billing-terms settlement, or both.
	InvoiceBillingReasonCommitmentTermination InvoiceBillingReason = "COMMITMENT_TERMINATION"
)

// PaymentRenewalReasons groups invoices reported as renewal payments.
var PaymentRenewalReasons = []InvoiceBillingReason{
	InvoiceBillingReasonSubscriptionCycle,
	InvoiceBillingReasonAutoInvoiceThreshold,
}

// PaymentNewSubscriptionReasons groups invoices reported as new subscription payments.
var PaymentNewSubscriptionReasons = []InvoiceBillingReason{
	InvoiceBillingReasonSubscriptionCreate,
	InvoiceBillingReasonSubscriptionTrialStart,
	InvoiceBillingReasonSubscriptionTrialEnd,
}

// PaymentUpgradeReasons groups invoices reported as upgrade payments.
var PaymentUpgradeReasons = []InvoiceBillingReason{
	InvoiceBillingReasonSubscriptionUpdate,
	InvoiceBillingReasonProration,
}

func (r InvoiceBillingReason) String() string {
	return string(r)
}

func (r InvoiceBillingReason) Validate() error {
	allowed := []InvoiceBillingReason{
		InvoiceBillingReasonSubscriptionCreate,
		InvoiceBillingReasonSubscriptionCycle,
		InvoiceBillingReasonSubscriptionUpdate,
		InvoiceBillingReasonSubscriptionTrialEnd,
		InvoiceBillingReasonSubscriptionTrialStart,
		InvoiceBillingReasonProration,
		InvoiceBillingReasonManual,
		InvoiceBillingReasonAutoInvoiceThreshold,
		InvoiceBillingReasonWalletAutoTopup,
		InvoiceBillingReasonSubscriptionPaused,
		InvoiceBillingReasonSubscriptionResume,
		InvoiceBillingReasonBillingTerms,
		InvoiceBillingReasonCommitmentTermination,
	}

	if r != "" && !lo.Contains(allowed, r) {
		return ierr.NewError("invalid invoice billing reason").
			WithHint("Please provide a valid invoice billing reason").
			WithReportableDetails(map[string]any{
				"allowed": allowed,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// IsFirstSubscriptionOpenInvoiceReason reports whether paying an invoice should run first-invoice
// activation for a subscription.
//
// Qualifying reasons:
//   - SUBSCRIPTION_CREATE
//   - SUBSCRIPTION_TRIAL_END
//   - SUBSCRIPTION_UPDATE
func (r InvoiceBillingReason) IsFirstSubscriptionOpenInvoiceReason() bool {
	switch r {
	case InvoiceBillingReasonSubscriptionCreate, InvoiceBillingReasonSubscriptionTrialEnd, InvoiceBillingReasonSubscriptionUpdate:
		return true
	default:
		return false
	}
}

// IsPaymentGatingAllowedInvoiceReason reports whether this invoice's payment can change subscription status or grants.
func (r InvoiceBillingReason) IsPaymentGatingAllowedInvoiceReason() bool {
	return lo.Contains([]InvoiceBillingReason{
		InvoiceBillingReasonSubscriptionCreate,
		InvoiceBillingReasonSubscriptionTrialEnd,
		InvoiceBillingReasonSubscriptionUpdate,
		InvoiceBillingReasonSubscriptionCycle,
	}, r)
}

const (
	// InvoiceDefaultDueDays is the default number of days after invoice creation when payment is due
	InvoiceDefaultDueDays = 1
)

type InvoiceNumberFormat string

const (
	InvoiceNumberFormatYYYYMM   InvoiceNumberFormat = "YYYYMM"
	InvoiceNumberFormatYYYYMMDD InvoiceNumberFormat = "YYYYMMDD"
	InvoiceNumberFormatYYMMDD   InvoiceNumberFormat = "YYMMDD"
	InvoiceNumberFormatYY       InvoiceNumberFormat = "YY"
	InvoiceNumberFormatYYYY     InvoiceNumberFormat = "YYYY"
)

// InvoiceConfig represents the configuration for automatic invoice number generation.
// It defines the format and sequencing rules used to create unique, human-readable invoice numbers.
//
// Fields:
//   - InvoiceNumberPrefix: A string prefix for all invoice numbers (e.g., "INV", "BILL")
//   - InvoiceNumberFormat: Date format template using Go time format (e.g., "YYYYMM" for year-month)
//   - InvoiceNumberStartSequence: Starting number for the sequence counter (typically 1)
//   - InvoiceNumberTimezone: Timezone for date formatting (e.g., "UTC", "America/New_York")
//   - InvoiceNumberSeparator: Character(s) used to separate parts of the invoice number (e.g., "-", "_", or "" for no separator)
//   - InvoiceNumberSuffixLength: Number of digits for the sequence number suffix (e.g., 5 for "00001")
//
// Generated invoice numbers follow the pattern: {prefix}{separator}{formatted_date}{separator}{padded_sequence}
//
// Example configuration with separator:
//
//	InvoiceNumberPrefix: "INV"
//	InvoiceNumberFormat: "YYYYMM"
//	InvoiceNumberStartSequence: 1
//	InvoiceNumberTimezone: "UTC"
//	InvoiceNumberSeparator: "-"
//	InvoiceNumberSuffixLength: 5
//
// Generated invoice numbers for January 2025:
//
//	"INV-202501-00001"
//	"INV-202501-00002"
//	"INV-202501-00003"
//
// Example configuration without separator:
//
//	InvoiceNumberPrefix: "INV"
//	InvoiceNumberFormat: "YYYYMM"
//	InvoiceNumberStartSequence: 1
//	InvoiceNumberTimezone: "UTC"
//	InvoiceNumberSeparator: ""
//	InvoiceNumberSuffixLength: 5
//
// Generated invoice numbers for January 2025:
//
//	"INV20250100001"
//	"INV20250100002"
//	"INV20250100003"
//
// Note: Sequences reset monthly and are tenant-environment-scoped for isolation.
type InvoiceConfig struct {
	InvoiceNumberPrefix                    string              `json:"prefix,omitempty" validate:"required,min=1,max=20"`
	InvoiceNumberFormat                    InvoiceNumberFormat `json:"format,omitempty" validate:"required"`
	InvoiceNumberStartSequence             int                 `json:"start_sequence,omitempty" validate:"required,min=0"`
	InvoiceNumberTimezone                  string              `json:"timezone,omitempty" validate:"required,min=1"`
	InvoiceNumberSeparator                 string              `json:"separator,omitempty"` // Empty string ("") is valid for no separator
	InvoiceNumberSuffixLength              int                 `json:"suffix_length,omitempty" validate:"required,min=1,max=10"`
	DueDateDays                            *int                `json:"due_date_days,omitempty" validate:"omitempty,min=0"` // Number of days after the issue date when payment is due
	PaymentTerms                           *PaymentTerms       `json:"payment_terms,omitempty"`                            // Tenant default payment terms; takes precedence over due_date_days when set
	AutoCompletePurchasedCreditTransaction bool                `json:"auto_complete_purchased_credit_transaction,omitempty"`
	FinalizationDelaySeconds               int                 `json:"finalization_delay_seconds" validate:"omitempty,min=0"` // Seconds to wait after invoice creation before finalization. 0 = immediate.
	AutoFinalize                           bool                `json:"auto_finalize"`                                         // When false, drafts are not finalized at period end and wait for a manual finalize. Defaults to true.
	IncludeZeroValueLineItems              bool                `json:"include_zero_value_line_items"`                         // Keep usage line items with zero quantity and zero amount on the invoice. Skipped by default.
	// When false, period-end drafts are not computed.
	AutoProcess bool `json:"auto_process"`
}

// Validate implements SettingConfig interface
func (c InvoiceConfig) Validate() error {
	// Validate struct using validation tags
	if err := validator.ValidateRequest(c); err != nil {
		return err
	}

	// Additional custom validation for InvoiceNumberFormat enum
	validFormats := []InvoiceNumberFormat{
		InvoiceNumberFormatYYYYMM,
		InvoiceNumberFormatYYYYMMDD,
		InvoiceNumberFormatYYMMDD,
		InvoiceNumberFormatYY,
		InvoiceNumberFormatYYYY,
	}
	valid := false
	for _, validFormat := range validFormats {
		if c.InvoiceNumberFormat == validFormat {
			valid = true
			break
		}
	}
	if !valid {
		return ierr.NewErrorf("invoice_config: 'format' must be one of %v, got %s", validFormats, c.InvoiceNumberFormat).
			WithHintf("Invoice config format must be one of %v", validFormats).
			Mark(ierr.ErrValidation)
	}

	if c.PaymentTerms != nil {
		if err := c.PaymentTerms.Validate(); err != nil {
			return err
		}
	}

	// Validate timezone directly on the struct
	if err := ValidateTimezone(c.InvoiceNumberTimezone); err != nil {
		return ierr.WithError(err).
			WithHintf("Invalid timezone: %s", c.InvoiceNumberTimezone).
			Mark(ierr.ErrValidation)
	}

	return nil
}

// InvoiceFilter represents the filter options for listing invoices
type InvoiceFilter struct {
	*QueryFilter
	*TimeRangeFilter

	Filters []*FilterCondition `json:"filters,omitempty" form:"filters" validate:"omitempty"`
	Sort    []*SortCondition   `json:"sort,omitempty" form:"sort" validate:"omitempty"`
	// invoice_ids restricts results to invoices with the specified IDs
	// Use this to retrieve specific invoices when you know their exact identifiers
	InvoiceIDs []string `json:"invoice_ids,omitempty" form:"invoice_ids"`

	// customer_id filters invoices for a specific customer using FlexPrice's internal customer ID
	// This is the ID returned by FlexPrice when creating or retrieving customers
	CustomerID string `json:"customer_id,omitempty" form:"customer_id"`

	// billing_entity_id filters by the customer's billing entity
	BillingEntityID string `json:"billing_entity_id,omitempty" form:"billing_entity_id"`

	// external_customer_id filters invoices for a customer using your system's customer identifier
	// This is the ID you provided when creating the customer in FlexPrice
	ExternalCustomerID string `json:"external_customer_id,omitempty" form:"external_customer_id"`

	// subscription_id filters invoices generated for a specific subscription
	// Only returns invoices that were created as part of the specified subscription's billing
	SubscriptionID string `json:"subscription_id,omitempty" form:"subscription_id"`

	// subscription_customer_id filters invoices by the subscription owner's customer ID
	SubscriptionCustomerIDs []string `json:"subscription_customer_id,omitempty" form:"subscription_customer_id"`

	// invoice_type filters by the nature of the invoice (SUBSCRIPTION, ONE_OFF, or CREDIT)
	// Use this to separate recurring charges from one-time fees or credit adjustments
	InvoiceType InvoiceType `json:"invoice_type,omitempty" form:"invoice_type"`

	// currency filters invoices by their currency (ISO 4217 code, e.g. "usd", "eur").
	// Matches on the invoices.currency column exactly.
	Currency string `json:"currency,omitempty" form:"currency"`

	// invoice_status filters by the current state of invoices in their lifecycle
	// Multiple statuses can be specified to include invoices in any of the listed states
	InvoiceStatus []InvoiceStatus `json:"invoice_status,omitempty" form:"invoice_status"`

	// payment_status filters by the payment state of invoices
	// Multiple statuses can be specified to include invoices with any of the listed payment states
	PaymentStatus []PaymentStatus `json:"payment_status,omitempty" form:"payment_status"`

	// BillingReason filters invoices by why they were generated
	BillingReason InvoiceBillingReason `json:"billing_reason,omitempty" form:"billing_reason"`

	// amount_due_gt filters invoices with a total amount due greater than the specified value
	// Useful for finding invoices above a certain threshold or identifying high-value invoices
	AmountDueGt *decimal.Decimal `json:"amount_due_gt,omitempty" form:"amount_due_gt" swaggertype:"string"`

	// amount_remaining_gt filters invoices with an outstanding balance greater than the specified value
	// Useful for finding invoices that still have significant unpaid amounts
	AmountRemainingGt *decimal.Decimal `json:"amount_remaining_gt,omitempty" form:"amount_remaining_gt" swaggertype:"string"`

	// period_start_gte filters invoices with period_start >= value
	PeriodStartGTE *time.Time `json:"period_start_gte,omitempty" form:"period_start_gte" validate:"omitempty,time_rfc3339"`
	// period_start_lte filters invoices with period_start <= value
	PeriodStartLTE *time.Time `json:"period_start_lte,omitempty" form:"period_start_lte" validate:"omitempty,time_rfc3339"`
	// period_end_gte filters invoices with period_end >= value
	PeriodEndGTE *time.Time `json:"period_end_gte,omitempty" form:"period_end_gte" validate:"omitempty,time_rfc3339"`
	// period_end_lte filters invoices with period_end <= value
	PeriodEndLTE *time.Time `json:"period_end_lte,omitempty" form:"period_end_lte" validate:"omitempty,time_rfc3339"`
	// period_start_lt filters invoices with period_start < value
	PeriodStartLT *time.Time `json:"period_start_lt,omitempty" form:"period_start_lt" validate:"omitempty,time_rfc3339"`
	// period_end_gt filters invoices with period_end > value
	PeriodEndGT *time.Time `json:"period_end_gt,omitempty" form:"period_end_gt" validate:"omitempty,time_rfc3339"`

	// finalized_at_gte filters invoices finalized at or after the given instant
	FinalizedAtGTE *time.Time `json:"finalized_at_gte,omitempty" form:"finalized_at_gte" validate:"omitempty,time_rfc3339"`
	// voided_at_gte filters invoices voided at or after the given instant
	VoidedAtGTE *time.Time `json:"voided_at_gte,omitempty" form:"voided_at_gte" validate:"omitempty,time_rfc3339"`
	// updated_at_gte filters invoices updated at or after the given instant
	UpdatedAtGTE *time.Time `json:"updated_at_gte,omitempty" form:"updated_at_gte" validate:"omitempty,time_rfc3339"`

	// SkipLineItems if true, will not include line items in the response.
	// Pages that include line items are limited to MaxInvoiceListLimitWithLineItems invoices.
	SkipLineItems bool `json:"skip_line_items,omitempty" form:"skip_line_items"`
}

// MaxInvoiceListLimitWithLineItems caps page size when line items are loaded, since each invoice can carry many lines.
const MaxInvoiceListLimitWithLineItems = 100

// NewInvoiceFilter creates a new invoice filter with default options
func NewInvoiceFilter() *InvoiceFilter {
	return &InvoiceFilter{
		QueryFilter: NewDefaultQueryFilter(),
	}
}

// NewNoLimitInvoiceFilter creates a new invoice filter without pagination
func NewNoLimitInvoiceFilter() *InvoiceFilter {
	return &InvoiceFilter{
		QueryFilter: NewNoLimitQueryFilter(),
	}
}

func (f *InvoiceFilter) Validate() error {
	if f.QueryFilter != nil {
		if err := f.QueryFilter.Validate(); err != nil {
			return ierr.WithError(err).WithHint("invalid query filter").Mark(ierr.ErrValidation)
		}
		if !f.SkipLineItems && f.QueryFilter.GetLimit() > MaxInvoiceListLimitWithLineItems {
			return ierr.NewErrorf("limit must be at most %d when line items are included", MaxInvoiceListLimitWithLineItems).
				WithHintf("Use limit <= %d, or pass skip_line_items=true to page up to 1000 invoices at a time", MaxInvoiceListLimitWithLineItems).
				WithReportableDetails(map[string]any{
					"limit":           f.QueryFilter.GetLimit(),
					"max_limit":       MaxInvoiceListLimitWithLineItems,
					"skip_line_items": false,
				}).
				Mark(ierr.ErrValidation)
		}
	}
	if f.TimeRangeFilter != nil {
		if err := f.TimeRangeFilter.Validate(); err != nil {
			return ierr.WithError(err).WithHint("invalid time range").Mark(ierr.ErrValidation)
		}
	}

	if f.BillingReason != "" {
		if err := f.BillingReason.Validate(); err != nil {
			return err
		}
	}

	return nil
}

// GetLimit implements BaseFilter interface
func (f *InvoiceFilter) GetLimit() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetLimit()
	}
	return f.QueryFilter.GetLimit()
}

// GetOffset implements BaseFilter interface
func (f *InvoiceFilter) GetOffset() int {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOffset()
	}
	return f.QueryFilter.GetOffset()
}

// GetSort implements BaseFilter interface
func (f *InvoiceFilter) GetSort() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetSort()
	}
	return f.QueryFilter.GetSort()
}

// GetOrder implements BaseFilter interface
func (f *InvoiceFilter) GetOrder() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetOrder()
	}
	return f.QueryFilter.GetOrder()
}

// GetStatus implements BaseFilter interface
func (f *InvoiceFilter) GetStatus() string {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetStatus()
	}
	return f.QueryFilter.GetStatus()
}

// GetExpand implements BaseFilter interface
func (f *InvoiceFilter) GetExpand() Expand {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().GetExpand()
	}
	return f.QueryFilter.GetExpand()
}

func (f *InvoiceFilter) IsUnlimited() bool {
	if f.QueryFilter == nil {
		return NewDefaultQueryFilter().IsUnlimited()
	}
	return f.QueryFilter.IsUnlimited()
}
