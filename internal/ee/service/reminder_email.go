package service

import (
	"context"
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/email/render"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// Metadata keys on a payment reminder email's log.
const (
	emailMetaReminderBody = "reminder_body"
	emailMetaReminderID   = "reminder_id"
	// emailMetaApprovedAt is when the reminder was approved (RFC 3339): a reply recorded after it stops the send.
	emailMetaApprovedAt = "reminder_approved_at"
)

// ReminderEmail is an approved payment reminder, frozen for sending.
type ReminderEmail struct {
	InvoiceID  string
	CustomerID string
	ReminderID string
	Recipients []string
	Subject    string
	Body       string
	ApprovedAt time.Time
}

// reminderEmailKey is stable for one approval: a repeated approval returns its email, a later one makes a new email.
func reminderEmailKey(invoiceID, reminderID string, approvedAt time.Time) string {
	return fmt.Sprintf("reminder:%s:%s:%d", invoiceID, reminderID, approvedAt.UnixMicro())
}

func (s *emailNotificationService) QueueReminderEmail(ctx context.Context, r ReminderEmail) (*emaillog.EmailLog, error) {
	key := reminderEmailKey(r.InvoiceID, r.ReminderID, r.ApprovedAt)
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
	mailbox, err := defaultNylasSender(scopedCtx, s.ServiceParams)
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
			emailMetaReminderBody: r.Body,
			emailMetaReminderID:   r.ReminderID,
			emailMetaApprovedAt:   r.ApprovedAt.UTC().Format(time.RFC3339Nano),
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
	body := e.Metadata[emailMetaReminderBody]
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
	// Checked again under lock right before the send; failing here first skips building the email.
	if err := s.replyStopsReminder(ctx, e); err != nil {
		return nil, err
	}
	viewURL, payable, err := invoiceButton(ctx, s.ServiceParams, inv)
	if err != nil {
		return nil, err
	}
	merchant, err := invoiceMerchant(ctx, s.ServiceParams, &inv.Invoice)
	if err != nil {
		return nil, err
	}

	view := render.Invoice{Number: invoiceNumber(&inv.Invoice), ViewURL: viewURL}
	composed := &composedEmail{metadata: map[string]string{}}
	if err := s.attachInvoiceFile(ctx, e, invoiceSvc, inv, &view, composed, true, linkPDF); err != nil {
		return nil, err
	}

	composed.content, err = render.PaymentReminder(e.Subject, render.Reminder{
		Merchant:     merchant.Name,
		ContactEmail: merchant.BillingDetails.ReplyToEmail(),
		Body:         body,
		ViewURL:      view.ViewURL,
		Payable:      payable,
		PDFAttached:  view.PDFAttached,
		PDFURL:       view.PDFURL,
	})
	return composed, err
}

// invoiceStillOwed reports an invoice a reminder can still be about: finalized and not paid.
func invoiceStillOwed(status types.InvoiceStatus, payment types.PaymentStatus, hasBalance bool) bool {
	return status == types.InvoiceStatusFinalized && payment != types.PaymentStatusSucceeded && hasBalance
}

// reminderEmails is the latest email of each approved reminder in rows, in one query; fresh reads from the primary.
func (s *reminderService) reminderEmails(ctx context.Context, rows []collections.InvoiceWithReminder, fresh bool) (map[string]*dto.ReminderEmailStatus, error) {
	keys := map[string]string{}
	for _, r := range rows {
		if rem := r.Reminder; rem != nil && rem.ReminderStatus == types.ReminderStatusApproved && rem.ApprovedAt != nil {
			keys[r.InvoiceID] = reminderEmailKey(r.InvoiceID, rem.ID, *rem.ApprovedAt)
		}
	}
	emails := map[string]*dto.ReminderEmailStatus{}
	if len(keys) == 0 {
		return emails, nil
	}
	if fresh {
		ctx = types.WithForceWriter(ctx)
	}
	filter := types.NewEmailLogFilter()
	filter.QueryFilter = types.NewNoLimitQueryFilter()
	filter.EntityType = types.SystemEntityTypeInvoice
	filter.EntityIDs = lo.Keys(keys)
	logs, err := s.EmailLogRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	for _, e := range logs {
		if e.TemplateKey == types.EmailTemplateInvoicePaymentReminder && lo.FromPtr(e.IdempotencyKey) == keys[e.EntityID] {
			emails[e.EntityID] = &dto.ReminderEmailStatus{
				Status: e.DeliveryStatus, To: e.ToAddresses, SentAt: e.SentAt, StatusReason: lo.FromPtr(e.StatusReason),
			}
		}
	}
	return emails, nil
}

// replyStopsReminder refuses a reminder the customer replied to after it was approved: the invoice is in Replies for
// an answer, and the reminder would talk past the customer. A reminder approved after the reply was a deliberate
// choice and still goes.
func (s *emailNotificationService) replyStopsReminder(ctx context.Context, e *emaillog.EmailLog) error {
	if e.TemplateKey != types.EmailTemplateInvoicePaymentReminder {
		return nil
	}
	// Measured from the approval, not the queueing just after it. Emails queued before this was stored fall back to
	// their creation time.
	since := e.CreatedAt
	if at, err := time.Parse(time.RFC3339Nano, e.Metadata[emailMetaApprovedAt]); err == nil {
		since = at
	}
	awaiting, err := awaitingReplySince(ctx, s.ServiceParams, e.EntityID, since)
	if err != nil {
		return err
	}
	if awaiting {
		return ierr.NewError("customer replied after approval").
			WithHint("The customer replied after this reminder was approved, so it was not sent. Answer them from Replies").
			Mark(ierr.ErrInvalidOperation)
	}
	return nil
}

// lockForSend locks a queued email for its send and makes the final checks. It returns nil when the email is no
// longer queued, or when a check stopped it, which is then set in stopped for the caller to record after the
// transaction. For a reminder the invoice's case row stays locked too, so a reply cannot be recorded mid-send.
func (s *emailNotificationService) lockForSend(ctx context.Context, id string, stopped *error) (*emaillog.EmailLog, error) {
	cur, err := s.EmailLogRepo.GetForUpdate(ctx, id)
	if err != nil || cur.DeliveryStatus != types.EmailDeliveryStatusQueued {
		return nil, err
	}
	if err := s.replyStopsReminder(ctx, cur); err != nil {
		if !ierr.IsInvalidOperation(err) {
			return nil, err
		}
		*stopped = err
		return nil, nil
	}
	held, err := s.promiseHoldsReminder(ctx, cur)
	if err != nil || held {
		return nil, err
	}
	return cur, nil
}

// promiseHoldsReminder skips a queued reminder email, already locked as cur, while a promise to pay holds the
// invoice: one still needing a date, or one within its grace. The guard is the queued status under the row lock.
func (s *emailNotificationService) promiseHoldsReminder(ctx context.Context, cur *emaillog.EmailLog) (bool, error) {
	if cur.TemplateKey != types.EmailTemplateInvoicePaymentReminder {
		return false, nil
	}
	held, err := invoiceHeldByPromise(ctx, s.ServiceParams, cur.EntityID, clock.Now())
	if err != nil || !held {
		return false, err
	}
	skipped := emaillog.NewEmailLogBuilder(cur).WithDeliveryStatus(types.EmailDeliveryStatusSkipped).WithStatusReason(promiseHoldReason).Build()
	return true, s.EmailLogRepo.Update(ctx, skipped)
}

// invoiceButton is the hosted invoice a reminder email links, and whether the customer can pay there, as the hosted
// page decides it. The checks only name the button, so a failed lookup keeps the link as View invoice.
func invoiceButton(ctx context.Context, params ServiceParams, inv *dto.InvoiceResponse) (string, bool, error) {
	if err := NewInvoiceService(params).WithHostedInvoiceURLs(ctx, inv); err != nil {
		return "", false, err
	}
	if inv.HostedInvoiceURL == "" {
		return "", false, nil
	}
	if err := NewInvoiceService(params).CheckInvoicePayable(ctx, inv); err != nil {
		if !ierr.IsInvalidOperation(err) {
			params.Logger.Info(ctx, "payability check failed, reminder links the invoice without Pay", "error", err, "invoice_id", inv.ID)
		}
		return inv.HostedInvoiceURL, false, nil
	}
	_, payable, err := paymentLinkGateway(ctx, params, inv)
	if err != nil {
		params.Logger.Info(ctx, "payment gateway lookup failed, reminder links the invoice without Pay", "error", err, "invoice_id", inv.ID)
		return inv.HostedInvoiceURL, false, nil
	}
	return inv.HostedInvoiceURL, payable, nil
}
