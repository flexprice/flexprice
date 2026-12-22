package emaillog

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository is the persistence contract for customer email logs.
type Repository interface {
	// Create inserts an email log; a second automatic email for the same entity and template,
	// or a repeated idempotency key, returns ErrAlreadyExists.
	Create(ctx context.Context, e *EmailLog) error

	Get(ctx context.Context, id string) (*EmailLog, error)

	// GetByIdempotencyKey returns the email created with this idempotency key.
	GetByIdempotencyKey(ctx context.Context, key string) (*EmailLog, error)

	// GetForUpdate reads an email log and locks its row until the surrounding transaction ends.
	GetForUpdate(ctx context.Context, id string) (*EmailLog, error)

	// Update saves the delivery fields: provider message id, status, reason, timestamps and metadata.
	Update(ctx context.Context, e *EmailLog) error
	// SwitchSender saves the provider, From and Reply-To with the metadata, for an email moved to another sender
	// before it was sent.
	SwitchSender(ctx context.Context, e *EmailLog) error

	List(ctx context.Context, filter *types.EmailLogFilter) ([]*EmailLog, error)
	Count(ctx context.Context, filter *types.EmailLogFilter) (int, error)

	// ListEnvironmentsWithQueuedEmails returns, across all tenants, every environment holding a queued email.
	ListEnvironmentsWithQueuedEmails(ctx context.Context) ([]types.TenantEnvironment, error)

	// ListQueued returns up to limit queued emails of the environment in ctx, manual sends first, then oldest first.
	ListQueued(ctx context.Context, limit int) ([]*EmailLog, error)

	// ConsoleReplyInFlight reports a dunning_reply log of the invoice thread queued within window and not marked
	// uncertain.
	ConsoleReplyInFlight(ctx context.Context, threadID string, window time.Duration) (bool, error)

	// UncertainConsoleAnswer returns the message answered by the invoice thread's latest dunning_reply log queued
	// within window and marked uncertain, and whether there is one.
	UncertainConsoleAnswer(ctx context.Context, threadID string, window time.Duration) (string, bool, error)
}
