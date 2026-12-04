package cron

import (
	"github.com/flexprice/flexprice/internal/domain/automation"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
	"time"
)

// AutomationScanWorkflow evaluates a single authenticated tenant/environment scope.
func AutomationScanWorkflow(ctx workflow.Context, in automation.WorkflowInput) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: 30 * time.Minute, RetryPolicy: &temporal.RetryPolicy{InitialInterval: time.Second * 5, MaximumAttempts: 3}})
	return workflow.ExecuteActivity(ctx, "ScanAutomationsActivity", in).Get(ctx, nil)
}

// AutomationExecutionWorkflow keeps durable progress for one resource occurrence.
func AutomationExecutionWorkflow(ctx workflow.Context, in automation.WorkflowInput) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: 5 * time.Minute, RetryPolicy: &temporal.RetryPolicy{InitialInterval: time.Second * 5, MaximumAttempts: 5}})
	for i := 0; i < 1000; i++ {
		var result automation.TickResult
		if err := workflow.ExecuteActivity(ctx, "TickAutomationActivity", in).Get(ctx, &result); err != nil {
			return err
		}
		if result.Done {
			return nil
		}
		wait := result.NextAt.Sub(workflow.Now(ctx))
		if wait < time.Minute {
			wait = time.Minute
		}
		if err := workflow.Sleep(ctx, wait); err != nil {
			return err
		}
	}
	return workflow.NewContinueAsNewError(ctx, AutomationExecutionWorkflow, in)
}
