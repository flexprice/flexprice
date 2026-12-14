package events

import (
	"errors"
	"time"

	eventsActivities "github.com/flexprice/flexprice/internal/temporal/activities/events"
	models "github.com/flexprice/flexprice/internal/temporal/models/events"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	ActivityEventDeletionListPending     = "EventDeletionListPending"
	ActivityEventDeletionRecord          = "EventDeletionRecord"
	ActivityEventDeletionMeterUsage      = "EventDeletionDeleteMeterUsage"
	ActivityEventDeletionEvents          = "EventDeletionDeleteEvents"
	ActivityEventDeletionVerify          = "EventDeletionVerify"
	ActivityEventDeletionRecomputeDrafts = "EventDeletionRecomputeDrafts"
	ActivityEventDeletionComplete        = "EventDeletionComplete"
	ActivityEventDeletionRecheck         = "EventDeletionRecheck"
	ActivityEventDeletionNoteFailure     = "EventDeletionNoteFailure"

	eventDeletionVerifyPasses    = 3
	eventDeletionVerifyExhausted = "VERIFY_EXHAUSTED"
	eventDeletionActivityFailed  = "ACTIVITY_FAILED"
	eventDeletionStepTimeout     = 24 * time.Hour
	eventDeletionStepAttempts    = 5
	eventDeletionBookkeepTimeout = 5 * time.Minute
	eventDeletionBookkeepRetries = 3
)

// EventDeletionSchedulerWorkflow runs due deletions, then rechecks.
func EventDeletionSchedulerWorkflow(ctx workflow.Context, _ models.EventDeletionSchedulerWorkflowInput) error {
	var pending models.EventDeletionPending
	err := workflow.ExecuteActivity(bookkeepingContext(ctx), ActivityEventDeletionListPending).Get(ctx, &pending)
	if err != nil {
		return err
	}

	stepCtx := stepContext(ctx)
	log := workflow.GetLogger(ctx)

	for _, input := range pending.Deletions {
		if err := ctx.Err(); err != nil {
			return err
		}

		err := runEventDeletion(stepCtx, input)
		if err != nil {
			log.Error("event deletion failed, continuing with the next request",
				"error", err, "request_id", input.RequestID)
		}
	}

	for _, input := range pending.Rechecks {
		if err := ctx.Err(); err != nil {
			return err
		}

		err := runEventDeletionStep(stepCtx, input, types.EventDeletionStepRechecking, ActivityEventDeletionRecheck, nil)
		if err != nil {
			log.Error("event deletion recheck failed, continuing with the next request",
				"error", err, "request_id", input.RequestID)
		}
	}

	return nil
}

func stepContext(ctx workflow.Context) workflow.Context {
	return workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: eventDeletionStepTimeout,
		HeartbeatTimeout:    2 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			MaximumAttempts: eventDeletionStepAttempts,
			MaximumInterval: 10 * time.Minute,
		},
	})
}

// Bookkeeping activities do not heartbeat.
func bookkeepingContext(ctx workflow.Context) workflow.Context {
	return workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: eventDeletionBookkeepTimeout,
		RetryPolicy: &temporal.RetryPolicy{
			MaximumAttempts: eventDeletionBookkeepRetries,
		},
	})
}

func runEventDeletion(ctx workflow.Context, input models.EventDeletionWorkflowInput) error {
	var refused bool
	err := runEventDeletionStep(ctx, input, types.EventDeletionStepRecording, ActivityEventDeletionRecord, &refused)
	if err != nil {
		return err
	}
	if refused {
		return nil
	}

	err = deleteEventDeletionRows(ctx, input)
	if err != nil {
		return err
	}

	err = verifyEventDeletion(ctx, input)
	if err != nil {
		return err
	}

	err = runEventDeletionStep(ctx, input, types.EventDeletionStepRecomputing, ActivityEventDeletionRecomputeDrafts, nil)
	if err != nil {
		return err
	}

	return runEventDeletionStep(ctx, input, types.EventDeletionStepCompleting, ActivityEventDeletionComplete, nil)
}

// runEventDeletionStep notes failure when retries end.
func runEventDeletionStep(
	ctx workflow.Context,
	input models.EventDeletionWorkflowInput,
	step types.EventDeletionStep,
	activityName string,
	result interface{},
) error {
	err := workflow.ExecuteActivity(ctx, activityName, input).Get(ctx, result)
	if err == nil {
		return nil
	}

	if ctx.Err() != nil || isFailureNoted(err) {
		return err
	}

	noteEventDeletionFailure(ctx, input, step, failureCode(err))
	return err
}

func isFailureNoted(err error) bool {
	var appErr *temporal.ApplicationError
	return errors.As(err, &appErr) && appErr.Type() == eventsActivities.ErrTypeFailureNoted
}

func noteEventDeletionFailure(ctx workflow.Context, input models.EventDeletionWorkflowInput, step types.EventDeletionStep, code string) {
	noteInput := eventsActivities.NoteFailureInput{
		EventDeletionWorkflowInput: input,
		Step:                       step,
		Code:                       code,
	}

	err := workflow.ExecuteActivity(bookkeepingContext(ctx), ActivityEventDeletionNoteFailure, noteInput).Get(ctx, nil)
	if err != nil {
		workflow.GetLogger(ctx).Error("event deletion failure could not be noted",
			"error", err, "request_id", input.RequestID)
	}
}

func failureCode(err error) string {
	var appErr *temporal.ApplicationError
	if errors.As(err, &appErr) && appErr.Type() != "" {
		return appErr.Type()
	}

	return eventDeletionActivityFailed
}

func deleteEventDeletionRows(ctx workflow.Context, input models.EventDeletionWorkflowInput) error {
	err := runEventDeletionStep(ctx, input, types.EventDeletionStepDeletingMeterUsage, ActivityEventDeletionMeterUsage, nil)
	if err != nil {
		return err
	}

	return runEventDeletionStep(ctx, input, types.EventDeletionStepDeletingEvents, ActivityEventDeletionEvents, nil)
}

func verifyEventDeletion(ctx workflow.Context, input models.EventDeletionWorkflowInput) error {
	for pass := 1; pass <= eventDeletionVerifyPasses; pass++ {
		var result eventsActivities.VerifyResult
		err := runEventDeletionStep(ctx, input, types.EventDeletionStepVerifying, ActivityEventDeletionVerify, &result)
		if err != nil {
			return err
		}
		if result.Passed {
			return nil
		}
		if pass == eventDeletionVerifyPasses {
			break
		}

		err = deleteEventDeletionRows(ctx, input)
		if err != nil {
			return err
		}
	}

	noteEventDeletionFailure(ctx, input, types.EventDeletionStepVerifying, eventDeletionVerifyExhausted)

	return temporal.NewApplicationError(eventDeletionVerifyExhausted, eventDeletionVerifyExhausted)
}
