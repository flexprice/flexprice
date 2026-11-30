package events

import (
	"context"
	"errors"
	"time"

	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/temporal/activities/heartbeat"
	models "github.com/flexprice/flexprice/internal/temporal/models/events"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/temporal"
)

const eventDeletionHeartbeatInterval = 30 * time.Second

type EventDeletionActivities struct {
	svc    service.EventDeletionService
	logger *logger.Logger
}

func NewEventDeletionActivities(svc service.EventDeletionService, log *logger.Logger) *EventDeletionActivities {
	return &EventDeletionActivities{svc: svc, logger: log}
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

	if ierr.IsValidation(err) || ierr.IsInvalidOperation(err) || ierr.IsNotFound(err) {
		return temporal.NewNonRetryableApplicationError(code, code, nil)
	}

	return temporal.NewApplicationError(code, code)
}

func (a *EventDeletionActivities) Claim(ctx context.Context, in models.EventDeletionWorkflowInput) (bool, error) {
	ctx = a.scope(ctx, in)

	claimed, err := a.svc.Claim(ctx, in.RequestID)
	if err != nil {
		return false, a.fail(ctx, in, types.EventDeletionStepClaiming, err)
	}

	return claimed, nil
}

func (a *EventDeletionActivities) FailUnclaimed(ctx context.Context, in models.EventDeletionWorkflowInput) error {
	ctx = a.scope(ctx, in)
	stop := heartbeat.Start(ctx, eventDeletionHeartbeatInterval)
	defer stop()

	err := a.svc.FailUnclaimed(ctx, in.RequestID)
	if err != nil {
		return a.fail(ctx, in, types.EventDeletionStepClaiming, err)
	}

	return nil
}

func (a *EventDeletionActivities) Record(ctx context.Context, in models.EventDeletionWorkflowInput) (bool, error) {
	ctx = a.scope(ctx, in)
	stop := heartbeat.Start(ctx, eventDeletionHeartbeatInterval)
	defer stop()

	refused, err := a.svc.Record(ctx, in.RequestID)
	if err != nil {
		return false, a.fail(ctx, in, types.EventDeletionStepRecording, err)
	}

	return refused, nil
}

func (a *EventDeletionActivities) DeleteMeterUsage(ctx context.Context, in models.EventDeletionWorkflowInput) error {
	ctx = a.scope(ctx, in)
	stop := heartbeat.Start(ctx, eventDeletionHeartbeatInterval)
	defer stop()

	err := a.svc.DeleteFrom(ctx, in.RequestID, events.DeletionTableMeterUsage)
	if err != nil {
		return a.fail(ctx, in, types.EventDeletionStepDeletingMeterUsage, err)
	}

	return nil
}

func (a *EventDeletionActivities) DeleteEvents(ctx context.Context, in models.EventDeletionWorkflowInput) error {
	ctx = a.scope(ctx, in)
	stop := heartbeat.Start(ctx, eventDeletionHeartbeatInterval)
	defer stop()

	err := a.svc.DeleteFrom(ctx, in.RequestID, events.DeletionTableEvents)
	if err != nil {
		return a.fail(ctx, in, types.EventDeletionStepDeletingEvents, err)
	}

	return nil
}

func (a *EventDeletionActivities) Verify(ctx context.Context, in models.EventDeletionWorkflowInput) (*VerifyResult, error) {
	ctx = a.scope(ctx, in)
	stop := heartbeat.Start(ctx, eventDeletionHeartbeatInterval)
	defer stop()

	passed, appended, err := a.svc.Verify(ctx, in.RequestID)
	if err != nil {
		return nil, a.fail(ctx, in, types.EventDeletionStepVerifying, err)
	}

	return &VerifyResult{Passed: passed, Appended: appended}, nil
}

func (a *EventDeletionActivities) RecomputeDrafts(ctx context.Context, in models.EventDeletionWorkflowInput) error {
	ctx = a.scope(ctx, in)
	stop := heartbeat.Start(ctx, eventDeletionHeartbeatInterval)
	defer stop()

	err := a.svc.RecomputeDrafts(ctx, in.RequestID)
	if err != nil {
		return a.fail(ctx, in, types.EventDeletionStepRecomputing, err)
	}

	return nil
}

func (a *EventDeletionActivities) Complete(ctx context.Context, in models.EventDeletionWorkflowInput) error {
	ctx = a.scope(ctx, in)
	stop := heartbeat.Start(ctx, eventDeletionHeartbeatInterval)
	defer stop()

	err := a.svc.Complete(ctx, in.RequestID)
	if err != nil {
		return a.fail(ctx, in, types.EventDeletionStepCompleting, err)
	}

	return nil
}

func (a *EventDeletionActivities) Recheck(ctx context.Context, in models.EventDeletionWorkflowInput) error {
	ctx = a.scope(ctx, in)
	stop := heartbeat.Start(ctx, eventDeletionHeartbeatInterval)
	defer stop()

	err := a.svc.Recheck(ctx, in.RequestID)
	if err != nil {
		return a.fail(ctx, in, types.EventDeletionStepRechecking, err)
	}

	return nil
}

func (a *EventDeletionActivities) NoteFailure(ctx context.Context, in NoteFailureInput) error {
	ctx = a.scope(ctx, in.EventDeletionWorkflowInput)

	err := a.svc.NoteFailure(ctx, in.RequestID, in.Step, in.Code)
	if err != nil {
		_, resolved := ierr.ResolveError(err)
		return temporal.NewApplicationError(string(resolved), string(resolved))
	}

	return nil
}
