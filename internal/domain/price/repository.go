package price

import (
	"context"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository defines the interface for price persistence operations
type Repository interface {
	// Core operations
	Create(ctx context.Context, price *Price) error
	Get(ctx context.Context, id string) (*Price, error)
	// GetLinkedCustomerID returns the customer the price is linked to, in any status; "" when it has none.
	GetLinkedCustomerID(ctx context.Context, id string) (string, error)
	List(ctx context.Context, filter *types.PriceFilter) ([]*Price, error)
	Count(ctx context.Context, filter *types.PriceFilter) (int, error)
	// CountBy returns the Count of the filter per value of one column, e.g. product_id; prices with no value are left out.
	CountBy(ctx context.Context, filter *types.PriceFilter, column string) (map[string]int, error)
	ListAll(ctx context.Context, filter *types.PriceFilter) ([]*Price, error)
	// Update writes the mutable fields of a price. Set bumpSequence to true
	// only when the caller is changing a sync-relevant field (today: end_date).
	// Cosmetic edits (display_name, description, metadata, lookup_key, group_id)
	// should pass false so the plan-price sync isn't woken up unnecessarily.
	Update(ctx context.Context, price *Price, bumpSequence bool) error
	// SetProduct sets only the product of the prices.
	SetProduct(ctx context.Context, ids []string, productID string) error
	Delete(ctx context.Context, id string) error

	// Bulk operations
	CreateBulk(ctx context.Context, prices []*Price) error
	DeleteBulk(ctx context.Context, ids []string) error
	// ListByIDs returns the prices whose ids are in ids, regardless of status.
	// Missing ids are simply absent from the result, not an error.
	ListByIDs(ctx context.Context, ids []string) ([]*Price, error)

	// Group-related operations (minimal set)
	GetByGroupIDs(ctx context.Context, groupIDs []string) ([]*Price, error)
	ClearByGroupID(ctx context.Context, groupID string) error

	GetByLookupKey(ctx context.Context, lookupKey string) (*Price, error)
}
