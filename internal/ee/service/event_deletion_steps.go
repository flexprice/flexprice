package service

import (
	"context"
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/events"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

const (
	mutationPollInterval = 5 * time.Second
	mutationFailingGrace = 15 * time.Minute
)

// Named customers only, never fenced.
func (s *eventDeletionService) scopeFor(rows []*events.DeletionRequest) (*events.MeterUsageQueryParams, events.ManifestRef) {
	first := rows[0]

	scope := &events.MeterUsageQueryParams{
		TenantID:            first.TenantID,
		EnvironmentID:       first.EnvironmentID,
		ExternalCustomerIDs: first.NamedCustomerIDs,
		MeterIDs:            first.MeterIDs,
		IDs:                 first.EventIDs,
		StartTime:           first.PeriodStart.UTC(),
		EndTime:             first.PeriodEnd.UTC(),
	}

	ref := events.ManifestRef{
		TenantID:      first.TenantID,
		EnvironmentID: first.EnvironmentID,
		RequestID:     first.RequestID,
	}

	return scope, ref
}

func (s *eventDeletionService) loadRows(ctx context.Context, requestID string) ([]*events.DeletionRequest, error) {
	rows, err := s.EventDeletionRequestRepo.ListByRequestID(ctx, requestID)
	if err != nil {
		return nil, err
	}

	if len(rows) == 0 {
		return nil, ierr.NewError("event deletion request not found").
			WithHint("No deletion request exists with this id").
			WithReportableDetails(map[string]interface{}{"request_id": requestID}).
			Mark(ierr.ErrNotFound)
	}

	return rows, nil
}

func (s *eventDeletionService) setStep(ctx context.Context, requestID string, step types.EventDeletionStep) error {
	return s.EventDeletionRequestRepo.UpdateProgress(ctx, requestID, &events.DeletionProgress{Step: &step})
}

func (s *eventDeletionService) Claim(ctx context.Context, requestID string) (bool, error) {
	rows, err := s.EventDeletionRequestRepo.ListByRequestID(ctx, requestID)
	if err != nil {
		return false, err
	}

	if len(rows) == 0 {
		return false, nil
	}

	claimed, err := s.EventDeletionRequestRepo.Claim(ctx, requestID, clock.Now().Add(-abandonAge))
	if err != nil || !claimed {
		return false, err
	}

	if err := s.setStep(ctx, requestID, types.EventDeletionStepClaiming); err != nil {
		return false, err
	}

	return true, nil
}

func (s *eventDeletionService) Record(ctx context.Context, requestID string) (bool, error) {
	rows, err := s.loadRows(ctx, requestID)
	if err != nil {
		return false, err
	}

	first := rows[0]
	if first.ManifestRecordedAt != nil {
		return false, nil
	}

	if err := s.setStep(ctx, requestID, types.EventDeletionStepRecording); err != nil {
		return false, err
	}

	scope, ref := s.scopeFor(rows)

	counts, err := s.EventDeletionLogRepo.CountTargets(ctx, scope, ref)
	if err != nil {
		return false, err
	}

	if counts.Events > events.MaxEventsPerRequest {
		return s.refuse(ctx, rows, ref, types.EventDeletionReasonTooManyEvents)
	}

	if len(scope.MeterIDs) > 0 {
		stranded, err := s.EventDeletionLogRepo.CountStrandedMeters(ctx, scope)
		if err != nil {
			return false, err
		}

		if stranded.EventCount > 0 {
			return s.refuse(ctx, rows, ref, types.EventDeletionReasonMultipleMetersPerEvent)
		}
	}

	now := clock.Now()
	stamp := events.DeletionStamp{
		RequestID:   requestID,
		DeletedBy:   first.CreatedBy,
		DeletedAt:   now,
		SkipPayload: first.SkipPayload,
	}

	if _, err := s.EventDeletionLogRepo.RecordManifest(ctx, scope, stamp); err != nil {
		return false, err
	}

	manifestRows, err := s.EventDeletionLogRepo.CountManifest(ctx, ref)
	if err != nil {
		return false, err
	}

	progress := &events.DeletionProgress{
		ManifestRecordedAt:    lo.ToPtr(now),
		ManifestRows:          &manifestRows,
		DeletedEvents:         &counts.Events,
		DeletedMeterUsageRows: &counts.MeterUsageRows,
	}

	return false, s.EventDeletionRequestRepo.UpdateProgress(ctx, requestID, progress)
}

func (s *eventDeletionService) refuse(
	ctx context.Context,
	rows []*events.DeletionRequest,
	ref events.ManifestRef,
	reason types.EventDeletionFailureReason,
) (bool, error) {
	if err := s.EventDeletionLogRepo.DeleteManifest(ctx, ref); err != nil {
		return false, err
	}

	ids := lo.Map(rows, func(row *events.DeletionRequest, _ int) string { return row.ID })
	err := s.EventDeletionRequestRepo.MarkTerminal(ctx, ids, types.EventDeletionStatusFailed, reason)
	if err != nil {
		return false, err
	}

	s.Logger.Info(ctx, "event deletion refused", "request_id", ref.RequestID, "reason", reason)
	return true, nil
}

func (s *eventDeletionService) DeleteFrom(ctx context.Context, requestID string, table events.DeletionTable) error {
	rows, err := s.loadRows(ctx, requestID)
	if err != nil {
		return err
	}

	first := rows[0]
	if first.ManifestRecordedAt == nil {
		return ierr.NewError("manifest is not recorded yet").
			WithHint("Record the manifest before deleting").
			WithReportableDetails(map[string]interface{}{"request_id": requestID}).
			Mark(ierr.ErrInvalidOperation)
	}

	step := types.EventDeletionStepDeletingMeterUsage
	if table == events.DeletionTableEvents {
		step = types.EventDeletionStepDeletingEvents
	}

	if err := s.setStep(ctx, requestID, step); err != nil {
		return err
	}

	if first.ManifestRows == 0 {
		return nil
	}

	scope, ref := s.scopeFor(rows)

	recorded, err := s.EventDeletionLogRepo.CountManifest(ctx, ref)
	if err != nil {
		return err
	}

	if recorded < first.ManifestRows {
		return ierr.NewError("manifest rows are not all visible yet").
			WithHint("Retry once the manifest replicates").
			WithReportableDetails(map[string]interface{}{
				"request_id": requestID,
				"expected":   first.ManifestRows,
				"found":      recorded,
			}).
			Mark(ierr.ErrDatabase)
	}

	return s.driveMutation(ctx, requestID, table, scope, ref, first.MutationAttempts[string(table)])
}

func deletionMarker(requestID string, table events.DeletionTable, attempt int) string {
	return fmt.Sprintf("%s:%s:%d", requestID, table, attempt)
}

func (s *eventDeletionService) driveMutation(
	ctx context.Context,
	requestID string,
	table events.DeletionTable,
	scope *events.MeterUsageQueryParams,
	ref events.ManifestRef,
	attempt int,
) error {
	repo := s.EventDeletionLogRepo

	for {
		marker := deletionMarker(requestID, table, attempt)

		status, err := repo.GetMutationStatus(ctx, table, marker)
		if err != nil {
			return err
		}

		switch status.State {
		case events.MutationDone:
			return nil

		case events.MutationFailing:
			stuck := status.FailingSince != nil && clock.Now().Sub(*status.FailingSince) > s.failingGrace
			if stuck {
				if err := repo.KillMutation(ctx, table, marker); err != nil {
					return err
				}

				attempt++
				if err := s.saveAttempt(ctx, requestID, table, attempt); err != nil {
					return err
				}

				if err := s.submitWhenClear(ctx, table, scope, ref, deletionMarker(requestID, table, attempt)); err != nil {
					return err
				}
				continue
			}

		case events.MutationAbsent:
			if err := s.submitWhenClear(ctx, table, scope, ref, marker); err != nil {
				return err
			}
			continue
		}

		if err := sleepCtx(ctx, s.mutationPoll); err != nil {
			return err
		}
	}
}

func (s *eventDeletionService) saveAttempt(ctx context.Context, requestID string, table events.DeletionTable, attempt int) error {
	rows, err := s.loadRows(ctx, requestID)
	if err != nil {
		return err
	}

	attempts := make(map[string]int, len(rows[0].MutationAttempts)+1)
	for key, value := range rows[0].MutationAttempts {
		attempts[key] = value
	}
	attempts[string(table)] = attempt

	return s.EventDeletionRequestRepo.UpdateProgress(ctx, requestID, &events.DeletionProgress{MutationAttempts: attempts})
}

func (s *eventDeletionService) submitWhenClear(
	ctx context.Context,
	table events.DeletionTable,
	scope *events.MeterUsageQueryParams,
	ref events.ManifestRef,
	marker string,
) error {
	for {
		running, err := s.EventDeletionLogRepo.OtherDeletionRunning(ctx, table, marker)
		if err != nil {
			return err
		}

		if !running {
			return s.EventDeletionLogRepo.SubmitDelete(ctx, table, scope, ref, marker)
		}

		if err := sleepCtx(ctx, s.mutationPoll); err != nil {
			return err
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s *eventDeletionService) NoteFailure(ctx context.Context, requestID string, step types.EventDeletionStep, code string) error {
	progress := &events.DeletionProgress{
		Step:              &step,
		LastError:         &code,
		IncrementAttempts: true,
	}

	if err := s.EventDeletionRequestRepo.UpdateProgress(ctx, requestID, progress); err != nil {
		return err
	}

	s.Logger.Error(ctx, "event deletion step failed", "error", code, "request_id", requestID, "step", step)
	return nil
}
