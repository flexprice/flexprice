package feature

import (
	"context"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository defines the interface for feature storage operations
type Repository interface {
	Create(ctx context.Context, feature *Feature) error
	Get(ctx context.Context, id string) (*Feature, error)
	List(ctx context.Context, filter *types.FeatureFilter) ([]*Feature, error)
	ListAll(ctx context.Context, filter *types.FeatureFilter) ([]*Feature, error)
	Count(ctx context.Context, filter *types.FeatureFilter) (int, error)
	// CountBy returns the Count of the filter per value of one column, e.g. product_id; features with no value are left out.
	CountBy(ctx context.Context, filter *types.FeatureFilter, column string) (map[string]int, error)
	Update(ctx context.Context, feature *Feature) error
	// SetProduct sets only the product of the features.
	SetProduct(ctx context.Context, ids []string, productID string) error
	Delete(ctx context.Context, id string) error
	ListByIDs(ctx context.Context, featureIDs []string) ([]*Feature, error)

	// GetFeaturesByMeterIDs returns the published feature for each of the given meter IDs
	// (a meter has at most one published feature).
	GetFeaturesByMeterIDs(ctx context.Context, meterIDs []string) ([]*Feature, error)

	// Group-related operations
	GetByGroupIDs(ctx context.Context, groupIDs []string) ([]*Feature, error)
	ClearByGroupID(ctx context.Context, groupID string) error
}
