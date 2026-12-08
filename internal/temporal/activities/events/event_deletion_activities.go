package events

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/activities/heartbeat"
	models "github.com/flexprice/flexprice/internal/temporal/models/events"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"go.temporal.io/sdk/temporal"
)

const (
	eventDeletionHeartbeatInterval = 30 * time.Second
	environmentPageSize            = 1000
)

// ErrTypeFailureNoted means failure already recorded.
const ErrTypeFailureNoted = "FAILURE_NOTED"

type EventDeletionActivities struct {
	svc                service.EventDeletionService
	tenantService      service.TenantService
	environmentService service.EnvironmentService
	logger             *logger.Logger
}

func NewEventDeletionActivities(
	svc service.EventDeletionService,
	tenantService service.TenantService,
	environmentService service.EnvironmentService,
	log *logger.Logger,
) *EventDeletionActivities {
	return &EventDeletionActivities{
		svc:                svc,
		tenantService:      tenantService,
		environmentService: environmentService,
		logger:             log,
	}
}

type VerifyResult struct {
	Passed   bool   `json:"passed"`
	Appended uint64 `json:"appended"`
}

type NoteFailureInput struct {
	models.EventDeletionWorkflowInput
	Step types.EventDeletionStep `json:"step"`
	Code string                  `json:"code"`
}

func (a *EventDeletionActivities) scope(ctx context.Context, in models.EventDeletionWorkflowInput) context.Context {
	ctx = types.SetTenantID(ctx, in.TenantID)
	ctx = types.SetEnvironmentID(ctx, in.EnvironmentID)
	return types.SetUserID(ctx, in.UserID)
}

func (a *EventDeletionActivities) fail(ctx context.Context, in models.EventDeletionWorkflowInput, step types.EventDeletionStep, err error) error {
	retryable := errors.Is(err, types.ErrEventDeletionRetryable)

	_, resolved := ierr.ResolveError(err)
	code := string(resolved)
	if retryable {
		code = string(ierr.ErrCodeInternalError)
	}

	a.logger.Error(ctx, "event deletion activity failed",
		"error", err,
		"request_id", in.RequestID,
		"step", step.String(),
	)

	if !errors.Is(err, types.ErrEventDeletionFailureNoted) {
		noteErr := a.svc.NoteFailure(ctx, in.RequestID, step, code)
		if noteErr != nil {
			a.logger.Error(ctx, "event deletion note failure failed",
				"error", noteErr,
				"request_id", in.RequestID,
				"step", step.String(),
			)
		}
	}

	if retryable {
		return temporal.NewApplicationError(code, code)
	}

	if errors.Is(err, types.ErrEventDeletionFailureNoted) {
		return temporal.NewNonRetryableApplicationError(code, ErrTypeFailureNoted, nil)
	}

	if ierr.IsValidation(err) || ierr.IsInvalidOperation(err) || ierr.IsNotFound(err) {
		return temporal.NewNonRetryableApplicationError(code, code, nil)
	}

	return temporal.NewApplicationError(code, code)
}

func (a *EventDeletionActivities) EventDeletionRecord(ctx context.Context, in models.EventDeletionWorkflowInput) (bool, error) {
	ctx = a.scope(ctx, in)
	stop := heartbeat.Start(ctx, eventDeletionHeartbeatInterval)
	defer stop()

	refused, err := a.svc.Record(ctx, in.RequestID)
	if err != nil {
		return false, a.fail(ctx, in, types.EventDeletionStepRecording, err)
	}

	return refused, nil
}

func (a *EventDeletionActivities) EventDeletionDeleteMeterUsage(ctx context.Context, in models.EventDeletionWorkflowInput) error {
	ctx = a.scope(ctx, in)
	stop := heartbeat.Start(ctx, eventDeletionHeartbeatInterval)
	defer stop()

	err := a.svc.DeleteFrom(ctx, in.RequestID, events.DeletionTableMeterUsage)
	if err != nil {
		return a.fail(ctx, in, types.EventDeletionStepDeletingMeterUsage, err)
	}

	return nil
}

func (a *EventDeletionActivities) EventDeletionDeleteEvents(ctx context.Context, in models.EventDeletionWorkflowInput) error {
	ctx = a.scope(ctx, in)
	stop := heartbeat.Start(ctx, eventDeletionHeartbeatInterval)
	defer stop()

	err := a.svc.DeleteFrom(ctx, in.RequestID, events.DeletionTableEvents)
	if err != nil {
		return a.fail(ctx, in, types.EventDeletionStepDeletingEvents, err)
	}

	return nil
}

func (a *EventDeletionActivities) EventDeletionVerify(ctx context.Context, in models.EventDeletionWorkflowInput) (*VerifyResult, error) {
	ctx = a.scope(ctx, in)
	stop := heartbeat.Start(ctx, eventDeletionHeartbeatInterval)
	defer stop()

	passed, appended, err := a.svc.Verify(ctx, in.RequestID)
	if err != nil {
		return nil, a.fail(ctx, in, types.EventDeletionStepVerifying, err)
	}

	return &VerifyResult{Passed: passed, Appended: appended}, nil
}

func (a *EventDeletionActivities) EventDeletionRecomputeDrafts(ctx context.Context, in models.EventDeletionWorkflowInput) error {
	ctx = a.scope(ctx, in)
	stop := heartbeat.Start(ctx, eventDeletionHeartbeatInterval)
	defer stop()

	err := a.svc.RecomputeDrafts(ctx, in.RequestID)
	if err != nil {
		return a.fail(ctx, in, types.EventDeletionStepRecomputing, err)
	}

	return nil
}

func (a *EventDeletionActivities) EventDeletionComplete(ctx context.Context, in models.EventDeletionWorkflowInput) error {
	ctx = a.scope(ctx, in)
	stop := heartbeat.Start(ctx, eventDeletionHeartbeatInterval)
	defer stop()

	err := a.svc.Complete(ctx, in.RequestID)
	if err != nil {
		return a.fail(ctx, in, types.EventDeletionStepCompleting, err)
	}

	return nil
}

func (a *EventDeletionActivities) EventDeletionRecheck(ctx context.Context, in models.EventDeletionWorkflowInput) error {
	ctx = a.scope(ctx, in)
	stop := heartbeat.Start(ctx, eventDeletionHeartbeatInterval)
	defer stop()

	err := a.svc.Recheck(ctx, in.RequestID)
	if err != nil {
		return a.fail(ctx, in, types.EventDeletionStepRechecking, err)
	}

	return nil
}

func (a *EventDeletionActivities) EventDeletionNoteFailure(ctx context.Context, in NoteFailureInput) error {
	ctx = a.scope(ctx, in.EventDeletionWorkflowInput)

	err := a.svc.NoteFailure(ctx, in.RequestID, in.Step, in.Code)
	if err != nil {
		_, resolved := ierr.ResolveError(err)
		return temporal.NewApplicationError(string(resolved), string(resolved))
	}

	return nil
}

// EventDeletionListPending spans all tenants.
func (a *EventDeletionActivities) EventDeletionListPending(ctx context.Context) (*models.EventDeletionPending, error) {
	tenants, err := a.tenantService.GetAllTenants(ctx)
	if err != nil {
		a.logger.Error(ctx, "failed to list tenants for event deletion", "error", err)
		return nil, err
	}

	var deletions, rechecks []pendingItem
	for _, tenant := range tenants {
		tenantCtx := types.SetTenantID(ctx, tenant.ID)

		environments, err := a.listEnvironments(tenantCtx)
		if err != nil {
			a.logger.Error(ctx, "failed to list environments for event deletion",
				"error", err,
				"tenant_id", tenant.ID,
			)
			continue
		}

		for _, environment := range environments {
			envCtx := types.SetEnvironmentID(tenantCtx, environment.ID)

			pending, err := a.svc.ListPending(envCtx)
			if err != nil {
				a.logger.Error(ctx, "failed to list pending event deletions",
					"error", err,
					"tenant_id", tenant.ID,
					"environment_id", environment.ID,
				)
				continue
			}

			for _, row := range pending.Deletions {
				deletions = append(deletions, newPendingItem(row, row.StartedAt))
			}
			for _, row := range pending.Rechecks {
				rechecks = append(rechecks, newPendingItem(row, lo.FromPtr(row.CompletedAt)))
			}
		}
	}

	return &models.EventDeletionPending{
		Deletions: inputsOldestFirst(deletions),
		Rechecks:  inputsOldestFirst(rechecks),
	}, nil
}

func (a *EventDeletionActivities) listEnvironments(ctx context.Context) ([]dto.EnvironmentResponse, error) {
	var all []dto.EnvironmentResponse

	filter := types.GetDefaultFilter()
	filter.Limit = environmentPageSize
	for {
		page, err := a.environmentService.GetEnvironments(ctx, filter)
		if err != nil {
			return nil, err
		}

		all = append(all, page.Environments...)
		if len(page.Environments) < environmentPageSize {
			return all, nil
		}

		filter.Offset += len(page.Environments)
	}
}

type pendingItem struct {
	input models.EventDeletionWorkflowInput
	since time.Time
}

func newPendingItem(row *events.DeletionRequest, since time.Time) pendingItem {
	return pendingItem{
		input: models.EventDeletionWorkflowInput{
			TenantID:      row.TenantID,
			EnvironmentID: row.EnvironmentID,
			UserID:        row.CreatedBy,
			RequestID:     row.RequestID,
		},
		since: since,
	}
}

func inputsOldestFirst(items []pendingItem) []models.EventDeletionWorkflowInput {
	sort.SliceStable(items, func(i, j int) bool { return items[i].since.Before(items[j].since) })

	if len(items) > service.MaxPendingDeletions {
		items = items[:service.MaxPendingDeletions]
	}

	inputs := make([]models.EventDeletionWorkflowInput, 0, len(items))
	for _, item := range items {
		inputs = append(inputs, item.input)
	}

	return inputs
}
