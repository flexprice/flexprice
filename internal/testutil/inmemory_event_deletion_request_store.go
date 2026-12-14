package testutil

import (
	"context"
	"sort"
	"time"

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
	if f.StartedAtLT != nil && !r.StartedAt.Before(*f.StartedAtLT) {
		return false
	}
	if f.CompletedAtLT != nil && (r.CompletedAt == nil || !r.CompletedAt.Before(*f.CompletedAtLT)) {
		return false
	}
	if f.HasLastError != nil && (r.LastError != nil) != *f.HasLastError {
		return false
	}
	if f.Rechecked != nil && (r.Recheck != nil) != *f.Rechecked {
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

func (s *InMemoryEventDeletionRequestStore) ListRequests(
	ctx context.Context,
	filter *types.EventDeletionRequestFilter,
) ([]*events.DeletionRequest, int, error) {
	if filter == nil {
		filter = types.NewNoLimitEventDeletionRequestFilter()
	}

	unpaged := *filter
	unpaged.QueryFilter = types.NewNoLimitQueryFilter()
	unpaged.DeletionStatus = ""
	rows, err := s.InMemoryStore.List(ctx, &unpaged, eventDeletionRequestFilterFn, nil)
	if err != nil {
		return nil, 0, err
	}

	matching := make(map[string]bool)
	for _, row := range rows {
		if legMatchesRequestFilter(row, filter) {
			matching[row.RequestID] = true
		}
	}

	var requestIDs []string
	startedAt := make(map[string]time.Time)
	legs := make(map[string][]*events.DeletionRequest)
	for _, row := range rows {
		if !matching[row.RequestID] {
			continue
		}
		if _, seen := startedAt[row.RequestID]; !seen {
			requestIDs = append(requestIDs, row.RequestID)
			startedAt[row.RequestID] = row.StartedAt
		}
		if row.StartedAt.Before(startedAt[row.RequestID]) {
			startedAt[row.RequestID] = row.StartedAt
		}
		legs[row.RequestID] = append(legs[row.RequestID], row)
	}

	sort.Slice(requestIDs, func(i, j int) bool {
		a, b := requestIDs[i], requestIDs[j]
		if !startedAt[a].Equal(startedAt[b]) {
			return startedAt[a].After(startedAt[b])
		}
		return a > b
	})

	total := len(requestIDs)
	offset := filter.GetOffset()
	if offset >= total {
		return nil, total, nil
	}
	requestIDs = requestIDs[offset:]
	if filter.QueryFilter != nil && !filter.IsUnlimited() && filter.GetLimit() < len(requestIDs) {
		requestIDs = requestIDs[:filter.GetLimit()]
	}

	var page []*events.DeletionRequest
	for _, id := range requestIDs {
		page = append(page, legs[id]...)
	}
	return page, total, nil
}

func legMatchesRequestFilter(row *events.DeletionRequest, filter *types.EventDeletionRequestFilter) bool {
	if filter.DeletionStatus != "" && row.DeletionStatus != filter.DeletionStatus {
		return false
	}

	if filter.ExternalCustomerID != "" &&
		row.ExternalCustomerID != filter.ExternalCustomerID &&
		!lo.Contains(row.ExternalCustomerIDs, filter.ExternalCustomerID) {
		return false
	}

	if len(filter.FeatureIDs) > 0 && !lo.Some(row.FeatureIDs, filter.FeatureIDs) {
		return false
	}

	if filter.StartTime != nil && row.StartedAt.Before(*filter.StartTime) {
		return false
	}
	if filter.EndTime != nil && !row.StartedAt.Before(*filter.EndTime) {
		return false
	}

	return true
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
		if progress.ManifestEvents != nil {
			row.ManifestEvents = *progress.ManifestEvents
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
