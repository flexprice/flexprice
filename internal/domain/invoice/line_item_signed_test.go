package invoice

import (
	"testing"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestSignedQuantityOnlyForUsageLines(t *testing.T) {
	usage, fixed := string(types.PRICE_TYPE_USAGE), string(types.PRICE_TYPE_FIXED)
	li := &InvoiceLineItem{PriceType: &usage, Quantity: decimal.NewFromInt(-30), Amount: decimal.NewFromInt(-30)}
	require.NoError(t, li.Validate())
	li.PriceType = &fixed
	require.Error(t, li.Validate())
}

func TestRoundOff(t *testing.T) {
	dec := decimal.RequireFromString
	converted := &InvoiceLineItem{
		Amount: dec("691667.22"), Currency: "inr", RoundingDifference: lo.ToPtr(dec("-0.006666666666667")),
		FxConversion: &types.FxConversion{ChargeCurrency: "usd", Source: types.FxConversionSource{Subtotal: dec("8333.34")}},
	}
	tests := []struct {
		name string
		line *InvoiceLineItem
		want *decimal.Decimal
	}{
		{"a cent added", &InvoiceLineItem{Amount: dec("8333.34"), Currency: "usd", RoundingDifference: lo.ToPtr(dec("-0.006666666666667"))}, lo.ToPtr(dec("0.01"))},
		{"a cent taken off", &InvoiceLineItem{Amount: dec("66.66"), Currency: "usd", RoundingDifference: lo.ToPtr(dec("0.006666666666667"))}, lo.ToPtr(dec("-0.01"))},
		{"rounding still owed", &InvoiceLineItem{Amount: dec("8333.33"), Currency: "usd", RoundingDifference: lo.ToPtr(dec("0.003333333333333"))}, nil},
		{"a usage line", &InvoiceLineItem{Amount: dec("33.33"), Currency: "usd"}, nil},
		{"billed in another currency", converted, lo.ToPtr(dec("0.83"))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := (&Invoice{FxConversion: &types.FxConversion{Rate: dec("83")}}).RoundOff(tt.line)
			require.Equal(t, tt.want == nil, got == nil)
			require.True(t, lo.FromPtr(tt.want).Equal(lo.FromPtr(got)), "got %s", got)
		})
	}
}
