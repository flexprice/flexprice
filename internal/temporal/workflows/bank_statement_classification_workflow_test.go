package workflows

import (
	"context"
	"errors"
	"testing"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

func TestBankStatementClassificationWorkflow(t *testing.T) {
	input := models.BankStatementClassificationWorkflowInput{FileSHA256: "sha", TenantID: "tenant_001", EnvironmentID: "env_001"}
	for _, tt := range []struct {
		name     string
		failures int
		// err is what every failing attempt returns; nil is a plain retryable error.
		err error
		// wantAttempts is how many attempts run; 0 does not check it.
		wantAttempts int
		// wantFailed is whether the file's remaining lines are marked suggestion_failed for a person.
		wantFailed bool
	}{
		{name: "classifies the file", wantAttempts: 1},
		{name: "recovers when a failed attempt is retried", failures: 1, wantAttempts: 2},
		{name: "marks the lines failed when every attempt fails", failures: 1000, wantAttempts: 3, wantFailed: true},
		{name: "gives up at once on a failure retrying cannot fix", failures: 1000, wantAttempts: 1, wantFailed: true,
			err: temporal.NewNonRetryableApplicationError("openrouter 402", "BankStatementClassificationError", nil)},
		{name: "marks the lines failed when the attempts outlast the budget", failures: 1000, wantFailed: true,
			err: temporal.NewTimeoutError(enumspb.TIMEOUT_TYPE_SCHEDULE_TO_CLOSE, nil)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			attempts, failures, failed := 0, tt.failures, 0
			env.RegisterActivityWithOptions(func(context.Context, models.BankStatementClassificationWorkflowInput) error { return nil },
				activity.RegisterOptions{Name: ActivityClassifyBankStatement})
			env.RegisterActivityWithOptions(func(context.Context, models.BankStatementClassificationWorkflowInput) error { return nil },
				activity.RegisterOptions{Name: ActivityMarkBankStatementSuggestionFailed})
			env.OnActivity(ActivityClassifyBankStatement, mock.Anything, input).Return(func(ctx context.Context, _ models.BankStatementClassificationWorkflowInput) error {
				info := activity.GetInfo(ctx)
				require.LessOrEqual(t, info.Deadline.Sub(info.StartedTime), bankStatementClassificationBudget,
					"an attempt may not outlast the file's budget")
				attempts++
				if failures > 0 {
					failures--
					if tt.err != nil {
						return tt.err
					}
					return errors.New("suggestion failed")
				}
				return nil
			})
			env.OnActivity(ActivityMarkBankStatementSuggestionFailed, mock.Anything, input).Return(
				func(context.Context, models.BankStatementClassificationWorkflowInput) error { failed++; return nil })

			env.ExecuteWorkflow(BankStatementClassificationWorkflow, input)
			require.True(t, env.IsWorkflowCompleted())
			require.NoError(t, env.GetWorkflowError())
			if tt.wantAttempts > 0 {
				require.Equal(t, tt.wantAttempts, attempts)
			}
			require.Equal(t, tt.wantFailed, failed == 1, "failed calls: %d", failed)
		})
	}

	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.ExecuteWorkflow(BankStatementClassificationWorkflow, models.BankStatementClassificationWorkflowInput{})
	require.Error(t, env.GetWorkflowError(), "an input without a file is refused")
}
