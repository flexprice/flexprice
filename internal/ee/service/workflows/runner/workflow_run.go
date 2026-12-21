package runner

import (
	"errors"
	"time"

	"github.com/flexprice/flexprice/internal/ee/service/workflows/actions"
	"github.com/flexprice/flexprice/internal/ee/service/workflows/engine"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// Bookkeeping activities of the workflow run workflow.
const (
	ActivityMarkRunStarted = "MarkWorkflowRunStartedActivity"
	ActivityFinishRun      = "FinishWorkflowRunActivity"
)

const (
	workflowStepFailedMessage  = "The step could not be completed. Run the workflow again."
	workflowStartFailedMessage = "The run could not be started. Run the workflow again."
)

// WorkflowRunWorkflow walks a workflow definition version's steps, one activity per action, and records the outcome. It stops at the first failed step.
func WorkflowRunWorkflow(ctx workflow.Context, in WorkflowRunWorkflowInput) error {
	if err := in.Validate(); err != nil {
		return err
	}

	markCtx := workflow.WithLocalActivityOptions(ctx, workflow.LocalActivityOptions{
		StartToCloseTimeout: 10 * time.Second,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 3},
	})
	mark := MarkWorkflowRunStartedInput{
		TenantID:      in.TenantID,
		EnvironmentID: in.EnvironmentID,
		UserID:        in.UserID,
		WorkflowRunID: in.WorkflowRunID,
		TemporalRunID: workflow.GetInfo(ctx).WorkflowExecution.RunID,
	}
	run := &workflowRunWalk{
		in:     in,
		state:  engine.RunState{Input: in.Input, Outputs: map[string]map[string]any{}},
		output: types.WorkflowRunOutput{},
	}

	// Steps run only once the start is recorded, so a later same-key retry can never repeat them.
	var runErr *types.WorkflowRunError
	var started MarkWorkflowRunStartedOutput
	if err := workflow.ExecuteLocalActivity(markCtx, ActivityMarkRunStarted, mark).Get(ctx, &started); err != nil {
		workflow.GetLogger(ctx).Error("failed to mark workflow run started", "error", err, "workflow_run_id", in.WorkflowRunID)
		runErr = &types.WorkflowRunError{Message: workflowStartFailedMessage}
	} else if started.Final {
		workflow.GetLogger(ctx).Info("workflow run already final, steps skipped", "workflow_run_id", in.WorkflowRunID)
	} else {
		runErr = run.walk(ctx, in.Steps)
	}

	// The finish runs even when the workflow is cancelled, so the run always reaches a final status.
	disconnected, _ := workflow.NewDisconnectedContext(ctx)
	finishCtx := workflow.WithActivityOptions(disconnected, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 0},
	})
	finish := FinishWorkflowRunInput{
		TenantID:      in.TenantID,
		EnvironmentID: in.EnvironmentID,
		UserID:        in.UserID,
		WorkflowRunID: in.WorkflowRunID,
		Output:        run.output,
		Error:         runErr,
	}
	return workflow.ExecuteActivity(finishCtx, ActivityFinishRun, finish).Get(finishCtx, nil)
}

type workflowRunWalk struct {
	in     WorkflowRunWorkflowInput
	state  engine.RunState
	output types.WorkflowRunOutput
}

func (r *workflowRunWalk) walk(ctx workflow.Context, steps []engine.Step) *types.WorkflowRunError {
	for _, step := range steps {
		if failure := r.runAction(ctx, step); failure != nil {
			return failure
		}
	}
	return nil
}

func (r *workflowRunWalk) runAction(ctx workflow.Context, step engine.Step) *types.WorkflowRunError {
	opts, ok := r.in.Actions[step.ID]
	if !ok {
		return r.fail(step.ID, errors.New("no activity options for step"))
	}

	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: opts.StartToClose,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    opts.Retry.InitialInterval,
			BackoffCoefficient: opts.Retry.BackoffCoefficient,
			MaximumInterval:    opts.Retry.MaximumInterval,
			MaximumAttempts:    opts.Retry.MaximumAttempts,
		},
	})
	input := WorkflowActionInput{
		TenantID:      r.in.TenantID,
		EnvironmentID: r.in.EnvironmentID,
		UserID:        r.in.UserID,
		WorkflowRunID: r.in.WorkflowRunID,
		StepID:        step.ID,
		Inputs:        engine.ResolveInputs(step.Inputs, r.state),
	}

	var result map[string]any
	if err := workflow.ExecuteActivity(actx, opts.ActivityName, input).Get(ctx, &result); err != nil {
		return r.fail(step.ID, err)
	}

	r.state.Outputs[step.ID] = result
	r.output[step.ID] = types.WorkflowStepResult{Status: types.WorkflowStepStatusSucceeded, Output: result}
	return nil
}

// fail records a step's failure: a final step or activity error keeps its message, anything else gets the generic one.
func (r *workflowRunWalk) fail(stepID string, err error) *types.WorkflowRunError {
	failure := &types.WorkflowRunError{StepID: stepID, Message: workflowStepFailedMessage}

	var stepErr *actions.StepError
	var appErr *temporal.ApplicationError
	switch {
	case errors.As(err, &stepErr):
		failure.Message = stepErr.Message
	case errors.As(err, &appErr) && appErr.NonRetryable():
		failure.Message = appErr.Message()
	}

	r.output[stepID] = types.WorkflowStepResult{Status: types.WorkflowStepStatusFailed, Error: failure}
	return failure
}
