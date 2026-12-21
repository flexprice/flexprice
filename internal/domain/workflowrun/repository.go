package workflowrun

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository stores workflow runs. Each state change moves the run only from its allowed statuses and reports whether it moved.
type Repository interface {
	Create(ctx context.Context, r *Run) error
	Get(ctx context.Context, id string) (*Run, error)
	GetByIdempotencyKey(ctx context.Context, workflowDefinitionID, key string) (*Run, error)
	List(ctx context.Context, filter *types.WorkflowRunFilter) ([]*Run, error)
	Count(ctx context.Context, filter *types.WorkflowRunFilter) (int, error)
	SetTemporalRunID(ctx context.Context, id, runID string) error
	MarkStarted(ctx context.Context, id, temporalRunID string, at time.Time) (bool, error)
	MarkCompleted(ctx context.Context, id string, output types.WorkflowRunOutput, at time.Time) (bool, error)
	MarkFailed(ctx context.Context, id string, output types.WorkflowRunOutput, failure types.WorkflowRunError, at time.Time) (bool, error)
}
