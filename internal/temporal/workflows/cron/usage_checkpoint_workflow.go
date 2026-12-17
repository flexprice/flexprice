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
func UsageCheckpointWorkflow(ctx workflow.Context, input cronModels.UsageCheckpointWorkflowInput) error {
	hasTenant, hasEnv := input.TenantID != "", input.EnvironmentID != ""
	if hasTenant != hasEnv {
		return temporal.NewNonRetryableApplicationError(
			"tenant_id and environment_id must both be provided when targeting a single environment",
			"VALIDATION_ERROR", nil)
	}
	if len(input.ExternalCustomerIDs) > 0 && !hasTenant {
		return temporal.NewNonRetryableApplicationError(
			"tenant_id and environment_id are required when external_customer_ids is specified",
			"VALIDATION_ERROR", nil)
	}

	scheduledTime, ok := scheduledStartTime(ctx)
	if !ok {
		scheduledTime = workflow.Now(ctx)
	}

	var environments []cronModels.UsageCheckpointEnvironment
	if hasTenant {
		environments = []cronModels.UsageCheckpointEnvironment{{
			TenantID:      input.TenantID,
			EnvironmentID: input.EnvironmentID,
		}}
	} else {
		listCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			StartToCloseTimeout: usageCheckpointListTimeout,
			RetryPolicy:         usageCheckpointRetryPolicy,
		})
		if err := workflow.ExecuteActivity(listCtx, ActivityListUsageCheckpointEnvironments).Get(ctx, &environments); err != nil {
			return err
		}
	}

	envCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: usageCheckpointEnvironmentTimeout,
		RetryPolicy:         usageCheckpointRetryPolicy,
	})
	futures := make([]workflow.Future, 0, len(environments))
	for _, environment := range environments {
		futures = append(futures, workflow.ExecuteActivity(envCtx, ActivityCheckpointEnvironmentUsage, cronModels.UsageCheckpointEnvironmentInput{
			TenantID:            environment.TenantID,
			EnvironmentID:       environment.EnvironmentID,
			ScheduledTime:       scheduledTime,
			ExternalCustomerIDs: input.ExternalCustomerIDs,
			UncheckpointedLimit: input.UncheckpointedLimit,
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
