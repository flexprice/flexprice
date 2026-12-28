package collections

import (
	"context"

	collectionsdomain "github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

// The dunning conversation lives in email_threads (one per provider conversation about an invoice, EmailThreadRepo)
// and the email logs placed in them, sent or received (EmailLogRepo); email_conversation.go composes it.
// Every write runs in the caller's transaction, after lockInvoiceConversation.

// emailMetaReconcileFailedAt, on an email log sent from a connected mailbox, is when reconciling the marked thread
// last failed; writing it requeues the email.
const emailMetaReconcileFailedAt = "nylas_reconcile_failed_at"

// lockInvoiceConversation takes the invoice's conversation lock for the rest of the transaction. Every writer to
// its threads takes it first (see collectionsdomain.ConversationLockKey), so a reply cannot be recorded mid-send.
func lockInvoiceConversation(ctx context.Context, p service.ServiceParams, invoiceID string) error {
	if err := p.DB.LockWithWait(ctx, postgres.LockRequest{Key: collectionsdomain.ConversationLockKey(ctx, invoiceID)}); err != nil {
		return ierr.WithError(err).WithHint("Failed to lock the invoice's email conversation").Mark(ierr.ErrDatabase)
	}

	return nil
}

// lockThreadInvoice takes the conversation lock of the invoice a thread belongs to, before the thread or its messages
// are written.
func lockThreadInvoice(ctx context.Context, p service.ServiceParams, threadID string) error {
	invoiceID, err := threadInvoiceID(ctx, p, threadID)
	if err != nil {
		return err
	}

	return lockInvoiceConversation(ctx, p, invoiceID)
}

// recordInvoiceThread records the invoice's dunning thread t, or moves on the live one of its provider thread; the
// thread's provider_thread_id is the only record of the provider's thread. A thread first recorded once the invoice
// is paid starts closed. It runs in the caller's transaction, after lockInvoiceConversation. The invoice row is
// locked, so a settlement either waits and then closes this thread, or commits before its status is read.
func recordInvoiceThread(ctx context.Context, p service.ServiceParams, t *emailthread.EmailThread) (string, error) {
	inv, err := p.InvoiceRepo.GetForUpdate(ctx, t.EntityID)
	if err != nil {
		return "", err
	}

	t.ThreadStatus = types.EmailThreadStatusOpen
	if invoiceSettled(inv) {
		t.ThreadStatus = types.EmailThreadStatusClosed
	}

	return upsertProviderThread(ctx, p, t)
}

// closeSettledInvoiceThreads closes the invoice's dunning threads once its payment status settles it. Every path that
// settles an owed invoice calls it in the transaction of its invoice update, without the conversation lock
// (closeEntityThreads).
func closeSettledInvoiceThreads(ctx context.Context, p service.ServiceParams, inv *invoice.Invoice) error {
	if !invoiceSettled(inv) {
		return nil
	}

	return closeEntityThreads(ctx, p, types.SystemEntityTypeInvoice, inv.ID)
}

// invoiceSettled reports whether nothing is left to collect: a gateway can report SUCCEEDED for a partial payment.
func invoiceSettled(inv *invoice.Invoice) bool {
	return inv.PaymentStatus.SettlesInvoice() && !inv.AmountRemaining.IsPositive()
}
