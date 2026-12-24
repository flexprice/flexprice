package cron

import (
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	WorkflowMarketplaceUsageSnapshot = "MarketplaceUsageSnapshotWorkflow"
	ActivityMarketplaceUsageSnapshot = "MarketplaceUsageSnapshotActivity"
)

// MarketplaceUsageSnapshotWorkflow runs every six hours across marketplace connections.
func MarketplaceUsageSnapshotWorkflow(ctx workflow.Context, _ models.MarketplaceUsageSnapshotWorkflowInput) (*models.MarketplaceUsageSnapshotWorkflowResult, error) {
	log := workflow.GetLogger(ctx)
	log.Info("Starting MarketplaceUsageSnapshotWorkflow")

	// Keep the same schedule anchor across activity retries.
	scheduledTime, ok := scheduledStartTime(ctx)
	if !ok {
		log.Warn("scheduled start time unavailable; falling back to current time for the reporting window")
		scheduledTime = workflow.Now(ctx)
	}

	ao := workflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    10 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    5 * time.Minute,
			MaximumAttempts:    3,
		},
	}
	ctx = workflow.WithActivityOptions(ctx, ao)

	activityInput := models.MarketplaceUsageSnapshotActivityInput{ScheduledTime: scheduledTime}

	var result models.MarketplaceUsageSnapshotWorkflowResult
	if err := workflow.ExecuteActivity(ctx, ActivityMarketplaceUsageSnapshot, activityInput).Get(ctx, &result); err != nil {
		log.Error("MarketplaceUsageSnapshotWorkflow activity failed", "error", err)
		return nil, err
	}

	log.Info("MarketplaceUsageSnapshotWorkflow completed",
		"scheduled_time", scheduledTime,
		"total", result.Total,
		"succeeded", result.Succeeded,
		"failed", result.Failed,
	)
	return &result, nil
}

// scheduledStartTime reads the schedule-provided start time for this workflow execution from the
// TemporalScheduledStartTime search attribute, returning false if it is not set.
func scheduledStartTime(ctx workflow.Context) (time.Time, bool) {
	attrs := workflow.GetTypedSearchAttributes(ctx)
	key := temporal.NewSearchAttributeKeyTime("TemporalScheduledStartTime")
	return attrs.GetTime(key)
}
