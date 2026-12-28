package cron

import (
	"time"

	cronModels "github.com/flexprice/flexprice/internal/temporal/models"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	ActivityTriggerARRReplay = "TriggerARRReplayActivity"
	arrReplayWindowLag       = 2 * time.Minute
)

// ARRReplayCron triggers daily ARR event replays for every ARR-enabled environment.
func ARRReplayCron(ctx workflow.Context, _ cronModels.ARRReplayCronInput) error {
	// Lag behind now so in-flight DB transactions and minor clock skew are visible on the next run.
	windowEnd := workflow.Now(ctx).Add(-arrReplayWindowLag)
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 10 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    10 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    2 * time.Minute,
			MaximumAttempts:    3,
		},
	})
	return workflow.ExecuteActivity(ctx, ActivityTriggerARRReplay, windowEnd).Get(ctx, nil)
}
