package cron

import (
	"time"

	cronModels "github.com/flexprice/flexprice/internal/temporal/models"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	ActivityListUsageCheckpointEnvironments = "ListUsageCheckpointEnvironmentsActivity"
	ActivityCheckpointEnvironmentUsage      = "CheckpointEnvironmentUsageActivity"

	// usageCheckpointEnvironmentTimeout stays below the hourly interval; the schedule skips overlapping runs.
	usageCheckpointEnvironmentTimeout = 50 * time.Minute
	usageCheckpointListTimeout        = 5 * time.Minute
)

var usageCheckpointRetryPolicy = &temporal.RetryPolicy{
	InitialInterval:    30 * time.Second,
	BackoffCoefficient: 2.0,
	MaximumInterval:    5 * time.Minute,
	MaximumAttempts:    2,
}

// UsageCheckpointWorkflow brings per-period meter totals up to the usage rollup cutoff, one activity
// per environment so a slow environment cannot time out the others. Activities derive the cutoff from
// the scheduled time, so a retry or manual re-run covers the same window.
func UsageCheckpointWorkflow(ctx workflow.Context, _ cronModels.UsageCheckpointWorkflowInput) error {
	scheduledTime, ok := scheduledStartTime(ctx)
	if !ok {
		scheduledTime = workflow.Now(ctx)
	}

	listCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: usageCheckpointListTimeout,
		RetryPolicy:         usageCheckpointRetryPolicy,
	})
	var environments []cronModels.UsageCheckpointEnvironment
	if err := workflow.ExecuteActivity(listCtx, ActivityListUsageCheckpointEnvironments).Get(ctx, &environments); err != nil {
		return err
	}

	envCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: usageCheckpointEnvironmentTimeout,
		RetryPolicy:         usageCheckpointRetryPolicy,
	})
	futures := make([]workflow.Future, 0, len(environments))
	for _, environment := range environments {
		futures = append(futures, workflow.ExecuteActivity(envCtx, ActivityCheckpointEnvironmentUsage, cronModels.UsageCheckpointEnvironmentInput{
			TenantID:      environment.TenantID,
			EnvironmentID: environment.EnvironmentID,
			ScheduledTime: scheduledTime,
		}))
	}
	var firstErr error
	for _, future := range futures {
		if err := future.Get(ctx, nil); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
