package interceptor

import (
	"context"
	"errors"
	"slices"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/flow"
	"github.com/flexprice/flexprice/internal/temporal/tracking"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/temporal"
)

const flowsDisabledMessage = "Flows were turned off while this run was in progress. Run it again once they are back on."

// flowBookkeepingActivities run even with flows off, so waiting runs still reach a final status.
var flowBookkeepingActivities = []string{
	flow.ActivityMarkRunStarted,
	flow.ActivityFinishRun,
	tracking.ActivityTrackWorkflowStart,
	tracking.ActivityTrackWorkflowEnd,
}

// FlowActivityInterceptor applies the region kill switch to flow actions and makes business refusals final.
type FlowActivityInterceptor struct {
	interceptor.InterceptorBase
	enabled bool
}

// NewFlowActivityInterceptor constructs the interceptor for the flows task queue.
func NewFlowActivityInterceptor(enabled bool) *FlowActivityInterceptor {
	return &FlowActivityInterceptor{enabled: enabled}
}

// InterceptActivity wraps every activity on the flows worker.
func (f *FlowActivityInterceptor) InterceptActivity(_ context.Context, next interceptor.ActivityInboundInterceptor) interceptor.ActivityInboundInterceptor {
	return &flowActivityInterceptor{
		ActivityInboundInterceptorBase: interceptor.ActivityInboundInterceptorBase{Next: next},
		enabled:                        f.enabled,
	}
}

type flowActivityInterceptor struct {
	interceptor.ActivityInboundInterceptorBase
	enabled bool
}

func (a *flowActivityInterceptor) ExecuteActivity(ctx context.Context, in *interceptor.ExecuteActivityInput) (interface{}, error) {
	if !a.enabled && !slices.Contains(flowBookkeepingActivities, activity.GetInfo(ctx).ActivityType.Name) {
		return nil, temporal.NewNonRetryableApplicationError(flowsDisabledMessage, string(flow.ErrorCodeFlowsDisabled), nil)
	}

	out, err := a.Next.ExecuteActivity(ctx, in)
	if err == nil {
		return out, nil
	}

	return out, finalFlowError(err)
}

// finalFlowError makes step errors, validation and not-found errors non-retryable; others stay retryable.
func finalFlowError(err error) error {
	var appErr *temporal.ApplicationError
	if errors.As(err, &appErr) {
		return err
	}

	var stepErr *flow.StepError
	if errors.As(err, &stepErr) {
		return temporal.NewNonRetryableApplicationError(stepErr.Message, string(stepErr.Code), nil)
	}

	if ierr.IsValidation(err) || ierr.IsNotFound(err) {
		return temporal.NewNonRetryableApplicationError(ierr.DisplayMessage(err), string(flow.ErrorCodeInvalidInput), nil)
	}

	return err
}
