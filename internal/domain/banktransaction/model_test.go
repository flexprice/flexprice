package banktransaction

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/banktransaction/split"

	"github.com/flexprice/flexprice/internal/domain/suggestion"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// Each transition sets its fields together on a copy and clears what the previous state left.
func TestBankTransactionTransitions(t *testing.T) {
	at := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	placed := &split.Split{}

	pending := &BankTransaction{ReconciliationStatus: types.BankTransactionStatusPending}
	customer := &suggestion.Suggestion{Type: types.SuggestionTypeCustomer}
	invoice := &suggestion.Suggestion{Type: types.SuggestionTypeInvoice}
	line := NewBuilder(pending).Classify(types.MatchClassificationExactMatch, at, customer, invoice).Build()
	require.Equal(t, types.MatchClassificationExactMatch, line.Classification)
	require.Equal(t, at, lo.FromPtr(line.ClassifiedAt))
	require.Equal(t, suggestion.Suggestions{customer, invoice}, line.Suggestions)
	require.Nil(t, line.CustomerID, "a suggestion is not the person's choice")
	require.Nil(t, line.Split)
	require.Equal(t, types.BankTransactionStatusPending, line.ReconciliationStatus, "classifying does not confirm")

	// A later run replaces each suggestion of its type and keeps the others; the earlier line is not changed.
	newer := &suggestion.Suggestion{Type: types.SuggestionTypeCustomer, Customer: &suggestion.CustomerSuggestion{}}
	again := NewBuilder(line).Classify(types.MatchClassificationCustomerUnclear, at, newer).Build()
	require.Equal(t, suggestion.Suggestions{newer, invoice}, again.Suggestions)
	require.Equal(t, suggestion.Suggestions{customer, invoice}, line.Suggestions)

	line = NewBuilder(pending).Confirm("cust_1", placed, "user_1", at).Build()
	require.Equal(t, types.BankTransactionStatusPending, pending.ReconciliationStatus, "the original is not changed")
	require.Equal(t, types.BankTransactionStatusConfirmed, line.ReconciliationStatus)
	require.Equal(t, "cust_1", lo.FromPtr(line.CustomerID))
	require.Same(t, placed, line.Split)
	require.Equal(t, "user_1", line.ConfirmedBy)
	require.Equal(t, at, lo.FromPtr(line.ConfirmedAt))

	line = NewBuilder(pending).Ignore("payout", at).Build()
	require.Equal(t, types.BankTransactionStatusIgnored, line.ReconciliationStatus)
	require.Equal(t, "payout", line.ReconciliationReason)

	line = NewBuilder(line).Reopen("is a customer payment", at.Add(time.Hour)).Build()
	require.Equal(t, types.BankTransactionStatusPending, line.ReconciliationStatus)
	require.Equal(t, "is a customer payment", line.ReconciliationReason)
	require.Equal(t, at.Add(time.Hour), line.UpdatedAt)

	line = NewBuilder(line).Confirm("", placed, "", at).Build()
	require.Nil(t, line.CustomerID, "an unapplied line with no customer stores none")
	require.Empty(t, line.ConfirmedBy)
}
