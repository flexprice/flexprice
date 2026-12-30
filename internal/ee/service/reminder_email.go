package service

import (
	"context"

	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/email/render"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

func (s *emailNotificationService) QueueReminderEmail(ctx context.Context, r emaillog.ReminderEmail) (*emaillog.EmailLog, error) {
	key := emaillog.ReminderEmailKey(r.InvoiceID, r.ReminderID, r.ApprovedAt)
	existing, err := s.EmailLogRepo.GetByIdempotencyKey(ctx, key)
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
	return s.queue(ctx, outgoingEmail{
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
		metadata:       types.Metadata{emaillog.MetaReminderBody: r.Body, emaillog.MetaReminderID: r.ReminderID},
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

	emailed := false
	err = s.transition(ctx, e.ID, func(cur *emaillog.EmailLog) *emaillog.EmailLog {
		switch {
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
func (s *emailNotificationService) composeReminderEmail(ctx context.Context, e *emaillog.EmailLog) (*composedEmail, error) {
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
	if !invoiceStillOwed(inv.InvoiceStatus, inv.PaymentStatus, inv.AmountRemaining.IsPositive()) {
		return nil, ierr.NewError("invoice is no longer owed").
			WithHint("The invoice was paid or voided before the reminder was sent").
			Mark(ierr.ErrInvalidOperation)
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
	if err := s.attachInvoiceFile(ctx, e, invoiceSvc, inv, &view, composed, true); err != nil {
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
