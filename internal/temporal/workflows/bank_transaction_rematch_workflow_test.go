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
		at         time.Duration
		customerID string
	}
	tests := []struct {
		name        string
		carried     []string
		signals     []signal
		failFirst   bool
		wantBatches [][]string
	}{
		{
			name:        "a burst gathers into one rematch",
			signals:     []signal{{0, "cust_a"}, {time.Second, "cust_b"}, {1500 * time.Millisecond, "cust_a"}},
			wantBatches: [][]string{{"cust_a", "cust_b"}},
		},
		{
			name:        "the run ends after a quiet gather; a later change starts a new run",
			signals:     []signal{{0, "cust_a"}, {10 * time.Second, "cust_c"}},
			wantBatches: [][]string{{"cust_a"}},
		},
		{
			name:        "a change during a rematch runs after it",
			signals:     []signal{{0, "cust_a"}, {3 * time.Second, "cust_b"}},
			wantBatches: [][]string{{"cust_a"}, {"cust_b"}},
		},
		{
			name:        "customers carried over from the previous run go first",
			carried:     []string{"cust_x"},
			wantBatches: [][]string{{"cust_x"}},
		},
		{
			name:        "a failed rematch is logged and later changes still run",
			signals:     []signal{{0, "cust_a"}, {3 * time.Second, "cust_b"}},
			failFirst:   true,
			wantBatches: [][]string{{"cust_a"}, {"cust_b"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			env.RegisterActivityWithOptions(rematchBankTransactionsStub, activity.RegisterOptions{Name: ActivityRematchBankTransactions})
			var batches [][]string
			env.OnActivity(ActivityRematchBankTransactions, mock.Anything, mock.Anything).Return(
				func(_ context.Context, in models.BankTransactionRematchWorkflowInput) error {
					batches = append(batches, in.CustomerIDs)
					require.Equal(t, "tenant_1", in.TenantID)
					require.Equal(t, "env_1", in.EnvironmentID)
					if tt.failFirst && len(batches) == 1 {
						return temporal.NewNonRetryableApplicationError("db down", "BankTransactionClassificationError", nil)
					}
					return nil
				})
			for _, s := range tt.signals {
				customerID := s.customerID
				env.RegisterDelayedCallback(func() { env.SignalWorkflow(models.BankTransactionRematchSignal, customerID) }, s.at)
			}

			env.ExecuteWorkflow(BankTransactionRematchWorkflow, models.BankTransactionRematchWorkflowInput{TenantID: "tenant_1", EnvironmentID: "env_1", CustomerIDs: tt.carried})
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
		customerID := fmt.Sprintf("cust_%d", i)
		env.RegisterDelayedCallback(func() { env.SignalWorkflow(models.BankTransactionRematchSignal, customerID) }, time.Duration(2*i+1)*time.Second)
	}

	env.ExecuteWorkflow(BankTransactionRematchWorkflow, models.BankTransactionRematchWorkflowInput{TenantID: "tenant_1", EnvironmentID: "env_1"})
	require.True(t, env.IsWorkflowCompleted())
	var continued *workflow.ContinueAsNewError
	require.ErrorAs(t, env.GetWorkflowError(), &continued)
	require.Equal(t, bankTransactionRematchRunsPerHistory, calls)
}

func TestBankTransactionRematchWorkflowID(t *testing.T) {
	input := models.BankTransactionRematchWorkflowInput{TenantID: "tenant_1", EnvironmentID: "env_1"}
	require.Equal(t, "bank-transaction-rematch-tenant_1-env_1", input.WorkflowID())
	require.Error(t, models.BankTransactionRematchWorkflowInput{TenantID: "tenant_1"}.Validate())
}
