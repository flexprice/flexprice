package dto

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/taxapplied"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateInvoiceRequest_ZeroOutAmounts(t *testing.T) {
	req := CreateInvoiceRequest{
		Subtotal:  decimal.NewFromInt(99),
		Total:     decimal.NewFromInt(99),
		AmountDue: decimal.NewFromInt(99),
		LineItems: []CreateInvoiceLineItemRequest{
			{Amount: decimal.NewFromInt(99), Quantity: decimal.NewFromInt(2)},
			{Amount: decimal.NewFromInt(49), Quantity: decimal.NewFromInt(1)},
		},
	}

	req.ZeroOutAmounts()

	assert.True(t, req.Subtotal.IsZero(), "Subtotal must be zero")
	assert.True(t, req.Total.IsZero(), "Total must be zero")
	assert.True(t, req.AmountDue.IsZero(), "AmountDue must be zero")

	for i, li := range req.LineItems {
		assert.True(t, li.Amount.IsZero(), "line item %d Amount must be zero", i)
		// Quantity is deliberately preserved — it shows the pricing skeleton.
		assert.False(t, li.Quantity.IsZero(), "line item %d Quantity must be preserved", i)
	}
}

func TestCreateInvoiceRequest_ZeroOutAmounts_EmptyLineItems(t *testing.T) {
	req := CreateInvoiceRequest{
		Subtotal:  decimal.NewFromInt(50),
		Total:     decimal.NewFromInt(50),
		AmountDue: decimal.NewFromInt(50),
	}
	req.ZeroOutAmounts() // must not panic on nil/empty LineItems
	assert.True(t, req.Subtotal.IsZero())
	assert.True(t, req.Total.IsZero())
	assert.True(t, req.AmountDue.IsZero())
}

// =============================================================================
// The tax_summary block on an invoice response.
//
// inclusive_tax and exclusive_tax are not persisted columns; they only exist by
// summing the loaded TaxApplied rows by behavior. These pin the three response
// shapes: tax charged, customer exempt, and no tax configured.
// =============================================================================

func taxRow(behavior types.TaxBehavior, amount string) *TaxAppliedResponse {
	return &TaxAppliedResponse{TaxApplied: taxapplied.TaxApplied{
		TaxBehavior: behavior,
		TaxAmount:   decimal.RequireFromString(amount),
	}}
}

// reversalRow is what a voided invoice leaves behind: it records tax being un-filed, carries no
// amounts and no behavior, and is not a tax the invoice charges.
func reversalRow() *TaxAppliedResponse {
	return &TaxAppliedResponse{TaxApplied: taxapplied.TaxApplied{
		TaxTransactionType: types.TaxTransactionTypeReversal,
	}}
}

func TestBuildTaxSummary(t *testing.T) {
	tests := []struct {
		name          string
		taxes         []*TaxAppliedResponse
		reasonCode    *types.TaxExemptionReasonCode
		wantInclusive string
		wantExclusive string
		wantTotal     string
		wantReason    *types.TaxExemptionReasonCode
		wantLabel     string
		why           string
	}{
		{
			name: "mixed — summed by behavior, exemption nil",
			taxes: []*TaxAppliedResponse{
				taxRow(types.TaxBehaviorInclusive, "90.91"),
				taxRow(types.TaxBehaviorExclusive, "163.64"),
			},
			wantInclusive: "90.91", wantExclusive: "163.64", wantTotal: "254.55",
			why: "nil exemption is the signal that tax was actually charged",
		},
		{
			name: "exclusive only",
			taxes: []*TaxAppliedResponse{
				taxRow(types.TaxBehaviorExclusive, "10.00"),
			},
			wantInclusive: "0", wantExclusive: "10", wantTotal: "10",
		},
		{
			name: "inclusive only",
			taxes: []*TaxAppliedResponse{
				taxRow(types.TaxBehaviorInclusive, "9.09"),
			},
			wantInclusive: "9.09", wantExclusive: "0", wantTotal: "9.09",
		},
		{
			name: "several rows of the same behavior are summed, not overwritten",
			taxes: []*TaxAppliedResponse{
				taxRow(types.TaxBehaviorExclusive, "8.00"),
				taxRow(types.TaxBehaviorExclusive, "2.00"),
			},
			wantInclusive: "0", wantExclusive: "10", wantTotal: "10",
		},
		{
			name: "several rows on both sides",
			taxes: []*TaxAppliedResponse{
				taxRow(types.TaxBehaviorInclusive, "78.95"),
				taxRow(types.TaxBehaviorInclusive, "43.86"),
				taxRow(types.TaxBehaviorExclusive, "70.18"),
				taxRow(types.TaxBehaviorExclusive, "17.54"),
			},
			wantInclusive: "122.81", wantExclusive: "87.72", wantTotal: "210.53",
		},
		{
			name:          "no rows and no reason code",
			taxes:         nil,
			wantInclusive: "0", wantExclusive: "0", wantTotal: "0",
			why: "not a shape the service produces — an untaxed invoice always carries a reason code — but it must not panic",
		},
		{
			name:          "customer exempt",
			reasonCode:    lo.ToPtr(types.TaxExemptionReasonCustomerExempt),
			wantInclusive: "0", wantExclusive: "0", wantTotal: "0",
			wantReason: lo.ToPtr(types.TaxExemptionReasonCustomerExempt),
			wantLabel:  "Customer is tax exempt",
		},
		{
			name:          "no tax configured",
			reasonCode:    lo.ToPtr(types.TaxExemptionReasonNoTaxConfigured),
			wantInclusive: "0", wantExclusive: "0", wantTotal: "0",
			wantReason: lo.ToPtr(types.TaxExemptionReasonNoTaxConfigured),
			wantLabel:  "No tax configured",
			why:        "same zeroed shape as the exempt case, different reason — the two must never be confused",
		},
		{
			name:          "reverse charged in one jurisdiction and taxed in another",
			taxes:         []*TaxAppliedResponse{taxRow(types.TaxBehaviorExclusive, "27.00")},
			reasonCode:    lo.ToPtr(types.TaxExemptionReasonReverseCharge),
			wantInclusive: "0", wantExclusive: "27", wantTotal: "27",
			wantReason: lo.ToPtr(types.TaxExemptionReasonReverseCharge),
			wantLabel:  types.TaxExemptionReasonReverseCharge.DisplayLabel(),
			why:        "a reason does not mean nothing was charged, and zeroing the total would hide tax the customer owes",
		},
		{
			name: "a reversal row is not a tax the invoice charges",
			taxes: []*TaxAppliedResponse{
				taxRow(types.TaxBehaviorExclusive, "27.00"),
				reversalRow(),
			},
			wantInclusive: "0", wantExclusive: "27", wantTotal: "27",
			why: "it records tax being un-filed after a void, so counting it would report the invoice as untaxed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			summary := buildTaxSummary(tt.taxes, tt.reasonCode)
			require.NotNil(t, summary)

			assert.True(t, decimal.RequireFromString(tt.wantInclusive).Equal(summary.TotalInclusiveTax),
				"inclusive_tax: want %s, got %s. %s", tt.wantInclusive, summary.TotalInclusiveTax, tt.why)
			assert.True(t, decimal.RequireFromString(tt.wantExclusive).Equal(summary.TotalExclusiveTax),
				"exclusive_tax: want %s, got %s", tt.wantExclusive, summary.TotalExclusiveTax)
			assert.True(t, decimal.RequireFromString(tt.wantTotal).Equal(summary.TotalTax),
				"total_tax: want %s, got %s", tt.wantTotal, summary.TotalTax)

			if tt.wantReason == nil {
				assert.Nil(t, summary.Exemption, "%s", tt.why)
				return
			}
			require.NotNil(t, summary.Exemption)
			assert.Equal(t, *tt.wantReason, summary.Exemption.ReasonCode)
			assert.Equal(t, tt.wantLabel, summary.Exemption.Reason,
				"reason is derived via DisplayLabel(), never stored")
		})
	}
}

// A row with an unrecognised behavior contributes to neither side rather than being counted
// as one of them — total_tax must never claim tax the response cannot attribute.
func TestBuildTaxSummary_UnknownBehaviorIsNotCounted(t *testing.T) {
	summary := buildTaxSummary([]*TaxAppliedResponse{
		taxRow(types.TaxBehaviorExclusive, "10.00"),
		taxRow(types.TaxBehavior("something_else"), "999.00"),
	}, nil)

	assert.True(t, decimal.NewFromInt(10).Equal(summary.TotalTax),
		"only the attributable row counts, got %s", summary.TotalTax)
}

// WithTaxes is what actually wires the summary onto a response: it must derive the summary
// from the rows plus the reason code already on the invoice, not leave it nil.
func TestInvoiceResponse_WithTaxes(t *testing.T) {
	t.Run("tax charged", func(t *testing.T) {
		r := &InvoiceResponse{}
		r.WithTaxes([]*TaxAppliedResponse{taxRow(types.TaxBehaviorExclusive, "10.00")})

		require.NotNil(t, r.TaxSummary)
		assert.Len(t, r.Taxes, 1)
		assert.True(t, decimal.NewFromInt(10).Equal(r.TaxSummary.TotalTax))
		assert.Nil(t, r.TaxSummary.Exemption)
	})

	t.Run("reason code already on the invoice is carried into the summary", func(t *testing.T) {
		r := &InvoiceResponse{}
		r.TaxExemptionReasonCode = lo.ToPtr(types.TaxExemptionReasonCustomerExempt)
		r.WithTaxes([]*TaxAppliedResponse{taxRow(types.TaxBehaviorExclusive, "0")})

		require.NotNil(t, r.TaxSummary)
		require.NotNil(t, r.TaxSummary.Exemption)
		assert.Equal(t, types.TaxExemptionReasonCustomerExempt, r.TaxSummary.Exemption.ReasonCode)
		assert.Len(t, r.Taxes, 1, "the $0 audit row is still surfaced")
	})

	t.Run("no taxes at all", func(t *testing.T) {
		r := &InvoiceResponse{}
		r.TaxExemptionReasonCode = lo.ToPtr(types.TaxExemptionReasonNoTaxConfigured)
		r.WithTaxes(nil)

		require.NotNil(t, r.TaxSummary)
		require.NotNil(t, r.TaxSummary.Exemption)
		assert.Equal(t, types.TaxExemptionReasonNoTaxConfigured, r.TaxSummary.Exemption.ReasonCode)
		assert.Empty(t, r.Taxes)
	})
}

// reason is derived from the stored code, never stored itself, so every code must
// produce a human-readable label.
func TestTaxExemptionReasonCode_DisplayLabel(t *testing.T) {
	tests := []struct {
		code types.TaxExemptionReasonCode
		want string
	}{
		{types.TaxExemptionReasonCustomerExempt, "Customer is tax exempt"},
		{types.TaxExemptionReasonNoTaxConfigured, "No tax configured"},
	}

	for _, tt := range tests {
		t.Run(string(tt.code), func(t *testing.T) {
			assert.Equal(t, tt.want, tt.code.DisplayLabel())
		})
	}

	assert.Equal(t, "future_code", types.TaxExemptionReasonCode("future_code").DisplayLabel(),
		"an unmapped code falls back to itself rather than rendering as empty")
}

// A converted invoice's API response exposes fx_conversion on the invoice and on each line (the line
// carries only charge_currency and source); a non-converted invoice omits both.
func TestInvoiceResponse_ExposesFxConversionAndLineOriginals(t *testing.T) {
	converted := &invoice.Invoice{
		ID:       "inv_fx",
		Currency: "inr",
		FxConversion: &types.FxConversion{
			ChargeCurrency: "usd", BillingCurrency: "inr",
			Rate: decimal.NewFromInt(83), Scope: "tenant",
		},
		LineItems: []*invoice.InvoiceLineItem{{
			ID: "il_fx", Currency: "inr", Amount: decimal.NewFromInt(8300),
			FxConversion: &types.FxConversion{
				ChargeCurrency: "usd",
				Source:         types.FxConversionSource{Subtotal: decimal.NewFromInt(100), Net: decimal.NewFromInt(100)},
			},
		}},
	}
	raw, err := json.Marshal(NewInvoiceResponse(converted))
	require.NoError(t, err)
	var got struct {
		FxConversion map[string]any `json:"fx_conversion"`
		LineItems    []struct {
			FxConversion map[string]any `json:"fx_conversion"`
		} `json:"line_items"`
	}
	require.NoError(t, json.Unmarshal(raw, &got))
	assert.Equal(t, "83", got.FxConversion["rate"])
	line := got.LineItems[0].FxConversion
	assert.Equal(t, "usd", line["charge_currency"])
	assert.Equal(t, "100", line["source"].(map[string]any)["subtotal"])
	assert.NotContains(t, line, "rate", "the rate lives on the invoice only")

	// Non-converted invoice omits them.
	plain := &invoice.Invoice{
		ID: "inv_plain", Currency: "usd",
		LineItems: []*invoice.InvoiceLineItem{{ID: "il_plain", Currency: "usd", Amount: decimal.NewFromInt(100)}},
	}
	rawp, err := json.Marshal(NewInvoiceResponse(plain))
	require.NoError(t, err)
	sp := string(rawp)
	assert.NotContains(t, sp, `"fx_conversion"`)
}

func TestInvoiceResponse_RoundOff(t *testing.T) {
	custom := func(rate string) *types.CustomCurrency {
		return &types.CustomCurrency{Code: "fpc", Rate: decimal.RequireFromString(rate)}
	}
	tests := []struct {
		name       string
		currency   string
		amount     string
		difference string // stored: exact amount minus billed
		custom     *types.CustomCurrency
		source     string // the line's amount in the custom currency
		want       string // empty when round_off is left out
	}{
		{name: "100,000 a year, first month", currency: "usd", amount: "8333.33", difference: "0.003333333333333"},
		{name: "third month bills the cent", currency: "usd", amount: "8333.34", difference: "-0.006666666666667", want: "0.01"},
		{name: "200 over three, rounded up", currency: "usd", amount: "66.67", difference: "-0.003333333333333"},
		{name: "third takes the cent off", currency: "usd", amount: "66.66", difference: "0.006666666666667", want: "-0.01"},
		{name: "3 at 33.333", currency: "usd", amount: "100", difference: "-0.001"},
		{name: "3 at 33.333, tenth month", currency: "usd", amount: "99.99", difference: "0.009", want: "-0.01"},
		{name: "three months on one line, their cent included", currency: "usd", amount: "25000", difference: "0"},
		{name: "two months on one line, a cent short of twice the price", currency: "usd", amount: "16666.66", difference: "0.006666666666666", want: "-0.01"},
		{name: "yen", currency: "jpy", amount: "8334", difference: "-0.666666666666667", want: "1"},
		{name: "after a credit of 1,000", currency: "usd", amount: "7333.34", difference: "-0.006666666666667", want: "0.01"},
		{name: "trial start", currency: "usd", amount: "0", difference: "0"},
		{name: "usage", currency: "usd", amount: "3.955", difference: "0"},
		{name: "custom currency at 5", currency: "usd", amount: "41666.70", difference: "-0.006666666666667", custom: custom("5"), source: "8333.34", want: "0.05"},
		{name: "custom currency at 0.1, less than a cent", currency: "usd", amount: "833.33", difference: "-0.006666666666667", custom: custom("0.1"), source: "8333.34"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			line := &invoice.InvoiceLineItem{
				Currency: tt.currency, Amount: decimal.RequireFromString(tt.amount), RoundingDifference: decimal.RequireFromString(tt.difference),
				LineItemDiscount: decimal.NewFromInt(5),
			}
			if tt.custom != nil {
				line.CustomCurrency = &types.CustomCurrencyLineItem{Amount: decimal.RequireFromString(tt.source)}
			}

			raw, err := json.Marshal(NewInvoiceResponse(&invoice.Invoice{CustomCurrency: tt.custom, LineItems: []*invoice.InvoiceLineItem{line}}))
			require.NoError(t, err)
			var got struct {
				LineItems []map[string]any `json:"line_items"`
			}
			require.NoError(t, json.Unmarshal(raw, &got))

			assert.NotContains(t, got.LineItems[0], "rounding_difference")
			if tt.want == "" {
				assert.NotContains(t, got.LineItems[0], "round_off")
				return
			}
			assert.Equal(t, tt.want, got.LineItems[0]["round_off"])
		})
	}
}

func TestCreateInvoiceRequest_ValidateIssueDate(t *testing.T) {
	tests := []struct {
		name      string
		issueDate *time.Time
		wantErr   bool
	}{
		{name: "unset", issueDate: nil},
		{name: "past", issueDate: lo.ToPtr(time.Now().AddDate(0, 0, -10))},
		{name: "future", issueDate: lo.ToPtr(time.Now().AddDate(0, 0, 1)), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := CreateInvoiceRequest{
				CustomerID:  "cust_1",
				InvoiceType: types.InvoiceTypeOneOff,
				Currency:    "usd",
				AmountDue:   decimal.NewFromInt(10),
				Subtotal:    decimal.NewFromInt(10),
				Total:       decimal.NewFromInt(10),
				IssueDate:   tt.issueDate,
				LineItems:   []CreateInvoiceLineItemRequest{{Amount: decimal.NewFromInt(10), Quantity: decimal.NewFromInt(1)}},
			}
			err := req.Validate()
			if tt.wantErr {
				require.ErrorContains(t, err, "issue_date cannot be in the future")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestCreateInvoiceRequest_ValidateBillingReason(t *testing.T) {
	start := time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)
	end := time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name        string
		invoiceType types.InvoiceType
		reason      types.InvoiceBillingReason
		wantErr     bool
	}{
		{name: "subscription without reason", invoiceType: types.InvoiceTypeSubscription, wantErr: true},
		{name: "subscription create", invoiceType: types.InvoiceTypeSubscription, reason: types.InvoiceBillingReasonSubscriptionCreate},
		{name: "subscription cycle", invoiceType: types.InvoiceTypeSubscription, reason: types.InvoiceBillingReasonSubscriptionCycle},
		{name: "one-off without reason", invoiceType: types.InvoiceTypeOneOff},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := CreateInvoiceRequest{
				CustomerID:    "cust_1",
				InvoiceType:   tt.invoiceType,
				BillingReason: tt.reason,
				Currency:      "usd",
			}
			if tt.invoiceType == types.InvoiceTypeSubscription {
				req.SubscriptionID = lo.ToPtr("subs_1")
				req.BillingPeriod = lo.ToPtr(string(types.BILLING_PERIOD_QUARTER))
				req.PeriodStart = &start
				req.PeriodEnd = &end
			}
			err := req.Validate()
			if tt.wantErr {
				require.ErrorContains(t, err, "billing_reason is required for subscription invoice")
				return
			}
			require.NoError(t, err)
		})
	}
}
