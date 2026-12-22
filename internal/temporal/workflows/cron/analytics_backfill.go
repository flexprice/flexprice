package cron

import (
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// AnalyticsBackfillWorkflow checkpoints every page in Temporal history. A
// continued run resumes at the last acknowledged replacement key.
func AnalyticsBackfillWorkflow(ctx workflow.Context, in models.AnalyticsBackfill) error {
	if in.TenantID == "" || in.EnvironmentID == "" || in.ConfigID == "" || in.Version < 1 || in.Cutover.IsZero() {
		return temporal.NewNonRetryableApplicationError("missing analytics backfill scope or cutover", "InvalidBackfill", nil)
	}
	// ingested_at is stamped before the canonical insert. Allow in-flight batches
	// to drain and verify coverage independently before publishing.
	if wait := in.Cutover.Add(time.Hour).Sub(workflow.Now(ctx)); wait > 0 {
		if err := workflow.Sleep(ctx, wait); err != nil {
			return err
		}
	}
	ctx = analyticsActivityContext(ctx)
	var days []time.Time
	if in.Watermark.IsZero() {
		in.Watermark = in.Cutover
	}
	if err := workflow.ExecuteActivity(ctx, "AnalyticsBackfillDays", in).Get(ctx, &days); err != nil {
		return err
	}
	steps := 0
	for _, day := range days {
		if day.Before(in.Day) {
			continue
		}
		in.Day = day
		for {
			if err := processAnalyticsStep(ctx, &in); err != nil {
				return err
			}
			steps++
			if in.Cursor == nil {
				in.Day = day.Add(24 * time.Hour)
			}
			if steps >= 500 || workflow.GetInfo(ctx).GetContinueAsNewSuggested() {
				return workflow.NewContinueAsNewError(ctx, AnalyticsBackfillWorkflow, in)
			}
			if in.Cursor == nil {
				break
			}
		}
	}
	if !in.Verifying {
		if err := rebuildBackfilledDays(ctx, in); err != nil {
			return err
		}
		in.Verifying = true
		in.Watermark = workflow.Now(ctx).UTC().Add(-time.Minute).Truncate(time.Second)
		in.Day = time.Time{}
		return workflow.NewContinueAsNewError(ctx, AnalyticsBackfillWorkflow, in)
	}
	return workflow.ExecuteActivity(ctx, "PublishAnalyticsBackfill", in).Get(ctx, nil)
}

func rebuildBackfilledDays(ctx workflow.Context, in models.AnalyticsBackfill) error {
	var partitions []time.Time
	if err := workflow.ExecuteActivity(ctx, "AnalyticsRollupDays", in).Get(ctx, &partitions); err != nil {
		return err
	}
	if len(partitions) == 0 {
		return nil
	}
	rebuild := models.AnalyticsRollupRebuild{Scope: in, Days: partitions}
	return workflow.ExecuteChildWorkflow(ctx, AnalyticsRollupRebuildWorkflow, rebuild).Get(ctx, nil)
}

func processAnalyticsStep(ctx workflow.Context, in *models.AnalyticsBackfill) error {
	if in.Verifying {
		in.Cursor = nil
		return workflow.ExecuteActivity(ctx, "VerifyAnalyticsDay", *in).Get(ctx, nil)
	}
	var next *models.AnalyticsCursor
	if err := workflow.ExecuteActivity(ctx, "BackfillAnalyticsPage", *in).Get(ctx, &next); err != nil {
		return err
	}
	in.Cursor = next
	return nil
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
		in.Scope.Day = day.UTC()
		if err := workflow.ExecuteActivity(ctx, "RebuildAnalyticsPartition", in.Scope).Get(ctx, nil); err != nil {
			return err
		}
		if i+1 < len(in.Days) && (i >= 499 || workflow.GetInfo(ctx).GetContinueAsNewSuggested()) {
			in.Days = in.Days[i+1:]
			return workflow.NewContinueAsNewError(ctx, AnalyticsRollupRebuildWorkflow, in)
		}
	}
	return nil
}
