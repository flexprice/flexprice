package interceptor

import (
	"context"
	"errors"
	"slices"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/temporal/tracking"
	"github.com/flexprice/flexprice/internal/workflowdef"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/temporal"
)

const flowsDisabledMessage = "Workflows were turned off while this run was in progress. Run it again once they are back on."

// workflowDefinitionBookkeepingActivities run even with workflows off, so waiting runs still reach a final status.
var workflowDefinitionBookkeepingActivities = []string{
	workflowdef.ActivityMarkRunStarted,
	workflowdef.ActivityFinishRun,
	tracking.ActivityTrackWorkflowStart,
	tracking.ActivityTrackWorkflowEnd,
}

// WorkflowRunActivityInterceptor applies the region kill switch to workflow actions and makes business refusals final.
type WorkflowRunActivityInterceptor struct {
	interceptor.InterceptorBase
	enabled bool
}

// NewWorkflowRunActivityInterceptor constructs the interceptor for the workflows task queue.
func NewWorkflowRunActivityInterceptor(enabled bool) *WorkflowRunActivityInterceptor {
	return &WorkflowRunActivityInterceptor{enabled: enabled}
}

// InterceptActivity wraps every activity on the workflows worker.
func (f *WorkflowRunActivityInterceptor) InterceptActivity(_ context.Context, next interceptor.ActivityInboundInterceptor) interceptor.ActivityInboundInterceptor {
	return &workflowDefinitionActivityInterceptor{
		ActivityInboundInterceptorBase: interceptor.ActivityInboundInterceptorBase{Next: next},
		enabled:                        f.enabled,
	}
}

type workflowDefinitionActivityInterceptor struct {
	interceptor.ActivityInboundInterceptorBase
	enabled bool
}

func (a *workflowDefinitionActivityInterceptor) ExecuteActivity(ctx context.Context, in *interceptor.ExecuteActivityInput) (interface{}, error) {
	if !a.enabled && !slices.Contains(workflowDefinitionBookkeepingActivities, activity.GetInfo(ctx).ActivityType.Name) {
		return nil, temporal.NewNonRetryableApplicationError(flowsDisabledMessage, string(workflowdef.ErrorCodeWorkflowsDisabled), nil)
	}

	out, err := a.Next.ExecuteActivity(ctx, in)
	if err == nil {
		return out, nil
	}

	return out, finalWorkflowDefinitionError(err)
}

// finalWorkflowDefinitionError makes step errors, validation and not-found errors non-retryable; others stay retryable.
func finalWorkflowDefinitionError(err error) error {
	var appErr *temporal.ApplicationError
	if errors.As(err, &appErr) {
		return err
	}

	var stepErr *workflowdef.StepError
	if errors.As(err, &stepErr) {
		return temporal.NewNonRetryableApplicationError(stepErr.Message, string(stepErr.Code), nil)
	}

	if ierr.IsValidation(err) || ierr.IsNotFound(err) {
		return temporal.NewNonRetryableApplicationError(ierr.DisplayMessage(err), string(workflowdef.ErrorCodeInvalidInput), nil)
	}

	return err
}
