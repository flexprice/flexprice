package collections

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	collectionsdomain "github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/ee/service"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

type ReminderService interface {
	List(ctx context.Context, req *dto.ListRemindersRequest) (*dto.ListRemindersResponse, error)
	Get(ctx context.Context, invoiceID string) (*dto.InvoiceReminderResponse, error)
	ListThreads(ctx context.Context, invoiceID string) (*dto.EmailThreadsResponse, error)
	ReplyToThread(ctx context.Context, invoiceID, threadID, idempotencyKey string, req *dto.SendEmailThreadReplyRequest) (*dto.EmailMessageResponse, error)
	HandleNylasWebhook(ctx context.Context, body []byte, header http.Header) error
	UpdateReminder(ctx context.Context, invoiceID string, req *dto.UpdateReminderRequest) (*dto.InvoiceReminderResponse, error)
	BulkUpdateReminders(ctx context.Context, req *dto.BulkUpdateRemindersRequest) (*dto.BulkUpdateRemindersResponse, error)
}

type reminderService struct {
	service.ServiceParams
}

func NewReminderService(params service.ServiceParams) ReminderService {
	return &reminderService{ServiceParams: params}
}

var reminderTransitions = map[types.ReminderStatus][]types.ReminderStatus{
	types.ReminderStatusPending:  {types.ReminderStatusApproved, types.ReminderStatusHeld, types.ReminderStatusSkipped},
	types.ReminderStatusHeld:     {types.ReminderStatusPending, types.ReminderStatusApproved, types.ReminderStatusSkipped},
	types.ReminderStatusApproved: {types.ReminderStatusPending},
	types.ReminderStatusSkipped:  {types.ReminderStatusPending},
}

type reminderMail struct {
	tone    types.ReminderTone
	subject string
	body    string
}

type reminderCtx struct {
	now    time.Time
	tenant string
	emails map[string]*dto.ReminderEmailStatus
}

func reminderStatusOf(r collectionsdomain.InvoiceWithReminder) types.ReminderStatus {
	if r.Reminder == nil {
		return types.ReminderStatusPending
	}
	return r.Reminder.ReminderStatus
}

func (s *reminderService) List(ctx context.Context, req *dto.ListRemindersRequest) (*dto.ListRemindersResponse, error) {
	if err := requireCollectionsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	if err := req.Validate(); err != nil {
		return nil, err
	}
	asOf, err := parsePageAsOf(req.AsOf, clock.Now())
	if err != nil {
		return nil, err
	}
	filter := collectionsdomain.InvoiceFilter{Column: types.CollectionsColumnOverdue, CustomerID: req.CustomerID}
	switch req.Status {
	case "":
	case types.ReminderFilterNeedsReply:
		awaiting := true
		filter.AwaitingReply = &awaiting
	default:
		// The tabs are exclusive: an invoice awaiting an answer is in Replies, not its status tab, until answered.
		awaiting := false
		filter.Statuses, filter.AwaitingReply = []types.ReminderStatus{types.ReminderStatus(req.Status)}, &awaiting
	}
	query := collectionsdomain.Query{AsOf: asOf, Text: req.Q, Currency: normalizedCurrency(req.Currency), Range: req.ToDomain()}

	invoices, hasMore, err := s.CollectionsRepo.ListInvoicesWithReminders(ctx, query, filter, req.PageOffset(), req.PageLimit())
	if err != nil {
		return nil, err
	}

	summary, err := s.CollectionsRepo.SummarizeReminders(ctx, query)
	if err != nil {
		return nil, err
	}

	currencies, err := s.CollectionsRepo.AvailableCurrencies(ctx, asOf)
	if err != nil {
		return nil, err
	}
	customers, err := lookupCustomers(ctx, s.CustomerRepo, customerIDs(invoices))
	if err != nil {
		return nil, err
	}

	rc := reminderCtx{
		now:    asOf,
		tenant: s.tenantName(ctx),
	}
	if rc.emails, err = s.reminderEmails(ctx, invoices, false); err != nil {
		return nil, err
	}
	summaryReminder := dto.ReminderSummary{
		OverdueTotals:   dtoTotals(summary.Totals),
		InvoiceCount:    summary.InvoiceCount,
		CustomerCount:   summary.CustomerCount,
		ToReview:        summary.Statuses[types.ReminderStatusPending],
		Approved:        summary.Statuses[types.ReminderStatusApproved],
		Held:            summary.Statuses[types.ReminderStatusHeld],
		Skipped:         summary.Statuses[types.ReminderStatusSkipped],
		Replies:         summary.Replies,
		RepliesAnswered: summary.RepliesAnswered,
	}
	resp := &dto.ListRemindersResponse{
		AsOf:                asOf,
		Range:               req.DateRange(),
		Summary:             summaryReminder,
		Drafts:              []dto.InvoiceReminderResponse{},
		Page:                req.PageNumber(),
		HasMore:             hasMore,
		AvailableCurrencies: currencies,
	}
	for _, r := range invoices {
		v, err := s.view(r, customers[r.CustomerID], rc)
		if err != nil {
			return nil, err
		}
		resp.Drafts = append(resp.Drafts, v)
	}
	return resp, nil
}

func (s *reminderService) Get(ctx context.Context, invoiceID string) (*dto.InvoiceReminderResponse, error) {
	if err := requireCollectionsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	invoices, customers, rc, err := s.load(ctx, []string{invoiceID})
	if err != nil {
		return nil, err
	}
	if rc.emails, err = s.reminderEmails(ctx, invoices, false); err != nil {
		return nil, err
	}
	v, err := s.view(invoices[0], customers[invoices[0].CustomerID], rc)
	if err != nil {
		return nil, err
	}
	extras, err := s.emailExtras(ctx, invoiceID)
	if err != nil {
		return nil, err
	}
	v.EmailExtras = []*dto.ReminderEmailExtras{extras}
	return &v, nil
}

// emailExtras reads what the reminder email would carry for the invoice if it were sent now.
func (s *reminderService) emailExtras(ctx context.Context, invoiceID string) (*dto.ReminderEmailExtras, error) {
	cfg, err := service.GetSettingFor[settings.EmailNotificationConfig](ctx, s.ServiceParams, types.SettingKeyEmailNotificationConfig)
	if err != nil {
		return nil, err
	}
	inv, err := service.NewInvoiceService(s.ServiceParams).GetInvoice(ctx, invoiceID)
	if err != nil {
		return nil, err
	}
	url, payable, err := service.InvoiceButton(ctx, s.ServiceParams, inv)
	if err != nil {
		return nil, err
	}
	return &dto.ReminderEmailExtras{InvoiceID: invoiceID, InvoiceURL: url, Payable: payable, AttachPDF: cfg.AttachInvoicePDF}, nil
}

func (s *reminderService) UpdateReminder(ctx context.Context, invoiceID string, req *dto.UpdateReminderRequest) (*dto.InvoiceReminderResponse, error) {
	if err := requireCollectionsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	if err := req.Validate(); err != nil {
		return nil, err
	}
	invoices, customers, rc, err := s.load(ctx, []string{invoiceID})
	if err != nil {
		return nil, err
	}
	row, c := invoices[0], customers[invoices[0].CustomerID]
	next, err := s.plan(ctx, row, c, rc, req)
	if err != nil {
		return nil, err
	}
	if next != nil {
		if err := s.save(ctx, row, c, next); err != nil {
			return nil, err
		}
		row.Reminder = next
	}
	if rc.emails, err = s.reminderEmails(ctx, []collectionsdomain.InvoiceWithReminder{row}, true); err != nil {
		return nil, err
	}
	v, err := s.view(row, c, rc)
	return &v, err
}

// BulkUpdateReminders applies one change to every invoice in one transaction: if any invoice fails, none changes.
func (s *reminderService) BulkUpdateReminders(ctx context.Context, req *dto.BulkUpdateRemindersRequest) (*dto.BulkUpdateRemindersResponse, error) {
	if err := requireCollectionsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}

	if err := req.Validate(); err != nil {
		return nil, err
	}

	invoices, customers, rc, err := s.load(ctx, lo.Uniq(req.InvoiceIDs))
	if err != nil {
		return nil, err
	}

	var updated []collectionsdomain.InvoiceWithReminder
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		updated = make([]collectionsdomain.InvoiceWithReminder, 0, len(invoices))
		var inserts []*collectionsdomain.InvoiceReminder

		for _, row := range invoices {
			c := customers[row.CustomerID]

			next, err := s.plan(txCtx, row, c, rc, &req.UpdateReminderRequest)
			if err != nil {
				return bulkReminderError(row, err)
			}

			if next != nil {
				// Reminders that queue no email are inserted together below.
				if row.Reminder == nil && next.ReminderStatus != types.ReminderStatusApproved {
					inserts = append(inserts, next)
				} else if err := s.save(txCtx, row, c, next); err != nil {
					return bulkReminderError(row, err)
				}
				row.Reminder = next
			}

			updated = append(updated, row)
		}

		return storeConflict(s.InvoiceReminderRepo.CreateMany(txCtx, inserts))
	})
	if err != nil {
		return nil, err
	}

	if rc.emails, err = s.reminderEmails(ctx, updated, true); err != nil {
		return nil, err
	}

	resp := &dto.BulkUpdateRemindersResponse{Drafts: make([]dto.InvoiceReminderResponse, 0, len(updated))}
	for _, row := range updated {
		view, err := s.view(row, customers[row.CustomerID], rc)
		if err != nil {
			return nil, err
		}

		resp.Drafts = append(resp.Drafts, view)
	}

	return resp, nil
}

// bulkReminderError tags err with the invoice that failed the bulk update, keeping its kind and hint.
func bulkReminderError(row collectionsdomain.InvoiceWithReminder, err error) error {
	return ierr.WithError(err).
		WithReportableDetails(map[string]any{"invoice_id": row.InvoiceID, "invoice_number": row.InvoiceNumber}).
		Error()
}

func (s *reminderService) load(ctx context.Context, ids []string) ([]collectionsdomain.InvoiceWithReminder, map[string]*customer.Customer, reminderCtx, error) {
	rc := reminderCtx{now: clock.Now(), tenant: s.tenantName(ctx)}

	invoices, err := s.InvoiceReminderRepo.GetInvoicesWithReminders(ctx, rc.now, ids)
	if err != nil {
		return nil, nil, rc, err
	}
	if err := attachReplies(ctx, s.ServiceParams, invoices); err != nil {
		return nil, nil, rc, err
	}

	found := map[string]collectionsdomain.InvoiceWithReminder{}
	for _, row := range invoices {
		found[row.InvoiceID] = row
	}

	ordered := make([]collectionsdomain.InvoiceWithReminder, 0, len(ids))
	for _, id := range ids {
		row, ok := found[id]
		if !ok {
			return nil, nil, rc, ierr.NewErrorf("reminder %s not found", id).
				WithHintf("Invoice %s was not found or is no longer open and overdue", id).
				Mark(ierr.ErrNotFound)
		}

		ordered = append(ordered, row)
	}

	customers, err := lookupCustomers(ctx, s.CustomerRepo, customerIDs(ordered))

	return ordered, customers, rc, err
}

func (s *reminderService) plan(ctx context.Context, row collectionsdomain.InvoiceWithReminder, c *customer.Customer, rc reminderCtx, req *dto.UpdateReminderRequest) (*collectionsdomain.InvoiceReminder, error) {
	current := reminderStatusOf(row)
	target := req.Status
	if target == "" {
		target = current
	}
	editsMail := req.Tone != nil || req.Subject != nil || req.Body != nil
	if err := checkReminderChange(current, target, req.Status, editsMail); err != nil {
		return nil, err
	}

	cur := row.Reminder
	shown, err := s.shown(row, c, rc)
	if err != nil {
		return nil, err
	}
	mail, err := s.editedMail(row, c, rc, shown, req)
	if err != nil {
		return nil, err
	}
	reasonChanged := target == current && req.StatusReason != "" && (cur == nil || req.StatusReason != cur.StatusReason)
	if target == current && mail == shown && !reasonChanged {
		return nil, nil
	}

	if cur == nil || (target == types.ReminderStatusApproved && !cur.Edited()) {
		written, err := s.render(row, c, rc, "")
		if err != nil {
			return nil, err
		}
		if cur == nil {
			cur = collectionsdomain.NewInvoiceReminderBuilder(&collectionsdomain.InvoiceReminder{
				ID:        types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE_REMINDER),
				InvoiceID: row.InvoiceID,
				BaseModel: types.GetDefaultBaseModel(ctx),
			}).WithStatus(types.ReminderStatusPending, "", nil).
				WithOriginal(written.tone, written.subject, written.body).
				WithText(written.tone, written.subject, written.body).Build()
		} else {
			cur = collectionsdomain.NewInvoiceReminderBuilder(cur).
				WithOriginal(written.tone, written.subject, written.body).
				WithText(written.tone, written.subject, written.body).Build()
		}
		if !editsMail {
			mail = written
			shown = written
		}
	}
	if target == types.ReminderStatusApproved && current != target &&
		((req.ExpectedSubject != nil && *req.ExpectedSubject != mail.subject) || (req.ExpectedBody != nil && *req.ExpectedBody != mail.body)) {
		return nil, reminderConflict("The reminder text changed since you opened it. Review it again before approving.")
	}
	reason, approvedAt := nextReminderReason(cur, req.StatusReason, current, target, reasonChanged, rc.now)
	next := collectionsdomain.NewInvoiceReminderBuilder(cur)
	if mail != shown {
		// Typed is decided now, against the template as it renders today: a later day's render must not decide it.
		written, err := s.render(row, c, rc, mail.tone)
		if err != nil {
			return nil, err
		}
		typed := written.subject != mail.subject || written.body != mail.body
		next = next.WithText(mail.tone, mail.subject, mail.body).WithTextEdited(typed)
	}
	return next.WithStatus(target, reason, approvedAt).Build(), nil
}

// checkReminderChange refuses a status change the reminder's current status does not allow, and mail edits once it
// is no longer editable.
func checkReminderChange(current, target, requested types.ReminderStatus, editsMail bool) error {
	switch {
	case requested == current && !editsMail:
		return reminderConflict("This reminder is already %s.", current)
	case target != current && !lo.Contains(reminderTransitions[current], target):
		return reminderConflict("This reminder is %s, so it cannot be set to %s.", current, target)
	case editsMail && !current.IsEditable():
		return reminderConflict("This reminder is %s, so its mail cannot be edited. Reopen it first.", current)
	}
	return nil
}

// editedMail is the shown mail with the request's tone, subject and body applied.
func (s *reminderService) editedMail(row collectionsdomain.InvoiceWithReminder, c *customer.Customer, rc reminderCtx, shown reminderMail, req *dto.UpdateReminderRequest) (reminderMail, error) {
	mail := shown
	if req.Tone != nil && types.ReminderTone(*req.Tone) != mail.tone {
		var err error
		if mail, err = s.render(row, c, rc, types.ReminderTone(*req.Tone)); err != nil {
			return reminderMail{}, err
		}
	}
	if req.Subject != nil {
		mail.subject = singleLine(*req.Subject)
	}
	if req.Body != nil {
		mail.body = *req.Body
	}
	return mail, nil
}

// nextReminderReason is the status reason and approval time the reminder carries after the change: a new status
// takes the request's reason and, when approved, the approval time now.
func nextReminderReason(cur *collectionsdomain.InvoiceReminder, requested string, current, target types.ReminderStatus, reasonChanged bool, now time.Time) (string, *time.Time) {
	reason, approvedAt := cur.StatusReason, cur.ApprovedAt
	if reasonChanged {
		reason = requested
	}
	if target != current {
		reason, approvedAt = requested, nil
		if target == types.ReminderStatusApproved {
			approvedAt = lo.ToPtr(now)
		}
	}
	return reason, approvedAt
}

func (s *reminderService) save(ctx context.Context, row collectionsdomain.InvoiceWithReminder, c *customer.Customer, next *collectionsdomain.InvoiceReminder) error {
	if !changesApproval(row.Reminder, next) {
		return s.store(ctx, row, next)
	}

	approving := next.ReminderStatus == types.ReminderStatusApproved
	if approving {
		if err := s.requireApprovable(c); err != nil {
			return err
		}
	}

	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.cancelEmail(txCtx, row, next); err != nil {
			return err
		}

		if approving {
			if err := s.queueEmail(txCtx, row, c, next); err != nil {
				return err
			}
		}

		return s.store(txCtx, row, next)
	})
}

// requireApprovable refuses an approval that cannot send its email: this deployment has no email provider, or the
// customer has no reminder recipient. Emails being on for the environment is guaranteed by Collections being enabled.
func (s *reminderService) requireApprovable(c *customer.Customer) error {
	if !s.Config.Email.IsProviderConfigured() {
		return ierr.NewError("emails are not available").
			WithHint("Emails are not available in this deployment").
			Mark(ierr.ErrServiceUnavailable)
	}

	if c == nil || len(c.EmailRecipients(types.EmailTypeInvoicePaymentReminder)) == 0 {
		return ierr.NewError("customer has no email address").
			WithHint("This customer has no email address. Add one, or a contact person receiving invoice_payment_reminder emails, before approving.").
			Mark(ierr.ErrValidation)
	}

	return nil
}

func (s *reminderService) store(ctx context.Context, row collectionsdomain.InvoiceWithReminder, next *collectionsdomain.InvoiceReminder) error {
	var err error
	if row.Reminder == nil {
		err = s.InvoiceReminderRepo.Create(ctx, next)
	} else {
		err = s.InvoiceReminderRepo.Update(ctx, next, row.Reminder)
	}
	return storeConflict(err)
}

// storeConflict turns a reminder created meanwhile by someone else into a version conflict.
func storeConflict(err error) error {
	if errors.Is(err, ierr.ErrAlreadyExists) {
		return ierr.NewError("reminder changed").WithHint("This reminder was changed by someone else. Reload and try again.").Mark(ierr.ErrVersionConflict)
	}
	return err
}

// changesApproval reports a change that approves a reminder or takes its approval back.
func changesApproval(prev, next *collectionsdomain.InvoiceReminder) bool {
	return next.ReminderStatus == types.ReminderStatusApproved || (prev != nil && prev.ReminderStatus == types.ReminderStatusApproved)
}

// queueEmail queues the email of a reminder that was just approved, with the text frozen as approved; the dispatcher sends it.
func (s *reminderService) queueEmail(ctx context.Context, row collectionsdomain.InvoiceWithReminder, c *customer.Customer, next *collectionsdomain.InvoiceReminder) error {
	if next.ReminderStatus != types.ReminderStatusApproved || next.ApprovedAt == nil {
		return nil
	}
	_, err := service.NewEmailNotificationService(s.ServiceParams).QueueReminderEmail(ctx, service.ReminderEmail{
		InvoiceID:  row.InvoiceID,
		CustomerID: row.CustomerID,
		ReminderID: next.ID,
		Recipients: c.EmailRecipients(types.EmailTypeInvoicePaymentReminder),
		Subject:    next.Subject,
		Body:       next.Body,
		ApprovedAt: *next.ApprovedAt,
	})
	return err
}

// cancelEmail withdraws the email of an approval that is being taken back.
func (s *reminderService) cancelEmail(ctx context.Context, row collectionsdomain.InvoiceWithReminder, next *collectionsdomain.InvoiceReminder) error {
	prev := row.Reminder
	if prev == nil || prev.ReminderStatus != types.ReminderStatusApproved || prev.ApprovedAt == nil || next.ReminderStatus == types.ReminderStatusApproved {
		return nil
	}
	return service.NewEmailNotificationService(s.ServiceParams).CancelReminderEmail(ctx, service.ReminderEmailKey(row.InvoiceID, prev.ID, *prev.ApprovedAt))
}

func (s *reminderService) render(r collectionsdomain.InvoiceWithReminder, c *customer.Customer, rc reminderCtx, tone types.ReminderTone) (reminderMail, error) {
	if tone == "" {
		tone = reminderToneForDays(types.CalendarDaysBetween(*r.DueDate, rc.now))
	}
	greeting := ""
	if c != nil {
		greeting = strings.TrimSpace(c.Name)
	}
	subject, body, err := renderReminder(tone, greeting, rc.tenant, reminderInvoice{number: r.InvoiceNumber, currency: r.Currency, remaining: r.AmountRemaining, due: *r.DueDate}, rc.now)
	if err != nil {
		return reminderMail{}, ierr.WithError(err).WithHint("Failed to write the reminder").Mark(ierr.ErrInternal)
	}
	return reminderMail{tone: tone, subject: subject, body: body}, nil
}

func (s *reminderService) shown(r collectionsdomain.InvoiceWithReminder, c *customer.Customer, rc reminderCtx) (reminderMail, error) {
	if rem := r.Reminder; rem != nil && (rem.Edited() || rem.ReminderStatus == types.ReminderStatusApproved) {
		return reminderMail{tone: rem.Tone, subject: rem.Subject, body: rem.Body}, nil
	}
	return s.render(r, c, rc, "")
}

func shownTone(r collectionsdomain.InvoiceWithReminder, days int) types.ReminderTone {
	if rem := r.Reminder; rem != nil && (rem.Edited() || rem.ReminderStatus == types.ReminderStatusApproved) {
		return rem.Tone
	}
	return reminderToneForDays(days)
}

func (s *reminderService) view(r collectionsdomain.InvoiceWithReminder, c *customer.Customer, rc reminderCtx) (dto.InvoiceReminderResponse, error) {
	mail, err := s.shown(r, c, rc)
	if err != nil {
		return dto.InvoiceReminderResponse{}, err
	}

	days := types.CalendarDaysBetween(*r.DueDate, rc.now)

	view := dto.InvoiceReminderResponse{
		ID:            r.InvoiceID,
		InvoiceID:     r.InvoiceID,
		InvoiceNumber: r.InvoiceNumber,
		CustomerID:    r.CustomerID,
		Currency:      r.Currency,
		Amount:        r.AmountRemaining,
		DueDate:       r.DueDate,
		DaysOverdue:   days,
		ReplyCount:    r.ReplyCount,
		LastReplyAt:   r.LastReplyAt,
		Status:        reminderStatusOf(r),
		Tone:          mail.tone,
		Subject:       mail.subject,
		Body:          mail.body,
	}
	if c != nil {
		view.CustomerName = c.Name
		view.CustomerEmail = c.Email
	}

	if rem := r.Reminder; rem != nil {
		view.StatusReason = rem.StatusReason
		view.ApprovedAt = rem.ApprovedAt
		view.CreatedAt = &rem.CreatedAt
		view.UpdatedAt = &rem.UpdatedAt

		view.Edited = rem.Edited()
		if view.Edited {
			original := rem.Original()
			view.OriginalTone = original.OriginalTone
			view.OriginalSubject = original.OriginalSubject
			view.OriginalBody = original.OriginalBody
			if typed, ok := rem.SavedTextEdited(); ok {
				view.TextEdited = typed
			} else {
				// Saved before the flag: compare with the template at the reminder's tone, as reads did then.
				written, err := s.render(r, c, rc, mail.tone)
				if err != nil {
					return dto.InvoiceReminderResponse{}, err
				}
				view.TextEdited = written.subject != mail.subject || written.body != mail.body
			}
		}
	}

	view.Email = rc.emails[r.InvoiceID]
	view.ToneReason = toneReason(view, days)
	view.SuggestedTone, view.SuggestedReason = reminderToneForDays(days), ageToneReason(days)

	return view, nil
}

// toneReason says why the reminder shows the tone it does: its age, the person who chose it, or the approval that froze it.
func toneReason(v dto.InvoiceReminderResponse, days int) string {
	age := fmt.Sprintf("invoice is %s", overdueLabel(days))
	if days == 0 {
		age = "invoice became overdue today"
	}

	switch {
	case v.Status == types.ReminderStatusApproved:
		return fmt.Sprintf("Approved with a %s tone, kept as approved (%s).", reminderToneLabel(v.Tone), overdueLabel(days))

	case v.Edited && v.Tone != v.OriginalTone:
		return fmt.Sprintf("Tone set to %s by you (%s).", reminderToneLabel(v.Tone), age)
	}

	return ageToneReason(days)
}

// ageToneReason is the reason for the tone the invoice's age alone picks.
func ageToneReason(days int) string {
	age := fmt.Sprintf("invoice is %s", overdueLabel(days))
	if days == 0 {
		age = "invoice became overdue today"
	}
	return fmt.Sprintf("%s, so a %s tone.", strings.ToUpper(age[:1])+age[1:], reminderToneLabel(reminderToneForDays(days)))
}

func (s *reminderService) tenantName(ctx context.Context) string {
	t, err := s.TenantRepo.GetByID(ctx, types.GetTenantID(ctx))
	if err != nil || t == nil {
		return ""
	}
	return strings.TrimSpace(t.Name)
}

func reminderConflict(hint string, args ...any) error {
	return ierr.NewErrorf("reminder cannot change").WithHintf(hint, args...).Mark(ierr.ErrVersionConflict)
}

// reminderEmails is the latest email of each approved reminder in rows, in one query; fresh reads from the primary.
func (s *reminderService) reminderEmails(ctx context.Context, rows []collectionsdomain.InvoiceWithReminder, fresh bool) (map[string]*dto.ReminderEmailStatus, error) {
	keys := map[string]string{}
	for _, r := range rows {
		if rem := r.Reminder; rem != nil && rem.ReminderStatus == types.ReminderStatusApproved && rem.ApprovedAt != nil {
			keys[r.InvoiceID] = service.ReminderEmailKey(r.InvoiceID, rem.ID, *rem.ApprovedAt)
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
