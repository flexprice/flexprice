package banktransaction

import (
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestSearchAmount(t *testing.T) {
	tests := []struct {
		search string
		amount string
		want   bool
	}{
		{"50685", "50685.60", true},
		{"50685", "50685", true},
		{"50685", "50685.99", true},
		{"50685", "50686", false},
		{"50685", "50684.99", false},
		{"50685.60", "50685.60", true},
		{"50685.6", "50685.60", true},
		{"50685.61", "50685.60", false},
		{"50685.00", "50685.60", false},
		{"₹50,685", "50685.60", true},
		{"50,685", "50685.60", true},
		{"INR 50685", "50685.60", true},
		{"50685 inr", "50685.60", true},
		{"50,00,000", "5000000.00", true},
		{"₹ 50,00,000.00", "5000000", true},
	}
	for _, tt := range tests {
		t.Run(tt.search+" vs "+tt.amount, func(t *testing.T) {
			got, ok := ParseSearchAmount(tt.search)
			require.True(t, ok)
			require.Equal(t, tt.want, got.Matches(decimal.RequireFromString(tt.amount)))
		})
	}

	for _, search := range []string{"", "hooli", "MOCK-ND-45", "₹", "INV001", "001 XYZ", "1e-2", "1E3", "-500"} {
		_, ok := ParseSearchAmount(search)
		require.False(t, ok, search)
	}
}

// Each new enum accepts its constants and refuses anything else; required ones also refuse empty.
