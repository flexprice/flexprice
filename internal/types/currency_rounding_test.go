package types

import (
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
)

// TestCurrencyRounding_AllPrecisions tests rounding for all configured currencies
func TestCurrencyRounding_AllPrecisions(t *testing.T) {
	tests := []struct {
		name        string
		amount      string
		currency    string
		expected    string
		precision   int32
		description string
	}{
		// 2-decimal currencies (most common)
		{
			name:        "USD_Standard",
			amount:      "10.275",
			currency:    "usd",
			expected:    "10.28",
			precision:   2,
			description: "USD rounds to 2 decimals",
		},

		// 0-decimal currencies
		{
			name:        "JPY_NoDecimals",
			amount:      "1000.5",
			currency:    "jpy",
			expected:    "1001",
			precision:   0,
			description: "JPY rounds to 0 decimals (no fractional yen)",
		},
		{
			name:        "KRW_NoDecimals",
			amount:      "1000.5",
			currency:    "krw",
			expected:    "1001",
			precision:   0,
			description: "KRW rounds to 0 decimals (no fractional won)",
		},
		{
			name:        "VND_NoDecimals",
			amount:      "1000.5",
			currency:    "vnd",
			expected:    "1001",
			precision:   0,
			description: "VND rounds to 0 decimals (no fractional dong)",
		},
		{
			name:        "CLP_NoDecimals",
			amount:      "1000.5",
			currency:    "clp",
			expected:    "1001",
			precision:   0,
			description: "CLP rounds to 0 decimals (no fractional peso)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			amount := decimal.RequireFromString(tt.amount)
			expected := decimal.RequireFromString(tt.expected)

			// Test RoundToCurrencyPrecision function
			rounded := RoundToCurrencyPrecision(amount, tt.currency)

			assert.True(t, rounded.Equal(expected),
				"%s: expected %s, got %s",
				tt.description, expected.String(), rounded.String())

			// Verify precision matches config
			actualPrecision := GetCurrencyPrecision(tt.currency)
			assert.Equal(t, tt.precision, actualPrecision,
				"%s: currency precision should be %d", tt.currency, tt.precision)

			// Verify rounded value respects precision
			assert.Equal(t, rounded.Round(actualPrecision), rounded,
				"Rounded value should already be at currency precision")
		})
	}
}

// TestCurrencyRounding_EdgeCases tests edge cases for currency rounding
func TestCurrencyRounding_EdgeCases(t *testing.T) {
	t.Run("SubCent_USD", func(t *testing.T) {
		tests := []struct {
			amount   string
			expected string
		}{
			{"0.001", "0.00"},
			{"0.004", "0.00"},
			{"0.005", "0.01"}, // Round half up
			{"0.009", "0.01"},
			{"0.014", "0.01"},
			{"0.015", "0.02"},
		}

		for _, tt := range tests {
			amount := decimal.RequireFromString(tt.amount)
			expected := decimal.RequireFromString(tt.expected)
			rounded := RoundToCurrencyPrecision(amount, "usd")

			assert.True(t, rounded.Equal(expected),
				"USD %s should round to %s, got %s",
				tt.amount, tt.expected, rounded.String())
		}
	})

	t.Run("Negative_Amounts", func(t *testing.T) {
		tests := []struct {
			amount   string
			currency string
			expected string
		}{
			{"-10.125", "usd", "-10.13"},
			{"-10.124", "usd", "-10.12"},
			{"-100.5", "jpy", "-101"},
			{"-100.4", "jpy", "-100"},
		}

		for _, tt := range tests {
			amount := decimal.RequireFromString(tt.amount)
			expected := decimal.RequireFromString(tt.expected)
			rounded := RoundToCurrencyPrecision(amount, tt.currency)

			assert.True(t, rounded.Equal(expected),
				"%s %s should round to %s, got %s",
				tt.currency, tt.amount, tt.expected, rounded.String())
		}
	})

}

// TestCurrencyRounding_PrecisionConfig tests the currency configuration
func TestCurrencyRounding_PrecisionConfig(t *testing.T) {
	t.Run("Verify_All_Configured_Currencies", func(t *testing.T) {
		var custom CustomCurrencyConfig
		for currency, cfg := range CURRENCY_CONFIG {
			assert.Equal(t, cfg.Precision, GetCurrencyPrecision(currency), currency)
			assert.Equal(t, cfg.Symbol, GetCurrencySymbol(currency), currency)
			assert.NoError(t, custom.EnforceCurrency(currency), currency)
		}
	})

	t.Run("Unknown_Currency_Uses_Default", func(t *testing.T) {
		unknownCurrency := "xxx"
		precision := GetCurrencyPrecision(unknownCurrency)

		assert.Equal(t, int32(DEFAULT_PRECISION), precision,
			"Unknown currency should use default precision %d", DEFAULT_PRECISION)
	})
}

func TestGatewayAmountMatches(t *testing.T) {
	tests := []struct {
		name             string
		smallestUnit     int64
		currency         string
		expected         string
		expectedCurrency string
		want             bool
	}{
		{name: "exact sar", smallestUnit: 100, currency: "SAR", expected: "1", expectedCurrency: "SAR", want: true},
		{name: "case-insensitive currency", smallestUnit: 1000000, currency: "INR", expected: "10000", expectedCurrency: "inr", want: true},
		{name: "sub-unit expected rounded up", smallestUnit: 1028, currency: "USD", expected: "10.275", expectedCurrency: "USD", want: true},
		{name: "sub-unit expected truncated", smallestUnit: 1027, currency: "INR", expected: "10.275", expectedCurrency: "INR", want: true},
		{name: "one unit short", smallestUnit: 999, currency: "INR", expected: "10", expectedCurrency: "INR", want: false},
		{name: "zero-decimal currency", smallestUnit: 1000, currency: "JPY", expected: "1000", expectedCurrency: "JPY", want: true},
		{name: "three-decimal currency", smallestUnit: 1500, currency: "KWD", expected: "1.5", expectedCurrency: "KWD", want: true},
		{name: "over charge", smallestUnit: 1000001, currency: "INR", expected: "10000", expectedCurrency: "INR", want: false},
		{name: "currency mismatch", smallestUnit: 100, currency: "USD", expected: "1", expectedCurrency: "SAR", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := GatewayAmountMatches(tt.smallestUnit, tt.currency, decimal.RequireFromString(tt.expected), tt.expectedCurrency)
			assert.Equal(t, tt.want, got)
		})
	}
}
