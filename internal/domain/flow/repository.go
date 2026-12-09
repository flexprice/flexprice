package flow

import (
	"context"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository stores flows.
type Repository interface {
	Create(ctx context.Context, f *Flow) error
	Get(ctx context.Context, id string) (*Flow, error)
	GetByLookupKey(ctx context.Context, lookupKey string) (*Flow, error)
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
