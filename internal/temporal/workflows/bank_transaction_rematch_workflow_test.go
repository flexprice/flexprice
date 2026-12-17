package workflows

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

func rematchBankTransactionsStub(context.Context, models.BankTransactionRematchWorkflowInput) (bool, error) {
	return false, nil
}

func TestBankTransactionRematchWorkflow(t *testing.T) {
	type passResult struct {
		moreWork bool
		err      error
	}
	tests := []struct {
		name      string
		passes    []passResult
		wantCalls int
	}{
		{
			name:      "single pass finishes when nothing changed mid-run",
			passes:    []passResult{{moreWork: false}},
			wantCalls: 1,
		},
		{
			name:      "mid-run invoice change triggers a follow-up pass",
			passes:    []passResult{{moreWork: true}, {moreWork: false}},
			wantCalls: 2,
		},
		{
			name:      "follow-up passes are capped at bankTransactionRematchMaxPasses",
			passes:    []passResult{{moreWork: true}, {moreWork: true}, {moreWork: true}, {moreWork: true}},
			wantCalls: bankTransactionRematchMaxPasses,
		},
		{
			name:      "activity failure is logged and workflow completes best effort",
			passes:    []passResult{{err: temporal.NewNonRetryableApplicationError("db down", "BankStatementClassificationError", nil)}},
			wantCalls: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			env.RegisterActivityWithOptions(rematchBankTransactionsStub, activity.RegisterOptions{Name: ActivityRematchBankTransactions})
			calls := 0
			env.OnActivity(ActivityRematchBankTransactions, mock.Anything, mock.Anything).Return(
				func(_ context.Context, in models.BankTransactionRematchWorkflowInput) (bool, error) {
					require.Equal(t, "tenant_1", in.TenantID)
					require.Equal(t, "env_1", in.EnvironmentID)
					res := tt.passes[calls]
					calls++
					return res.moreWork, res.err
				})

			env.ExecuteWorkflow(BankTransactionRematchWorkflow, models.BankTransactionRematchWorkflowInput{
				TenantID:      "tenant_1",
				EnvironmentID: "env_1",
			})
			require.True(t, env.IsWorkflowCompleted())
			require.NoError(t, env.GetWorkflowError())
			require.Equal(t, tt.wantCalls, calls)
		})
	}
}

func TestBankTransactionRematchWorkflowIDAndValidation(t *testing.T) {
	envOne := models.BankTransactionRematchWorkflowInput{TenantID: "tenant_1", EnvironmentID: "env_1"}
	require.Equal(t, "bank-transaction-rematch-tenant_1-env_1", envOne.WorkflowID())
	require.NotEqual(t, envOne.WorkflowID(), models.BankTransactionRematchWorkflowInput{TenantID: "tenant_1", EnvironmentID: "env_2"}.WorkflowID())
	require.Error(t, models.BankTransactionRematchWorkflowInput{TenantID: "tenant_1"}.Validate())
	require.Error(t, models.BankTransactionRematchWorkflowInput{EnvironmentID: "env_1"}.Validate())

	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.ExecuteWorkflow(BankTransactionRematchWorkflow, models.BankTransactionRematchWorkflowInput{TenantID: "tenant_1"})
	require.True(t, env.IsWorkflowCompleted())
	require.Error(t, env.GetWorkflowError())
}
