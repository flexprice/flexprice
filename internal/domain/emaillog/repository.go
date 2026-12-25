package emaillog

import (
	"context"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository is the persistence contract for customer email logs.
type Repository interface {
	// Create inserts an email log; a second automatic email for the same entity and template, a repeated idempotency
	// key, or a provider message already stored returns ErrAlreadyExists.
	Create(ctx context.Context, e *EmailLog) error

	// Get returns the email log of the tenant and environment in ctx, archived or not.
	Get(ctx context.Context, id string) (*EmailLog, error)

	// GetByIdempotencyKey returns the email created with this idempotency key.
	GetByIdempotencyKey(ctx context.Context, key string) (*EmailLog, error)

	// GetForUpdate reads an email log and locks its row until the surrounding transaction ends.
	GetForUpdate(ctx context.Context, id string) (*EmailLog, error)

	// Update saves every field that may change after creation as given, so a nil field is cleared; callers start
	// from a loaded row. The kind (direction, template, trigger), sender, delivery and thread fields, retry wait,
	// pending provider thread, metadata and status are saved.
	Update(ctx context.Context, e *EmailLog) error

	// List and Count return the emails matching filter; see types.EmailLogFilter for the scope and direction rules.
	List(ctx context.Context, filter *types.EmailLogFilter) ([]*EmailLog, error)
	Count(ctx context.Context, filter *types.EmailLogFilter) (int, error)

	// ListEnvironmentsWithQueuedEmails returns, across all tenants, every environment holding a queued email.
	ListEnvironmentsWithQueuedEmails(ctx context.Context) ([]types.TenantEnvironment, error)

	// ListQueued returns up to limit queued outbound emails of the environment in ctx, manual sends first, then
	// oldest first. An email waiting out a retry is left out until its wait ends or it is a day old.
	ListQueued(ctx context.Context, limit int) ([]*EmailLog, error)
}
