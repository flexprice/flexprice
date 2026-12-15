package banktransaction

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

// Each transition sets its fields together on a copy and clears what the previous state left.
func TestBankTransactionTransitions(t *testing.T) {
	at := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	split := &types.BankTransactionSplit{}

	pending := &BankTransaction{ReconciliationStatus: types.BankTransactionStatusPending}
	line := NewBuilder(pending).Classify(types.MatchClassificationExactMatch, lo.ToPtr("cust_1"), split, at).Build()
	require.Equal(t, types.MatchClassificationExactMatch, line.Classification)
	require.Equal(t, at, lo.FromPtr(line.ClassifiedAt))
	require.Equal(t, "cust_1", lo.FromPtr(line.CustomerID))
	require.Same(t, split, line.Split)
	require.Equal(t, types.BankTransactionStatusPending, line.ReconciliationStatus, "classifying does not confirm")

	line = NewBuilder(pending).Confirm("cust_1", split, "user_1", at).Build()
	require.Equal(t, types.BankTransactionStatusPending, pending.ReconciliationStatus, "the original is not changed")
	require.Equal(t, types.BankTransactionStatusConfirmed, line.ReconciliationStatus)
	require.Equal(t, "cust_1", lo.FromPtr(line.CustomerID))
	require.Same(t, split, line.Split)
	require.Equal(t, "user_1", line.ConfirmedBy)
	require.Equal(t, at, lo.FromPtr(line.ConfirmedAt))

	line = NewBuilder(pending).Ignore("payout", at).Build()
	require.Equal(t, types.BankTransactionStatusIgnored, line.ReconciliationStatus)
	require.Equal(t, "payout", line.ReconciliationReason)

	line = NewBuilder(line).Reopen("is a customer payment", at.Add(time.Hour)).Build()
	require.Equal(t, types.BankTransactionStatusPending, line.ReconciliationStatus)
	require.Equal(t, "is a customer payment", line.ReconciliationReason)
	require.Equal(t, at.Add(time.Hour), line.UpdatedAt)

	line = NewBuilder(line).Confirm("", split, "", at).Build()
	require.Nil(t, line.CustomerID, "an unapplied line with no customer stores none")
	require.Empty(t, line.ConfirmedBy)
}
