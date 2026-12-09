package flow

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository stores flows.
type Repository interface {
	Create(ctx context.Context, f *Flow) error
	Get(ctx context.Context, id string) (*Flow, error)
	GetByLookupKey(ctx context.Context, lookupKey string) (*Flow, error)
	ListByIDs(ctx context.Context, ids []string) ([]*Flow, error)
	List(ctx context.Context, filter *types.FlowFilter) ([]*Flow, error)
	Count(ctx context.Context, filter *types.FlowFilter) (int, error)
	SetCurrentVersion(ctx context.Context, id, name, versionID string) (*Flow, error)
	Archive(ctx context.Context, id string) error
}

// VersionRepository stores flow versions.
type VersionRepository interface {
	Create(ctx context.Context, v *Version) error
	Get(ctx context.Context, id string) (*Version, error)
	GetByNumber(ctx context.Context, flowID string, version int) (*Version, error)
	GetLatestNumber(ctx context.Context, flowID string) (int, error)
	ListByIDs(ctx context.Context, ids []string) ([]*Version, error)
	ListNumbersByIDs(ctx context.Context, ids []string) (map[string]int, error)
}

// RunRepository stores flow runs. Each state change moves the run only from its allowed statuses and reports whether it moved.
type RunRepository interface {
	Create(ctx context.Context, r *Run) error
	Get(ctx context.Context, id string) (*Run, error)
	GetByIdempotencyKey(ctx context.Context, flowID, key string) (*Run, error)
	List(ctx context.Context, filter *types.FlowRunFilter) ([]*Run, error)
	Count(ctx context.Context, filter *types.FlowRunFilter) (int, error)
	ListOpen(ctx context.Context, flowID, concurrencyValue string) ([]*Run, error)
	SetTemporalRunID(ctx context.Context, id, runID string) error
	MarkStarted(ctx context.Context, id, temporalRunID string, at time.Time) (bool, error)
	RecordStepDecision(ctx context.Context, id, stepID string, d types.FlowStepDecision) (bool, error)
	MarkCompleted(ctx context.Context, id string, output types.FlowRunOutput, at time.Time) (bool, error)
	MarkFailed(ctx context.Context, id string, output types.FlowRunOutput, failure types.FlowRunError, at time.Time) (bool, error)
	DeleteQueued(ctx context.Context, id string) (bool, error)
}
