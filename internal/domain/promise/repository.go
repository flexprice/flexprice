package promise

import (
	"context"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository stores promises to pay. Every method reads and writes the tenant and environment in ctx, except a List
// with PromiseFilter.AcrossTenants.
type Repository interface {
	Create(ctx context.Context, p *Promise) error

	Get(ctx context.Context, id string) (*Promise, error)

	// GetForUpdate reads a published promise and locks its row until the surrounding transaction ends.
	GetForUpdate(ctx context.Context, id string) (*Promise, error)

	// Update saves the state, date, grace, note and resolution.
	Update(ctx context.Context, p *Promise) error

	// List and Count return the promises matching filter, published ones unless it names a status.
	List(ctx context.Context, filter *types.PromiseFilter) ([]*Promise, error)
	Count(ctx context.Context, filter *types.PromiseFilter) (int, error)
}
