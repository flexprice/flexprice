package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/errors"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/emailthread"
	"github.com/flexprice/flexprice/internal/domain/hostedinvoicetoken"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/tenant"
	"github.com/flexprice/flexprice/internal/email/emailtypes"
	"github.com/flexprice/flexprice/internal/email/nylas"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// emailSetup says which of the gates in front of a reminder email are open.
type emailSetup struct {
	provider, enabled, attachPDF bool
	replyTo                      string
}

var emailsOn = emailSetup{provider: true, enabled: true, replyTo: "billing@flex.test"}

// withEmail opens or closes the gates in front of the reminder email and rebuilds the service.
func (f *reminderFixture) withEmail(t *testing.T, ctx context.Context, o emailSetup) {
	t.Helper()
	f.emailOn = o.provider
	require.NoError(t, f.tenants.Update(ctx, &tenant.Tenant{ID: types.GetTenantID(ctx), Name: "Flex", BillingDetails: tenant.TenantBillingDetails{Email: o.replyTo}}))
	_ = f.settings.DeleteByKey(ctx, types.SettingKeyEmailNotificationConfig)
	require.NoError(t, f.settings.Create(ctx, &settings.Setting{
		ID: types.GenerateUUIDWithPrefix("setting"), Key: types.SettingKeyEmailNotificationConfig, Value: map[string]interface{}{"enabled": o.enabled, "attach_invoice_pdf": o.attachPDF},
		EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}))
	f.svc = f.serviceWith(f.reminders)
}

func (f *reminderFixture) emails(t *testing.T, ctx context.Context, invoiceID string) []*emaillog.EmailLog {
	t.Helper()
	filter := types.NewEmailLogFilter()
	filter.EntityIDs = []string{invoiceID}
	logs, err := f.logs.List(ctx, filter)
	require.NoError(t, err)
	return logs
}

// customerReplied records a customer reply to the invoice, received at, that its thread still awaits an answer to.
func (f *reminderFixture) customerReplied(t *testing.T, ctx context.Context, invoiceID string, at time.Time) {
	t.Helper()
	threadID := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_THREAD)
	require.NoError(t, f.threads.Create(ctx, &emailthread.EmailThread{
		ID: threadID, EntityType: types.SystemEntityTypeInvoice, EntityID: invoiceID, Provider: types.EmailProviderNylas,
		ProviderThreadID: "pthread-" + threadID, AwaitingReply: true, LastExchangeAt: &at, BaseModel: types.GetDefaultBaseModel(ctx),
	}))
	reply := customerMessage(ctx, threadID, invoiceID, "msg-"+threadID, at)
	reply.CreatedAt, reply.UpdatedAt = at, at
	require.NoError(t, f.logs.Create(ctx, reply))
}

func emailFixture(t *testing.T, o emailSetup) (*reminderFixture, context.Context) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newReminderFixture(t, ctx)
	f.customer(t, ctx, "cust_1", "Acme", "ap@acme.test")
	f.customer(t, ctx, "cust_noemail", "No Mail", "")
	f.overdue(t, ctx, "a1", "cust_1", 100, 5)
	f.withEmail(t, ctx, o)
	return f, ctx
}

// dispatch runs the email dispatcher once, as the Temporal cron does.
func (f *reminderFixture) dispatch(t *testing.T, ctx context.Context) *EmailDispatchResult {
	t.Helper()
	res, err := NewEmailNotificationService(f.params(f.reminders)).DispatchEmails(ctx)
	require.NoError(t, err)
	return res
}

func TestReminderEmail_ApproveOnlyQueuesTheFrozenText(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	_, err := f.svc.UpdateReminder(ctx, "a1", &dto.UpdateReminderRequest{Subject: lo.ToPtr("Custom subject"), Body: lo.ToPtr("Custom body")})
	require.NoError(t, err)
	require.Empty(t, f.emails(t, ctx, "a1"), "editing a reminder sends nothing")

	approved, err := f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)
	require.Empty(t, f.sent.all(), "approving never calls the provider")
	logs := f.emails(t, ctx, "a1")
	require.Len(t, logs, 1)
	e := logs[0]
	require.Equal(t, types.EmailTemplateInvoicePaymentReminder, e.TemplateKey)
	require.Equal(t, types.EmailTriggerManual, e.Trigger)
	require.Equal(t, types.SystemEntityTypeInvoice, e.EntityType)
	require.Equal(t, "cust_1", e.CustomerID)
	require.Equal(t, []string{"ap@acme.test"}, e.ToAddresses)
	require.Equal(t, "billing@flex.test", e.ReplyTo)
	require.Equal(t, types.EmailDeliveryStatusQueued, e.DeliveryStatus)
	require.Equal(t, "Custom subject", e.Subject)
	require.Equal(t, "Custom body", e.Metadata[emailMetaReminderBody])
	require.Equal(t, reminderEmailKey("a1", f.reminders.All(ctx)[0].ID, *approved.ApprovedAt), lo.FromPtr(e.IdempotencyKey))
	require.Equal(t, &dto.ReminderEmailStatus{Status: types.EmailDeliveryStatusQueued, To: []string{"ap@acme.test"}}, approved.Email)

	_, err = f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	requireKind(t, err, ierr.ErrVersionConflict)
	_, err = f.svc.UpdateReminder(ctx, "a1", &dto.UpdateReminderRequest{Body: lo.ToPtr("Changed after approval")})
	requireKind(t, err, ierr.ErrVersionConflict)
	require.Len(t, f.emails(t, ctx, "a1"), 1, "a repeated approval makes no second email")
	require.Empty(t, f.sent.all())

	res := f.dispatch(t, ctx)
	require.Equal(t, 1, res.Sent, "the dispatcher sends it")
	sent := f.sent.all()
	require.Len(t, sent, 1)
	require.Equal(t, []string{"ap@acme.test"}, sent[0].To)
	require.Equal(t, "Custom subject", sent[0].Subject)
	require.Contains(t, sent[0].Text, "Custom body")
	got, err := f.svc.Get(ctx, "a1")
	require.NoError(t, err)
	require.Equal(t, types.EmailDeliveryStatusSent, got.Email.Status, "the reminder shows what the dispatcher did")
	require.NotNil(t, got.Email.SentAt)
	require.Equal(t, 0, f.dispatch(t, ctx).Sent, "and sends it once")
}

func TestReminderEmail_ProviderOutageKeepsTheEmailQueuedForTheNextRun(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	_, err := f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)

	f.sent.down = true
	require.Equal(t, 1, f.dispatch(t, ctx).Deferred)
	got, err := f.svc.Get(ctx, "a1")
	require.NoError(t, err)
	require.Equal(t, types.EmailDeliveryStatusQueued, got.Email.Status)

	f.sent.down = false
	require.Equal(t, 1, f.dispatch(t, ctx).Sent)
}

func TestReminderEmail_ReopenCancelsAQueuedEmailAndApprovingAgainMakesANewOne(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	_, err := f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)

	reopened, err := f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusPending, ""))
	require.NoError(t, err)
	require.Equal(t, types.ReminderStatusPending, reopened.Status)
	require.Nil(t, reopened.Email, "a reminder that is not approved carries no email")
	logs := f.emails(t, ctx, "a1")
	require.Len(t, logs, 1)
	require.Equal(t, types.EmailDeliveryStatusSkipped, logs[0].DeliveryStatus)
	require.Contains(t, lo.FromPtr(logs[0].StatusReason), "reopened")
	require.Equal(t, 0, f.dispatch(t, ctx).Sent, "a cancelled email is never sent")

	_, err = f.svc.UpdateReminder(ctx, "a1", &dto.UpdateReminderRequest{Body: lo.ToPtr("Second round")})
	require.NoError(t, err)
	second, err := f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)
	statuses := lo.Map(f.emails(t, ctx, "a1"), func(e *emaillog.EmailLog, _ int) types.EmailDeliveryStatus { return e.DeliveryStatus })
	require.ElementsMatch(t, []types.EmailDeliveryStatus{types.EmailDeliveryStatusSkipped, types.EmailDeliveryStatusQueued}, statuses)
	require.Equal(t, types.EmailDeliveryStatusQueued, second.Email.Status, "the response shows the new email, not the cancelled one")
}

func TestReminderEmail_ReopenAfterTheEmailWentOutIsRefused(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	_, err := f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)
	require.Equal(t, 1, f.dispatch(t, ctx).Sent)

	_, err = f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusPending, ""))
	requireKind(t, err, ierr.ErrVersionConflict)
	got, err := f.svc.Get(ctx, "a1")
	require.NoError(t, err)
	require.Equal(t, types.ReminderStatusApproved, got.Status, "the reminder stays approved")
}

func TestReminderEmail_DeliveryEventsReachTheReminder(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	_, err := f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)
	f.dispatch(t, ctx)

	e := f.emails(t, ctx, "a1")[0]
	require.NoError(t, f.logs.Update(ctx, applyDeliveryEvent(e, emailtypes.DeliveryEvent{
		ProviderMessageID: lo.FromPtr(e.ProviderMessageID), Status: types.EmailDeliveryStatusBounced, Reason: "mailbox full", OccurredAt: clock.Now(),
	})))
	got, err := f.svc.Get(ctx, "a1")
	require.NoError(t, err)
	require.Equal(t, types.EmailDeliveryStatusBounced, got.Email.Status, "a webhook event moves the status the reminder shows")
	require.Equal(t, "mailbox full", got.Email.StatusReason)
}

func TestReminderEmail_CustomerWithoutAddressCannotBeApproved(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	f.overdue(t, ctx, "a2", "cust_noemail", 100, 5)

	_, err := f.svc.UpdateReminder(ctx, "a2", setStatus(types.ReminderStatusApproved, ""))
	requireKind(t, err, ierr.ErrValidation)
	require.Equal(t, "This customer has no email address. Add one, or a contact person receiving invoice_payment_reminder emails, before approving.", errors.FlattenHints(err))

	got, err := f.svc.Get(ctx, "a2")
	require.NoError(t, err)
	require.Equal(t, types.ReminderStatusPending, got.Status, "the approval is not recorded")
	require.Empty(t, got.CustomerEmail, "the response shows the missing address so a UI can ask for it")
	require.Empty(t, f.emails(t, ctx, "a2"), "no email row, not even a skipped one")
	require.Empty(t, f.reminders.All(ctx), "and no reminder row")
}

func TestReminderEmail_ApprovingFailsLoudlyWhereEmailsCannotBeSent(t *testing.T) {
	tests := []struct {
		name  string
		setup emailSetup
		kind  error
		hint  string
	}{
		{"deployment has no email provider", emailSetup{provider: false, enabled: true, replyTo: "billing@flex.test"}, ierr.ErrServiceUnavailable, "Emails are not available in this deployment"},
		{"environment emails switched off behind Collections", emailSetup{provider: true, enabled: false, replyTo: "billing@flex.test"}, ierr.ErrInvalidOperation, "Enable emails in this environment's settings to send them"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, ctx := emailFixture(t, tt.setup)

			_, err := f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
			requireKind(t, err, tt.kind)
			require.Equal(t, tt.hint, errors.FlattenHints(err))

			got, err := f.svc.Get(ctx, "a1")
			require.NoError(t, err)
			require.Equal(t, types.ReminderStatusPending, got.Status, "nothing is stored")
			require.Empty(t, f.emails(t, ctx, "a1"))
			require.Empty(t, f.reminders.All(ctx))
		})
	}
}

func TestReminderEmail_EnabledButTenantHasNoReplyToFailsLoudly(t *testing.T) {
	f, ctx := emailFixture(t, emailSetup{provider: true, enabled: true})

	_, err := f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	requireKind(t, err, ierr.ErrInvalidOperation)

	got, err := f.svc.Get(ctx, "a1")
	require.NoError(t, err)
	require.Equal(t, types.ReminderStatusPending, got.Status, "the approval rolls back with the email")
	require.Empty(t, f.emails(t, ctx, "a1"))
}

func TestReminderEmail_BulkApproveFailsForACustomerWithoutAddress(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	f.overdue(t, ctx, "a2", "cust_noemail", 100, 5)
	f.overdue(t, ctx, "a3", "cust_1", 100, 5)

	_, err := f.svc.BulkUpdateReminders(ctx, bulkStatus(types.ReminderStatusApproved, []string{"a2", "a1", "a3"}))
	requireKind(t, err, ierr.ErrValidation)
	require.Empty(t, f.queued(t, ctx), "no email is queued when the request fails")
}

func TestReminderEmail_BulkApproveQueuesOneEmailPerInvoice(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	f.overdue(t, ctx, "a2", "cust_1", 100, 5)
	f.overdue(t, ctx, "a3", "cust_1", 100, 5)
	_, err := f.svc.UpdateReminder(ctx, "a3", setStatus(types.ReminderStatusHeld, "wait"))
	require.NoError(t, err)

	out, err := f.svc.BulkUpdateReminders(ctx, bulkStatus(types.ReminderStatusApproved, []string{"a1", "a2", "a3"}))
	require.NoError(t, err)
	require.Len(t, out.Drafts, 3)
	for _, d := range out.Drafts {
		require.NotNil(t, d.Email, d.ID)
		require.Equal(t, types.EmailDeliveryStatusQueued, d.Email.Status, d.ID)
	}
	require.Empty(t, f.sent.all(), "bulk approving never calls the provider")
	_, err = f.svc.BulkUpdateReminders(ctx, bulkStatus(types.ReminderStatusApproved, []string{"a1", "a2", "a3"}))
	requireKind(t, err, ierr.ErrVersionConflict)

	require.Equal(t, 3, f.dispatch(t, ctx).Sent, "one run sends them all, once each")
	require.Len(t, f.sent.all(), 3)
	_, err = f.svc.BulkUpdateReminders(ctx, bulkStatus(types.ReminderStatusPending, []string{"a1", "a2", "a3"}))
	requireKind(t, err, ierr.ErrVersionConflict)
}

func TestReminderEmail_BulkReopenCancelsQueuedEmails(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	f.overdue(t, ctx, "a2", "cust_1", 100, 5)
	_, err := f.svc.BulkUpdateReminders(ctx, bulkStatus(types.ReminderStatusApproved, []string{"a1", "a2"}))
	require.NoError(t, err)
	back, err := f.svc.BulkUpdateReminders(ctx, bulkStatus(types.ReminderStatusPending, []string{"a1", "a2"}))
	require.NoError(t, err)
	require.Len(t, back.Drafts, 2)
	for _, id := range []string{"a1", "a2"} {
		require.Equal(t, types.EmailDeliveryStatusSkipped, f.emails(t, ctx, id)[0].DeliveryStatus, id)
	}
	require.Equal(t, 0, f.dispatch(t, ctx).Sent)
}

func TestReminderEmail_ListCarriesTheEmailOfApprovedRemindersInOneQuery(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	for _, id := range []string{"a2", "a3", "a4"} {
		f.overdue(t, ctx, id, "cust_1", 100, 5)
	}
	_, err := f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)
	f.dispatch(t, ctx)
	_, err = f.svc.UpdateReminder(ctx, "a2", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)
	_, err = f.svc.UpdateReminder(ctx, "a3", setStatus(types.ReminderStatusHeld, "wait"))
	require.NoError(t, err)

	f.lists = 0
	resp, err := f.svc.List(ctx, &dto.ListRemindersRequest{})
	require.NoError(t, err)
	require.Equal(t, 1, f.lists, "one email query for the whole page")
	byID := lo.KeyBy(resp.Drafts, func(d dto.InvoiceReminderResponse) string { return d.ID })
	require.Equal(t, types.EmailDeliveryStatusSent, byID["a1"].Email.Status)
	require.Equal(t, types.EmailDeliveryStatusQueued, byID["a2"].Email.Status)
	require.Nil(t, byID["a3"].Email, "a held reminder has no email")
	require.Nil(t, byID["a4"].Email, "neither has a reminder nobody acted on")
}

func TestReminderEmail_PDFThatCannotBeProducedNeverHoldsTheEmail(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newReminderFixture(t, ctx)
	f.customer(t, ctx, "cust_1", "Acme", "ap@acme.test")
	f.overdue(t, ctx, "a1", "cust_1", 100, 5)
	f.withEmail(t, ctx, emailSetup{provider: true, enabled: true, attachPDF: true, replyTo: "billing@flex.test"})

	_, err := f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)
	res := f.dispatch(t, ctx)
	require.Equal(t, 1, res.Sent, "no PDF, and the dispatcher still sends on its first run")
	require.Zero(t, res.Deferred)
	require.Len(t, f.sent.all(), 1)
	require.Empty(t, f.sent.all()[0].Attachments)
	e := f.emails(t, ctx, "a1")[0]
	require.Equal(t, emailPDFUnavailable, e.Metadata[emailMetaPDF])
	require.Empty(t, f.queued(t, ctx), "nothing is left queued")
}

func TestReminderEmail_WithoutObjectStorageThePDFIsRenderedIntoTheEmail(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newReminderFixture(t, ctx)
	f.pdf = []byte("%PDF-a1")
	f.customer(t, ctx, "cust_1", "Acme", "ap@acme.test")
	f.overdue(t, ctx, "a1", "cust_1", 100, 5)
	f.withEmail(t, ctx, emailSetup{provider: true, enabled: true, attachPDF: true, replyTo: "billing@flex.test"})

	got, err := f.svc.Get(ctx, "a1")
	require.NoError(t, err)
	require.Equal(t, &dto.ReminderEmailExtras{AttachPDF: true}, got.EmailExtras, "no hosted invoice page here, only the PDF")

	_, err = f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)
	f.dispatch(t, ctx)
	require.Len(t, f.sent.all(), 1)
	sent := f.sent.all()[0]
	require.Len(t, sent.Attachments, 1)
	require.Equal(t, "INV-a1.pdf", sent.Attachments[0].Filename)
	require.Equal(t, f.pdf, sent.Attachments[0].Content)
	require.Contains(t, sent.Text, "The invoice PDF is attached.")
	require.Equal(t, emailPDFAttached, f.emails(t, ctx, "a1")[0].Metadata[emailMetaPDF])
}

func TestReminderEmail_PDFLinkStillAccompaniesTheEmail(t *testing.T) {
	ctx := reminderCtxFor("tenant_a", "env_a")
	f := newReminderFixture(t, ctx)
	f.customer(t, ctx, "cust_1", "Acme", "ap@acme.test")
	f.invoice(t, ctx, "a1", func(i *invoice.Invoice) {
		due := clock.Now().Add(-5 * day)
		i.CustomerID, i.DueDate, i.InvoicePDFURL = "cust_1", &due, lo.ToPtr("https://files.test/a1.pdf")
	})
	f.withEmail(t, ctx, emailSetup{provider: true, enabled: true, attachPDF: true, replyTo: "billing@flex.test"})

	_, err := f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)
	f.dispatch(t, ctx)
	e := f.emails(t, ctx, "a1")[0]
	require.Equal(t, types.EmailDeliveryStatusSent, e.DeliveryStatus)
	require.Equal(t, emailPDFInvoiceLink, e.Metadata[emailMetaPDF], "a PDF that can be linked is still linked")
	require.Contains(t, f.sent.all()[0].Text, "https://files.test/a1.pdf")
}

func TestReminderEmail_LinksTheHostedInvoiceAndSaysPayOnlyWhereTheCustomerCanPay(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stripe bool
		// activationPending makes the invoice the first of a subscription still incomplete, which the page refuses.
		activationPending bool
		payable           bool
		button, other     string
	}{
		{name: "no gateway makes payment links", button: "View invoice: https://pay.test/hit_1.", other: "Pay invoice"},
		{name: "stripe is connected", stripe: true, payable: true, button: "Pay invoice: https://pay.test/hit_1.", other: "View invoice"},
		{name: "the page cannot take payment for the invoice", stripe: true, activationPending: true,
			button: "View invoice: https://pay.test/hit_1.", other: "Pay invoice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, ctx := emailFixture(t, emailsOn)
			f.hostedURL = "https://pay.test"
			require.NoError(t, f.tokens.Create(ctx, &hostedinvoicetoken.HostedInvoiceToken{
				ID: "hit_1", InvoiceID: "a1", EnvironmentID: types.GetEnvironmentID(ctx),
				ExpiresAt: clock.Now().Add(30 * day), BaseModel: types.GetDefaultBaseModel(ctx),
			}))
			if tc.stripe {
				require.NoError(t, f.conns.Create(ctx, &connection.Connection{
					ID: "conn_stripe", ProviderType: types.SecretProviderStripe,
					EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
				}))
			}
			if tc.activationPending {
				require.NoError(t, f.subs.Create(ctx, &subscription.Subscription{
					ID: "sub_1", CustomerID: "cust_1", SubscriptionStatus: types.SubscriptionStatusIncomplete,
					EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
				}))
				inv, err := f.invoices.Get(ctx, "a1")
				require.NoError(t, err)
				inv.SubscriptionID, inv.BillingReason = lo.ToPtr("sub_1"), string(types.InvoiceBillingReasonSubscriptionCreate)
				require.NoError(t, f.invoices.Update(ctx, inv))
			}
			f.withEmail(t, ctx, emailsOn)

			got, err := f.svc.Get(ctx, "a1")
			require.NoError(t, err)
			require.NotNil(t, got.EmailExtras)
			require.True(t, strings.HasPrefix(got.EmailExtras.InvoiceURL, "https://pay.test/hit_1."), got.EmailExtras.InvoiceURL)
			require.Equal(t, tc.payable, got.EmailExtras.Payable, "the reminder shows the button its email will carry")

			_, err = f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
			require.NoError(t, err)
			f.dispatch(t, ctx)
			require.Len(t, f.sent.all(), 1)
			text := f.sent.all()[0].Text
			require.Contains(t, text, tc.button)
			require.NotContains(t, text, tc.other)
		})
	}
}

func TestReminderEmail_WithoutThePDFSettingNothingIsRecordedAboutIt(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	_, err := f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)
	f.dispatch(t, ctx)
	require.Equal(t, emailPDFDisabled, f.emails(t, ctx, "a1")[0].Metadata[emailMetaPDF])
}

// queued lists the emails still waiting for the dispatcher.
func (f *reminderFixture) queued(t *testing.T, ctx context.Context) []*emaillog.EmailLog {
	t.Helper()
	filter := types.NewEmailLogFilter()
	filter.DeliveryStatuses = []types.EmailDeliveryStatus{types.EmailDeliveryStatusQueued}
	logs, err := f.logs.List(ctx, filter)
	require.NoError(t, err)
	return logs
}

// cancelsOnRead cancels the reminder email right after DeliverEmail first reads it as queued: a reopen that lands
// before the send but after the dispatcher looked.
type cancelsOnRead struct {
	emaillog.Repository
	cancel func()
	once   bool
}

func (c *cancelsOnRead) Get(ctx context.Context, id string) (*emaillog.EmailLog, error) {
	e, err := c.Repository.Get(ctx, id)
	if err == nil && !c.once {
		c.once = true
		c.cancel()
	}
	return e, err
}

func TestReminderEmail_ReopenBetweenTheReadAndTheSendIsNotEmailed(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	_, err := f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)
	queued := f.queued(t, ctx)
	require.Len(t, queued, 1)

	params := f.params(f.reminders)
	svc := NewEmailNotificationService(params)
	params.EmailLogRepo = &cancelsOnRead{Repository: params.EmailLogRepo, cancel: func() {
		require.NoError(t, svc.CancelReminderEmail(ctx, lo.FromPtr(queued[0].IdempotencyKey)))
	}}
	require.NoError(t, NewEmailNotificationService(params).DeliverEmail(ctx, queued[0].ID, false))

	require.Empty(t, f.sent.all(), "the reopened reminder is not emailed")
	logs := f.emails(t, ctx, "a1")
	require.Len(t, logs, 1)
	require.Equal(t, types.EmailDeliveryStatusSkipped, logs[0].DeliveryStatus, "and the log says why it was not sent")
}

func TestReminderEmail_ApproveSendsToReminderContactsWithoutCustomerEmail(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	reminderTypes := []types.EmailType{types.EmailTypeInvoicePaymentReminder}
	require.NoError(t, f.customers.Create(ctx, &customer.Customer{
		ID: "cust_contacts", Name: "Contacts", BaseModel: types.GetDefaultBaseModel(ctx),
		ContactPersons: []*customer.ContactPerson{
			{ID: "p1", Email: "ar@acme.test", EmailTypes: reminderTypes},
			{ID: "p2", Email: "cfo@acme.test", EmailTypes: reminderTypes},
			{ID: "p3", Email: "invoices@acme.test", EmailTypes: []types.EmailType{types.EmailTypeInvoice}},
		},
	}))
	f.overdue(t, ctx, "a2", "cust_contacts", 100, 5)

	approved, err := f.svc.UpdateReminder(ctx, "a2", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)
	want := []string{"ar@acme.test", "cfo@acme.test"}
	require.Equal(t, want, approved.Email.To)

	f.dispatch(t, ctx)
	sent := f.sent.all()
	require.Len(t, sent, 1)
	require.Equal(t, want, sent[0].To)
}

// queueForMailbox approves a1 and rewrites its queued email as if a connected mailbox had been the default.
func queueForMailbox(ctx context.Context, t *testing.T, f *reminderFixture, sharedReplyTo string) *emaillog.EmailLog {
	t.Helper()
	_, err := f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)
	e := f.queued(t, ctx)[0]
	e.Provider = types.EmailProviderNylas
	e.FromAddress = "Flex AR <ar@flex.test>"
	e.ReplyTo = "ar@flex.test"
	e.ConnectionID = lo.ToPtr("conn_gone")
	if sharedReplyTo != "" {
		e.Metadata[emailMetaSharedReplyTo] = sharedReplyTo
	}
	require.NoError(t, f.logs.Update(ctx, e))
	return e
}

func TestReminderEmail_DisconnectedMailboxFallsBackToTheSharedSender(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	e := queueForMailbox(ctx, t, f, "billing@flex.test")

	require.Equal(t, 1, f.dispatch(t, ctx).Sent)
	sent := f.sent.all()
	require.Len(t, sent, 1, "the customer still gets the reminder")
	require.Contains(t, sent[0].From, "@mail.test", "from the shared domain, not the lost mailbox")
	require.Equal(t, "billing@flex.test", sent[0].ReplyTo)

	got, err := f.logs.Get(ctx, e.ID)
	require.NoError(t, err)
	require.Equal(t, types.EmailDeliveryStatusSent, got.DeliveryStatus)
	require.Equal(t, types.EmailProviderLocal, got.Provider)
	require.Nil(t, got.ConnectionID)
	require.NotEmpty(t, got.Metadata[emailMetaMailboxFallback])
}

func TestReminderEmail_MailboxLostAfterComposingStillFallsBack(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	e := queueForMailbox(ctx, t, f, "billing@flex.test")
	svc := NewEmailNotificationService(f.params(f.reminders)).(*emailNotificationService)

	// As if the mailbox passed the first check, then disconnected while the email was composed for it.
	err := svc.deliverFromMailbox(ctx, e, &composedEmail{})
	require.ErrorIs(t, err, errSenderSwitched)
	require.Equal(t, deliveryDeferred, classifyDelivery(err))
	got, err := f.logs.Get(ctx, e.ID)
	require.NoError(t, err)
	require.Equal(t, types.EmailDeliveryStatusQueued, got.DeliveryStatus, "not failed: the shared sender takes it")
	require.Equal(t, types.EmailProviderLocal, got.Provider)

	require.Equal(t, 1, f.dispatch(t, ctx).Sent)
	require.Contains(t, f.sent.all()[0].From, "@mail.test")
}

func TestReminderEmail_MailboxSendWaitsForItsKeyToBeStamped(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	e := queueForMailbox(ctx, t, f, "billing@flex.test")
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { called = true }))
	defer srv.Close()
	client, err := nylas.New(nylas.Config{APIKey: "key", BaseURL: srv.URL})
	require.NoError(t, err)
	svc := NewEmailNotificationService(f.params(f.reminders)).(*emailNotificationService)
	send := &mailboxSend{conn: &connection.Connection{ID: "conn_gone"}, composed: &composedEmail{}}

	// Another worker's 429 rotated the key after this attempt stamped the old one: the new key has no first-use time.
	var a mailboxAttempt
	require.NoError(t, svc.DB.WithTx(ctx, func(txCtx context.Context) error {
		return svc.sendFromMailboxLocked(txCtx, e.ID, client, "grant", send, &a)
	}))
	require.True(t, a.backingOff, "left for the next dispatch, which stamps the key first")
	require.False(t, called, "never sent under a key with no committed first-use time")

	// Once the dispatch has committed the stamp, the locked send goes ahead through the mailbox, still connected.
	liveMailbox(ctx, t, f, svc, "conn_gone", "grant")
	_, err = svc.noteMailboxKeyUse(ctx, e.ID, "conn_gone", "grant")
	require.NoError(t, err)
	a = mailboxAttempt{}
	_ = svc.DB.WithTx(ctx, func(txCtx context.Context) error {
		return svc.sendFromMailboxLocked(txCtx, e.ID, client, "grant", send, &a)
	})
	require.False(t, a.backingOff)
	require.True(t, called, "a stamped key is sent")
}

// A worker holding the email as read before another worker stamped its key, which may then have sent it, learns of
// that attempt from the locked row, so its own send is treated as resumed and the thread is read from the mailbox.
func TestReminderEmail_MailboxKeyStampedByAnotherWorkerMeansTheSendMayBeOut(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	e := queueForMailbox(ctx, t, f, "billing@flex.test")
	svc := NewEmailNotificationService(f.params(f.reminders)).(*emailNotificationService)

	mayHaveSent, err := svc.noteMailboxKeyUse(ctx, e.ID, "conn_gone", "grant")
	require.NoError(t, err)
	require.False(t, mayHaveSent, "the first attempt under the key")

	require.Empty(t, e.Metadata[emailMetaKeyFirstUsed], "this worker's copy predates the stamp")
	mayHaveSent, err = svc.noteMailboxKeyUse(ctx, e.ID, "conn_gone", "grant")
	require.NoError(t, err)
	require.True(t, mayHaveSent, "the other worker's attempt may already be out")
}

// liveMailbox stores the mailbox as connected with the grant, as the locked send reads it.
func liveMailbox(ctx context.Context, t *testing.T, f *reminderFixture, svc *emailNotificationService, id, grant string) *connection.Connection {
	t.Helper()
	conn := &connection.Connection{
		ID: id, Name: "AR mailbox", ProviderType: types.SecretProviderNylas, EnvironmentID: types.GetEnvironmentID(ctx),
		Metadata: map[string]interface{}{"grant_hash": svc.EncryptionService.Hash(grant)}, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	require.NoError(t, f.conns.Create(ctx, conn))
	return conn
}

// A mailbox archived after the email was prepared for it is not sent through; the email stays queued for the next
// dispatch to fall back to the shared sender.
func TestReminderEmail_MailboxSendStopsWhenTheMailboxWasArchived(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	e := queueForMailbox(ctx, t, f, "billing@flex.test")
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { called = true }))
	defer srv.Close()
	client, err := nylas.New(nylas.Config{APIKey: "key", BaseURL: srv.URL})
	require.NoError(t, err)
	svc := NewEmailNotificationService(f.params(f.reminders)).(*emailNotificationService)
	conn := liveMailbox(ctx, t, f, svc, "conn_gone", "grant")
	_, err = svc.noteMailboxKeyUse(ctx, e.ID, "conn_gone", "grant")
	require.NoError(t, err)
	send := &mailboxSend{conn: conn, composed: &composedEmail{}}

	conn.Status = types.StatusArchived
	require.NoError(t, f.conns.Delete(ctx, conn))
	var a mailboxAttempt
	err = svc.DB.WithTx(ctx, func(txCtx context.Context) error {
		return svc.sendFromMailboxLocked(txCtx, e.ID, client, "grant", send, &a)
	})
	require.ErrorIs(t, err, errSenderSwitched)
	require.False(t, called, "nothing is sent through a mailbox that is gone")
	got, err := f.logs.Get(ctx, e.ID)
	require.NoError(t, err)
	require.Equal(t, types.EmailDeliveryStatusQueued, got.DeliveryStatus)
}

func TestReminderEmail_DisconnectedMailboxWithoutASharedReplyToFails(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	e := queueForMailbox(ctx, t, f, "")

	f.dispatch(t, ctx)
	require.Empty(t, f.sent.all())
	got, err := f.logs.Get(ctx, e.ID)
	require.NoError(t, err)
	require.Equal(t, types.EmailDeliveryStatusFailed, got.DeliveryStatus)
}

func TestReminderEmail_PossiblySentMailboxEmailNeverMovesToTheSharedSender(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	e := queueForMailbox(ctx, t, f, "billing@flex.test")
	e.Metadata[emailMetaSendUncertain] = "true"
	require.NoError(t, f.logs.Update(ctx, e))

	f.dispatch(t, ctx)
	require.Empty(t, f.sent.all(), "an earlier attempt may have reached the customer from the mailbox")
	got, err := f.logs.Get(ctx, e.ID)
	require.NoError(t, err)
	require.Equal(t, types.EmailProviderNylas, got.Provider)
	require.Equal(t, types.EmailDeliveryStatusFailed, got.DeliveryStatus)
}

func TestReminderEmail_MailboxEmailWithAnUnfinishedSendNeverMovesToTheSharedSender(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	e := queueForMailbox(ctx, t, f, "billing@flex.test")
	// The key was stamped for a send whose outcome was never recorded, as when the worker stopped mid-send.
	e.Metadata[emailMetaKeyFirstUsed] = time.Now().UTC().Format(time.RFC3339)
	require.NoError(t, f.logs.Update(ctx, e))

	f.dispatch(t, ctx)
	require.Empty(t, f.sent.all(), "the interrupted send may have reached the customer from the mailbox")
	got, err := f.logs.Get(ctx, e.ID)
	require.NoError(t, err)
	require.Equal(t, types.EmailProviderNylas, got.Provider)
}

func TestReminderEmail_MailboxLostDuringARateLimitWaitFallsBackAtOnce(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	e := queueForMailbox(ctx, t, f, "billing@flex.test")
	e.NextAttemptAt = lo.ToPtr(time.Now().Add(2 * time.Hour).UTC())
	require.NoError(t, f.logs.Update(ctx, e))

	require.Equal(t, 1, f.dispatch(t, ctx).Sent, "the shared sender does not wait out the lost mailbox's rate limit")
	require.Contains(t, f.sent.all()[0].From, "@mail.test")
}

func TestReminderEmail_ReplyBetweenApprovalAndQueueingStopsTheReminder(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	_, err := f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)
	e := f.emails(t, ctx, "a1")[0]
	require.NotEmpty(t, e.Metadata[emailMetaApprovedAt], "the approval time travels with the email")
	// Widen the gap between approval and queueing so the reply lands inside it.
	e.Metadata[emailMetaApprovedAt] = e.CreatedAt.Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	require.NoError(t, f.logs.Update(ctx, e))
	f.customerReplied(t, ctx, "a1", e.CreatedAt.Add(-30*time.Second))

	f.dispatch(t, ctx)
	require.Empty(t, f.sent.all(), "the reply came after the approval, even though before the email was queued")
}

func TestReminderEmail_CustomerReplyAfterApprovalStopsTheReminder(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	_, err := f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)
	e := f.emails(t, ctx, "a1")[0]
	f.customerReplied(t, ctx, "a1", e.CreatedAt.Add(time.Minute))

	f.dispatch(t, ctx)
	require.Empty(t, f.sent.all(), "the reminder would talk past the customer's reply")
	got, err := f.logs.Get(ctx, e.ID)
	require.NoError(t, err)
	require.Equal(t, types.EmailDeliveryStatusFailed, got.DeliveryStatus)
	require.Contains(t, lo.FromPtr(got.StatusReason), "replied after this reminder was approved")
}

func TestReminderEmail_ReminderApprovedAfterTheReplyStillGoes(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	_, err := f.svc.UpdateReminder(ctx, "a1", setStatus(types.ReminderStatusApproved, ""))
	require.NoError(t, err)
	e := f.emails(t, ctx, "a1")[0]
	f.customerReplied(t, ctx, "a1", e.CreatedAt.Add(-time.Minute))

	require.Equal(t, 1, f.dispatch(t, ctx).Sent, "approving after reading the reply is a deliberate choice")
}

// A mailbox send whose log another worker moved to a different sender is deferred, not counted as sent.
func TestReminderEmail_MailboxSendDefersWhenTheSenderChangedUnderIt(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	e := queueForMailbox(ctx, t, f, "billing@flex.test")
	svc := NewEmailNotificationService(f.params(f.reminders)).(*emailNotificationService)

	send := &mailboxSend{conn: &connection.Connection{ID: "conn_prepared_for"}, composed: &composedEmail{}}
	var attempt mailboxAttempt
	err := svc.sendFromMailboxLocked(ctx, e.ID, nil, "grant", send, &attempt)
	require.ErrorIs(t, err, errSenderSwitched)
	require.False(t, attempt.sent)
	require.Equal(t, deliveryDeferred, classifyDelivery(err))
}

// A key first sent through one grant is not retried through another: the mailbox was reconnected meanwhile, and Nylas
// would not know the key under the new grant, so the customer could get the email twice.
func TestReminderEmail_MailboxSendIsNotRetriedThroughAReconnectedGrant(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	e := queueForMailbox(ctx, t, f, "billing@flex.test")
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { called = true }))
	defer srv.Close()
	client, err := nylas.New(nylas.Config{APIKey: "key", BaseURL: srv.URL})
	require.NoError(t, err)
	svc := NewEmailNotificationService(f.params(f.reminders)).(*emailNotificationService)
	send := &mailboxSend{conn: &connection.Connection{ID: "conn_gone"}, composed: &composedEmail{}}

	_, err = svc.noteMailboxKeyUse(ctx, e.ID, "conn_gone", "grant-before")
	require.NoError(t, err)
	var a mailboxAttempt
	require.NoError(t, svc.DB.WithTx(ctx, func(txCtx context.Context) error {
		return svc.sendFromMailboxLocked(txCtx, e.ID, client, "grant-after", send, &a)
	}))
	require.Error(t, a.stopped, "stopped as possibly sent")
	require.False(t, called, "never sent again through the new grant")
}

// A console reply invites the customer's answer, so like a reminder it is refused while answers cannot be received.
func TestReplyToThread_NeedsAWebhookSecretToReceiveTheAnswer(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	p := f.params(f.reminders)
	p.Config.Email.Nylas.WebhookSecret = ""
	svc := &reminderService{ServiceParams: p}

	_, err := svc.ReplyToThread(ctx, "inv_1", "thr_1", "key-1", &dto.SendEmailThreadReplyRequest{BodyText: "We will look into it."})
	require.True(t, ierr.IsInvalidOperation(err), "refused before the thread is read: %v", err)
	require.ErrorContains(t, err, "mailbox replies cannot be received")
}

// A console reply is fenced like a reminder: it goes out through a live mailbox, and is refused without reaching
// Nylas once the mailbox was removed.
func TestReplyToThread_IsNotSentFromARemovedMailbox(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"data":{"id":"msg-1","thread_id":"pthread-1"}}`))
	}))
	defer srv.Close()
	client, err := nylas.New(nylas.Config{APIKey: "key", BaseURL: srv.URL})
	require.NoError(t, err)
	p := f.params(f.reminders)
	notifications := NewEmailNotificationService(p).(*emailNotificationService)
	svc := &reminderService{ServiceParams: p}
	conn := liveMailbox(ctx, t, f, notifications, "conn_ar", "grant")
	email := emailtypes.OutboundEmail{IdempotencyKey: "reply:1", From: "ar@flex.test", To: []string{"ap@acme.test"}, Text: "Thanks"}

	_, reached, err := svc.sendThreadReply(ctx, client, conn.ID, "grant", email, "msg-0")
	require.NoError(t, err)
	require.True(t, reached)
	require.Equal(t, 1, calls)

	conn.Status = types.StatusArchived
	require.NoError(t, f.conns.Delete(ctx, conn))
	_, reached, err = svc.sendThreadReply(ctx, client, conn.ID, "grant", email, "msg-0")
	require.True(t, ierr.IsInvalidOperation(err), "refused: %v", err)
	require.False(t, reached, "known to have sent nothing")
	require.Equal(t, 1, calls, "nothing reaches Nylas from a removed mailbox")
}

// Console replies hold a writer connection while they send, so only a few send at once; one beyond that waits for a
// slot and, if none frees up, is refused before its log exists, so the same key can be sent again.
func TestReplyToThread_SendsAreBoundedPerProcess(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	p := f.params(f.reminders)
	p.Config.Email.Nylas.WebhookSecret = "secret"
	svc := &reminderService{ServiceParams: p}
	wait := replySendWait
	replySendWait = time.Millisecond
	t.Cleanup(func() { replySendWait = wait })
	for range cap(replySendSlots) {
		replySendSlots <- struct{}{} // every slot is taken by a reply already sending
	}

	_, err := svc.ReplyToThread(ctx, "inv_1", "thr_1", "key-1", &dto.SendEmailThreadReplyRequest{BodyText: "We will look into it."})
	require.True(t, ierr.IsServiceUnavailable(err), "refused for a retry: %v", err)
	sum := sha256.Sum256([]byte("key-1"))
	replayed, err := svc.replayThreadReply(ctx, "inv_1", "reply:thr_1:"+hex.EncodeToString(sum[:16]))
	require.NoError(t, err, "no log is left, so the same key can be sent again")
	require.Nil(t, replayed)

	for range cap(replySendSlots) {
		<-replySendSlots
	}
	replySendWait = wait
	release, err := acquireReplySendSlot(ctx)
	require.NoError(t, err, "a freed slot is taken")
	release()
}

// A reply Nylas may have accepted is not offered for sending again: a retry with the same key of its uncertain log
// says to check the conversation. A rejection or rate limit sent nothing.
func TestReplyToThread_ReplyThatMayHaveGoneOutIsNotOfferedAgain(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	client, err := nylas.New(nylas.Config{APIKey: "key", BaseURL: srv.URL})
	require.NoError(t, err)
	p := f.params(f.reminders)
	svc := &reminderService{ServiceParams: p}
	conn := liveMailbox(ctx, t, f, NewEmailNotificationService(p).(*emailNotificationService), "conn_ar", "grant")

	_, reached, sendErr := svc.sendThreadReply(ctx, client, conn.ID, "grant", emailtypes.OutboundEmail{IdempotencyKey: "reply:1"}, "")
	require.True(t, reached)
	require.True(t, replySendUncertain(sendErr), "a 5xx may have been sent: %v", sendErr)

	key := "reply:thr_1:abc"
	log := &emaillog.EmailLog{
		ID: "elog_reply", EnvironmentID: types.GetEnvironmentID(ctx), EntityType: types.SystemEntityTypeInvoice, EntityID: "inv_1",
		TemplateKey: types.EmailTemplateDunningReply, Provider: types.EmailProviderNylas, DeliveryStatus: types.EmailDeliveryStatusQueued,
		IdempotencyKey: &key, Metadata: types.Metadata{emailMetaSendUncertain: "true"}, EmailThreadID: lo.ToPtr("thr_1"),
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	require.NoError(t, f.logs.Create(ctx, log)) // as abandonThreadReply leaves it (TestEchoOfAPossiblySentConsoleReplyRecordsTheAnswer)

	// A concurrent request with the same key, refused at the log's unique key, is answered as a retry.
	dup := *log
	dup.ID = "elog_reply_dup"
	_, err = svc.reserveThreadReply(ctx, "inv_1", &dup)
	require.ErrorContains(t, err, "reply already attempted")

	_, err = svc.replayThreadReply(ctx, "inv_other", key)
	require.True(t, ierr.IsNotFound(err), "not shown under another invoice: %v", err)
	_, err = svc.replayThreadReply(ctx, "inv_1", key)
	require.ErrorContains(t, err, "reply already attempted")
	require.Contains(t, errors.FlattenHints(err), "may already have been sent")

	require.False(t, replySendUncertain(ierr.NewError("rejected").Mark(ierr.ErrValidation)), "a 4xx sent nothing")
}

// Invoice emails, reminder emails and console replies share one idempotency key space, and invoice email keys are
// chosen by clients. Each path replays or cancels only its own kind of email under a key.
func TestEmailIdempotencyKeysAreNotSharedAcrossEmailKinds(t *testing.T) {
	f, ctx := emailFixture(t, emailsOn)
	p := f.params(f.reminders)
	notifications := NewEmailNotificationService(p).(*emailNotificationService)
	replies := &reminderService{ServiceParams: p}
	held := func(id string, template types.EmailTemplateKey, key string, status types.EmailDeliveryStatus) {
		require.NoError(t, f.logs.Create(ctx, &emaillog.EmailLog{
			ID: id, EnvironmentID: types.GetEnvironmentID(ctx), EntityType: types.SystemEntityTypeInvoice, EntityID: "inv_1",
			TemplateKey: template, Provider: types.EmailProviderResend, DeliveryStatus: status,
			IdempotencyKey: &key, Metadata: types.Metadata{}, BaseModel: types.GetDefaultBaseModel(ctx),
		}))
	}

	held("elog_invoice", types.EmailTemplateInvoiceFinalized, "reply:thr_1:taken", types.EmailDeliveryStatusSent)
	invoiceEmail, err := f.logs.Get(ctx, "elog_invoice")
	require.NoError(t, err)
	invoiceEmail.SentAt = lo.ToPtr(time.Now()) // as complete as a sent reply's log
	require.NoError(t, f.logs.Update(ctx, invoiceEmail))
	_, err = replies.replayThreadReply(ctx, "inv_1", "reply:thr_1:taken")
	require.True(t, ierr.IsVersionConflict(err), "an invoice email is not replayed as a reply: %v", err)

	held("elog_reply", types.EmailTemplateDunningReply, "client-key", types.EmailDeliveryStatusSent)
	_, err = notifications.findInvoiceEmailReplay(ctx, "inv_1", lo.ToPtr("client-key"))
	require.True(t, ierr.IsValidation(err), "a reply is not replayed as an invoice email: %v", err)

	approvedAt := time.Now()
	reminderKey := reminderEmailKey("inv_1", "rem_1", approvedAt)
	held("elog_claimed", types.EmailTemplateInvoiceFinalized, reminderKey, types.EmailDeliveryStatusQueued)
	_, err = notifications.QueueReminderEmail(ctx, ReminderEmail{InvoiceID: "inv_1", ReminderID: "rem_1", ApprovedAt: approvedAt})
	require.True(t, ierr.IsAlreadyExists(err), "an invoice email is not returned as the reminder: %v", err)
	require.NoError(t, notifications.CancelReminderEmail(ctx, reminderKey))
	got, err := f.logs.Get(ctx, "elog_claimed")
	require.NoError(t, err)
	require.Equal(t, types.EmailDeliveryStatusQueued, got.DeliveryStatus, "the queued invoice email is not cancelled")
}
