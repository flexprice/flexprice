package cron

import (
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// AnalyticsBackfillWorkflow loads the current mapping once and pins its version
// for expansion, partition replacement and publication.
func AnalyticsBackfillWorkflow(ctx workflow.Context, in models.AnalyticsBackfill) error {
	ctx = analyticsActivityContext(ctx)
	var scope models.AnalyticsBackfillScope
	if err := workflow.ExecuteActivity(ctx, "LoadAnalyticsBackfillScope", in).Get(ctx, &scope); err != nil {
		return err
	}
	// Allow in-flight canonical writes to drain before listing historical days.
	readyAt := scope.Cutover.Add(time.Hour)
	if workflow.Now(ctx).Before(readyAt) {
		return temporal.NewNonRetryableApplicationError(
			"Backfill started too early. Run again at or after "+readyAt.UTC().Format(time.RFC3339Nano),
			"BackfillTooEarly", nil)
	}
	var days []time.Time
	if err := workflow.ExecuteActivity(ctx, "AnalyticsBackfillDays", scope).Get(ctx, &days); err != nil {
		return err
	}
	// A single day can span many pages. Heartbeats detect a stalled worker.
	dayCtx := workflow.WithStartToCloseTimeout(ctx, time.Hour)
	dayCtx = workflow.WithScheduleToCloseTimeout(dayCtx, 3*time.Hour)
	dayCtx = workflow.WithHeartbeatTimeout(dayCtx, 5*time.Minute)
	for _, day := range days {
		if err := workflow.ExecuteActivity(dayCtx, "BackfillAnalyticsDay", scope, day).Get(ctx, nil); err != nil {
			return err
		}
	}
	var partitions []time.Time
	if err := workflow.ExecuteActivity(ctx, "AnalyticsRollupDays", scope).Get(ctx, &partitions); err != nil {
		return err
	}
	if len(partitions) > 0 {
		rebuild := models.AnalyticsRollupRebuild{Scope: scope, Days: partitions}
		if err := workflow.ExecuteChildWorkflow(ctx, AnalyticsRollupRebuildWorkflow, rebuild).Get(ctx, nil); err != nil {
			return err
		}
	}
	return workflow.ExecuteActivity(ctx, "PublishAnalyticsBackfill", scope).Get(ctx, nil)
}

func analyticsActivityContext(ctx workflow.Context) workflow.Context {
	return workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 5 * time.Minute, ScheduleToCloseTimeout: 15 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{InitialInterval: 5 * time.Second, MaximumInterval: 30 * time.Second, MaximumAttempts: 3},
	})
}

// AnalyticsRollupRebuildWorkflow only needs expanded usage. The caller selects
// physical partitions, never a subset of customers within a partition.
func AnalyticsRollupRebuildWorkflow(ctx workflow.Context, in models.AnalyticsRollupRebuild) error {
	ctx = analyticsActivityContext(ctx)
	for i, day := range in.Days {
		if day.IsZero() || !day.Equal(day.UTC().Truncate(24*time.Hour)) {
			return temporal.NewNonRetryableApplicationError("expected UTC bucket date", "InvalidPartition", nil)
		}
		if wait := models.AnalyticsPartitionReadyAt(day).Sub(workflow.Now(ctx)); wait > 0 {
			if err := workflow.Sleep(ctx, wait); err != nil {
				return err
			}
		}
		if err := workflow.ExecuteActivity(ctx, "RebuildAnalyticsPartition", in.Scope, day.UTC()).Get(ctx, nil); err != nil {
			return err
		}
		if i+1 < len(in.Days) && (i >= 499 || workflow.GetInfo(ctx).GetContinueAsNewSuggested()) {
			in.Days = in.Days[i+1:]
			return workflow.NewContinueAsNewError(ctx, AnalyticsRollupRebuildWorkflow, in)
		}
	}
	return nil
}
