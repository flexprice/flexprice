package workflow

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/types"
)

// RunRepository stores workflow runs. Each state change moves the run only from its allowed statuses and reports whether it moved.
type RunRepository interface {
	Create(ctx context.Context, r *WorkflowRun) error
	Get(ctx context.Context, id string) (*WorkflowRun, error)
	GetByIdempotencyKey(ctx context.Context, workflowDefinitionID, key string) (*WorkflowRun, error)
	List(ctx context.Context, filter *types.WorkflowRunFilter) ([]*WorkflowRun, error)
	Count(ctx context.Context, filter *types.WorkflowRunFilter) (int, error)
	// CountByDefinition counts the filter's runs per workflow definition; definitions without runs are left out.
	CountByDefinition(ctx context.Context, filter *types.WorkflowRunFilter) (map[string]int, error)
	SetTemporalRunID(ctx context.Context, id, runID string) error
	MarkStarted(ctx context.Context, id, temporalRunID string, at time.Time) (bool, error)
	// UpdateOutput replaces the output of a running run, for runs that report progress before they finish.
	UpdateOutput(ctx context.Context, id string, output types.WorkflowRunOutput) (bool, error)
	MarkCompleted(ctx context.Context, id string, output types.WorkflowRunOutput, at time.Time) (bool, error)
	MarkFailed(ctx context.Context, id string, output types.WorkflowRunOutput, failure types.WorkflowRunError, at time.Time) (bool, error)
}
