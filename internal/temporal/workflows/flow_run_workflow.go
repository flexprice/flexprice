package workflows

import (
	"errors"
	"time"

	flowdef "github.com/flexprice/flexprice/internal/flow"
	"github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	WorkflowFlowRun            = "FlowRunWorkflow"
	ActivityMarkFlowRunStarted = "MarkFlowRunStartedActivity"
	ActivityFinishFlowRun      = "FinishFlowRunActivity"
)

const flowStepFailedMessage = "The step could not be completed. Run the flow again."

const (
	flowStepSucceeded = "succeeded"
	flowStepFailed    = "failed"
)

// FlowRunWorkflow walks a flow version's steps, one activity per action, and records the outcome. It stops at the first failed step.
func FlowRunWorkflow(ctx workflow.Context, in models.FlowRunWorkflowInput) error {
	if err := in.Validate(); err != nil {
		return err
	}

	markCtx := workflow.WithLocalActivityOptions(ctx, workflow.LocalActivityOptions{
		StartToCloseTimeout: 10 * time.Second,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 3},
	})
	mark := models.MarkFlowRunStartedInput{
		TenantID:      in.TenantID,
		EnvironmentID: in.EnvironmentID,
		UserID:        in.UserID,
		FlowRunID:     in.FlowRunID,
		TemporalRunID: workflow.GetInfo(ctx).WorkflowExecution.RunID,
	}
	if err := workflow.ExecuteLocalActivity(markCtx, ActivityMarkFlowRunStarted, mark).Get(ctx, nil); err != nil {
		workflow.GetLogger(ctx).Error("failed to mark flow run started", "error", err, "flow_run_id", in.FlowRunID)
	}

	run := &flowRunWalk{
		in:     in,
		state:  flowdef.RunState{Input: in.Input, Outputs: map[string]map[string]any{}},
		output: types.FlowRunOutput{},
	}
	runErr := run.walk(ctx, in.Steps)

	finishCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 0},
	})
	finish := models.FinishFlowRunInput{
		TenantID:      in.TenantID,
		EnvironmentID: in.EnvironmentID,
		UserID:        in.UserID,
		FlowRunID:     in.FlowRunID,
		Output:        run.output,
		Error:         runErr,
	}
	return workflow.ExecuteActivity(finishCtx, ActivityFinishFlowRun, finish).Get(ctx, nil)
}

type flowRunWalk struct {
	in     models.FlowRunWorkflowInput
	state  flowdef.RunState
	output types.FlowRunOutput
}

func (r *flowRunWalk) walk(ctx workflow.Context, steps []flowdef.Step) *types.FlowRunError {
	for _, step := range steps {
		var failure *types.FlowRunError
		switch step.Kind {
		case flowdef.StepKindIf:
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

func (r *flowRunWalk) runIf(ctx workflow.Context, step flowdef.Step) *types.FlowRunError {
	branch, err := flowdef.SelectBranch(step, r.state)
	if err != nil {
		return r.fail(step.ID, err)
	}
	return r.walk(ctx, branch)
}

func (r *flowRunWalk) runAction(ctx workflow.Context, step flowdef.Step) *types.FlowRunError {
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
	input := models.FlowActionInput{
		TenantID:      r.in.TenantID,
		EnvironmentID: r.in.EnvironmentID,
		UserID:        r.in.UserID,
		FlowRunID:     r.in.FlowRunID,
		StepID:        step.ID,
		Inputs:        flowdef.ResolveInputs(step.Inputs, r.state),
	}

	var result map[string]any
	if err := workflow.ExecuteActivity(actx, opts.ActivityName, input).Get(ctx, &result); err != nil {
		return r.fail(step.ID, err)
	}

	r.state.Outputs[step.ID] = result
	r.output[step.ID] = types.FlowStepResult{Status: flowStepSucceeded, Output: result}
	return nil
}

// fail records a step's failure: a final step or activity error keeps its code and message, anything else is internal_error.
func (r *flowRunWalk) fail(stepID string, err error) *types.FlowRunError {
	failure := &types.FlowRunError{StepID: stepID, Code: string(flowdef.ErrorCodeInternalError), Message: flowStepFailedMessage}

	var stepErr *flowdef.StepError
	var appErr *temporal.ApplicationError
	switch {
	case errors.As(err, &stepErr):
		failure.Code, failure.Message = string(stepErr.Code), stepErr.Message
	case errors.As(err, &appErr) && appErr.NonRetryable():
		failure.Code, failure.Message = appErr.Type(), appErr.Message()
	}

	r.output[stepID] = types.FlowStepResult{Status: flowStepFailed, Error: failure}
	return failure
}
