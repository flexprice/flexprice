package arr

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/activity"
)

const defaultARRPageSize = 1000

// ARRActivities implements Temporal activities for bulk ARR computation.
type ARRActivities struct {
	subRepo    subscription.Repository
	arrService service.ARRService
	logger     *logger.Logger
}

// NewARRActivities constructs ARRActivities with its repository and service dependencies.
func NewARRActivities(
	subRepo subscription.Repository,
	arrService service.ARRService,
	logger *logger.Logger,
) *ARRActivities {
	return &ARRActivities{
		subRepo:    subRepo,
		arrService: arrService,
		logger:     logger,
	}
}

// ListARRSubscriptions returns one keyset-paginated page of subscription IDs for the given scope.
func (a *ARRActivities) ListARRSubscriptions(ctx context.Context, in models.ListARRSubscriptionsInput) (*models.ListARRSubscriptionsResult, error) {
	ctx = context.WithValue(ctx, types.CtxTenantID, in.TenantID)
	ctx = context.WithValue(ctx, types.CtxEnvironmentID, in.EnvironmentID)

	limit := in.Limit
	if limit <= 0 {
		limit = defaultARRPageSize
	}

	ids, err := a.subRepo.ListIDsForARRScope(ctx, in.Scope, in.ScopeID, in.Cursor, limit+1)
	if err != nil {
		return nil, err
	}

	hasMore := len(ids) > limit
	if hasMore {
		ids = ids[:limit]
	}

	nextCursor := ""
	if len(ids) > 0 {
		nextCursor = ids[len(ids)-1]
	}

	return &models.ListARRSubscriptionsResult{
		SubscriptionIDs: ids,
		NextCursor:      nextCursor,
		HasMore:         hasMore,
	}, nil
}

// ComputeARRBatch recomputes ARR facts for a batch of subscriptions, heartbeating each completed ID
// so retries resume after the last completed subscription. Per-subscription errors are logged and
// returned in FailedIDs instead of aborting the batch.
func (a *ARRActivities) ComputeARRBatch(ctx context.Context, in models.ComputeARRBatchInput) (*models.ComputeARRBatchResult, error) {
	ctx = context.WithValue(ctx, types.CtxTenantID, in.TenantID)
	ctx = context.WithValue(ctx, types.CtxEnvironmentID, in.EnvironmentID)

	startIdx := 0
	if activity.HasHeartbeatDetails(ctx) {
		var lastID string
		if err := activity.GetHeartbeatDetails(ctx, &lastID); err == nil && lastID != "" {
			for i, id := range in.SubscriptionIDs {
				if id == lastID {
					startIdx = i + 1
					break
				}
			}
		}
	}

	processed := startIdx
	var failedIDs []string

	for _, subID := range in.SubscriptionIDs[startIdx:] {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		if err := a.arrService.ComputeSubscription(ctx, subID); err != nil {
			a.logger.Error(ctx, "failed to compute ARR for subscription",
				"subscription_id", subID,
				"error", err,
			)
			failedIDs = append(failedIDs, subID)
		}

		processed++
		activity.RecordHeartbeat(ctx, subID)
	}

	return &models.ComputeARRBatchResult{
		ProcessedCount: processed,
		FailedIDs:      failedIDs,
	}, nil
}
