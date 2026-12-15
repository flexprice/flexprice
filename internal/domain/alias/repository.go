package alias

import (
	"context"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository persists aliases.
type Repository interface {
	// Create saves the alias; the latest wins: one of the same entity type and value for another entity is turned off,
	// one for the same entity is kept and takes this alias's source.
	Create(ctx context.Context, a *Alias) error
	// Find returns the entity each value of entityType maps to; values with none are absent.
	Find(ctx context.Context, entityType types.AliasEntityType, values []string) (map[string]string, error)
	Get(ctx context.Context, id string) (*Alias, error)
	// List returns active aliases, newest first unless sorted, with the total that match.
	List(ctx context.Context, filter *types.AliasFilter) ([]*Alias, int, error)
	// Delete deactivates one alias.
	Delete(ctx context.Context, id string) error
	// GetLinkedCustomerID returns the customer a customer alias points at, in any status; "" for another entity type.
	GetLinkedCustomerID(ctx context.Context, id string) (string, error)
}
