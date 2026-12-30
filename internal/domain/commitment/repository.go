package commitment

import (
	"context"
	"time"
)

// Repository is the storage surface for commitments.
type Repository interface {
	Create(ctx context.Context, c *Commitment) (*Commitment, error)
	Get(ctx context.Context, id string) (*Commitment, error)
	GetByIdempotencyKey(ctx context.Context, key string) (*Commitment, error)
	Update(ctx context.Context, c *Commitment) (*Commitment, error)
	// Delete archives the commitment, which frees its idempotency key.
	Delete(ctx context.Context, id string) error
	List(ctx context.Context, filter *Filter) ([]*Commitment, error)
	// ListTrueUpCustomerIDs returns distinct customers with binding per-period commitments overlapping [start, end).
	ListTrueUpCustomerIDs(ctx context.Context, start, end time.Time) ([]string, error)
	Count(ctx context.Context, filter *Filter) (int, error)
	// CountBy returns the Count of the filter per value of one column, e.g. product_id; commitments with no value are left out.
	CountBy(ctx context.Context, filter *Filter, column string) (map[string]int, error)
}
