package collections

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/types"
)

// WithHooks returns p with Collections set to this package's hooks, which run with the returned params.
func WithHooks(p service.ServiceParams) service.ServiceParams {
	h := &hooks{}
	p.Collections = h
	h.p = p

	return p
}

// hooks implements service.CollectionsHooks.
type hooks struct {
	p service.ServiceParams
}

// CloseSettledInvoiceThreads closes the invoice's dunning threads once its payment settles it. Every path that settles
// an owed invoice calls it in the transaction of its invoice update, without the conversation lock (closeEntityThreads).
func (h *hooks) CloseSettledInvoiceThreads(ctx context.Context, inv *invoice.Invoice) error {
	if !invoiceSettled(inv) {
		return nil
	}

	return closeEntityThreads(ctx, h.p, types.SystemEntityTypeInvoice, inv.ID)
}

func (h *hooks) DeleteMailbox(ctx context.Context, id string) error {
	return NewEmailSenderService(h.p).DeleteEmailSender(ctx, id)
}

func (h *hooks) SweepMailboxReplies(ctx context.Context) {
	s := &reminderService{ServiceParams: h.p}
	s.reconcileMarkedMailboxEmails(ctx)
	s.settleStalledConsoleReplies(ctx)
}

func (h *hooks) ReconcileMailboxThread(ctx context.Context, emailLogID string) error {
	return (&reminderService{ServiceParams: h.p}).reconcileMailboxThread(ctx, emailLogID)
}

func (h *hooks) AwaitingReplySince(ctx context.Context, invoiceID string, since time.Time) (bool, error) {
	return awaitingReplySince(ctx, h.p, invoiceID, since)
}

func (h *hooks) OpenMailboxThread(ctx context.Context, t *emailthread.EmailThread) (string, error) {
	if err := lockInvoiceConversation(ctx, h.p, t.EntityID); err != nil {
		return "", err
	}

	return recordInvoiceThread(ctx, h.p, t)
}

func (h *hooks) SupersedeMailboxCopy(ctx context.Context, threadID, providerMessageID, mailbox string) error {
	return supersedeMailboxCopy(ctx, h.p, threadID, providerMessageID, mailbox)
}

func (h *hooks) RecomputeReplyState(ctx context.Context, threadID, mailbox string) error {
	return recomputeReplyState(ctx, h.p, threadID, mailbox)
}
