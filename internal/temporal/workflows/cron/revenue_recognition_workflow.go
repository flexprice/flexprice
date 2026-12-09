package cron

import (
	"errors"
	"time"

	cronModels "github.com/flexprice/flexprice/internal/temporal/models"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	ActivityReconcileBilling = "ReconcileBillingActivity"
	ActivityRecognizeRevenue = "RecognizeRevenueActivity"
	ActivityBackfillRevenue  = "BackfillRevenueActivity"

	// recognitionBillingLookback re-posts billing changed in the last week, so a post that failed is retried by later
	// runs. A recalculation reposts its scope's whole history instead.
	recognitionBillingLookback = 7 * 24 * time.Hour
)

// RevenueRecognitionWorkflow posts missed billing, then recognizes revenue as of its scheduled time.
func RevenueRecognitionWorkflow(ctx workflow.Context, in cronModels.RevenueRecognitionInput) error {
	asOf, ok := scheduledStartTime(ctx)
	if !ok {
		asOf = workflow.Now(ctx)
	}
	if in.AsOf != nil {
		asOf = *in.AsOf
	}
	since := asOf.Add(-recognitionBillingLookback)
	if in.Since != nil {
		since = *in.Since
	}
	billingSince := since
	if in.Recalculate {
		billingSince = time.Time{}
	}

	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		// The run heartbeats per contract and resumes from its cursor on retry.
		StartToCloseTimeout: 2 * time.Hour,
		HeartbeatTimeout:    10 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    10 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    5 * time.Minute,
			MaximumAttempts:    3,
		},
	})

	billing := cronModels.RecognizeRevenueActivityInput{
		Since: billingSince, TenantID: in.TenantID, EnvironmentID: in.EnvironmentID, ContractID: in.ContractID, CustomerID: in.CustomerID,
	}
	// A failed step does not stop the next one; the run still fails with every step's error.
	billingErr := workflow.ExecuteActivity(ctx, ActivityReconcileBilling, billing).Get(ctx, nil)

	recognizeErr := workflow.ExecuteActivity(ctx, ActivityRecognizeRevenue, cronModels.RecognizeRevenueActivityInput{
		Since: since, AsOf: asOf, Recalculate: in.Recalculate, TenantID: in.TenantID, EnvironmentID: in.EnvironmentID, ContractID: in.ContractID, CustomerID: in.CustomerID,
	}).Get(ctx, nil)

	return errors.Join(billingErr, recognizeErr)
}

// RevenueRecognitionBackfillWorkflow rebuilds one environment's revenue recognition from history, as of its start: it
// syncs contracts and POBs, posts all billing, then recognizes every unit.
func RevenueRecognitionBackfillWorkflow(ctx workflow.Context, in cronModels.RevenueRecognitionBackfillInput) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		// A full history can be large; the run heartbeats per contract and resumes from its cursor on retry.
		StartToCloseTimeout: 12 * time.Hour,
		HeartbeatTimeout:    10 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    10 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    5 * time.Minute,
			MaximumAttempts:    3,
		},
	})

	// A failed step does not stop the next one; the run still fails with every step's error.
	sync := cronModels.BackfillRevenueActivityInput{TenantID: in.TenantID, EnvironmentID: in.EnvironmentID}
	syncErr := workflow.ExecuteActivity(ctx, ActivityBackfillRevenue, sync).Get(ctx, nil)

	all := cronModels.RecognizeRevenueActivityInput{AsOf: workflow.Now(ctx), TenantID: in.TenantID, EnvironmentID: in.EnvironmentID}
	billingErr := workflow.ExecuteActivity(ctx, ActivityReconcileBilling, all).Get(ctx, nil)

	recognizeErr := workflow.ExecuteActivity(ctx, ActivityRecognizeRevenue, all).Get(ctx, nil)

	return errors.Join(syncErr, billingErr, recognizeErr)
}
