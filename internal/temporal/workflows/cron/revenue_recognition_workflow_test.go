package cron

import (
	"context"
	"testing"

	cronModels "github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

func recognizeRevenueStub(_ context.Context, _ cronModels.RevenueRecognitionInput) error {
	return nil
}

// unitsFailed is what an activity returns when some of its units failed.
var unitsFailed = temporal.NewNonRetryableApplicationError("revenue recognition units failed", "UnitFailures", nil)

func TestRevenueRecognitionWorkflow(t *testing.T) {
	tests := []struct {
		name string
		in   cronModels.RevenueRecognitionInput
		err  error
	}{
		{"everything", cronModels.RevenueRecognitionInput{}, nil},
		{"one contract", cronModels.RevenueRecognitionInput{TenantID: "tenant_1", EnvironmentID: "env_1", ContractID: "contract_1"}, nil},
		{"failed units fail the run", cronModels.RevenueRecognitionInput{}, unitsFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			env.RegisterActivityWithOptions(recognizeRevenueStub, activity.RegisterOptions{Name: ActivityRecognizeRevenue})
			env.OnActivity(ActivityRecognizeRevenue, mock.Anything, tt.in).Return(tt.err).Once()

			env.ExecuteWorkflow(RevenueRecognitionWorkflow, tt.in)
			require.True(t, env.IsWorkflowCompleted())
			if tt.err != nil {
				require.ErrorContains(t, env.GetWorkflowError(), "units failed")
			} else {
				require.NoError(t, env.GetWorkflowError())
			}
			env.AssertExpectations(t)
		})
	}
}

func backfillRevenueStub(_ context.Context, _ cronModels.BackfillRevenueActivityInput) error {
	return nil
}

func TestRevenueRecognitionBackfillWorkflow(t *testing.T) {
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.RegisterActivityWithOptions(backfillRevenueStub, activity.RegisterOptions{Name: ActivityBackfillRevenue})
	env.OnActivity(ActivityBackfillRevenue, mock.Anything, cronModels.BackfillRevenueActivityInput{TenantID: "tenant_1", EnvironmentID: "env_1"}).Return(unitsFailed).Once()

	env.ExecuteWorkflow(RevenueRecognitionBackfillWorkflow, cronModels.RevenueRecognitionBackfillInput{TenantID: "tenant_1", EnvironmentID: "env_1"})
	require.True(t, env.IsWorkflowCompleted())
	require.ErrorContains(t, env.GetWorkflowError(), "units failed")
	env.AssertExpectations(t)
}
