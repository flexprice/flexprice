package workflows

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

func rematchBankTransactionsStub(context.Context, models.BankTransactionRematchWorkflowInput) error {
	return nil
}

func TestBankTransactionRematchWorkflow(t *testing.T) {
	type signal struct {
		at        time.Duration
		invoiceID string
	}
	tests := []struct {
		name        string
		carried     []string
		signals     []signal
		failFirst   bool
		wantBatches [][]string
	}{
		{
			name:        "a burst gathers into one rematch, each invoice once",
			signals:     []signal{{0, "inv_a"}, {time.Second, "inv_b"}, {1500 * time.Millisecond, "inv_a"}},
			wantBatches: [][]string{{"inv_a", "inv_b"}},
		},
		{
			name:        "the run ends after a quiet gather",
			signals:     []signal{{0, "inv_a"}, {10 * time.Second, "inv_c"}},
			wantBatches: [][]string{{"inv_a"}},
		},
		{
			name:        "a change during a rematch runs after it",
			signals:     []signal{{0, "inv_a"}, {3 * time.Second, "inv_b"}},
			wantBatches: [][]string{{"inv_a"}, {"inv_b"}},
		},
		{
			name:        "invoices carried over from the previous run go first",
			carried:     []string{"inv_x"},
			wantBatches: [][]string{{"inv_x"}},
		},
		{
			name:        "a failed rematch is logged and later changes still run",
			signals:     []signal{{0, "inv_a"}, {3 * time.Second, "inv_b"}},
			failFirst:   true,
			wantBatches: [][]string{{"inv_a"}, {"inv_b"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			env.RegisterActivityWithOptions(rematchBankTransactionsStub, activity.RegisterOptions{Name: ActivityRematchBankTransactions})
			var batches [][]string
			env.OnActivity(ActivityRematchBankTransactions, mock.Anything, mock.Anything).Return(
				func(_ context.Context, in models.BankTransactionRematchWorkflowInput) error {
					batches = append(batches, in.InvoiceIDs)
					require.Equal(t, "tenant_1", in.TenantID)
					require.Equal(t, "env_1", in.EnvironmentID)
					if tt.failFirst && len(batches) == 1 {
						return temporal.NewNonRetryableApplicationError("db down", "BankStatementClassificationError", nil)
					}
					return nil
				})
			for _, s := range tt.signals {
				invoiceID := s.invoiceID
				env.RegisterDelayedCallback(func() { env.SignalWorkflow(models.BankTransactionRematchSignal, invoiceID) }, s.at)
			}

			env.ExecuteWorkflow(BankTransactionRematchWorkflow, models.BankTransactionRematchWorkflowInput{TenantID: "tenant_1", EnvironmentID: "env_1", InvoiceIDs: tt.carried})
			require.True(t, env.IsWorkflowCompleted())
			require.NoError(t, env.GetWorkflowError())
			require.Equal(t, tt.wantBatches, batches)
		})
	}
}

// A run that keeps receiving changes continues as new before its history grows unbounded.
func TestBankTransactionRematchWorkflowContinuesAsNew(t *testing.T) {
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.RegisterActivityWithOptions(rematchBankTransactionsStub, activity.RegisterOptions{Name: ActivityRematchBankTransactions})
	calls := 0
	env.OnActivity(ActivityRematchBankTransactions, mock.Anything, mock.Anything).Return(
		func(context.Context, models.BankTransactionRematchWorkflowInput) error {
			calls++
			return nil
		})
	for i := 0; i <= bankTransactionRematchRunsPerHistory; i++ {
		invoiceID := fmt.Sprintf("inv_%d", i)
		env.RegisterDelayedCallback(func() { env.SignalWorkflow(models.BankTransactionRematchSignal, invoiceID) }, time.Duration(2*i+1)*time.Second)
	}

	env.ExecuteWorkflow(BankTransactionRematchWorkflow, models.BankTransactionRematchWorkflowInput{TenantID: "tenant_1", EnvironmentID: "env_1"})
	require.True(t, env.IsWorkflowCompleted())
	var continued *workflow.ContinueAsNewError
	require.ErrorAs(t, env.GetWorkflowError(), &continued)
	require.Equal(t, bankTransactionRematchRunsPerHistory, calls)
}

// Signal-with-start targets one workflow id per environment, so every invoice change of an environment joins the
// same open run and another environment gets its own.
func TestBankTransactionRematchWorkflowID(t *testing.T) {
	envOne := models.BankTransactionRematchWorkflowInput{TenantID: "tenant_1", EnvironmentID: "env_1"}
	require.Equal(t, "bank-transaction-rematch-tenant_1-env_1", envOne.WorkflowID())
	require.Equal(t, envOne.WorkflowID(), models.BankTransactionRematchWorkflowInput{TenantID: "tenant_1", EnvironmentID: "env_1", InvoiceIDs: []string{"inv_a"}}.WorkflowID())
	require.NotEqual(t, envOne.WorkflowID(), models.BankTransactionRematchWorkflowInput{TenantID: "tenant_1", EnvironmentID: "env_2"}.WorkflowID())
	require.Error(t, models.BankTransactionRematchWorkflowInput{TenantID: "tenant_1"}.Validate())
}
