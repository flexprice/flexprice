package emailthread

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/types"
)

// Repository writes dunning threads and reads them with their messages, the email logs placed in them; writes to those
// logs go through emaillog.Repository. Writes run in the caller's transaction, after the caller took the invoice's
// conversation lock (collections.ConversationLockKey); the repository never takes it.
type Repository interface {
	// UpsertForProviderThread returns the id of the live thread for t's connection and provider thread, creating it
	// from t when new. An existing thread only moves its last_message_at forward; its reply and thread status are left
	// alone, so a reminder never clears awaiting_reply and a closed thread stays closed.
	UpsertForProviderThread(ctx context.Context, t *EmailThread) (string, error)

	// CloseForEntity closes the entity's live threads; closing a closed thread does nothing. Unlike the other writes it
	// runs without the conversation lock: thread_status is read by no conversation write, and the invoice payment
	// paths that call it must not wait on a send.
	CloseForEntity(ctx context.Context, entityType types.SystemEntityType, entityID string) error

	// TouchLastMessageAt moves the thread's activity time forward to at, for a message newly placed in it;
	// ErrNotFound when there is no such thread.
	TouchLastMessageAt(ctx context.Context, threadID string, at time.Time) error

	// GetInvoiceID returns the invoice an invoice thread belongs to, archived or not; ErrNotFound when there is no such
	// thread.
	GetInvoiceID(ctx context.Context, threadID string) (string, error)

	// RecomputeReplyState sets awaiting_reply and last_exchange_at from the thread's live messages: the customer awaits
	// an answer when their latest message not from mailbox is covered neither by a mailbox answer written at or after
	// it (one held for a console reply aside) nor by a sent console reply to a message written at or after it.
	// ErrNotFound when there is no such thread; an unchanged state is not an error.
	RecomputeReplyState(ctx context.Context, threadID, mailbox string) error

	// ListByInvoice returns the invoice's live threads, most recently active first, each with its live messages.
	ListByInvoice(ctx context.Context, invoiceID string) ([]*ThreadWithMessages, error)

	// GetReplyTarget returns the invoice's live thread and its latest live message, skipping an inbound one claiming
	// the thread's mailbox as sender; ErrNotFound when there is no such thread or message.
	GetReplyTarget(ctx context.Context, invoiceID, threadID string) (*ReplyTarget, error)

	// InboundSince reports whether the thread has a live inbound message not from mailbox written after the message
	// answeredID (by sent_at, then recording order), or any such message when answeredID is not in the thread.
	InboundSince(ctx context.Context, threadID, answeredID, mailbox string) (bool, error)

	// FindByGrant returns, across tenants, up to two live threads of the provider thread whose mailbox holds the grant
	// with hash grantHash. It reads tenants from the matches, not from ctx.
	FindByGrant(ctx context.Context, grantHash, providerThreadID string) ([]*GrantThreadMatch, error)

	// UnmatchedGrantThread reads, across tenants, the thread, unrecorded-thread marks and in-progress sends of the
	// grant's mailboxes for a provider thread, in one statement.
	UnmatchedGrantThread(ctx context.Context, grantHash, providerThreadID string) (*UnmatchedGrantThread, error)

	// LatestUnrecordedMessage returns the thread's newest live message from outside Flexprice (the customer's, or one
	// sent from the mailbox itself; never a console reply or reminder), with whether it was recorded after the chain of
	// console replies ending at queuedAt began: each reply queued within window of the next. It returns (nil, nil) when
	// the thread has no such message. An inbound copy claiming mailbox as sender, not confirmed in Sent, never counts.
	LatestUnrecordedMessage(ctx context.Context, threadID, mailbox string, queuedAt time.Time, window time.Duration) (*LatestMessage, error)
}
