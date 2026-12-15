package workflows

import (
	"context"
	"errors"
	"testing"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"
)

func TestBankStatementClassificationWorkflow(t *testing.T) {
	input := models.BankStatementClassificationWorkflowInput{FileSHA256: "sha", TenantID: "tenant_001", EnvironmentID: "env_001"}
	for _, tt := range []struct {
		name    string
		err     error
		calls   int
		wantErr bool
	}{
		{name: "classifies the file", calls: 1},
		{name: "retries, then fails", err: errors.New("suggestion failed"), calls: 3, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			calls := 0
			env.RegisterActivityWithOptions(func(_ context.Context, got models.BankStatementClassificationWorkflowInput) error {
				calls++
				require.Equal(t, input, got)
				return tt.err
			}, activity.RegisterOptions{Name: ActivityClassifyBankStatement})
			env.ExecuteWorkflow(BankStatementClassificationWorkflow, input)
			require.True(t, env.IsWorkflowCompleted())
			require.Equal(t, tt.wantErr, env.GetWorkflowError() != nil)
			require.Equal(t, tt.calls, calls)
		})
	}

	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.ExecuteWorkflow(BankStatementClassificationWorkflow, models.BankStatementClassificationWorkflowInput{})
	require.Error(t, env.GetWorkflowError(), "an input without a file is refused")
}
