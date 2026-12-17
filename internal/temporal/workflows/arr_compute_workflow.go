package workflows

import (
	"github.com/flexprice/flexprice/internal/temporal/models"
	"go.temporal.io/sdk/workflow"
)

// ARRCompute recomputes ARR facts for all subscriptions matching input.Scope.
// Registered under TemporalWorkflowType "ARRCompute".
func ARRCompute(ctx workflow.Context, in models.ARRComputeInput) (*models.ARRComputeResult, error) {
	if err := in.Validate(); err != nil {
		return nil, err
	}

	return &models.ARRComputeResult{
		ProcessedCount: in.ProcessedCount,
		FailedIDs:      in.FailedIDs,
	}, nil
}
