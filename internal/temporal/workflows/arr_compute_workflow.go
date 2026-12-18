package workflows

import (
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/samber/lo"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	ActivityListARRSubscriptions = "ListARRSubscriptions"
	ActivityComputeARRBatch      = "ComputeARRBatch"

	arrPageSize             = 1000
	arrBatchSize            = 100
	arrMaxConcurrentBatches = 5
	arrPagesPerRun          = 50
)

// ARRCompute recomputes ARR facts for all subscriptions matching input.Scope.
// Keyset-paginates 1,000 IDs per page, runs 100-ID batches at concurrency 5, and
// continues as new every 50 pages (50,000 subscriptions) to keep workflow history bounded.
func ARRCompute(ctx workflow.Context, in models.ARRComputeInput) (*models.ARRComputeResult, error) {
	if err := in.Validate(); err != nil {
		return nil, err
	}

	listCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 2 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    30 * time.Second,
			MaximumAttempts:    3,
		},
	})

	batchCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 10 * time.Minute,
		HeartbeatTimeout:    time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    2 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    time.Minute,
			MaximumAttempts:    3,
		},
	})

	cursor := in.Cursor
	processed := in.ProcessedCount
	failedIDs := append([]string(nil), in.FailedIDs...)

	for page := 0; page < arrPagesPerRun; page++ {
		var pageRes models.ListARRSubscriptionsResult
		err := workflow.ExecuteActivity(listCtx, ActivityListARRSubscriptions, models.ListARRSubscriptionsInput{
			TenantID:      in.TenantID,
			EnvironmentID: in.EnvironmentID,
			Scope:         in.Scope,
			ScopeID:       in.ScopeID,
			Cursor:        cursor,
			Limit:         arrPageSize,
		}).Get(ctx, &pageRes)
		if err != nil {
			return nil, err
		}

		if len(pageRes.SubscriptionIDs) > 0 {
			batches := lo.Chunk(pageRes.SubscriptionIDs, arrBatchSize)
			pageProcessed, pageFailed, err := runARRBatches(batchCtx, in.TenantID, in.EnvironmentID, batches)
			if err != nil {
				return nil, err
			}
			processed += pageProcessed
			failedIDs = append(failedIDs, pageFailed...)
		}

		cursor = pageRes.NextCursor
		if !pageRes.HasMore {
			return &models.ARRComputeResult{
				ProcessedCount: processed,
				FailedIDs:      failedIDs,
			}, nil
		}
	}

	in.Cursor = cursor
	in.ProcessedCount = processed
	in.FailedIDs = failedIDs
	return nil, workflow.NewContinueAsNewError(ctx, ARRCompute, in)
}

func runARRBatches(ctx workflow.Context, tenantID, envID string, batches [][]string) (int, []string, error) {
	processed := 0
	var failedIDs []string

	for start := 0; start < len(batches); start += arrMaxConcurrentBatches {
		end := start + arrMaxConcurrentBatches
		if end > len(batches) {
			end = len(batches)
		}

		futures := make([]workflow.Future, 0, end-start)
		for _, batch := range batches[start:end] {
			f := workflow.ExecuteActivity(ctx, ActivityComputeARRBatch, models.ComputeARRBatchInput{
				TenantID:        tenantID,
				EnvironmentID:   envID,
				SubscriptionIDs: batch,
			})
			futures = append(futures, f)
		}

		for _, f := range futures {
			var res models.ComputeARRBatchResult
			if err := f.Get(ctx, &res); err != nil {
				return processed, failedIDs, err
			}
			processed += res.ProcessedCount
			failedIDs = append(failedIDs, res.FailedIDs...)
		}
	}

	return processed, failedIDs, nil
}
