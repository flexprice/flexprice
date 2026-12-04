package cron

import (
	"context"
	"github.com/flexprice/flexprice/internal/domain/automation"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"
	"testing"
	"time"
)

func TestAutomationExecutionDurableWait(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	in := automation.WorkflowInput{TenantID: "tenant", EnvironmentID: "env", AutomationID: "auto", ExecutionID: "exec"}
	calls := 0
	env.RegisterActivityWithOptions(func(ctx context.Context, input automation.WorkflowInput) (automation.TickResult, error) {
		require.Equal(t, in, input)
		calls++
		return automation.TickResult{Done: calls == 2, NextAt: env.Now().Add(24 * time.Hour)}, nil
	}, activity.RegisterOptions{Name: "TickAutomationActivity"})
	env.ExecuteWorkflow(AutomationExecutionWorkflow, in)
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	require.Equal(t, 2, calls)
}
func TestAutomationScanPreservesScope(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	in := automation.WorkflowInput{TenantID: "tenant", EnvironmentID: "env"}
	env.RegisterActivityWithOptions(func(context.Context, automation.WorkflowInput) error { return nil }, activity.RegisterOptions{Name: "ScanAutomationsActivity"})
	env.OnActivity("ScanAutomationsActivity", mock.Anything, in).Return(nil).Once()
	env.ExecuteWorkflow(AutomationScanWorkflow, in)
	require.NoError(t, env.GetWorkflowError())
	env.AssertExpectations(t)
}
