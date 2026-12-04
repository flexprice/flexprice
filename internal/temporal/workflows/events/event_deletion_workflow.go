package events

import (
	"time"

	eventsActivities "github.com/flexprice/flexprice/internal/temporal/activities/events"
	models "github.com/flexprice/flexprice/internal/temporal/models/events"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	ActivityEventDeletionClaim           = "Claim"
	ActivityEventDeletionRecord          = "Record"
	ActivityEventDeletionMeterUsage      = "DeleteMeterUsage"
	ActivityEventDeletionEvents          = "DeleteEvents"
	ActivityEventDeletionVerify          = "Verify"
	ActivityEventDeletionRecomputeDrafts = "RecomputeDrafts"
	ActivityEventDeletionComplete        = "Complete"
	ActivityEventDeletionRecheck         = "Recheck"
	ActivityEventDeletionNoteFailure     = "NoteFailure"
	ActivityEventDeletionFailUnclaimed   = "FailUnclaimed"

	eventDeletionClaimWait         = 2 * time.Minute
	eventDeletionClaimPoll         = 10 * time.Second
	eventDeletionSuppressionWait   = 30 * time.Second
	eventDeletionRecheckDelay      = time.Hour
	eventDeletionVerifyPasses      = 3
	eventDeletionVerifyExhausted   = "VERIFY_EXHAUSTED"
	eventDeletionClaimedStartClose = 24 * time.Hour
)

func EventDeletionWorkflow(ctx workflow.Context, input models.EventDeletionWorkflowInput) error {
	if err := input.Validate(); err != nil {
		return err
	}

	claimed, err := claimEventDeletion(ctx, input)
	if err != nil {
		return err
	}

	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: eventDeletionClaimedStartClose,
		HeartbeatTimeout:    2 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			MaximumAttempts: 0,
			MaximumInterval: 10 * time.Minute,
		},
	})

	if !claimed {
		return workflow.ExecuteActivity(ctx, ActivityEventDeletionFailUnclaimed, input).Get(ctx, nil)
	}

	if err := workflow.Sleep(ctx, eventDeletionSuppressionWait); err != nil {
		return err
	}

	var refused bool
	err = workflow.ExecuteActivity(ctx, ActivityEventDeletionRecord, input).Get(ctx, &refused)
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

	err = workflow.ExecuteActivity(ctx, ActivityEventDeletionRecomputeDrafts, input).Get(ctx, nil)
	if err != nil {
		return err
	}

	err = workflow.ExecuteActivity(ctx, ActivityEventDeletionComplete, input).Get(ctx, nil)
	if err != nil {
		return err
	}

	err = workflow.Sleep(ctx, eventDeletionRecheckDelay)
	if err != nil {
		return err
	}

	return workflow.ExecuteActivity(ctx, ActivityEventDeletionRecheck, input).Get(ctx, nil)
}

// Errors poll like misses.
func claimEventDeletion(ctx workflow.Context, input models.EventDeletionWorkflowInput) (bool, error) {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout:    30 * time.Second,
		ScheduleToCloseTimeout: 2 * time.Minute,
	})

	start := workflow.Now(ctx)

	for {
		var claimed bool
		err := workflow.ExecuteActivity(ctx, ActivityEventDeletionClaim, input).Get(ctx, &claimed)
		if err == nil && claimed {
			return true, nil
		}

		if workflow.Now(ctx).Sub(start) >= eventDeletionClaimWait {
			return false, nil
		}

		err = workflow.Sleep(ctx, eventDeletionClaimPoll)
		if err != nil {
			return false, err
		}
	}
}

func deleteEventDeletionRows(ctx workflow.Context, input models.EventDeletionWorkflowInput) error {
	err := workflow.ExecuteActivity(ctx, ActivityEventDeletionMeterUsage, input).Get(ctx, nil)
	if err != nil {
		return err
	}

	return workflow.ExecuteActivity(ctx, ActivityEventDeletionEvents, input).Get(ctx, nil)
}

func verifyEventDeletion(ctx workflow.Context, input models.EventDeletionWorkflowInput) error {
	for pass := 1; pass <= eventDeletionVerifyPasses; pass++ {
		var result eventsActivities.VerifyResult
		err := workflow.ExecuteActivity(ctx, ActivityEventDeletionVerify, input).Get(ctx, &result)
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

	noteInput := eventsActivities.NoteFailureInput{
		EventDeletionWorkflowInput: input,
		Step:                       types.EventDeletionStepVerifying,
		Code:                       eventDeletionVerifyExhausted,
	}
	err := workflow.ExecuteActivity(ctx, ActivityEventDeletionNoteFailure, noteInput).Get(ctx, nil)
	if err != nil {
		return err
	}

	return temporal.NewApplicationError(eventDeletionVerifyExhausted, eventDeletionVerifyExhausted)
}
