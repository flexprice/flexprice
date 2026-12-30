package service

import (
	"context"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/email/render"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

func (s *emailNotificationService) QueueReminderEmail(ctx context.Context, r emaillog.ReminderEmail) (*emaillog.EmailLog, error) {
	key := emaillog.ReminderEmailKey(r.InvoiceID, r.ReminderID, r.ApprovedAt)
	existing, err := s.EmailLogRepo.GetByIdempotencyKey(ctx, key)
	if err == nil && existing.TemplateKey != types.EmailTemplateInvoicePaymentReminder {
		// The key space is shared with emails whose keys clients choose; another email holding it is not this one.
		return nil, ierr.NewError("reminder email key already used by another email").Mark(ierr.ErrAlreadyExists)
	}
	if err == nil {
		return existing, nil
	}
	if !ierr.IsNotFound(err) {
		return nil, err
	}

	inv, err := s.InvoiceRepo.Get(ctx, r.InvoiceID)
	if err != nil {
		return nil, err
	}
	merchant, err := invoiceMerchant(ctx, s.ServiceParams, inv)
	if err != nil {
		return nil, err
	}
	// With a default mailbox connected, the reminder goes from it so the customer's reply comes back as a thread.
	scopedCtx, err := NewBillingEntityService(s.ServiceParams).ScopeToInvoice(ctx, inv.ID)
	if err != nil {
		return nil, err
	}
	mailbox, err := NewMailboxService(s.ServiceParams).defaultSender(scopedCtx)
	if err != nil {
		return nil, err
	}
	return s.queue(ctx, outgoingEmail{
		mailbox:        mailbox,
		entityType:     types.SystemEntityTypeInvoice,
		entityID:       r.InvoiceID,
		customerID:     r.CustomerID,
		templateKey:    types.EmailTemplateInvoicePaymentReminder,
		trigger:        types.EmailTriggerManual,
		subject:        r.Subject,
		to:             r.Recipients,
		senderName:     merchant.Name,
		replyTo:        merchant.BillingDetails.ReplyToEmail(),
		idempotencyKey: &key,
		bodyText:       r.Body,
		metadata: types.Metadata{
			emaillog.MetaReminderBody: r.Body,
			emaillog.MetaReminderID:   r.ReminderID,
			emaillog.MetaApprovedAt:   r.ApprovedAt.UTC().Format(time.RFC3339Nano),
		},
	})
}

func (s *emailNotificationService) CancelReminderEmail(ctx context.Context, key string) error {
	e, err := s.EmailLogRepo.GetByIdempotencyKey(ctx, key)
	if ierr.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if e.TemplateKey != types.EmailTemplateInvoicePaymentReminder {
		return nil // another email holds the key; no reminder email was queued under it
	}

	emailed := false
	err = s.transition(ctx, e.ID, func(cur *emaillog.EmailLog) *emaillog.EmailLog {
		switch {
		// A mailbox attempt may be out unrecorded; the send finishing under its key records it.
		case cur.DeliveryStatus == types.EmailDeliveryStatusQueued && mailboxMayHaveSent(cur):
			emailed = true
		case cur.DeliveryStatus == types.EmailDeliveryStatusQueued:
			return emaillog.NewEmailLogBuilder(cur).
				WithDeliveryStatus(types.EmailDeliveryStatusSkipped).
				WithStatusReason("The reminder was reopened before this email was sent").
				Build()
		case !cur.DeliveryStatus.IsFinal():
			emailed = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	if emailed {
		return ierr.NewError("reminder already emailed").
			WithHint("This reminder was already emailed to the customer, so it cannot be reopened.").
			Mark(ierr.ErrVersionConflict)
	}
	return nil
}

// composeReminderEmail lays the text frozen at approval into the shared layout; it never rewrites the text.
func (s *emailNotificationService) composeReminderEmail(ctx context.Context, e *emaillog.EmailLog, linkPDF bool) (*composedEmail, error) {
	body := e.Metadata[emaillog.MetaReminderBody]
	if body == "" {
		return nil, ierr.NewError("reminder email has no text").
			WithHint("The approved reminder text is missing from this email").
			Mark(ierr.ErrValidation)
	}

	invoiceSvc := NewInvoiceService(s.ServiceParams)
	inv, err := invoiceSvc.GetInvoice(ctx, e.EntityID)
	if err != nil {
		return nil, err
	}
	// An earlier mailbox attempt may be out: retried under its key, Nylas returns the accepted email instead of
	// sending again, so it is recorded with its thread rather than failed for a payment or reply that came after.
	resumed := mailboxMayHaveSent(e)
	if !resumed && !invoiceStillOwed(inv.InvoiceStatus, inv.PaymentStatus, inv.AmountRemaining.IsPositive()) {
		return nil, ierr.NewError("invoice is no longer owed").
			WithHint("The invoice was paid or voided before the reminder was sent").
			Mark(ierr.ErrInvalidOperation)
	}
	// Checked again under lock right before the send; failing here first skips building the email.
	if !resumed {
		if err := s.replyStopsReminder(ctx, e); err != nil {
			return nil, err
		}
	}
	if err := invoiceSvc.WithHostedInvoiceURLs(ctx, inv); err != nil {
		return nil, err
	}
	merchant, err := invoiceMerchant(ctx, s.ServiceParams, &inv.Invoice)
	if err != nil {
		return nil, err
	}

	view := render.Invoice{Number: invoiceNumber(&inv.Invoice), ViewURL: inv.HostedInvoiceURL}
	composed := &composedEmail{metadata: map[string]string{}}
	if err := s.attachInvoiceFile(ctx, e, invoiceSvc, inv, &view, composed, true, linkPDF); err != nil {
		return nil, err
	}

	composed.content, err = render.PaymentReminder(e.Subject, render.Reminder{
		Merchant:     merchant.Name,
		ContactEmail: merchant.BillingDetails.ReplyToEmail(),
		Body:         body,
		ViewURL:      view.ViewURL,
		PDFAttached:  view.PDFAttached,
		PDFURL:       view.PDFURL,
	})
	return composed, err
}

// invoiceStillOwed reports an invoice a reminder can still be about: finalized and not paid.
func invoiceStillOwed(status types.InvoiceStatus, payment types.PaymentStatus, hasBalance bool) bool {
	return status == types.InvoiceStatusFinalized && payment != types.PaymentStatusSucceeded && hasBalance
}

// replyStopsReminder lets a reminder approved after the reply go: that was a deliberate choice.
func (s *emailNotificationService) replyStopsReminder(ctx context.Context, e *emaillog.EmailLog) error {
	if e.TemplateKey != types.EmailTemplateInvoicePaymentReminder {
		return nil
	}
	// Measured from the approval, not the queueing just after it. Emails queued before this was stored fall back to
	// their creation time.
	since := e.CreatedAt
	if at, err := time.Parse(time.RFC3339Nano, e.Metadata[emaillog.MetaApprovedAt]); err == nil {
		since = at
	}
	if s.Collections == nil {
		return nil
	}

	awaiting, err := s.Collections.AwaitingReplySince(ctx, e.EntityID, since)
	if err != nil {
		return err
	}
	if awaiting {
		return ierr.NewError("customer replied after approval").
			WithHint("The customer replied after this reminder was approved, so it was not sent. Answer them from Replies or from the connected mailbox.").
			Mark(ierr.ErrInvalidOperation)
	}
	return nil
}

// lockForSend locks a queued email for its send and makes the final checks. It returns nil when the email is no
// longer queued, or when a check stopped it, which is then set in stopped for the caller to record after the
// transaction. For a reminder the invoice's case row stays locked too, so a reply cannot be recorded mid-send. A
// resumed send skips the reply check, as composeReminderEmail does.
func (s *emailNotificationService) lockForSend(ctx context.Context, id string, resumed bool, stopped *error) (*emaillog.EmailLog, error) {
	cur, err := s.EmailLogRepo.GetForUpdate(ctx, id)
	if err != nil || cur.DeliveryStatus != types.EmailDeliveryStatusQueued {
		return nil, err
	}
	if resumed {
		return cur, nil
	}
	if err := s.replyStopsReminder(ctx, cur); err != nil {
		if !ierr.IsInvalidOperation(err) {
			return nil, err
		}
		*stopped = err
		return nil, nil
	}
	return cur, nil
}

func (s *emailNotificationService) ReminderEmailExtras(ctx context.Context, invoiceID string) (*dto.ReminderEmailExtras, error) {
	cfg, err := GetSetting[settings.EmailNotificationConfig](ctx, NewSettingsService(s.ServiceParams), types.SettingKeyEmailNotificationConfig)
	if err != nil {
		return nil, err
	}

	invoiceSvc := NewInvoiceService(s.ServiceParams)

	inv, err := invoiceSvc.GetInvoice(ctx, invoiceID)
	if err != nil {
		return nil, err
	}

	if err := invoiceSvc.WithHostedInvoiceURLs(ctx, inv); err != nil {
		return nil, err
	}

	return &dto.ReminderEmailExtras{
		InvoiceID:  invoiceID,
		InvoiceURL: inv.HostedInvoiceURL,
		AttachPDF:  cfg.AttachInvoicePDF,
	}, nil
}
