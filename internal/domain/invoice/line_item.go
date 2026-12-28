package invoice

import (
	"fmt"
	"time"

	"github.com/flexprice/flexprice/ent"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// InvoiceLineItem represents a single line item in an invoice
type InvoiceLineItem struct {
	ID               string                `json:"id"`
	InvoiceID        string                `json:"invoice_id"`
	CustomerID       string                `json:"customer_id"`
	SubscriptionID   *string               `json:"subscription_id,omitempty"`
	EntityID         *string               `json:"entity_id,omitempty"`
	EntityType       *string               `json:"entity_type,omitempty"`
	PlanDisplayName  *string               `json:"plan_display_name,omitempty"`
	PriceID          *string               `json:"price_id,omitempty"`
	PriceType        *string               `json:"price_type,omitempty"`
	MeterID          *string               `json:"meter_id,omitempty"`
	MeterDisplayName *string               `json:"meter_display_name,omitempty"`
	PriceUnitID      *string               `json:"price_unit_id,omitempty"`
	PriceUnit        *string               `json:"price_unit,omitempty"`
	PriceUnitAmount  *decimal.Decimal      `json:"price_unit_amount,omitempty" swaggertype:"string"`
	DisplayName      *string               `json:"display_name,omitempty"`
	Amount           decimal.Decimal       `json:"amount" swaggertype:"string"`
	Quantity         decimal.Decimal       `json:"quantity" swaggertype:"string"`
	Currency         string                `json:"currency"`
	PeriodStart      *time.Time            `json:"period_start,omitempty"`
	PeriodEnd        *time.Time            `json:"period_end,omitempty" `
	Metadata         types.Metadata        `json:"metadata,omitempty"`
	EnvironmentID    string                `json:"environment_id"`
	CommitmentInfo   *types.CommitmentInfo `json:"commitment_info,omitempty"`

	// prepaid_credits_applied is the amount in invoice currency reduced from this line item due to prepaid credits application.
	PrepaidCreditsApplied decimal.Decimal `json:"prepaid_credits_applied" swaggertype:"string"`

	// line_item_discount is the discount amount in invoice currency applied directly to this line item.
	LineItemDiscount decimal.Decimal `json:"line_item_discount" swaggertype:"string"`

	// invoice_level_discount is the discount amount in invoice currency applied to all line items on the invoice.
	InvoiceLevelDiscount decimal.Decimal `json:"invoice_level_discount" swaggertype:"string"`

	// RoundingDifference is a fixed subscription charge's exact amount minus Amount, in the currency it was priced in.
	// Nil on every other line.
	RoundingDifference *decimal.Decimal `json:"-"`

	// adjusted_entitlement_quantity is the entitlement-covered portion deducted from raw usage.
	// Nil when no entitlement was applied. Raw usage = Quantity + AdjustedEntitlementQuantity.
	AdjustedEntitlementQuantity *decimal.Decimal `json:"adjusted_entitlement_quantity,omitempty" swaggertype:"string"`

	// sub_line_item_id links this invoice line item to the subscription_line_item that generated it.
	SubscriptionLineItemID *string `json:"subscription_line_item_id,omitempty"`

	// commitment_id links this line item to the commitment it bills.
	CommitmentID *string `json:"commitment_id,omitempty"`

	// billing_instalment_id links this line item to the billing instalment it bills.
	BillingInstalmentID *string `json:"billing_instalment_id,omitempty"`

	// product_id is the product of the price or commitment this line item bills, as it was when the line was last computed.
	ProductID *string `json:"product_id,omitempty"`

	// parent_line_item_id links this line item to the line item it replaced, if it was created by editing
	// an existing line item. Forms a linked-list chain across edits; nil for line items that were never edited.
	ParentLineItemID *string `json:"parent_line_item_id,omitempty"`

	// custom_currency holds this line item's amounts in the tenant's custom currency.
	// The fields above are fiat projections of it; nil for fiat invoices.
	CustomCurrency *types.CustomCurrencyLineItem `json:"custom_currency,omitempty"`

	// fx_conversion holds this line's charge-currency amounts from before conversion (charge_currency
	// and source only; the rate lives on the invoice). Nil for lines that were never converted.
	FxConversion *types.FxConversion `json:"fx_conversion,omitempty"`

	types.BaseModel
}

// FromEnt converts an ent.InvoiceLineItem to domain InvoiceLineItem
func (i *InvoiceLineItem) FromEnt(e *ent.InvoiceLineItem) *InvoiceLineItem {
	if e == nil {
		return nil
	}

	return &InvoiceLineItem{
		ID:                          e.ID,
		InvoiceID:                   e.InvoiceID,
		CustomerID:                  e.CustomerID,
		SubscriptionID:              e.SubscriptionID,
		EntityID:                    e.EntityID,
		EntityType:                  lo.ToPtr(string(lo.FromPtr(e.EntityType))),
		PlanDisplayName:             e.PlanDisplayName,
		PriceID:                     e.PriceID,
		PriceType:                   lo.ToPtr(string(lo.FromPtr(e.PriceType))),
		MeterID:                     e.MeterID,
		MeterDisplayName:            e.MeterDisplayName,
		PriceUnitID:                 e.PriceUnitID,
		PriceUnit:                   e.PriceUnit,
		PriceUnitAmount:             e.PriceUnitAmount,
		DisplayName:                 e.DisplayName,
		Amount:                      e.Amount,
		Quantity:                    e.Quantity,
		Currency:                    e.Currency,
		PeriodStart:                 e.PeriodStart,
		PeriodEnd:                   e.PeriodEnd,
		Metadata:                    e.Metadata,
		CommitmentInfo:              e.CommitmentInfo,
		EnvironmentID:               e.EnvironmentID,
		PrepaidCreditsApplied:       lo.FromPtrOr(e.PrepaidCreditsApplied, decimal.Zero),
		LineItemDiscount:            lo.FromPtrOr(e.LineItemDiscount, decimal.Zero),
		InvoiceLevelDiscount:        lo.FromPtrOr(e.InvoiceLevelDiscount, decimal.Zero),
		RoundingDifference:          e.RoundingDifference,
		AdjustedEntitlementQuantity: e.AdjustedEntitlementQuantity,
		SubscriptionLineItemID:      e.SubscriptionLineItemID,
		CommitmentID:                e.CommitmentID,
		BillingInstalmentID:         e.BillingInstalmentID,
		ProductID:                   e.ProductID,
		ParentLineItemID:            e.ParentLineItemID,
		CustomCurrency:              e.CustomCurrency,
		FxConversion:                e.FxConversion,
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

// Denomination returns the amounts money math operates on: the custom-currency values
// when present, the fiat fields otherwise. Read-only.
func (i *InvoiceLineItem) Denomination() types.CustomCurrencyLineItem {
	if i.CustomCurrency != nil {
		return *i.CustomCurrency
	}
	return types.CustomCurrencyLineItem{
		Amount:                i.Amount,
		LineItemDiscount:      i.LineItemDiscount,
		InvoiceLevelDiscount:  i.InvoiceLevelDiscount,
		PrepaidCreditsApplied: i.PrepaidCreditsApplied,
	}
}

// ProjectCustomCurrency recomputes the fiat amounts from the denomination at the invoice's rate.
func (i *InvoiceLineItem) ProjectCustomCurrency(cc *types.CustomCurrency, fiatCurrency string) {
	if i.CustomCurrency == nil || cc == nil {
		return
	}

	i.Amount = cc.ToFiat(i.CustomCurrency.Amount, fiatCurrency)
	i.LineItemDiscount = cc.ToFiat(i.CustomCurrency.LineItemDiscount, fiatCurrency)
	i.InvoiceLevelDiscount = cc.ToFiat(i.CustomCurrency.InvoiceLevelDiscount, fiatCurrency)
	i.PrepaidCreditsApplied = cc.ToFiat(i.CustomCurrency.PrepaidCreditsApplied, fiatCurrency)
	i.Currency = fiatCurrency
}

// Validate validates the invoice line item.
// Amount may be negative: a credit line (e.g. unused time on a plan being replaced) sits on the
// same invoice as the charges it offsets. Usage quantities may also be signed.
func (i *InvoiceLineItem) Validate() error {
	if i.Quantity.IsNegative() && lo.FromPtr(i.PriceType) != string(types.PRICE_TYPE_USAGE) {
		return ierr.NewError("invoice line item validation failed").WithHint("quantity must be non negative").Mark(ierr.ErrValidation)
	}

	if i.PeriodStart != nil && i.PeriodEnd != nil {
		if i.PeriodEnd.Before(*i.PeriodStart) {
			return ierr.NewError("invoice line item validation failed").WithHint("period_end must be after period_start").Mark(ierr.ErrValidation)
		}
	}

	if i.PrepaidCreditsApplied.IsNegative() {
		return ierr.NewError("invoice line item validation failed").
			WithHint("prepaid_credits_applied must be non-negative").
			WithReportableDetails(map[string]any{
				"prepaid_credits_applied": i.PrepaidCreditsApplied.String(),
			}).
			Mark(ierr.ErrValidation)
	}

	if i.LineItemDiscount.IsNegative() {
		return ierr.NewError("invoice line item validation failed").
			WithHint("line_item_discount must be non-negative").
			WithReportableDetails(map[string]any{
				"line_item_discount": i.LineItemDiscount.String(),
			}).
			Mark(ierr.ErrValidation)
	}

	// Validate invoice_level_discount: must be non-negative (zero is allowed, meaning no discount)
	if i.InvoiceLevelDiscount.IsNegative() {
		return ierr.NewError("invoice line item validation failed").
			WithHint("invoice_level_discount must be non-negative").
			WithReportableDetails(map[string]any{
				"invoice_level_discount": i.InvoiceLevelDiscount.String(),
			}).
			Mark(ierr.ErrValidation)
	}

	if i.AdjustedEntitlementQuantity != nil && i.AdjustedEntitlementQuantity.IsNegative() {
		return ierr.NewError("invoice line item validation failed").
			WithHint("adjusted_entitlement_quantity must be non-negative").
			WithReportableDetails(map[string]any{
				"adjusted_entitlement_quantity": i.AdjustedEntitlementQuantity.String(),
			}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

// GetDescription builds a human-readable description for this line item,
// falling back through DisplayName, PlanDisplayName and MeterDisplayName.
// When the quantity is not 1, it is appended to the description so that
// integrations which can only sync an amount (e.g. Stripe, which sends
// Amount instead of Quantity) don't lose the original quantity.
func (i *InvoiceLineItem) GetDescription() string {
	name := lo.FromPtr(i.DisplayName)
	if name == "" {
		name = lo.FromPtr(i.PlanDisplayName)
	}
	if name == "" {
		name = lo.FromPtr(i.MeterDisplayName)
	}

	if i.Quantity.Equal(decimal.NewFromInt(1)) {
		return name
	}

	return fmt.Sprintf("%s (Qty: %s)", name, i.Quantity.String())
}

// LineItemFromEnt converts an Ent InvoiceLineItem to the domain model.
// Use this in repository code; it delegates to the existing receiver method.
func LineItemFromEnt(e *ent.InvoiceLineItem) *InvoiceLineItem {
	return new(InvoiceLineItem).FromEnt(e)
}
