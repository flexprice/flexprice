package cron

import (
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// AnalyticsBackfillWorkflow copies historical meter_usage rows into
// meter_usage_expanded, then rebuilds affected analytics_rollup_daily partitions.
// Each activity checks that the original config version is still active.
func AnalyticsBackfillWorkflow(ctx workflow.Context, input models.AnalyticsBackfillConfig) error {
	ctx = analyticsActivityContext(ctx)
	var backfillConfig models.AnalyticsBackfillConfig
	if err := workflow.ExecuteActivity(ctx, "LoadAnalyticsBackfillConfig", input).Get(ctx, &backfillConfig); err != nil {
		return err
	}

	// Allow an hour for in-flight meter_usage inserts to finish.
	earliestStart := backfillConfig.LiveIngestionFrom.Add(time.Hour)
	if workflow.Now(ctx).Before(earliestStart) {
		return temporal.NewNonRetryableApplicationError(
			"Backfill started too early. Run again at or after "+earliestStart.UTC().Format(time.RFC3339Nano),
			"BackfillTooEarly", nil)
	}

	// Group historical meter_usage rows by UTC event date. The ingestion
	// timestamp determines whether the backfill or the live consumer owns a row.
	var meterUsageDays []time.Time
	if err := workflow.ExecuteActivity(ctx, "ListMeterUsageDaysToBackfill", backfillConfig).Get(ctx, &meterUsageDays); err != nil {
		return err
	}

	// A single event day can span many pages. Heartbeats detect a stalled worker.
	expansionCtx := workflow.WithStartToCloseTimeout(ctx, time.Hour)
	expansionCtx = workflow.WithScheduleToCloseTimeout(expansionCtx, 3*time.Hour)
	expansionCtx = workflow.WithHeartbeatTimeout(expansionCtx, 5*time.Minute)
	for _, eventDay := range meterUsageDays {
		if err := workflow.ExecuteActivity(expansionCtx, "BackfillExpandedMeterUsageForDay", backfillConfig, eventDay).Get(ctx, nil); err != nil {
			return err
		}
	}

	// A customer's local midnight can fall on the previous UTC date.
	// Derive partition dates from local_day_start in the expanded rows.
	var rollupPartitionDates []time.Time
	if err := workflow.ExecuteActivity(ctx, "ListDailyRollupPartitionsToRebuild", backfillConfig).Get(ctx, &rollupPartitionDates); err != nil {
		return err
	}
	if len(rollupPartitionDates) > 0 {
		rebuildInput := models.AnalyticsRollupRebuild{BackfillConfig: backfillConfig, PartitionDates: rollupPartitionDates}
		if err := workflow.ExecuteChildWorkflow(ctx, AnalyticsRollupRebuildWorkflow, rebuildInput).Get(ctx, nil); err != nil {
			return err
		}
	}
	// Let in-flight live batches drain. A mismatch leaves canonical reads active.
	before := workflow.Now(ctx).Add(-time.Minute)
	if err := workflow.ExecuteActivity(expansionCtx, "VerifyExpandedUsage", backfillConfig, before).Get(ctx, nil); err != nil {
		return err
	}
	return workflow.ExecuteActivity(ctx, "MarkAnalyticsBackfillComplete", backfillConfig).Get(ctx, nil)
}

func analyticsActivityContext(ctx workflow.Context) workflow.Context {
	return workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 5 * time.Minute, ScheduleToCloseTimeout: 15 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{InitialInterval: 5 * time.Second, MaximumInterval: 30 * time.Second, MaximumAttempts: 3},
	})
}

// AnalyticsRollupRebuildWorkflow only needs expanded usage. The caller selects
// physical partitions, never a subset of customers within a partition.
func AnalyticsRollupRebuildWorkflow(ctx workflow.Context, rebuild models.AnalyticsRollupRebuild) error {
	ctx = analyticsActivityContext(ctx)
	for i, partitionDate := range rebuild.PartitionDates {
		if partitionDate.IsZero() || !partitionDate.Equal(partitionDate.UTC().Truncate(24*time.Hour)) {
			return temporal.NewNonRetryableApplicationError("expected UTC bucket date", "InvalidPartition", nil)
		}
		if untilPartitionReady := models.AnalyticsPartitionReadyAt(partitionDate).Sub(workflow.Now(ctx)); untilPartitionReady > 0 {
			if err := workflow.Sleep(ctx, untilPartitionReady); err != nil {
				return err
			}
		}
		if err := workflow.ExecuteActivity(ctx, "RebuildDailyRollupPartition", rebuild.BackfillConfig, partitionDate.UTC()).Get(ctx, nil); err != nil {
			return err
		}
		if i+1 < len(rebuild.PartitionDates) && (i >= 499 || workflow.GetInfo(ctx).GetContinueAsNewSuggested()) {
			rebuild.PartitionDates = rebuild.PartitionDates[i+1:]
			return workflow.NewContinueAsNewError(ctx, AnalyticsRollupRebuildWorkflow, rebuild)
		}
	}
	return nil
}
