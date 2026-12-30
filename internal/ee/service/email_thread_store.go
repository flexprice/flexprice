package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
)

// emailMetaReconcileFailedAt is written when reconciling a marked thread fails, which requeues the email.
const emailMetaReconcileFailedAt = "nylas_reconcile_failed_at"

// LockInvoiceConversation takes the invoice's conversation advisory lock first, before any thread or message row, for
// every writer to the invoice's threads (a reminder send, a recorded reply, a merchant's answer), so a reply cannot be
// recorded mid-send and the row locks never cross.
func (s *emailThreadService) LockInvoiceConversation(ctx context.Context, invoiceID string) error {
	key := "collections_conversation:" + types.GetTenantID(ctx) + ":" + types.GetEnvironmentID(ctx) + ":" + invoiceID
	if err := s.DB.LockWithWait(ctx, postgres.LockRequest{Key: key}); err != nil {
		return ierr.WithError(err).WithHint("Failed to lock the invoice's email conversation").Mark(ierr.ErrDatabase)
	}

	return nil
}

func (s *emailThreadService) lockThreadInvoice(ctx context.Context, threadID string) error {
	invoiceID, err := s.threadInvoiceID(ctx, threadID)
	if err != nil {
		return err
	}

	return s.LockInvoiceConversation(ctx, invoiceID)
}

// RecordInvoiceThread locks the invoice row, so a settlement either waits and closes this thread or commits first
// and the thread starts closed.
func (s *emailThreadService) RecordInvoiceThread(ctx context.Context, t *emailthread.EmailThread) (string, error) {
	inv, err := s.InvoiceRepo.GetForUpdate(ctx, t.EntityID)
	if err != nil {
		return "", err
	}

	t.ThreadStatus = types.EmailThreadStatusOpen
	if invoiceSettled(inv) {
		t.ThreadStatus = types.EmailThreadStatusClosed
	}

	return s.upsertProviderThread(ctx, t)
}

// invoiceSettled checks the balance too: a gateway can report SUCCEEDED for a partial payment.
func invoiceSettled(inv *invoice.Invoice) bool {
	return inv.PaymentStatus.SettlesInvoice() && !inv.AmountRemaining.IsPositive()
}
