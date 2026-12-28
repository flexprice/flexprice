package suggestion

import (
	"context"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository stores suggestions kept for review. Every method reads and writes the tenant and environment in ctx.
type Repository interface {
	// Create inserts s; a second published suggestion of its type for the same source message returns
	// ErrAlreadyExists.
	Create(ctx context.Context, s *StoredSuggestion) error

	Get(ctx context.Context, id string) (*StoredSuggestion, error)

	// GetForUpdate reads a published suggestion and locks its row until the surrounding transaction ends.
	GetForUpdate(ctx context.Context, id string) (*StoredSuggestion, error)

	// Update saves the review status, override payload and reviewer.
	Update(ctx context.Context, s *StoredSuggestion) error

	// List and Count return the suggestions matching filter, published ones unless it names a status.
	List(ctx context.Context, filter *types.SuggestionFilter) ([]*StoredSuggestion, error)
	Count(ctx context.Context, filter *types.SuggestionFilter) (int, error)
}
