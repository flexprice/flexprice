package collections

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/types"
)

type hooks struct {
	s *reminderService
}

func NewHooks(p service.ServiceParams) interfaces.CollectionsHook {
	return &hooks{s: newReminderService(p)}
}

// CloseSettledInvoiceThreads runs in its own transaction once the settling invoice update commits, without the
// conversation lock.
func (h *hooks) CloseSettledInvoiceThreads(ctx context.Context, inv *invoice.Invoice) error {
	if !invoiceSettled(inv) {
		return nil
	}

	return h.s.closeEntityThreads(ctx, types.SystemEntityTypeInvoice, inv.ID)
}

func (h *hooks) SweepMailboxReplies(ctx context.Context) {
	h.s.reconcileMarkedMailboxEmails(ctx)
}

func (h *hooks) ReconcileMailboxThread(ctx context.Context, emailLogID string) error {
	return h.s.reconcileMailboxThread(ctx, emailLogID)
}

func (h *hooks) AwaitingReplySince(ctx context.Context, invoiceID string, since time.Time) (bool, error) {
	return h.s.awaitingReplySince(ctx, invoiceID, since)
}

func (h *hooks) OpenMailboxThread(ctx context.Context, t *emailthread.EmailThread) (string, error) {
	if err := h.s.lockInvoiceConversation(ctx, t.EntityID); err != nil {
		return "", err
	}

	return h.s.recordInvoiceThread(ctx, t)
}

func (h *hooks) SupersedeMailboxCopy(ctx context.Context, threadID, providerMessageID, mailbox string) error {
	return h.s.supersedeMailboxCopy(ctx, threadID, providerMessageID, mailbox)
}

func (h *hooks) RecomputeReplyState(ctx context.Context, threadID, mailbox string) error {
	return h.s.recomputeReplyState(ctx, threadID, mailbox)
}
