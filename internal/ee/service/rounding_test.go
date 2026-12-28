package service

import (
	"testing"

	"github.com/flexprice/flexprice/internal/domain/coupon"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
)

// TestDiscountRounding_PercentageDiscounts tests that percentage discounts
// are rounded at source before being aggregated
func TestDiscountRounding_PercentageDiscounts(t *testing.T) {
	tests := []struct {
		name             string
		originalPrice    string
		percentageOff    string
		currency         string
		expectedDiscount string
		expectedFinal    string
		description      string
	}{
		{
			name:             "Rounding_33.333Percent_USD",
			originalPrice:    "10.00",
			percentageOff:    "33.333",
			currency:         "usd",
			expectedDiscount: "3.33", // 10.00 * 0.33333 = 3.3333 -> 3.33
			expectedFinal:    "6.67",
			description:      "33.333% off $10.00 rounds to $3.33 discount",
		},
		{
			name:             "JPY_WithRounding",
			originalPrice:    "1000",
			percentageOff:    "33.333",
			currency:         "jpy",
			expectedDiscount: "333", // 1000 * 0.33333 = 333.33 -> 333
			expectedFinal:    "667",
			description:      "33.333% off ¥1000 rounds to ¥333",
		},
		{
			name:             "SubCent_Result",
			originalPrice:    "1.00",
			percentageOff:    "0.1",
			currency:         "usd",
			expectedDiscount: "0.00", // 1.00 * 0.001 = 0.001 -> 0.00
			expectedFinal:    "1.00",
			description:      "Sub-cent discount rounds to zero",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			originalPrice := decimal.RequireFromString(tt.originalPrice)
			percentageOff := decimal.RequireFromString(tt.percentageOff)
			expectedDiscount := decimal.RequireFromString(tt.expectedDiscount)
			expectedFinal := decimal.RequireFromString(tt.expectedFinal)

			// Create coupon with percentage discount
			coupon := &coupon.Coupon{
				Type:          types.CouponTypePercentage,
				PercentageOff: &percentageOff,
			}

			// Apply discount with currency (our new implementation)
			result := coupon.ApplyDiscount(originalPrice, tt.currency)

			assert.True(t, result.Discount.Equal(expectedDiscount),
				"%s: expected discount %s, got %s",
				tt.description, expectedDiscount.String(), result.Discount.String())

			assert.True(t, result.FinalPrice.Equal(expectedFinal),
				"%s: expected final price %s, got %s",
				tt.description, expectedFinal.String(), result.FinalPrice.String())

			// Verify the discount is properly rounded for the currency
			precision := types.GetCurrencyPrecision(tt.currency)
			assert.Equal(t, result.Discount.Round(precision), result.Discount,
				"Discount should already be rounded to currency precision")
		})
	}
}

// TestDiscountRounding_FixedDiscounts tests that fixed amount discounts
// are handled correctly (they should already be in correct currency precision)
func TestDiscountRounding_FixedDiscounts(t *testing.T) {
	tests := []struct {
		name             string
		originalPrice    string
		amountOff        string
		currency         string
		expectedDiscount string
		expectedFinal    string
		description      string
	}{
		{
			name:             "Simple_Fixed_USD",
			originalPrice:    "100.00",
			amountOff:        "10.00",
			currency:         "usd",
			expectedDiscount: "10.00",
			expectedFinal:    "90.00",
			description:      "$10 off $100 = $90 final",
		},
		{
			name:             "Fixed_Exceeds_Price",
			originalPrice:    "10.00",
			amountOff:        "15.00",
			currency:         "usd",
			expectedDiscount: "10.00", // Clamped to original price
			expectedFinal:    "0.00",
			description:      "$15 discount on $10 item clamps to $10",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			originalPrice := decimal.RequireFromString(tt.originalPrice)
			amountOff := decimal.RequireFromString(tt.amountOff)
			expectedDiscount := decimal.RequireFromString(tt.expectedDiscount)
			expectedFinal := decimal.RequireFromString(tt.expectedFinal)

			// Create coupon with fixed discount
			coupon := &coupon.Coupon{
				Type:      types.CouponTypeFixed,
				AmountOff: &amountOff,
			}

			// Apply discount with currency
			result := coupon.ApplyDiscount(originalPrice, tt.currency)

			assert.True(t, result.Discount.Equal(expectedDiscount),
				"%s: expected discount %s, got %s",
				tt.description, expectedDiscount.String(), result.Discount.String())

			assert.True(t, result.FinalPrice.Equal(expectedFinal),
				"%s: expected final price %s, got %s",
				tt.description, expectedFinal.String(), result.FinalPrice.String())

			// Verify final price is not negative
			assert.True(t, result.FinalPrice.GreaterThanOrEqual(decimal.Zero),
				"Final price should never be negative")
		})
	}
}

// TestDiscountRounding_MultiCurrency tests discounts across different currencies
func TestDiscountRounding_MultiCurrency(t *testing.T) {
	tests := []struct {
		name             string
		originalPrice    string
		percentageOff    string
		currency         string
		expectedDiscount string
		description      string
	}{
		{
			name:             "USD_2_Decimals",
			originalPrice:    "99.999",
			percentageOff:    "10",
			currency:         "usd",
			expectedDiscount: "10.00", // 99.999 * 0.10 = 9.9999 -> 10.00
			description:      "USD rounds to 2 decimals",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			originalPrice := decimal.RequireFromString(tt.originalPrice)
			percentageOff := decimal.RequireFromString(tt.percentageOff)
			expectedDiscount := decimal.RequireFromString(tt.expectedDiscount)

			coupon := &coupon.Coupon{
				Type:          types.CouponTypePercentage,
				PercentageOff: &percentageOff,
			}

			result := coupon.ApplyDiscount(originalPrice, tt.currency)

			assert.True(t, result.Discount.Equal(expectedDiscount),
				"%s: expected discount %s, got %s",
				tt.description, expectedDiscount.String(), result.Discount.String())

			// Verify currency precision
			precision := types.GetCurrencyPrecision(tt.currency)
			roundedDiscount := result.Discount.Round(precision)
			assert.True(t, roundedDiscount.Equal(result.Discount),
				"Discount should be rounded to currency precision")
		})
	}
}
