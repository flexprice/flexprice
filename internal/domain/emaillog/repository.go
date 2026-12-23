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

	// Update saves the delivery fields (provider message id, status, reason, timestamps, metadata) and what a dunning
	// thread shows of a sent email (thread, from name, body text, attachments).
	Update(ctx context.Context, e *EmailLog) error
	// SwitchSender saves the provider, From, Reply-To and mailbox with the metadata, for an email moved to another
	// sender before it was sent.
	SwitchSender(ctx context.Context, e *EmailLog) error

	// List and Count return one direction of emails, outbound unless the filter asks for inbound.
	List(ctx context.Context, filter *types.EmailLogFilter) ([]*EmailLog, error)
	Count(ctx context.Context, filter *types.EmailLogFilter) (int, error)

	// ListEnvironmentsWithQueuedEmails returns, across all tenants, every environment holding a queued email.
	ListEnvironmentsWithQueuedEmails(ctx context.Context) ([]types.TenantEnvironment, error)

	// ListQueued returns up to limit queued outbound emails of the environment in ctx, manual sends first, then
	// oldest first.
	ListQueued(ctx context.Context, limit int) ([]*EmailLog, error)

	// RecordThreadMessage stores e, an email received in its dunning thread or sent from the mailbox outside
	// Flexprice, unless the thread holds its provider message already: then it returns that row's id and false, or an
	// empty id when the provider message is stored outside the thread.
	RecordThreadMessage(ctx context.Context, e *EmailLog) (string, bool, error)

	// MarkMessageSent turns the thread's stored inbound copy of a provider message from mailbox into the merchant's own
	// mailbox message. It reports whether a row changed.
	MarkMessageSent(ctx context.Context, threadID, providerMessageID, mailbox string) (bool, error)

	// SupersedeMailboxCopy archives the thread's copy of a provider message from mailbox, recorded from the mailbox
	// before the email log that sent it was placed in the thread, and frees its provider id for that log.
	SupersedeMailboxCopy(ctx context.Context, threadID, providerMessageID, mailbox string) error

	// SetAnswerHeld marks the thread's message id as a mailbox answer held for a console reply, or releases it;
	// ErrNotFound when the thread has no email id.
	SetAnswerHeld(ctx context.Context, threadID, id string, held bool) error

	// ConsoleReplyInFlight reports a dunning_reply log of the invoice thread queued within window and not marked
	// uncertain.
	ConsoleReplyInFlight(ctx context.Context, threadID string, window time.Duration) (bool, error)

	// UncertainConsoleAnswer returns the thread message answered by the invoice thread's latest dunning_reply log
	// queued within window and marked uncertain, and whether there is one.
	UncertainConsoleAnswer(ctx context.Context, threadID string, window time.Duration) (string, bool, error)

	// ListUnrecordedThreads returns, across tenants, up to limit sent mailbox emails whose provider thread is not
	// yet fully recorded, least recently updated first. Only ID, TenantID and EnvironmentID are set.
	ListUnrecordedThreads(ctx context.Context, limit int) ([]*EmailLog, error)

	// ListStalledConsoleReplies returns, across tenants, up to limit console replies still queued after age and not
	// marked uncertain, oldest first. Only ID, TenantID and EnvironmentID are set.
	ListStalledConsoleReplies(ctx context.Context, age time.Duration, limit int) ([]*EmailLog, error)
}
