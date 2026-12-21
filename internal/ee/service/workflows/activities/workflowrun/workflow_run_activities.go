package workflowrun

import (
	"context"

	"github.com/flexprice/flexprice/internal/ee/service/workflows"
	"github.com/flexprice/flexprice/internal/ee/service/workflows/runner"
)

// WorkflowRunActivities records workflow starts and results.
type WorkflowRunActivities struct {
	runService workflows.RunService
}

func NewWorkflowRunActivities(runService workflows.RunService) *WorkflowRunActivities {
	return &WorkflowRunActivities{runService: runService}
}

func (a *WorkflowRunActivities) MarkWorkflowRunStartedActivity(ctx context.Context, in runner.MarkWorkflowRunStartedInput) (*runner.MarkWorkflowRunStartedOutput, error) {
	ctx = runner.ScopeContext(ctx, in.TenantID, in.EnvironmentID, in.UserID)
	final, err := a.runService.MarkStarted(ctx, in.WorkflowRunID, in.TemporalRunID)
	if err != nil {
		return nil, err
	}
	return &runner.MarkWorkflowRunStartedOutput{Final: final}, nil
}

func (a *WorkflowRunActivities) FinishWorkflowRunActivity(ctx context.Context, in runner.FinishWorkflowRunInput) error {
	ctx = runner.ScopeContext(ctx, in.TenantID, in.EnvironmentID, in.UserID)
	return a.runService.FinishRun(ctx, in.WorkflowRunID, in.Output, in.Error)
}
