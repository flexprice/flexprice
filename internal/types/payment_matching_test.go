package types

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBankTransactionEnumsValidate(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		wantErr bool
	}{
		{"known classification", MatchClassificationExactMatch.Validate(), false},
		{"suggestion failed", MatchClassificationSuggestionFailed.Validate(), false},
		{"no classification yet", MatchClassification("").Validate(), false},
		{"unknown classification", MatchClassification("MAYBE").Validate(), true},
		{"uppercase classification", MatchClassification("EXACT_MATCH").Validate(), true},
		{"uppercase status", BankTransactionStatus("PENDING").Validate(), true},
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
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.wantErr, tt.err != nil, "err: %v", tt.err)
		})
	}
}

func TestMatchClassificationIsInvoiceRematchable(t *testing.T) {
	tests := []struct {
		classification MatchClassification
		want           bool
	}{
		{MatchClassificationExactMatch, true},
		{MatchClassificationPartialPayment, true},
		{MatchClassificationMultipleInvoices, true},
		{MatchClassificationOverpayment, true},
		{MatchClassificationLikelyMatch, true},
		{MatchClassificationAmbiguousMatch, true},
		{MatchClassificationNoMatchingInvoice, true},
		{MatchClassificationDoublePayment, true},
		{MatchClassificationCurrencyMismatch, true},
		{MatchClassificationUnknownCustomer, false},
		{MatchClassificationCustomerUnclear, false},
		{MatchClassificationNotCustomerPayment, false},
		{MatchClassificationSuggestionFailed, false},
		{MatchClassification(""), false},
	}
	for _, tt := range tests {
		t.Run(string(tt.classification), func(t *testing.T) {
			require.Equal(t, tt.want, tt.classification.IsInvoiceRematchable())
		})
	}
}
