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
	line := NewBuilder(pending).Confirm("cust_1", split, "user_1", at).Build()
	require.Equal(t, types.BankTransactionStatusPending, pending.ReconciliationStatus, "the original is not changed")
	require.Equal(t, types.BankTransactionStatusConfirmed, line.ReconciliationStatus)
	require.Equal(t, "cust_1", lo.FromPtr(line.CustomerID))
	require.Same(t, split, line.Split)
	require.Equal(t, "user_1", lo.FromPtr(line.ConfirmedBy))
	require.Equal(t, at, lo.FromPtr(line.ConfirmedAt))

	line = NewBuilder(line).Reopen("wrong customer", at.Add(time.Hour)).Build()
	require.Equal(t, types.BankTransactionStatusPending, line.ReconciliationStatus)
	require.Nil(t, line.ConfirmedBy)
	require.Nil(t, line.ConfirmedAt)
	require.Equal(t, "wrong customer", lo.FromPtr(line.ReconciliationReason))
	require.Equal(t, at.Add(time.Hour), line.UpdatedAt)

	line = NewBuilder(line).MarkDuplicate("btxn_other", at).Build()
	require.Equal(t, types.BankTransactionStatusDuplicate, line.ReconciliationStatus)
	require.Equal(t, "btxn_other", lo.FromPtr(line.DuplicateOfID))
	line = NewBuilder(line).Reopen("not a duplicate", at).Build()
	require.Nil(t, line.DuplicateOfID)

	line = NewBuilder(line).Ignore("payout", at).Build()
	require.Equal(t, types.BankTransactionStatusIgnored, line.ReconciliationStatus)
	require.Equal(t, "payout", lo.FromPtr(line.ReconciliationReason))

	line = NewBuilder(line).Confirm("", split, "", at).Build()
	require.Nil(t, line.CustomerID, "a write-off with no customer stores none")
	require.Nil(t, line.ConfirmedBy)
}
