package cron

import (
	"time"

	cronModels "github.com/flexprice/flexprice/internal/temporal/models"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	ActivityRecognizeRevenue = "RecognizeRevenueActivity"
	ActivityBackfillRevenue  = "BackfillRevenueActivity"
)

// RevenueRecognitionWorkflow puts the changed billing in the books and recalculates revenue, for the input's scope.
func RevenueRecognitionWorkflow(ctx workflow.Context, in cronModels.RevenueRecognitionInput) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 2 * time.Hour,
		HeartbeatTimeout:    10 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    10 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    5 * time.Minute,
			MaximumAttempts:    3,
		},
	})

	return workflow.ExecuteActivity(ctx, ActivityRecognizeRevenue, in).Get(ctx, nil)
}

// RevenueRecognitionBackfillWorkflow rebuilds one environment: contracts and POBs, all billing, then all revenue.
func RevenueRecognitionBackfillWorkflow(ctx workflow.Context, in cronModels.RevenueRecognitionBackfillInput) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 12 * time.Hour,
		HeartbeatTimeout:    10 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    10 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    5 * time.Minute,
			MaximumAttempts:    3,
		},
	})

	backfill := cronModels.BackfillRevenueActivityInput{TenantID: in.TenantID, EnvironmentID: in.EnvironmentID}
	return workflow.ExecuteActivity(ctx, ActivityBackfillRevenue, backfill).Get(ctx, nil)
}
