package planversion

import (
	"context"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository is the storage surface for plan versions.
type Repository interface {
	Create(ctx context.Context, version *PlanVersion) error

	// List returns the versions matching the filter.
	List(ctx context.Context, filter *types.PlanVersionFilter) ([]*PlanVersion, error)

	// Count returns how many versions match the filter, ignoring pagination.
	Count(ctx context.Context, filter *types.PlanVersionFilter) (int, error)
}
