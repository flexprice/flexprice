package plan

import (
	"context"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository defines the interface for plan persistence operations
type Repository interface {
	// Core operations
	Create(ctx context.Context, plan *Plan) error
	Get(ctx context.Context, id string) (*Plan, error)
	List(ctx context.Context, filter *types.PlanFilter) ([]*Plan, error)
	ListAll(ctx context.Context, filter *types.PlanFilter) ([]*Plan, error)
	Count(ctx context.Context, filter *types.PlanFilter) (int, error)
	Update(ctx context.Context, plan *Plan) error
	Delete(ctx context.Context, plan *Plan) error

	// GetVersion reads the plan's version from the database, never from the cache, so a read under
	// the plan pricing lock sees the latest price write's version.
	GetVersion(ctx context.Context, id string) (int, error)
	// SetVersion sets the plan's version. Setting the version the plan already has, or a plan that does
	// not exist, writes nothing and is not an error.
	SetVersion(ctx context.Context, id string, version int) error

	// Lookup operations
	GetByLookupKey(ctx context.Context, lookupKey string) (*Plan, error)
	ListByIDs(ctx context.Context, planIDs []string) ([]*Plan, error)
}
