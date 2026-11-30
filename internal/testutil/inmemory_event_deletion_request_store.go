package testutil

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/events"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// InMemoryEventDeletionRequestStore implements events.DeletionRequestRepository for tests.
type InMemoryEventDeletionRequestStore struct {
	*InMemoryStore[*events.DeletionRequest]
}

func NewInMemoryEventDeletionRequestStore() *InMemoryEventDeletionRequestStore {
	return &InMemoryEventDeletionRequestStore{
		InMemoryStore: NewInMemoryStore[*events.DeletionRequest](),
	}
}

func eventDeletionRequestFilterFn(ctx context.Context, r *events.DeletionRequest, filter interface{}) bool {
	if r == nil {
		return false
	}
	f, ok := filter.(*types.EventDeletionRequestFilter)
	if !ok {
		return true
	}

	if !CheckTenantFilter(ctx, r.TenantID) {
		return false
	}
	if !CheckEnvironmentFilter(ctx, r.EnvironmentID) {
		return false
	}
	if r.Status != types.StatusPublished {
		return false
	}

	if len(f.ExternalCustomerIDs) > 0 && !lo.Contains(f.ExternalCustomerIDs, r.ExternalCustomerID) {
		return false
	}
	if f.DeletionStatus != "" && r.DeletionStatus != f.DeletionStatus {
		return false
	}
	if f.PeriodStartLT != nil && !r.PeriodStart.Before(*f.PeriodStartLT) {
		return false
	}
	if f.PeriodEndGT != nil && !r.PeriodEnd.After(*f.PeriodEndGT) {
		return false
	}
	if f.Claimed != nil && (r.ClaimedAt != nil) != *f.Claimed {
		return false
	}
	if f.ClaimedOrStartedAtGT != nil && r.ClaimedAt == nil && !r.StartedAt.After(*f.ClaimedOrStartedAtGT) {
		return false
	}
	if f.StartedAtLT != nil && !r.StartedAt.Before(*f.StartedAtLT) {
		return false
	}

	return true
}

func (s *InMemoryEventDeletionRequestStore) CreateBulk(ctx context.Context, requests []*events.DeletionRequest) error {
	for _, req := range requests {
		if err := req.Validate(); err != nil {
			return err
		}
	}

	inProgress := types.NewNoLimitEventDeletionRequestFilter()
	inProgress.DeletionStatus = types.EventDeletionStatusDeleting
	inProgress.ExternalCustomerIDs = lo.Map(requests, func(r *events.DeletionRequest, _ int) string {
		return r.ExternalCustomerID
	})
	existing, err := s.ListAll(ctx, inProgress)
	if err != nil {
		return err
	}
	if len(existing) > 0 {
		return ierr.NewError("a deletion is already in progress for one of the customers in this request").
			WithReportableDetails(map[string]interface{}{
				"reason":               types.EventDeletionReasonDeletionInProgress,
				"external_customer_id": existing[0].ExternalCustomerID,
			}).
			Mark(ierr.ErrAlreadyExists)
	}

	for _, req := range requests {
		if req.TenantID == "" {
			req.TenantID = types.GetTenantID(ctx)
		}
		if req.EnvironmentID == "" {
			req.EnvironmentID = types.GetEnvironmentID(ctx)
		}
		if req.Status == "" {
			req.Status = types.StatusPublished
		}
		if err := s.InMemoryStore.Create(ctx, req.ID, req); err != nil {
			return err
		}
	}
	return nil
}

func (s *InMemoryEventDeletionRequestStore) ListAll(
	ctx context.Context,
	filter *types.EventDeletionRequestFilter,
) ([]*events.DeletionRequest, error) {
	if filter == nil {
		filter = types.NewNoLimitEventDeletionRequestFilter()
	}
	return s.InMemoryStore.List(ctx, filter, eventDeletionRequestFilterFn, nil)
}

func (s *InMemoryEventDeletionRequestStore) MarkTerminal(
	ctx context.Context,
	ids []string,
	status types.EventDeletionStatus,
	reason types.EventDeletionFailureReason,
) error {
	if len(ids) == 0 {
		return nil
	}

	rows, err := s.ListAll(ctx, types.NewNoLimitEventDeletionRequestFilter())
	if err != nil {
		return err
	}

	now := time.Now().UTC()
	for _, row := range rows {
		if !lo.Contains(ids, row.ID) || row.DeletionStatus != types.EventDeletionStatusDeleting {
			continue
		}
		row.DeletionStatus = status
		if status == types.EventDeletionStatusCompleted {
			row.CompletedAt = &now
			row.LastError = nil
		} else {
			row.FailedAt = &now
			row.FailureReason = lo.ToPtr(reason.String())
		}
		if err := s.InMemoryStore.Update(ctx, row.ID, row); err != nil {
			return err
		}
	}
	return nil
}

func (s *InMemoryEventDeletionRequestStore) FailUnclaimed(
	ctx context.Context,
	ids []string,
	reason types.EventDeletionFailureReason,
) error {
	rows, err := s.ListAll(ctx, types.NewNoLimitEventDeletionRequestFilter())
	if err != nil {
		return err
	}

	now := clock.Now()
	for _, row := range rows {
		if !lo.Contains(ids, row.ID) || row.DeletionStatus != types.EventDeletionStatusDeleting || row.ClaimedAt != nil {
			continue
		}
		row.DeletionStatus = types.EventDeletionStatusFailed
		row.FailedAt = &now
		row.FailureReason = lo.ToPtr(reason.String())
		if err := s.InMemoryStore.Update(ctx, row.ID, row); err != nil {
			return err
		}
	}
	return nil
}

func (s *InMemoryEventDeletionRequestStore) ListByRequestID(
	ctx context.Context,
	requestID string,
) ([]*events.DeletionRequest, error) {
	rows, err := s.ListAll(ctx, types.NewNoLimitEventDeletionRequestFilter())
	if err != nil {
		return nil, err
	}

	return lo.Filter(rows, func(row *events.DeletionRequest, _ int) bool {
		return row.RequestID == requestID
	}), nil
}

func (s *InMemoryEventDeletionRequestStore) Claim(
	ctx context.Context,
	requestID string,
	notBefore time.Time,
) (bool, error) {
	rows, err := s.ListByRequestID(ctx, requestID)
	if err != nil {
		return false, err
	}
	if len(rows) == 0 {
		return false, nil
	}

	allClaimed := lo.EveryBy(rows, func(row *events.DeletionRequest) bool {
		return row.DeletionStatus == types.EventDeletionStatusDeleting && row.ClaimedAt != nil
	})
	if allClaimed {
		return true, nil
	}

	claimable := lo.EveryBy(rows, func(row *events.DeletionRequest) bool {
		if row.DeletionStatus != types.EventDeletionStatusDeleting {
			return false
		}
		if row.ClaimedAt != nil {
			return true
		}
		return row.FailureReason == nil && row.StartedAt.After(notBefore)
	})
	if !claimable {
		return false, nil
	}

	now := clock.Now()
	for _, row := range rows {
		if row.ClaimedAt != nil {
			continue
		}
		row.ClaimedAt = &now
		if err := s.InMemoryStore.Update(ctx, row.ID, row); err != nil {
			return false, err
		}
	}

	return true, nil
}

func (s *InMemoryEventDeletionRequestStore) UpdateProgress(
	ctx context.Context,
	requestID string,
	progress *events.DeletionProgress,
) error {
	rows, err := s.ListByRequestID(ctx, requestID)
	if err != nil {
		return err
	}

	for _, row := range rows {
		if progress.Step != nil {
			row.Step = *progress.Step
		}
		if progress.ManifestRows != nil {
			row.ManifestRows = *progress.ManifestRows
		}
		if progress.DeletedMeterUsageRows != nil {
			row.DeletedMeterUsageRows = *progress.DeletedMeterUsageRows
		}
		if progress.MutationAttempts != nil {
			row.MutationAttempts = progress.MutationAttempts
		}
		if progress.Recheck != nil {
			row.Recheck = progress.Recheck
		}
		if progress.LastError != nil {
			row.LastError = progress.LastError
		}
		if progress.ClearLastError {
			row.LastError = nil
		}
		if err := s.InMemoryStore.Update(ctx, row.ID, row); err != nil {
			return err
		}
	}

	return nil
}
