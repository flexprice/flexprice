package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// emailMetaReconcileFailedAt is written when reconciling a marked thread fails, which requeues the email.
const emailMetaReconcileFailedAt = "nylas_reconcile_failed_at"

// lockInvoiceConversation takes the invoice's conversation advisory lock first, before any thread or message, for
// every writer to the invoice's threads (a reminder send, a recorded reply, a merchant's answer), so a reply cannot be
// recorded mid-send and the locks on threads and messages never cross.
func (s *emailThreadService) lockInvoiceConversation(ctx context.Context, invoiceID string) error {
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

	return s.lockInvoiceConversation(ctx, invoiceID)
}

// recordInvoiceThread locks the invoice, so a settlement either waits and closes this thread or commits first
// and the thread starts closed.
func (s *emailThreadService) recordInvoiceThread(ctx context.Context, t *emailthread.EmailThread) (string, error) {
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

// RecordMailboxSend takes the conversation lock first; the mailbox's copy of the message, when recorded before the
// send, is archived, since it may have counted as the merchant's answer and the email replacing it never does.
func (s *emailThreadService) RecordMailboxSend(ctx context.Context, sent *emaillog.EmailLog, providerThreadID string) error {
	if err := s.lockInvoiceConversation(ctx, sent.EntityID); err != nil {
		return err
	}

	threadID, err := s.recordInvoiceThread(ctx, &emailthread.EmailThread{
		ID:               types.GenerateUUIDWithPrefix(types.UUIDPrefixEmailThread),
		EntityType:       types.SystemEntityTypeInvoice,
		EntityID:         sent.EntityID,
		ConnectionID:     sent.ConnectionID,
		Provider:         types.EmailProviderNylas,
		ProviderThreadID: providerThreadID,
		Subject:          lo.ToPtr(sent.Subject),
		BaseModel:        types.BaseModel{CreatedAt: lo.FromPtr(sent.SentAt)},
	})
	if err != nil {
		return err
	}

	mailbox := types.BareAddress(sent.FromAddress)
	if err := s.supersedeMailboxCopy(ctx, threadID, lo.FromPtr(sent.ProviderMessageID), mailbox); err != nil {
		return err
	}

	if err := s.EmailLogRepo.Update(ctx, emaillog.NewEmailLogBuilder(sent).WithThread(threadID).Build()); err != nil {
		return err
	}

	return s.recomputeReplyState(ctx, threadID, mailbox)
}

// invoiceSettled checks the balance too: a gateway can report SUCCEEDED for a partial payment.
func invoiceSettled(inv *invoice.Invoice) bool {
	return inv.PaymentStatus.SettlesInvoice() && !inv.AmountRemaining.IsPositive()
}
