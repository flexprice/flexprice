package arr

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/flexprice/flexprice/internal/domain/subscription"
	domainsystemevent "github.com/flexprice/flexprice/internal/domain/systemevent"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/activity"
)

const defaultARRPageSize = 1000

// ARRActivities implements Temporal activities for bulk ARR computation.
type ARRActivities struct {
	subRepo         subscription.Repository
	systemEventRepo domainsystemevent.Repository
	arrService      service.ARRService
	logger          *logger.Logger
}

// NewARRActivities constructs ARRActivities with its repository and service dependencies.
func NewARRActivities(
	subRepo subscription.Repository,
	systemEventRepo domainsystemevent.Repository,
	arrService service.ARRService,
	logger *logger.Logger,
) *ARRActivities {
	return &ARRActivities{
		subRepo:         subRepo,
		systemEventRepo: systemEventRepo,
		arrService:      arrService,
		logger:          logger,
	}
}

func (a *ARRActivities) StartARRBackfills(ctx context.Context) error {
	targets, err := a.arrService.ListEnabledEnvironments(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, target := range targets {
		envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, target.TenantID), target.EnvironmentID)
		if _, _, err := a.arrService.StartBackfill(envCtx, false); err != nil {
			a.logger.Error(envCtx, "failed to start ARR backfill for environment", "error", err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ListARRSubscriptions returns one keyset-paginated page of subscription IDs for the given scope.
func (a *ARRActivities) ListARRSubscriptions(ctx context.Context, in models.ListARRSubscriptionsInput) (*models.ListARRSubscriptionsResult, error) {
	ctx = types.SetEnvironmentID(types.SetTenantID(ctx, in.TenantID), in.EnvironmentID)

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

type arrBatchHeartbeat struct {
	LastID    string   `json:"last_id"`
	FailedIDs []string `json:"failed_ids,omitempty"`
}

// ComputeARRBatch recomputes ARR facts for a batch of subscriptions, heartbeating each completed ID
// so retries resume after the last completed subscription. Per-subscription errors are logged and
// returned in FailedIDs instead of aborting the batch.
func (a *ARRActivities) ComputeARRBatch(ctx context.Context, in models.ComputeARRBatchInput) (*models.ComputeARRBatchResult, error) {
	ctx = types.SetEnvironmentID(types.SetTenantID(ctx, in.TenantID), in.EnvironmentID)

	startIdx := 0
	var failedIDs []string
	if activity.HasHeartbeatDetails(ctx) {
		var hb arrBatchHeartbeat
		if err := activity.GetHeartbeatDetails(ctx, &hb); err == nil && hb.LastID != "" {
			failedIDs = hb.FailedIDs
			for i, id := range in.SubscriptionIDs {
				if id == hb.LastID {
					startIdx = i + 1
					break
				}
			}
		}
	}

	processed := startIdx

	for _, subID := range in.SubscriptionIDs[startIdx:] {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		if err := a.arrService.ComputeSubscription(ctx, subID); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			a.logger.Error(ctx, "failed to compute ARR for subscription",
				"subscription_id", subID,
				"error", err,
			)
			failedIDs = append(failedIDs, subID)
		}

		processed++
		activity.RecordHeartbeat(ctx, arrBatchHeartbeat{LastID: subID, FailedIDs: failedIDs})
	}

	return &models.ComputeARRBatchResult{
		ProcessedCount: processed,
		FailedIDs:      failedIDs,
	}, nil
}

// ResolveARRReplayTargets pages system_events in [WindowStart, WindowEnd) and extracts deduplicated
// direct subscription IDs and bulk plan/addon targets for ARR replay.
func (a *ARRActivities) ResolveARRReplayTargets(ctx context.Context, in models.ResolveARRReplayTargetsInput) (*models.ResolveARRReplayTargetsResult, error) {
	if a.systemEventRepo == nil {
		return nil, ierr.NewError("system event repository not configured").
			WithHint("System event repository is required for ARR replay").
			Mark(ierr.ErrInternal)
	}

	ctx = types.WithForceWriter(ctx)
	ctx = types.SetEnvironmentID(types.SetTenantID(ctx, in.TenantID), in.EnvironmentID)

	limit := in.Limit
	if limit <= 0 {
		limit = defaultARRPageSize
	}

	events, err := a.systemEventRepo.ListByWindow(ctx, in.WindowStart, in.WindowEnd, types.ARRTriggerWebhookEvents, in.AfterID, limit+1)
	if err != nil {
		return nil, err
	}

	hasMore := len(events) > limit
	if hasMore {
		events = events[:limit]
	}

	nextCursor := ""
	if len(events) > 0 {
		nextCursor = events[len(events)-1].ID
	}

	seenSubs := make(map[string]struct{}, len(events))
	seenBulk := make(map[models.ARRReplayBulkTarget]struct{})
	var subIDs []string
	var bulkTargets []models.ARRReplayBulkTarget

	for _, ev := range events {
		if ev == nil || ev.Payload == nil {
			continue
		}
		rawPayload, err := json.Marshal(ev.Payload)
		if err != nil {
			a.logger.Error(ctx, "failed to marshal system event payload during ARR replay, skipping",
				"event_id", ev.ID,
				"event_name", ev.EventName,
				"error", err,
			)
			continue
		}

		subID, scope, scopeID, err := a.arrService.ResolveEventTarget(ctx, ev.EventName, rawPayload)
		if err != nil {
			return nil, err
		}
		if subID != "" {
			if _, exists := seenSubs[subID]; !exists {
				seenSubs[subID] = struct{}{}
				subIDs = append(subIDs, subID)
			}
			continue
		}
		if scope != "" && scopeID != "" {
			target := models.ARRReplayBulkTarget{Scope: scope, ScopeID: scopeID}
			if _, exists := seenBulk[target]; !exists {
				seenBulk[target] = struct{}{}
				bulkTargets = append(bulkTargets, target)
			}
		}
	}

	return &models.ResolveARRReplayTargetsResult{
		SubscriptionIDs: subIDs,
		BulkTargets:     bulkTargets,
		NextCursor:      nextCursor,
		HasMore:         hasMore,
	}, nil
}
