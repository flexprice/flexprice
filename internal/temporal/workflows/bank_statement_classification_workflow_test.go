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
		name     string
		failures int
		wantErr  bool
	}{
		{name: "classifies the file"},
		{name: "recovers when a failed attempt is retried", failures: 1},
		{name: "fails when every attempt fails", failures: 1000, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			failures := tt.failures
			env.RegisterActivityWithOptions(func(_ context.Context, got models.BankStatementClassificationWorkflowInput) error {
				require.Equal(t, input, got)
				if failures > 0 {
					failures--
					return errors.New("suggestion failed")
				}
				return nil
			}, activity.RegisterOptions{Name: ActivityClassifyBankStatement})
			env.ExecuteWorkflow(BankStatementClassificationWorkflow, input)
			require.True(t, env.IsWorkflowCompleted())
			require.Equal(t, tt.wantErr, env.GetWorkflowError() != nil)
		})
	}

	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.ExecuteWorkflow(BankStatementClassificationWorkflow, models.BankStatementClassificationWorkflowInput{})
	require.Error(t, env.GetWorkflowError(), "an input without a file is refused")
}
