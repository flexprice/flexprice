package workflows

import (
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	ActivityStartARRBackfills       = "StartARRBackfills"
	ActivityListARRSubscriptions    = "ListARRSubscriptions"
	ActivityComputeARRBatch         = "ComputeARRBatch"
	ActivityResolveARRReplayTargets = "ResolveARRReplayTargets"

	arrPageSize             = 1000
	arrBatchSize            = 100
	arrMaxConcurrentBatches = 5
	arrPagesPerRun          = 50
	arrMaxFailedIDs         = 1000
)

func ARRBackfillWorkflow(ctx workflow.Context) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 10 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    10 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    2 * time.Minute,
			MaximumAttempts:    3,
		},
	})
	return workflow.ExecuteActivity(ctx, ActivityStartARRBackfills).Get(ctx, nil)
}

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

	if in.Scope == types.ARRComputeScopeEnvironment && in.BackfillStartedAt == nil {
		startedAt := workflow.GetInfo(ctx).WorkflowStartTime
		in.BackfillStartedAt = &startedAt
	}

	res := &models.ARRComputeResult{
		ProcessedCount: in.ProcessedCount,
		FailedCount:    in.FailedCount,
		FailedIDs:      append([]string(nil), in.FailedIDs...),
	}
	pagesUsed := 0
	cursor := in.Cursor
	eventsDone := in.ReplayEventsDone
	targets := append([]models.ARRReplayBulkTarget(nil), in.ReplayBulkTargets...)

	if in.Scope != types.ARRComputeScopeReplay {
		targets = []models.ARRReplayBulkTarget{{Scope: in.Scope, ScopeID: in.ScopeID}}
	} else if !eventsDone {
		var err error
		cursor, eventsDone, targets, pagesUsed, err = runARRReplayEvents(ctx, listCtx, batchCtx, in, cursor, targets, res)
		if err != nil {
			return nil, err
		}
		if !eventsDone {
			in.Cursor = cursor
			in.ReplayEventsDone = false
			in.ReplayBulkTargets = targets
			in.ProcessedCount = res.ProcessedCount
			in.FailedCount = res.FailedCount
			in.FailedIDs = res.FailedIDs
			return nil, workflow.NewContinueAsNewError(ctx, ARRCompute, in)
		}
	}

	for len(targets) > 0 {
		remaining := arrPagesPerRun - pagesUsed
		if remaining <= 0 {
			break
		}

		nextCursor, done, used, err := runARRScopePages(ctx, listCtx, batchCtx, in.TenantID, in.EnvironmentID, targets[0], cursor, remaining, res)
		if err != nil {
			return nil, err
		}
		pagesUsed += used
		if !done {
			cursor = nextCursor
			break
		}
		targets = targets[1:]
		cursor = ""
	}

	if len(targets) == 0 {
		if res.FailedCount > 0 {
			return res, ierr.NewErrorf("ARR %s failed for one or more subscriptions", in.Scope).
				WithHint("Some subscriptions failed during ARR compute; retry once the underlying error is resolved").
				WithReportableDetails(map[string]interface{}{"failed_count": res.FailedCount}).
				Mark(ierr.ErrInternal)
		}
		return res, nil
	}

	in.Cursor = cursor
	in.ProcessedCount = res.ProcessedCount
	in.FailedCount = res.FailedCount
	in.FailedIDs = res.FailedIDs
	if in.Scope == types.ARRComputeScopeReplay {
		in.ReplayEventsDone = true
		in.ReplayBulkTargets = targets
	}
	return nil, workflow.NewContinueAsNewError(ctx, ARRCompute, in)
}

func runARRScopePages(
	ctx, listCtx, batchCtx workflow.Context,
	tenantID, envID string,
	target models.ARRReplayBulkTarget,
	cursor string,
	maxPages int,
	res *models.ARRComputeResult,
) (nextCursor string, done bool, pagesUsed int, err error) {
	for pagesUsed < maxPages {
		var pageRes models.ListARRSubscriptionsResult
		err = workflow.ExecuteActivity(listCtx, ActivityListARRSubscriptions, models.ListARRSubscriptionsInput{
			TenantID:      tenantID,
			EnvironmentID: envID,
			Scope:         target.Scope,
			ScopeID:       target.ScopeID,
			Cursor:        cursor,
			Limit:         arrPageSize,
		}).Get(ctx, &pageRes)
		if err != nil {
			return cursor, false, pagesUsed, err
		}

		if err = runARRBatches(batchCtx, tenantID, envID, pageRes.SubscriptionIDs, res); err != nil {
			return cursor, false, pagesUsed, err
		}

		pagesUsed++
		cursor = pageRes.NextCursor
		if !pageRes.HasMore {
			return "", true, pagesUsed, nil
		}
	}

	return cursor, false, pagesUsed, nil
}

func runARRReplayEvents(
	ctx, listCtx, batchCtx workflow.Context,
	in models.ARRComputeInput,
	cursor string,
	bulkTargets []models.ARRReplayBulkTarget,
	res *models.ARRComputeResult,
) (nextCursor string, done bool, targets []models.ARRReplayBulkTarget, pagesUsed int, err error) {
	seenBulk := make(map[models.ARRReplayBulkTarget]struct{}, len(bulkTargets))
	for _, target := range bulkTargets {
		seenBulk[target] = struct{}{}
	}
	seenSubs := make(map[string]struct{})

	for pagesUsed < arrPagesPerRun {
		var pageRes models.ResolveARRReplayTargetsResult
		err = workflow.ExecuteActivity(listCtx, ActivityResolveARRReplayTargets, models.ResolveARRReplayTargetsInput{
			TenantID:      in.TenantID,
			EnvironmentID: in.EnvironmentID,
			WindowStart:   *in.WindowStart,
			WindowEnd:     *in.WindowEnd,
			AfterID:       cursor,
			Limit:         arrPageSize,
		}).Get(ctx, &pageRes)
		if err != nil {
			return cursor, false, bulkTargets, pagesUsed, err
		}

		freshSubs := appendUnique(nil, seenSubs, pageRes.SubscriptionIDs)
		if err = runARRBatches(batchCtx, in.TenantID, in.EnvironmentID, freshSubs, res); err != nil {
			return cursor, false, bulkTargets, pagesUsed, err
		}
		bulkTargets = appendUnique(bulkTargets, seenBulk, pageRes.BulkTargets)

		pagesUsed++
		if !pageRes.HasMore {
			return "", true, bulkTargets, pagesUsed, nil
		}
		cursor = pageRes.NextCursor
	}

	return cursor, false, bulkTargets, pagesUsed, nil
}

func runARRBatches(ctx workflow.Context, tenantID, envID string, subscriptionIDs []string, res *models.ARRComputeResult) error {
	if len(subscriptionIDs) == 0 {
		return nil
	}

	batches := lo.Chunk(subscriptionIDs, arrBatchSize)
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
			var batchRes models.ComputeARRBatchResult
			if err := f.Get(ctx, &batchRes); err != nil {
				return err
			}
			res.ProcessedCount += batchRes.ProcessedCount
			res.FailedCount += len(batchRes.FailedIDs)
			if remaining := arrMaxFailedIDs - len(res.FailedIDs); remaining > 0 {
				if len(batchRes.FailedIDs) > remaining {
					res.FailedIDs = append(res.FailedIDs, batchRes.FailedIDs[:remaining]...)
				} else {
					res.FailedIDs = append(res.FailedIDs, batchRes.FailedIDs...)
				}
			}
		}
	}

	return nil
}

func appendUnique[T comparable](dst []T, seen map[T]struct{}, items []T) []T {
	for _, item := range items {
		if _, exists := seen[item]; exists {
			continue
		}
		seen[item] = struct{}{}
		dst = append(dst, item)
	}
	return dst
}
