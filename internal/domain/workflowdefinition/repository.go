package workflowdefinition

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository stores workflows.
type Repository interface {
	Create(ctx context.Context, f *WorkflowDefinition) error
	Get(ctx context.Context, id string) (*WorkflowDefinition, error)
	GetByLookupKey(ctx context.Context, lookupKey string) (*WorkflowDefinition, error)
	ListByIDs(ctx context.Context, ids []string) ([]*WorkflowDefinition, error)
	List(ctx context.Context, filter *types.WorkflowDefinitionFilter) ([]*WorkflowDefinition, error)
	Count(ctx context.Context, filter *types.WorkflowDefinitionFilter) (int, error)
	SetCurrentVersion(ctx context.Context, id, name, versionID string) (*WorkflowDefinition, error)
	Archive(ctx context.Context, id string) error
}

// VersionRepository stores workflow definition versions.
type VersionRepository interface {
	Create(ctx context.Context, v *Version) error
	Get(ctx context.Context, id string) (*Version, error)
	GetByNumber(ctx context.Context, workflowDefinitionID string, version int) (*Version, error)
	GetLatestNumber(ctx context.Context, workflowDefinitionID string) (int, error)
	ListByIDs(ctx context.Context, ids []string) ([]*Version, error)
	ListNumbersByIDs(ctx context.Context, ids []string) (map[string]int, error)
}

// RunRepository stores workflow runs. Each state change moves the run only from its allowed statuses and reports whether it moved.
type RunRepository interface {
	Create(ctx context.Context, r *Run) error
	Get(ctx context.Context, id string) (*Run, error)
	GetByIdempotencyKey(ctx context.Context, workflowDefinitionID, key string) (*Run, error)
	List(ctx context.Context, filter *types.WorkflowRunFilter) ([]*Run, error)
	Count(ctx context.Context, filter *types.WorkflowRunFilter) (int, error)
	ListOpen(ctx context.Context, workflowDefinitionID, concurrencyValue string) ([]*Run, error)
	SetTemporalRunID(ctx context.Context, id, runID string) error
	MarkStarted(ctx context.Context, id, temporalRunID string, at time.Time) (bool, error)
	RecordStepDecision(ctx context.Context, id, stepID string, d types.WorkflowStepDecision) (bool, error)
	MarkCompleted(ctx context.Context, id string, output types.WorkflowRunOutput, at time.Time) (bool, error)
	MarkFailed(ctx context.Context, id string, output types.WorkflowRunOutput, failure types.WorkflowRunError, at time.Time) (bool, error)
	DeleteQueued(ctx context.Context, id string) (bool, error)
}
