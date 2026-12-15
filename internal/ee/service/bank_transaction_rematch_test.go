package service

import (
	"context"
	"testing"

	bankline "github.com/flexprice/flexprice/internal/domain/banktransaction"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/models"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// rematchTemporal records the signal-with-starts it is asked for; any other call panics.
type rematchTemporal struct {
	temporalservice.TemporalService
	ids     []string
	signals []any
}

func (t *rematchTemporal) SignalWithStartWorkflow(_ context.Context, signalName string, signalArg any, options models.StartWorkflowOptions, workflow types.TemporalWorkflowType, _ ...any) (models.WorkflowRun, error) {
	if signalName != models.BankTransactionRematchSignal || workflow != types.TemporalBankTransactionRematchWorkflow {
		panic("unexpected signal " + signalName)
	}
	t.ids, t.signals = append(t.ids, options.ID), append(t.signals, signalArg)
	return nil, nil
}

// A finalized or voided invoice signals its environment's rematch run only when the environment has a pending bank
// line; an environment with none, or without Temporal, starts nothing.
func TestSignalBankTransactionRematch(t *testing.T) {
	ctx := types.SetEnvironmentID(types.SetTenantID(context.Background(), "tenant_1"), "env_1")
	store := testutil.NewInMemoryBankTransactionStore()
	params := ServiceParams{Logger: logger.NewNoopLogger(), BankTransactionRepo: store}
	temporal := &rematchTemporal{}

	require.NoError(t, signalBankTransactionRematch(ctx, params, nil, "inv_1"))
	require.NoError(t, signalBankTransactionRematch(ctx, params, temporal, "inv_1"))
	require.Empty(t, temporal.ids, "no bank lines: nothing starts")

	base := types.GetDefaultBaseModel(ctx)
	require.NoError(t, store.CreateBulk(ctx, []*bankline.BankTransaction{{
		ID: "btxn_1", IdempotencyKey: "key_1", Amount: decimal.NewFromInt(10), Currency: "usd",
		ReconciliationStatus: types.BankTransactionStatusConfirmed, EnvironmentID: "env_1", BaseModel: base,
	}}))
	require.NoError(t, signalBankTransactionRematch(ctx, params, temporal, "inv_1"))
	require.Empty(t, temporal.ids, "no pending bank line: nothing starts")

	require.NoError(t, store.CreateBulk(ctx, []*bankline.BankTransaction{{
		ID: "btxn_2", IdempotencyKey: "key_2", Amount: decimal.NewFromInt(10), Currency: "usd",
		ReconciliationStatus: types.BankTransactionStatusPending, EnvironmentID: "env_1", BaseModel: base,
	}}))
	require.NoError(t, signalBankTransactionRematch(ctx, params, temporal, "inv_1"))
	require.NoError(t, signalBankTransactionRematch(ctx, params, temporal, "inv_2"))
	require.Equal(t, []string{"bank-transaction-rematch-tenant_1-env_1", "bank-transaction-rematch-tenant_1-env_1"}, temporal.ids)
	require.Equal(t, []any{"inv_1", "inv_2"}, temporal.signals)

	other := types.SetEnvironmentID(ctx, "env_2")
	require.NoError(t, signalBankTransactionRematch(other, params, temporal, "inv_3"))
	require.Len(t, temporal.ids, 2, "env_2 has no pending bank line")
}
