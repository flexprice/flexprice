package emailthread

import (
	"context"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository stores email threads; their messages are email logs, written through emaillog.Repository.
type Repository interface {
	// Create inserts a thread; a second live thread for the same connection and provider thread returns
	// ErrAlreadyExists.
	Create(ctx context.Context, t *EmailThread) error

	// Get returns the thread of the tenant and environment in ctx, archived or not.
	Get(ctx context.Context, id string) (*EmailThread, error)

	// GetForUpdate reads a thread and locks its row until the surrounding transaction ends.
	GetForUpdate(ctx context.Context, id string) (*EmailThread, error)

	// Update saves the subject, thread status, activity times, reply state and status.
	Update(ctx context.Context, t *EmailThread) error

	// List and Count return the threads matching filter, published ones unless it names a status.
	List(ctx context.Context, filter *types.EmailThreadFilter) ([]*EmailThread, error)
	Count(ctx context.Context, filter *types.EmailThreadFilter) (int, error)
}
