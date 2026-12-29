package collections

import (
	"context"

	collectionsdomain "github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

// emailMetaReconcileFailedAt is written when reconciling a marked thread fails, which requeues the email.
const emailMetaReconcileFailedAt = "nylas_reconcile_failed_at"

// lockInvoiceConversation is taken first by every writer to the invoice's threads, so a reply cannot be recorded
// mid-send.
func (p *conversationService) lockInvoiceConversation(ctx context.Context, invoiceID string) error {
	if err := p.DB.LockWithWait(ctx, postgres.LockRequest{Key: collectionsdomain.ConversationLockKey(ctx, invoiceID)}); err != nil {
		return ierr.WithError(err).WithHint("Failed to lock the invoice's email conversation").Mark(ierr.ErrDatabase)
	}

	return nil
}

func (p *conversationService) lockThreadInvoice(ctx context.Context, threadID string) error {
	invoiceID, err := p.threadInvoiceID(ctx, threadID)
	if err != nil {
		return err
	}

	return p.lockInvoiceConversation(ctx, invoiceID)
}

// recordInvoiceThread locks the invoice row, so a settlement either waits and closes this thread or commits first
// and the thread starts closed.
func (p *conversationService) recordInvoiceThread(ctx context.Context, t *emailthread.EmailThread) (string, error) {
	inv, err := p.InvoiceRepo.GetForUpdate(ctx, t.EntityID)
	if err != nil {
		return "", err
	}

	t.ThreadStatus = types.EmailThreadStatusOpen
	if invoiceSettled(inv) {
		t.ThreadStatus = types.EmailThreadStatusClosed
	}

	return p.upsertProviderThread(ctx, t)
}

// invoiceSettled checks the balance too: a gateway can report SUCCEEDED for a partial payment.
func invoiceSettled(inv *invoice.Invoice) bool {
	return inv.PaymentStatus.SettlesInvoice() && !inv.AmountRemaining.IsPositive()
}
