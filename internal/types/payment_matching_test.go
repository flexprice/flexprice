package types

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
func TestBankTransactionEnumsValidate(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		wantErr bool
	}{
		{"known classification", MatchClassificationExactMatch.Validate(), false},
		{"no classification yet", MatchClassification("").Validate(), false},
		{"unknown classification", MatchClassification("MAYBE").Validate(), true},
		{"known alias entity type", AliasEntityTypeCustomer.Validate(), false},
		{"empty alias entity type", AliasEntityType("").Validate(), true},
		{"unknown alias entity type", AliasEntityType("invoice").Validate(), true},
		{"known alias source", AliasSourceBankTransaction.Validate(), false},
		{"no alias source", AliasSource("").Validate(), true},
		{"unknown alias source", AliasSource("CSV").Validate(), true},
		{"known line source", BankTransactionSourceStatementUpload.Validate(), false},
		{"empty line source", BankTransactionSource("").Validate(), true},
		{"unknown line source", BankTransactionSource("api").Validate(), true},
		{"known view", PaymentViewMatched.Validate(), false},
		{"no view means all", PaymentView("").Validate(), false},
		{"unknown view", PaymentView("archived").Validate(), true},
		{"known include", TransactionListIncludeSummary.Validate(), false},
		{"no include", TransactionListInclude("").Validate(), false},
		{"unknown include", TransactionListInclude("totals").Validate(), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.wantErr, tt.err != nil, "err: %v", tt.err)
		})
	}
}
