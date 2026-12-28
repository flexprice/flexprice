package service

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	ierr "github.com/flexprice/flexprice/internal/errors"
)

// CollectionsHooks is what billing and the email engine need from dunning collections
// (internal/ee/service/collections), which is built on this package. main injects it into ServiceParams, so this
// package never imports collections.
type CollectionsHooks interface {
	// CloseSettledInvoiceThreads closes the invoice's dunning threads once its payment settles it. It runs in the
	// transaction of the invoice update.
	CloseSettledInvoiceThreads(ctx context.Context, inv *invoice.Invoice) error

	// DeleteMailbox removes a connected mailbox and revokes its grant unless another mailbox holds it.
	DeleteMailbox(ctx context.Context, id string) error

	// SweepMailboxReplies reads the threads of mailbox sends not yet read and settles console replies whose request
	// stopped mid-send. The email dispatcher runs it each run.
	SweepMailboxReplies(ctx context.Context)

	// ReconcileMailboxThread reads the thread of a sent mailbox email whose send was resumed, so replies that arrived
	// while it was unrecorded are recorded.
	ReconcileMailboxThread(ctx context.Context, emailLogID string) error

	// AwaitingReplySince reports whether the customer replied about the invoice after since and is waiting on an answer.
	AwaitingReplySince(ctx context.Context, invoiceID string, since time.Time) (bool, error)

	// OpenMailboxThread records the invoice's dunning thread a mailbox email started, or moves on the one it was sent
	// into, under the invoice's conversation lock. It returns the thread's id.
	OpenMailboxThread(ctx context.Context, t *emailthread.EmailThread) (string, error)

	// SupersedeMailboxCopy replaces the mailbox's copy of a sent message, recorded before the send was, with the send.
	SupersedeMailboxCopy(ctx context.Context, threadID, providerMessageID, mailbox string) error

	// RecomputeReplyState recomputes whether the thread waits on an answer from mailbox.
	RecomputeReplyState(ctx context.Context, threadID, mailbox string) error
}

// collections returns the injected collections hooks, or ones that do nothing when none are: only tests of this
// package build ServiceParams without them, and they cannot import collections.
func (p ServiceParams) collections() CollectionsHooks {
	if p.Collections == nil {
		return noCollections{}
	}

	return p.Collections
}

// noCollections stands in for collections when it is not wired. Removing a mailbox fails rather than leaving its
// grant behind; everything else has nothing to update.
type noCollections struct{}

func (noCollections) CloseSettledInvoiceThreads(context.Context, *invoice.Invoice) error { return nil }

func (noCollections) DeleteMailbox(context.Context, string) error {
	return ierr.NewError("collections is not configured").
		WithHint("Connected mailboxes cannot be removed in this deployment").
		Mark(ierr.ErrInvalidOperation)
}

func (noCollections) SweepMailboxReplies(context.Context) {}

func (noCollections) ReconcileMailboxThread(context.Context, string) error { return nil }

func (noCollections) AwaitingReplySince(context.Context, string, time.Time) (bool, error) {
	return false, nil
}

func (noCollections) OpenMailboxThread(context.Context, *emailthread.EmailThread) (string, error) {
	return "", nil
}

func (noCollections) SupersedeMailboxCopy(context.Context, string, string, string) error { return nil }

func (noCollections) RecomputeReplyState(context.Context, string, string) error { return nil }
