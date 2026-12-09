package workflows

import (
	"errors"
	"time"

	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	workflowdef "github.com/flexprice/flexprice/internal/workflowdef"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const WorkflowWorkflowRun = "WorkflowRunWorkflow"

const workflowStepFailedMessage = "The step could not be completed. Run the workflow again."

// WorkflowRunWorkflow walks a workflow definition version's steps, one activity per action, and records the outcome. It stops at the first failed step.
func WorkflowRunWorkflow(ctx workflow.Context, in models.WorkflowRunWorkflowInput) error {
	if err := in.Validate(); err != nil {
		return err
	}

	markCtx := workflow.WithLocalActivityOptions(ctx, workflow.LocalActivityOptions{
		StartToCloseTimeout: 10 * time.Second,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 3},
	})
	mark := models.MarkWorkflowRunStartedInput{
		TenantID:      in.TenantID,
		EnvironmentID: in.EnvironmentID,
		UserID:        in.UserID,
		WorkflowRunID: in.WorkflowRunID,
		TemporalRunID: workflow.GetInfo(ctx).WorkflowExecution.RunID,
	}
	var started models.MarkWorkflowRunStartedOutput
	if err := workflow.ExecuteLocalActivity(markCtx, workflowdef.ActivityMarkRunStarted, mark).Get(ctx, &started); err != nil {
		workflow.GetLogger(ctx).Error("failed to mark workflow run started", "error", err, "workflow_run_id", in.WorkflowRunID)
	}

	run := &workflowRunWalk{
		in:     in,
		state:  workflowdef.RunState{Input: in.Input, Outputs: map[string]map[string]any{}},
		output: types.WorkflowRunOutput{},
	}

	var runErr *types.WorkflowRunError
	if started.Final {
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
	finish := models.FinishWorkflowRunInput{
		TenantID:      in.TenantID,
		EnvironmentID: in.EnvironmentID,
		UserID:        in.UserID,
		WorkflowRunID: in.WorkflowRunID,
		Output:        run.output,
		Error:         runErr,
	}
	return workflow.ExecuteActivity(finishCtx, workflowdef.ActivityFinishRun, finish).Get(finishCtx, nil)
}

type workflowRunWalk struct {
	in     models.WorkflowRunWorkflowInput
	state  workflowdef.RunState
	output types.WorkflowRunOutput
}

func (r *workflowRunWalk) walk(ctx workflow.Context, steps []workflowdef.Step) *types.WorkflowRunError {
	for _, step := range steps {
		var failure *types.WorkflowRunError
		switch step.Kind {
		case workflowdef.StepKindIf:
			failure = r.runIf(ctx, step)
		default:
			failure = r.runAction(ctx, step)
		}
		if failure != nil {
			return failure
		}
	}
	return nil
}

func (r *workflowRunWalk) runIf(ctx workflow.Context, step workflowdef.Step) *types.WorkflowRunError {
	branch, err := workflowdef.SelectBranch(step, r.state)
	if err != nil {
		return r.fail(step.ID, err)
	}
	return r.walk(ctx, branch)
}

func (r *workflowRunWalk) runAction(ctx workflow.Context, step workflowdef.Step) *types.WorkflowRunError {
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
	input := models.WorkflowActionInput{
		TenantID:      r.in.TenantID,
		EnvironmentID: r.in.EnvironmentID,
		UserID:        r.in.UserID,
		WorkflowRunID: r.in.WorkflowRunID,
		StepID:        step.ID,
		Inputs:        workflowdef.ResolveInputs(step.Inputs, r.state),
	}

	var result map[string]any
	if err := workflow.ExecuteActivity(actx, opts.ActivityName, input).Get(ctx, &result); err != nil {
		return r.fail(step.ID, err)
	}

	r.state.Outputs[step.ID] = result
	r.output[step.ID] = types.WorkflowStepResult{Status: types.WorkflowStepStatusSucceeded, Output: result}
	return nil
}

// fail records a step's failure: a final step or activity error keeps its code and message, anything else is internal_error.
func (r *workflowRunWalk) fail(stepID string, err error) *types.WorkflowRunError {
	failure := &types.WorkflowRunError{StepID: stepID, Code: string(workflowdef.ErrorCodeInternalError), Message: workflowStepFailedMessage}

	var stepErr *workflowdef.StepError
	var appErr *temporal.ApplicationError
	switch {
	case errors.As(err, &stepErr):
		failure.Code, failure.Message = string(stepErr.Code), stepErr.Message
	case errors.As(err, &appErr) && appErr.NonRetryable():
		failure.Code, failure.Message = appErr.Type(), appErr.Message()
	}

	r.output[stepID] = types.WorkflowStepResult{Status: types.WorkflowStepStatusFailed, Error: failure}
	return failure
}
