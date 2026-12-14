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
	// List returns active aliases, newest first, optionally for one entity.
	List(ctx context.Context, entityID string, limit, offset int) ([]*Alias, int, error)
	// Delete deactivates one alias.
	Delete(ctx context.Context, id string) error
}
