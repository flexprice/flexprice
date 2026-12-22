package emailthread

import (
	"context"
	"time"
)

// Repository stores dunning threads and their messages. Writes run in the caller's transaction, after the caller took
// the invoice's conversation lock (collections.ConversationLockKey); the repository never takes it.
type Repository interface {
	// UpsertForProviderThread returns the id of the live thread for t's connection and provider thread, creating it
	// from t when new. An existing thread only moves its last_message_at forward; its reply state is left alone, so a
	// reminder never clears awaiting_reply.
	UpsertForProviderThread(ctx context.Context, t *EmailThread) (string, error)

	// RecordMessage stores m and moves its thread's activity time. When the provider message is already in the thread
	// it returns that row's id and false.
	RecordMessage(ctx context.Context, m *EmailMessage) (string, bool, error)

	// GetInvoiceID returns the invoice an invoice thread belongs to, archived or not; ErrNotFound when there is no such
	// thread.
	GetInvoiceID(ctx context.Context, threadID string) (string, error)

	// SetReplyState sets whether the customer awaits an answer as of at, unless the thread's latest exchange is
	// newer; on a tie the later call wins.
	SetReplyState(ctx context.Context, threadID string, awaitingReply bool, at time.Time) error

	// ListByInvoice returns the invoice's live threads, most recently active first, each with its live messages.
	ListByInvoice(ctx context.Context, invoiceID string) ([]*ThreadWithMessages, error)

	// GetMessage returns a message by id, archived or not; ErrNotFound when there is none.
	GetMessage(ctx context.Context, id string) (*EmailMessage, error)

	// GetReplyTarget returns the invoice's live thread and its latest live message, skipping an inbound one claiming
	// the thread's mailbox as sender; ErrNotFound when there is no such thread or message.
	GetReplyTarget(ctx context.Context, invoiceID, threadID string) (*ReplyTarget, error)

	// InboundSince reports whether the thread has a live inbound message not from mailbox written after the message
	// with the provider id answered (by sent_at, then recording order), or any such message when answered is not stored.
	InboundSince(ctx context.Context, threadID, answered, mailbox string) (bool, error)

	// MarkMessageSent turns the thread's stored inbound copy of a provider message from mailbox into an outbound one.
	// It reports whether a row changed.
	MarkMessageSent(ctx context.Context, threadID, providerMessageID, mailbox string) (bool, error)

	// ReopenAfterConsoleAnswer marks the customer as awaiting an answer when the thread's latest exchange is a console
	// reply and the inbound provider message was written after the message that reply answered.
	ReopenAfterConsoleAnswer(ctx context.Context, threadID, providerMessageID string) error

	// FindByGrant returns, across tenants, up to two live threads of the provider thread whose mailbox holds the grant
	// with hash grantHash. It reads tenants from the matches, not from ctx.
	FindByGrant(ctx context.Context, grantHash, providerThreadID string) ([]*GrantThreadMatch, error)

	// UnmatchedGrantThread reads, across tenants, the thread, unrecorded-thread marks and in-progress sends of the
	// grant's mailboxes for a provider thread, in one statement.
	UnmatchedGrantThread(ctx context.Context, grantHash, providerThreadID string) (*UnmatchedGrantThread, error)

	// LatestUnrecordedMessage returns the thread's newest live message that is not a recorded console reply, with
	// whether it was recorded after the chain of console replies ending at queuedAt began: each reply queued within
	// window of the next. It returns (nil, nil) when the thread has no such message.
	LatestUnrecordedMessage(ctx context.Context, threadID string, queuedAt time.Time, window time.Duration) (*LatestMessage, error)
}
