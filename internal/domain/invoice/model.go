package invoice

import (
	"time"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/domain/coupon_application"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// Invoice represents the invoice domain model
type Invoice struct {
	// id is the unique identifier for this invoice
	ID string `json:"id"`

	// customer_id is the ID of the customer who will receive this invoice
	CustomerID string `json:"customer_id"`

	// subscription_id is the ID of the subscription this invoice is associated with (only present for subscription-based invoices)
	SubscriptionID *string `json:"subscription_id,omitempty"`

	// subscription_customer_id is the subscription owner's customer ID (Subscription.CustomerID).
	// It may differ from customer_id when the subscription uses an invoicing customer. Set internally; nullable in DB.
	SubscriptionCustomerID *string `json:"subscription_customer_id,omitempty"`

	// invoice_type indicates the type of invoice - whether this is a subscription invoice, one-time charge, or other billing type
	InvoiceType types.InvoiceType `json:"invoice_type"`

	// invoice_status represents the current status of the invoice - values include draft, open, paid, void, etc.
	InvoiceStatus types.InvoiceStatus `json:"invoice_status"`

	// payment_status indicates whether the invoice has been paid, is pending, or failed
	PaymentStatus types.PaymentStatus `json:"payment_status"`

	// currency is the three-letter ISO currency code (e.g., USD, EUR, GBP) that applies to all monetary amounts on this invoice
	Currency string `json:"currency"`

	// amount_due is the total amount that needs to be paid for this invoice
	AmountDue decimal.Decimal `json:"amount_due" swaggertype:"string"`

	// amount_paid is the amount that has already been paid towards this invoice
	AmountPaid decimal.Decimal `json:"amount_paid" swaggertype:"string"`

	// custom_currency is the custom-currency equivalent; Currency itself is always fiat
	CustomCurrency *types.CustomCurrency `json:"custom_currency,omitempty"`

	// fx_conversion is the frozen fiat→fiat conversion applied at finalize; nil when the invoice was never converted.
	FxConversion *types.FxConversion `json:"fx_conversion,omitempty"`

	// BillingEntity is the billing entity frozen at finalization; nil for customers without an entity.
	BillingEntity *types.InvoiceBillingEntity `json:"billing_entity,omitempty"`

	// BillingEntityID is the entity that bills the invoice; nil while the environment has no billing entities. Never changes once set.
	BillingEntityID *string `json:"billing_entity_id"`

	// subtotal is the sum of all line items before any taxes, discounts, or additional fees
	Subtotal decimal.Decimal `json:"subtotal" swaggertype:"string"`

	// total is the final amount including taxes, fees, and discounts
	Total decimal.Decimal `json:"total" swaggertype:"string"`

	// total_discount is the sum of all coupon discounts applied to the invoice
	TotalDiscount decimal.Decimal `json:"total_discount" swaggertype:"string"`

	// amount_remaining is the outstanding amount still owed on this invoice (calculated as amount_due minus amount_paid)
	AmountRemaining decimal.Decimal `json:"amount_remaining" swaggertype:"string"`

	// invoice_number is the human-readable invoice number displayed to customers (e.g., INV-2024-001)
	InvoiceNumber *string `json:"invoice_number"`

	// idempotency_key is a unique key used to prevent duplicate invoice creation when retrying API calls
	IdempotencyKey *string `json:"idempotency_key"`

	// billing_sequence is the sequential number indicating the billing cycle for subscription invoices
	BillingSequence *int `json:"billing_sequence"`

	// description is an optional description or notes about this invoice
	Description string `json:"description,omitempty"`

	// due_date is the date when payment for this invoice is due
	DueDate *time.Time `json:"due_date,omitempty"`

	// paid_at is the timestamp when this invoice was fully paid
	PaidAt *time.Time `json:"paid_at,omitempty"`

	// voided_at is the timestamp when this invoice was voided or cancelled
	VoidedAt *time.Time `json:"voided_at,omitempty"`

	// billing_period describes the billing period this invoice covers (e.g., "January 2024", "Q1 2024")
	BillingPeriod *string `json:"billing_period,omitempty"`

	// finalized_at is the timestamp when this invoice was finalized and made ready for payment
	FinalizedAt *time.Time `json:"finalized_at,omitempty"`

	// issue_date is the user-facing date of the invoice. Defaults to created_at if not set.
	IssueDate *time.Time `json:"issue_date,omitempty"`

	// last_computed_at is the timestamp when this invoice was last computed by ComputeInvoice
	LastComputedAt *time.Time `json:"last_computed_at,omitempty"`

	// period_start is the start date of the billing period covered by this invoice
	PeriodStart *time.Time `json:"period_start,omitempty"`

	// period_end is the end date of the billing period covered by this invoice
	PeriodEnd *time.Time `json:"period_end,omitempty"`

	// invoice_pdf_url is the URL where customers can download the PDF version of this invoice
	InvoicePDFURL *string `json:"invoice_pdf_url,omitempty"`

	// billing_reason indicates why this invoice was generated (e.g., "subscription_billing", "manual_charge")
	BillingReason string `json:"billing_reason,omitempty"`

	// metadata contains custom key-value pairs for storing additional information about this invoice
	Metadata types.Metadata `json:"metadata,omitempty" activity:"drop"`

	// line_items contains the individual items and charges that make up this invoice
	LineItems []*InvoiceLineItem `json:"line_items,omitempty"`

	// coupon_applications contains the coupon applications that were applied to this invoice
	CouponApplications []*coupon_application.CouponApplication `json:"coupon_applications,omitempty"`

	// version is the version number for tracking changes to this invoice
	Version int `json:"version" activity:"drop"`

	// environment_id is the ID of the environment this invoice belongs to (for multi-environment setups)
	EnvironmentID string `json:"environment_id"`

	// adjustment_amount is the total sum of credit notes of type "adjustment".
	// These are non-cash reductions applied to the invoice (e.g. goodwill credit, billing correction).
	AdjustmentAmount decimal.Decimal `json:"adjustment_amount" swaggertype:"string"`

	// refunded_amount is the total sum of credit notes of type "refund".
	// These are actual refunds issued to the customer.
	RefundedAmount decimal.Decimal `json:"refunded_amount" swaggertype:"string"`

	// total_tax is the sum of all taxes combined at the invoice level.
	TotalTax decimal.Decimal `json:"total_tax" swaggertype:"string"`

	// tax_exemption_reason_code is why no tax was charged; null only when tax was actually charged.
	TaxExemptionReasonCode *types.TaxExemptionReasonCode `json:"tax_exemption_reason_code,omitempty"`

	// total_prepaid_credits_applied is the total amount of prepaid credits applied to this invoice.
	TotalPrepaidCreditsApplied decimal.Decimal `json:"total_prepaid_credits_applied" swaggertype:"string"`

	// recalculated_invoice_id is the ID of the replacement invoice created when this invoice was voided and recalculated.
	// When set, it forms a parent→child link from this (voided) invoice to the new replacement invoice.
	RecalculatedInvoiceID *string `json:"recalculated_invoice_id,omitempty"`

	SourceType types.InvoiceSourceType `json:"source_type,omitempty"`

	// is_manually_edited is true once a user has manually added, edited, or removed a line item on this draft invoice.
	// Once set, automated recomputation of this invoice's line items must no-op rather than overwrite the manual edit.
	IsManuallyEdited bool `json:"is_manually_edited"`

	// common fields including tenant information, creation/update timestamps, and status
	types.BaseModel
}

func (i *Invoice) GetId() string {
	if i == nil {
		return ""
	}
	return i.ID
}

// FromEnt converts an ent.Invoice to domain Invoice
func FromEnt(e *ent.Invoice) *Invoice {
	if e == nil {
		return nil
	}

	var lineItems []*InvoiceLineItem
	if e.Edges.LineItems != nil {
		lineItems = make([]*InvoiceLineItem, len(e.Edges.LineItems))
		for i, item := range e.Edges.LineItems {
			lineItem := &InvoiceLineItem{}
			lineItems[i] = lineItem.FromEnt(item)
		}
	}

	var couponApplications []*coupon_application.CouponApplication
	if e.Edges.CouponApplications != nil {
		couponApplications = coupon_application.FromEntList(e.Edges.CouponApplications)
	}
	return &Invoice{
		ID:                     e.ID,
		CustomerID:             e.CustomerID,
		SubscriptionID:         e.SubscriptionID,
		SubscriptionCustomerID: e.SubscriptionCustomerID,
		InvoiceType:            types.InvoiceType(e.InvoiceType),
		InvoiceStatus:          types.InvoiceStatus(e.InvoiceStatus),
		PaymentStatus:          types.PaymentStatus(e.PaymentStatus),
		Currency:               e.Currency,
		AmountDue:              e.AmountDue,
		AmountPaid:             e.AmountPaid,
		CustomCurrency:         e.CustomCurrency,
		FxConversion:           e.FxConversion,
		BillingEntity:          e.BillingEntity,
		BillingEntityID:        e.BillingEntityID,
		Subtotal:               e.Subtotal,
		Total:                  e.Total,
		TotalDiscount:          lo.FromPtrOr(e.TotalDiscount, decimal.Zero),
		TotalTax:               lo.FromPtrOr(e.TotalTax, decimal.Zero),
		TaxExemptionReasonCode: e.TaxExemptionReasonCode,
		AmountRemaining:        e.AmountRemaining,
		AdjustmentAmount:       e.AdjustmentAmount,
		RefundedAmount:         e.RefundedAmount,
		// TODO: remove optional and nillable after migration
		TotalPrepaidCreditsApplied: lo.FromPtrOr(e.TotalPrepaidCreditsApplied, decimal.Zero),
		InvoiceNumber:              e.InvoiceNumber,
		IdempotencyKey:             e.IdempotencyKey,
		BillingSequence:            e.BillingSequence,
		Description:                e.Description,
		DueDate:                    e.DueDate,
		PaidAt:                     e.PaidAt,
		VoidedAt:                   e.VoidedAt,
		FinalizedAt:                e.FinalizedAt,
		IssueDate:                  e.IssueDate,
		LastComputedAt:             e.LastComputedAt,
		BillingPeriod:              lo.ToPtr(string(lo.FromPtr(e.BillingPeriod))),
		PeriodStart:                e.PeriodStart,
		PeriodEnd:                  e.PeriodEnd,
		InvoicePDFURL:              e.InvoicePdfURL,
		BillingReason:              e.BillingReason,
		Metadata:                   e.Metadata,
		LineItems:                  lineItems,
		CouponApplications:         couponApplications,
		Version:                    e.Version,
		EnvironmentID:              e.EnvironmentID,
		RecalculatedInvoiceID:      e.RecalculatedInvoiceID,
		SourceType:                 e.SourceType,
		IsManuallyEdited:           e.IsManuallyEdited,
		BaseModel: types.BaseModel{
			TenantID:  e.TenantID,
			Status:    types.Status(e.Status),
			CreatedBy: e.CreatedBy,
			UpdatedBy: e.UpdatedBy,
			CreatedAt: e.CreatedAt,
			UpdatedAt: e.UpdatedAt,
		},
	}
}

// Default helper methods

func (i *Invoice) GetRemainingAmount() decimal.Decimal {
	return i.AmountDue.Sub(i.AmountPaid)
}

// ResolveServicePeriod returns the coverage envelope of this invoice's selected line items.
// A nil include selects all items. The end stays exclusive; invalid periods are ignored.
func (i *Invoice) ResolveServicePeriod(include func(*InvoiceLineItem) bool) (start, end *time.Time) {
	for _, item := range i.LineItems {
		if item == nil || item.PeriodStart == nil || item.PeriodEnd == nil {
			continue
		}
		if include != nil && !include(item) {
			continue
		}
		if item.PeriodStart.IsZero() || item.PeriodEnd.IsZero() || item.PeriodEnd.Before(*item.PeriodStart) {
			continue
		}
		if start == nil || item.PeriodStart.Before(*start) {
			value := *item.PeriodStart
			start = &value
		}
		if end == nil || item.PeriodEnd.After(*end) {
			value := *item.PeriodEnd
			end = &value
		}
	}
	return start, end
}

func (i *Invoice) Validate() error {
	// amount validations
	if i.AmountDue.IsNegative() {
		return ierr.NewError("invoice validation failed").WithHint("amount_due must be non negative").Mark(ierr.ErrValidation)
	}

	if i.AmountPaid.IsNegative() {
		return ierr.NewError("invoice validation failed").WithHint("amount_paid must be non negative").Mark(ierr.ErrValidation)
	}

	// Allow overpayments when payment status is OVERPAID
	if i.AmountPaid.GreaterThan(i.AmountDue) && i.PaymentStatus != types.PaymentStatusOverpaid {
		return ierr.NewError("invoice validation failed").WithHint("amount_paid must be less than or equal to amount_due unless payment status is OVERPAID").Mark(ierr.ErrValidation)
	}

	if i.AmountRemaining.IsNegative() {
		return ierr.NewError("invoice validation failed").WithHint("amount_remaining must be non negative").Mark(ierr.ErrValidation)
	}

	if i.AmountRemaining.GreaterThan(i.AmountDue) {
		return ierr.NewError("invoice validation failed").WithHint("amount_remaining must be less than or equal to amount_due").Mark(ierr.ErrValidation)
	}

	// For overpaid invoices, amount_remaining should be 0
	// For regular invoices, amount_remaining must equal amount_due - amount_paid
	if i.PaymentStatus == types.PaymentStatusOverpaid {
		if !i.AmountRemaining.IsZero() {
			return ierr.NewError("invoice validation failed").WithHint("amount_remaining must be zero for overpaid invoices").Mark(ierr.ErrValidation)
		}
	} else {
		if !i.AmountPaid.Add(i.AmountRemaining).Equal(i.AmountDue) {
			return ierr.NewError("invoice validation failed").WithHint("amount_remaining must equal amount_due - amount_paid").Mark(ierr.ErrValidation)
		}
	}

	if i.PeriodStart != nil && i.PeriodEnd != nil {
		if i.PeriodEnd.Before(*i.PeriodStart) {
			return ierr.NewError("invoice validation failed").WithHint("period_end must be after period_start").Mark(ierr.ErrValidation)
		}
	}

	if i.InvoiceType == types.InvoiceTypeSubscription && i.BillingPeriod == nil {
		return ierr.NewError("invoice validation failed").WithHint("billing_period must be set for subscription invoices").Mark(ierr.ErrValidation)
	}

	// validate line items if present
	if i.LineItems != nil {
		for _, item := range i.LineItems {
			if item.Currency != i.Currency {
				return ierr.NewError("invoice validation failed").WithHint("line_items currency must match invoice currency").Mark(ierr.ErrValidation)
			}
			if err := item.Validate(); err != nil {
				return err
			}
		}
	}

	return nil
}

// DenominationCurrency is the currency money math runs in: the custom currency when set,
// the invoice's fiat currency otherwise.
func (i *Invoice) DenominationCurrency() string {
	if i.CustomCurrency != nil {
		return i.CustomCurrency.Code
	}
	return i.Currency
}

// RestoreFromDenomination copies the denomination back into the amount fields so money
// math runs in the custom currency. Call it at the start of any write path that loaded
// the invoice from the database, where the amount fields hold fiat. Pair with
// CaptureCustomCurrencyDenomination and ProjectCustomCurrency, which snapshot the result
// and convert it exactly once.
func (i *Invoice) RestoreFromDenomination() {
	if i.CustomCurrency == nil {
		return
	}

	cc := i.CustomCurrency
	i.Subtotal = cc.Subtotal
	i.TotalDiscount = cc.TotalDiscount
	i.TotalTax = cc.TotalTax
	i.TotalPrepaidCreditsApplied = cc.TotalPrepaidCreditsApplied
	i.Total = cc.Total
	i.AmountDue = cc.AmountDue

	for _, item := range i.LineItems {
		if item.CustomCurrency == nil {
			continue
		}
		item.Amount = item.CustomCurrency.Amount
		item.LineItemDiscount = item.CustomCurrency.LineItemDiscount
		item.InvoiceLevelDiscount = item.CustomCurrency.InvoiceLevelDiscount
		item.PrepaidCreditsApplied = item.CustomCurrency.PrepaidCreditsApplied
	}
}

// CaptureCustomCurrencyDenomination snapshots the amount fields into the denomination.
// Compute runs the pricing, coupon and discount pipeline in the subscription's currency;
// this is where that becomes explicit. Follow it with ProjectCustomCurrency to write the
// fiat columns back.
func (i *Invoice) CaptureCustomCurrencyDenomination() {
	if i.CustomCurrency == nil {
		return
	}

	cc := i.CustomCurrency
	cc.Subtotal = i.Subtotal
	cc.TotalDiscount = i.TotalDiscount
	cc.TotalTax = i.TotalTax
	cc.TotalPrepaidCreditsApplied = i.TotalPrepaidCreditsApplied
	cc.Total = i.Total
	cc.AmountDue = i.AmountDue

	for _, item := range i.LineItems {
		item.CustomCurrency = &types.CustomCurrencyLineItem{
			Amount:                item.Amount,
			LineItemDiscount:      item.LineItemDiscount,
			InvoiceLevelDiscount:  item.InvoiceLevelDiscount,
			PrepaidCreditsApplied: item.PrepaidCreditsApplied,
		}
	}
}

// RoundOff is the part of a line's amount that its exact price does not explain, in the line's currency: the cents added,
// or taken off when negative, for what rounding lost on the charge's invoices. Nil when there is none.
func (i *Invoice) RoundOff(line *InvoiceLineItem) *decimal.Decimal {
	if line.RoundingDifference == nil {
		return nil
	}

	// The difference is in the currency the charge was priced in, so a converted line starts from its amount there.
	amount, currency, rate := line.Amount, line.Currency, decimal.NewFromInt(1)
	switch {
	case line.FxConversion != nil && i.FxConversion != nil:
		amount, currency, rate = line.FxConversion.Source.Subtotal, line.FxConversion.ChargeCurrency, i.FxConversion.Rate
	case line.CustomCurrency != nil && i.CustomCurrency != nil:
		amount, currency, rate = line.CustomCurrency.Amount, i.CustomCurrency.Code, i.CustomCurrency.Rate
	}

	exact := amount.Add(*line.RoundingDifference)
	roundOff := amount.Sub(types.RoundToCurrencyPrecision(exact, currency))
	roundOff = types.RoundToCurrencyPrecision(roundOff.Mul(rate), line.Currency)
	if roundOff.IsZero() {
		return nil
	}
	return &roundOff
}

// MirrorTaxIntoDenomination divides the tax totals back into the denomination. Tax is
// calculated after the conversion, in fiat, so capture cannot pick it up — capture copies
// the amount fields as they are, and by then they hold fiat.
func (i *Invoice) MirrorTaxIntoDenomination() {
	if i.CustomCurrency == nil {
		return
	}

	cc := i.CustomCurrency
	cc.TotalTax = cc.FromFiat(i.TotalTax)
	cc.Total = cc.FromFiat(i.Total)
	cc.AmountDue = cc.Total
}

// ProjectCustomCurrency recomputes the fiat amount columns from the denomination. Runs at
// compute with the live rate and at finalization with the frozen one.
func (i *Invoice) ProjectCustomCurrency() {
	if i.CustomCurrency == nil {
		return
	}

	cc := i.CustomCurrency
	i.Subtotal = cc.ToFiat(cc.Subtotal, i.Currency)
	i.TotalDiscount = cc.ToFiat(cc.TotalDiscount, i.Currency)
	i.TotalTax = cc.ToFiat(cc.TotalTax, i.Currency)
	i.TotalPrepaidCreditsApplied = cc.ToFiat(cc.TotalPrepaidCreditsApplied, i.Currency)
	i.Total = cc.ToFiat(cc.Total, i.Currency)
	i.AmountDue = cc.ToFiat(cc.AmountDue, i.Currency)

	for _, item := range i.LineItems {
		item.ProjectCustomCurrency(cc, i.Currency)
	}
}

// PendingProviderInvoice is a lightweight projection of a finalized+unpaid invoice
// belonging to a tenant/env that has an active connection for a given provider.
type PendingProviderInvoice struct {
	InvoiceID     string
	TenantID      string
	EnvironmentID string
}

// BillingDate is the day the invoice bills on, the business date of its invoice_finalized journal entry: the issue
// date, else when it was finalized; zero with neither.
func (i *Invoice) BillingDate() time.Time {
	return lo.FromPtrOr(i.IssueDate, lo.FromPtr(i.FinalizedAt))
}

func IssueDateFor(reason types.InvoiceBillingReason, periodStart, periodEnd *time.Time) *time.Time {
	switch reason {
	case types.InvoiceBillingReasonSubscriptionCycle,
		types.InvoiceBillingReasonProration,
		types.InvoiceBillingReasonAutoInvoiceThreshold,
		types.InvoiceBillingReasonSubscriptionPaused:
		return periodEnd
	case types.InvoiceBillingReasonSubscriptionCreate,
		types.InvoiceBillingReasonSubscriptionTrialStart,
		types.InvoiceBillingReasonSubscriptionTrialEnd,
		types.InvoiceBillingReasonSubscriptionResume,
		types.InvoiceBillingReasonSubscriptionUpdate:
		return periodStart
	default:
		return nil
	}
}
