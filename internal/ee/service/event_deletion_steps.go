package service

import (
	"context"
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/meterusagecheckpoint"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

const (
	mutationPollInterval = 5 * time.Second
	mutationFailingGrace = 15 * time.Minute
	dedupReleasePageSize = 10_000

	maxMutationAttempts = 3

	mutationFailingCode = "MUTATION_FAILING"
	strandedMeterCode   = "STRANDED_METER"

	manifestNotReplicatedCode = "MANIFEST_NOT_REPLICATED"
)

// Named customers only, never fenced.
func (s *eventDeletionService) scopeFor(ctx context.Context, rows []*events.DeletionRequest) (*events.MeterUsageQueryParams, events.ManifestRef, error) {
	first := rows[0]

	meterIDs, err := s.resolveMeterIDs(ctx, first.FeatureIDs)
	if err != nil {
		return nil, events.ManifestRef{}, err
	}

	scope := &events.MeterUsageQueryParams{
		TenantID:            first.TenantID,
		EnvironmentID:       first.EnvironmentID,
		ExternalCustomerIDs: first.ExternalCustomerIDs,
		MeterIDs:            meterIDs,
		IDs:                 first.EventIDs,
		StartTime:           first.PeriodStart.UTC(),
		EndTime:             first.PeriodEnd.UTC(),
	}

	ref := events.ManifestRef{
		TenantID:      first.TenantID,
		EnvironmentID: first.EnvironmentID,
		RequestID:     first.RequestID,
	}

	return scope, ref, nil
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

func (s *eventDeletionService) Record(ctx context.Context, requestID string) (bool, error) {
	rows, err := s.loadRows(ctx, requestID)
	if err != nil {
		return false, err
	}

	first := rows[0]
	if first.Step.Recorded() {
		return false, nil
	}

	if err := s.setStep(ctx, requestID, types.EventDeletionStepRecording); err != nil {
		return false, err
	}

	scope, ref, err := s.scopeFor(ctx, rows)
	if err != nil {
		return false, err
	}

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

	if err := s.requireReplicatedManifest(ctx, requestID); err != nil {
		return false, err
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

	manifest, err := s.EventDeletionLogRepo.CountManifest(ctx, ref)
	if err != nil {
		return false, err
	}

	progress := &events.DeletionProgress{
		Step:                  lo.ToPtr(types.EventDeletionStepDeletingMeterUsage),
		ManifestRows:          &manifest.Rows,
		ManifestEvents:        &manifest.Events,
		DeletedMeterUsageRows: &counts.MeterUsageRows,
	}

	return false, s.EventDeletionRequestRepo.UpdateProgress(ctx, requestID, progress)
}

func (s *eventDeletionService) requireReplicatedManifest(ctx context.Context, requestID string) error {
	repo := s.EventDeletionLogRepo

	manifest, err := repo.TableReplication(ctx, events.DeletedEventsLogsTable)
	if err != nil {
		return err
	}

	if manifest.Replicated {
		return nil
	}

	for _, table := range []events.DeletionTable{events.DeletionTableEvents, events.DeletionTableMeterUsage} {
		data, err := repo.TableReplication(ctx, string(table))
		if err != nil {
			return err
		}

		if !data.Replicated {
			continue
		}

		if err := s.NoteFailure(ctx, requestID, types.EventDeletionStepRecording, manifestNotReplicatedCode); err != nil {
			return err
		}

		return ierr.WithError(types.ErrEventDeletionFailureNoted).
			WithHint("The deletion manifest table must be replicated like the data tables").
			WithReportableDetails(map[string]interface{}{"request_id": requestID, "table": string(table)}).
			Mark(ierr.ErrInvalidOperation)
	}

	return nil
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
	if !first.Step.Recorded() {
		return notRecordedError(requestID)
	}

	if err := s.setStep(ctx, requestID, deletionStep(table)); err != nil {
		return err
	}

	scope, ref, err := s.scopeFor(ctx, rows)
	if err != nil {
		return err
	}

	// ClickHouse is the truth; the stored count can lag a late append.
	manifest, err := s.requireManifestVisible(ctx, first, ref)
	if err != nil {
		return err
	}

	if manifest.Rows == 0 {
		return nil
	}

	return s.driveMutation(ctx, requestID, table, scope, ref, first.MutationAttempts[string(table)])
}

func (s *eventDeletionService) requireManifestVisible(
	ctx context.Context,
	first *events.DeletionRequest,
	ref events.ManifestRef,
) (events.ManifestCounts, error) {
	recorded, err := s.EventDeletionLogRepo.CountManifest(ctx, ref)
	if err != nil {
		return events.ManifestCounts{}, err
	}

	if recorded.Rows >= first.ManifestRows {
		return recorded, nil
	}

	return events.ManifestCounts{}, ierr.NewError("manifest rows are not all visible yet").
		WithHint("Retry once the manifest replicates").
		WithReportableDetails(map[string]interface{}{
			"request_id": first.RequestID,
			"expected":   first.ManifestRows,
			"found":      recorded.Rows,
		}).
		Mark(ierr.ErrDatabase)
}

func notRecordedError(requestID string) error {
	return ierr.NewError("manifest is not recorded yet").
		WithHint("Record the manifest before deleting").
		WithReportableDetails(map[string]interface{}{"request_id": requestID}).
		Mark(ierr.ErrInvalidOperation)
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

	var failingSeen time.Time
	replacements := 0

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
			now := clock.Now()
			if failingSeen.IsZero() {
				failingSeen = now
				if err := s.NoteFailure(ctx, requestID, deletionStep(table), mutationFailingCode); err != nil {
					return err
				}

				s.Logger.Error(ctx, "event deletion mutation is failing",
					"error", mutationFailingCode,
					"request_id", requestID,
					"table", string(table),
				)
			}

			if now.Sub(failingSeen) >= s.failingGrace {
				if err := repo.KillMutation(ctx, table, marker); err != nil {
					return err
				}

				if replacements >= maxMutationAttempts {
					return s.abandonMutation(ctx, requestID, table)
				}

				replacements++
				attempt++
				failingSeen = time.Time{}
				if err := s.saveAttempt(ctx, requestID, table, attempt); err != nil {
					return err
				}

				if err := s.submitWhenClear(ctx, requestID, table, scope, ref, deletionMarker(requestID, table, attempt)); err != nil {
					return err
				}
			}

		case events.MutationAbsent:
			failingSeen = time.Time{}
			if err := s.submitWhenClear(ctx, requestID, table, scope, ref, marker); err != nil {
				return err
			}

		default:
			failingSeen = time.Time{}
		}

		if err := sleepCtx(ctx, s.mutationPoll); err != nil {
			return err
		}
	}
}

func (s *eventDeletionService) abandonMutation(ctx context.Context, requestID string, table events.DeletionTable) error {
	if err := s.NoteFailure(ctx, requestID, deletionStep(table), mutationFailingCode); err != nil {
		return err
	}

	return ierr.WithError(types.ErrEventDeletionFailureNoted).
		WithHint("The delete kept failing after repeated resubmission").
		WithReportableDetails(map[string]interface{}{
			"request_id": requestID,
			"table":      string(table),
		}).
		Mark(ierr.ErrInvalidOperation)
}

func deletionStep(table events.DeletionTable) types.EventDeletionStep {
	if table == events.DeletionTableEvents {
		return types.EventDeletionStepDeletingEvents
	}

	return types.EventDeletionStepDeletingMeterUsage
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
	requestID string,
	table events.DeletionTable,
	scope *events.MeterUsageQueryParams,
	ref events.ManifestRef,
	marker string,
) error {
	waiting := false

	for {
		running, err := s.EventDeletionLogRepo.OtherDeletionRunning(ctx, table, marker)
		if err != nil {
			return err
		}

		if !running {
			return s.EventDeletionLogRepo.SubmitDelete(ctx, table, scope, ref, marker)
		}

		if !waiting {
			waiting = true
			s.Logger.Info(ctx, "waiting for another deletion to finish", "request_id", requestID, "table", string(table))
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
		Step:      &step,
		LastError: &code,
	}

	return s.EventDeletionRequestRepo.UpdateProgress(ctx, requestID, progress)
}

func (s *eventDeletionService) Verify(ctx context.Context, requestID string) (bool, uint64, error) {
	rows, err := s.loadRows(ctx, requestID)
	if err != nil {
		return false, 0, err
	}

	first := rows[0]
	if !first.Step.Recorded() {
		return false, 0, notRecordedError(requestID)
	}

	if first.Step.Verified() {
		return true, 0, nil
	}

	if err := s.setStep(ctx, requestID, types.EventDeletionStepVerifying); err != nil {
		return false, 0, err
	}

	scope, ref, err := s.scopeFor(ctx, rows)
	if err != nil {
		return false, 0, err
	}

	if _, err := s.requireManifestVisible(ctx, first, ref); err != nil {
		return false, 0, err
	}

	survivors, err := s.EventDeletionLogRepo.CountSurvivors(ctx, scope, ref, nil)
	if err != nil {
		return false, 0, err
	}

	remaining := survivors.ManifestMeterUsage + survivors.ManifestEvents + survivors.ScopeMeterUsage + survivors.ScopeEvents
	if remaining == 0 {
		// Late rows may have landed on another meter since recording.
		if len(scope.MeterIDs) > 0 {
			if err := s.requireNoStrandedMeters(ctx, requestID, scope); err != nil {
				return false, 0, err
			}
		}
		return true, 0, nil
	}

	var appended uint64
	if survivors.ScopeMeterUsage+survivors.ScopeEvents > 0 {
		if err := s.requireNoStrandedMeters(ctx, requestID, scope); err != nil {
			return false, 0, err
		}

		appended, err = s.appendLateRows(ctx, first, scope)
		if err != nil {
			return false, 0, err
		}
	}

	// A crashed append leaves stored counts stale, so always recount.
	if err := s.storeManifestCounts(ctx, requestID, ref); err != nil {
		return false, 0, err
	}

	if err := s.rearmDeletes(ctx, requestID, first.MutationAttempts); err != nil {
		return false, 0, err
	}

	return false, appended, nil
}

func (s *eventDeletionService) requireNoStrandedMeters(ctx context.Context, requestID string, scope *events.MeterUsageQueryParams) error {
	stranded, err := s.EventDeletionLogRepo.CountStrandedMeters(ctx, scope)
	if err != nil {
		return err
	}

	if stranded.EventCount == 0 {
		return nil
	}

	if err := s.NoteFailure(ctx, requestID, types.EventDeletionStepVerifying, strandedMeterCode); err != nil {
		return err
	}

	return ierr.WithError(types.ErrEventDeletionFailureNoted).
		WithHint("Late rows share an event with usage on a meter outside the request").
		WithReportableDetails(map[string]interface{}{
			"request_id": requestID,
			"events":     stranded.EventCount,
			"meters":     stranded.MetersInvolved,
		}).
		Mark(ierr.ErrInvalidOperation)
}

func (s *eventDeletionService) appendLateRows(
	ctx context.Context,
	first *events.DeletionRequest,
	scope *events.MeterUsageQueryParams,
) (uint64, error) {
	stamp := events.DeletionStamp{
		RequestID:   first.RequestID,
		DeletedBy:   first.CreatedBy,
		DeletedAt:   clock.Now(),
		SkipPayload: first.SkipPayload,
	}

	return s.EventDeletionLogRepo.RecordManifest(ctx, scope, stamp)
}

func (s *eventDeletionService) storeManifestCounts(ctx context.Context, requestID string, ref events.ManifestRef) error {
	manifest, err := s.EventDeletionLogRepo.CountManifest(ctx, ref)
	if err != nil {
		return err
	}

	progress := &events.DeletionProgress{ManifestRows: &manifest.Rows, ManifestEvents: &manifest.Events}
	return s.EventDeletionRequestRepo.UpdateProgress(ctx, requestID, progress)
}

func (s *eventDeletionService) rearmDeletes(ctx context.Context, requestID string, attempts map[string]int) error {
	for _, table := range []events.DeletionTable{events.DeletionTableMeterUsage, events.DeletionTableEvents} {
		if err := s.saveAttempt(ctx, requestID, table, attempts[string(table)]+1); err != nil {
			return err
		}
	}

	return nil
}

func (s *eventDeletionService) RecomputeDrafts(ctx context.Context, requestID string) error {
	rows, err := s.loadRows(ctx, requestID)
	if err != nil {
		return err
	}

	if err := s.setStep(ctx, requestID, types.EventDeletionStepRecomputing); err != nil {
		return err
	}

	scope, _, err := s.scopeFor(ctx, rows)
	if err != nil {
		return err
	}

	customerIDs, err := s.customerIDsByExternalID(ctx, scope.ExternalCustomerIDs)
	if err != nil {
		return err
	}

	if err := s.dropCheckpointsAfter(ctx, customerIDs, scope); err != nil {
		return err
	}

	subscriptionIDs, err := s.affectedSubscriptionIDs(ctx, customerIDs, scope.MeterIDs)
	if err != nil {
		return err
	}

	return s.recomputeDrafts(ctx, subscriptionIDs, scope)
}

// Spanning running totals are stale.
func (s *eventDeletionService) dropCheckpointsAfter(ctx context.Context, customerIDs []string, scope *events.MeterUsageQueryParams) error {
	return s.MeterUsageCheckpointRepo.DeleteAfter(ctx, meterusagecheckpoint.DeleteAfterParams{
		CustomerIDs: customerIDs,
		MeterIDs:    scope.MeterIDs,
		After:       scope.StartTime,
	})
}

func (s *eventDeletionService) customerIDsByExternalID(ctx context.Context, externalCustomerIDs []string) ([]string, error) {
	filter := types.NewCustomerFilter()
	filter.ExternalIDs = externalCustomerIDs

	customers, err := s.CustomerRepo.ListAll(ctx, filter)
	if err != nil {
		return nil, err
	}

	return lo.Map(customers, func(c *customer.Customer, _ int) string { return c.ID }), nil
}

func (s *eventDeletionService) affectedSubscriptionIDs(ctx context.Context, customerIDs, meterIDs []string) ([]string, error) {
	subs, err := s.resolveSubscriptions(ctx, customerIDs)
	if err != nil {
		return nil, err
	}

	affected := affectedSubscriptions(subs, meterIDs)

	return lo.Map(affected, func(sub *subscription.Subscription, _ int) string { return sub.ID }), nil
}

func (s *eventDeletionService) Complete(ctx context.Context, requestID string) error {
	rows, err := s.loadRows(ctx, requestID)
	if err != nil {
		return err
	}

	if !rows[0].Step.Verified() {
		return ierr.NewError("deletion is not verified yet").
			WithHint("Verify the deletion before completing it").
			WithReportableDetails(map[string]interface{}{"request_id": requestID}).
			Mark(ierr.ErrInvalidOperation)
	}

	if rows[0].DeletionStatus == types.EventDeletionStatusCompleted {
		progress := &events.DeletionProgress{
			Step:           lo.ToPtr(types.EventDeletionStepRechecking),
			ClearLastError: true,
		}
		return s.EventDeletionRequestRepo.UpdateProgress(ctx, requestID, progress)
	}

	if err := s.setStep(ctx, requestID, types.EventDeletionStepCompleting); err != nil {
		return err
	}

	_, ref, err := s.scopeFor(ctx, rows)
	if err != nil {
		return err
	}

	after := ""
	for {
		ids, err := s.EventDeletionLogRepo.ManifestIDsAfter(ctx, ref, after, dedupReleasePageSize)
		if err != nil {
			return err
		}

		if len(ids) == 0 {
			break
		}

		if err := s.releaseDedupLocks(ctx, ids); err != nil {
			return err
		}
		after = ids[len(ids)-1]

		if len(ids) < dedupReleasePageSize {
			break
		}
	}

	rowIDs := lo.Map(rows, func(row *events.DeletionRequest, _ int) string { return row.ID })
	if err := s.EventDeletionRequestRepo.MarkTerminal(ctx, rowIDs, types.EventDeletionStatusCompleted, ""); err != nil {
		return err
	}

	return s.setStep(ctx, requestID, types.EventDeletionStepRechecking)
}

func (s *eventDeletionService) Recheck(ctx context.Context, requestID string) error {
	rows, err := s.loadRows(ctx, requestID)
	if err != nil {
		return err
	}

	completedAt := rows[0].CompletedAt
	if completedAt == nil {
		return ierr.NewError("deletion is not completed yet").
			WithHint("Complete the deletion before rechecking it").
			WithReportableDetails(map[string]interface{}{"request_id": requestID}).
			Mark(ierr.ErrInvalidOperation)
	}

	if err := s.setStep(ctx, requestID, types.EventDeletionStepRechecking); err != nil {
		return err
	}

	scope, ref, err := s.scopeFor(ctx, rows)
	if err != nil {
		return err
	}

	customerIDs, err := s.customerIDsByExternalID(ctx, scope.ExternalCustomerIDs)
	if err != nil {
		return err
	}

	// In-flight usage runs save late checkpoints.
	if err := s.dropCheckpointsAfter(ctx, customerIDs, scope); err != nil {
		return err
	}

	survivors, err := s.EventDeletionLogRepo.CountSurvivors(ctx, scope, ref, completedAt)
	if err != nil {
		return err
	}

	remaining := survivors.ManifestMeterUsage + survivors.ManifestEvents + survivors.ScopeMeterUsage

	progress := &events.DeletionProgress{
		Step: lo.ToPtr(types.EventDeletionStepDone),
		Recheck: &types.EventDeletionRecheck{
			CheckedAt:  clock.Now(),
			Survivors:  remaining,
			Reingested: survivors.Reingested,
		},
	}
	if err := s.EventDeletionRequestRepo.UpdateProgress(ctx, requestID, progress); err != nil {
		return err
	}

	if remaining > 0 {
		s.Logger.Error(ctx, "deleted events reappeared after verification",
			"error", "deleted events reappeared",
			"request_id", requestID,
			"survivors", remaining,
		)
	}

	return nil
}
