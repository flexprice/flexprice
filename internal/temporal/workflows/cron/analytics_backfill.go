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
	if wait := in.Cutover.Add(2 * time.Minute).Sub(workflow.Now(ctx)); wait > 0 {
		if err := workflow.Sleep(ctx, wait); err != nil {
			return err
		}
	}
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 5 * time.Minute, ScheduleToCloseTimeout: 15 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{InitialInterval: 5 * time.Second, MaximumInterval: 30 * time.Second, MaximumAttempts: 3},
	})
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
		in.Verifying = true
		in.Watermark = workflow.Now(ctx).UTC().Add(-time.Minute).Truncate(time.Second)
		in.Day = time.Time{}
		return workflow.NewContinueAsNewError(ctx, AnalyticsBackfillWorkflow, in)
	}
	return workflow.ExecuteActivity(ctx, "PublishAnalyticsBackfill", in).Get(ctx, nil)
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
