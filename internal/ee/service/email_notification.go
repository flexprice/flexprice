package service

import (
	"context"
	"fmt"
	"net/http"
	"net/mail"
	"strings"

	"github.com/cockroachdb/errors"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/email"
	"github.com/flexprice/flexprice/internal/email/emailtypes"
	"github.com/flexprice/flexprice/internal/email/render"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/nylas"
	pubsubRouter "github.com/flexprice/flexprice/internal/pubsub/router"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
	"github.com/samber/lo"
)

// EmailNotificationService sends emails to customers and records each one in email_log.
type EmailNotificationService interface {
	// SendInvoiceEmail queues the email for a finalized invoice; DispatchEmails sends it.
	SendInvoiceEmail(ctx context.Context, invoiceID string, req *dto.SendInvoiceEmailRequest) (*dto.EmailLogResponse, error)

	// SendAutoInvoiceEmail queues the email for a finalized invoice when the environment's auto-send
	// setting covers invoices. A second call for the same invoice is a no-op.
	SendAutoInvoiceEmail(ctx context.Context, invoiceID string) error

	// ListInvoiceEmails returns the emails sent for an invoice, newest first.
	ListInvoiceEmails(ctx context.Context, invoiceID string) (*dto.ListEmailLogsResponse, error)

	// ListEmails returns the emails matching filter, newest first unless it sorts otherwise.
	ListEmails(ctx context.Context, filter *types.EmailLogFilter) (*dto.ListEmailLogsResponse, error)

	// DeliverEmail renders a queued email and hands it to the provider. With allowMissingAttachments
	// it sends without attachments it cannot produce; otherwise those are retryable errors.
	// Errors marked ierr.ErrValidation are permanent: the email is already marked failed.
	DeliverEmail(ctx context.Context, emailLogID string, allowMissingAttachments bool) error

	// MarkEmailFailed records that delivery gave up on a queued email.
	MarkEmailFailed(ctx context.Context, emailLogID string, reason string) error

	// DispatchEmails sends queued emails from every environment, one at a time.
	DispatchEmails(ctx context.Context) (*EmailDispatchResult, error)

	// HandleDeliveryWebhook verifies a provider's delivery webhook and records each event on its email.
	// Events for another region, events without tenant tags and events for unknown emails are dropped.
	HandleDeliveryWebhook(ctx context.Context, provider types.EmailProvider, body []byte, header http.Header) error

	// QueueReminderEmail queues the email of an approved payment reminder with its text frozen at approval.
	// It fails when emails are off for the deployment or environment, or the tenant has no reply-to email.
	QueueReminderEmail(ctx context.Context, reminder emaillog.ReminderEmail) (*emaillog.EmailLog, error)

	// CancelReminderEmail withdraws the email of a reminder approval being undone. An email that already went
	// out cannot be withdrawn and returns a version conflict.
	CancelReminderEmail(ctx context.Context, key string) error

	ReminderEmailExtras(ctx context.Context, invoiceID string) (*dto.ReminderEmailExtras, error)

	// RegisterHandler registers the email-events consumer that auto-sends emails for finalized invoices.
	RegisterHandler(router *pubsubRouter.Router, cfg *config.Configuration)
}

type emailNotificationService struct {
	ServiceParams
}

func NewEmailNotificationService(params ServiceParams) EmailNotificationService {
	return &emailNotificationService{ServiceParams: params}
}

// outgoingEmail is what every email type supplies to queue an email.
type outgoingEmail struct {
	entityType  types.SystemEntityType
	entityID    string
	customerID  string
	templateKey types.EmailTemplateKey
	trigger     types.EmailTrigger
	subject     string
	to          []string
	cc          []string
	// senderName and replyTo fall back to the tenant's name and reply-to email when empty.
	senderName     string
	replyTo        string
	idempotencyKey *string
	// skipReason records the email as skipped instead of sending it.
	skipReason string
	// metadata is stored on the email log, for example the text a composer renders.
	metadata types.Metadata
	// mailbox sends the email from a connected Nylas mailbox instead of the shared sending domain.
	mailbox *connection.Connection
}

// composedEmail is an email type's rendered content for one email log.
type composedEmail struct {
	content     render.Content
	attachments []email.Attachment
	metadata    map[string]string
}

func (s *emailNotificationService) SendInvoiceEmail(ctx context.Context, invoiceID string, req *dto.SendInvoiceEmailRequest) (*dto.EmailLogResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	replayed, err := s.findInvoiceEmailReplay(ctx, invoiceID, req.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	if replayed != nil {
		return dto.NewEmailLogResponse(replayed), nil
	}

	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return nil, err
	}
	if inv.InvoiceStatus != types.InvoiceStatusFinalized {
		return nil, ierr.NewError("invoice is not finalized").
			WithHint("Only finalized invoices can be emailed").
			WithReportableDetails(map[string]any{"invoice_id": invoiceID, "invoice_status": inv.InvoiceStatus}).
			Mark(ierr.ErrInvalidOperation)
	}

	to := req.To
	if len(to) == 0 {
		cust, err := s.CustomerRepo.Get(ctx, inv.CustomerID)
		if err != nil {
			return nil, err
		}
		to = cust.EmailRecipients(types.EmailTypeInvoice)
	}

	merchant, err := invoiceMerchant(ctx, s.ServiceParams, inv)
	if err != nil {
		return nil, err
	}

	e, err := s.queue(ctx, outgoingEmail{
		entityType:     types.SystemEntityTypeInvoice,
		entityID:       inv.ID,
		customerID:     inv.CustomerID,
		templateKey:    types.EmailTemplateInvoiceFinalized,
		trigger:        types.EmailTriggerManual,
		subject:        invoiceEmailSubject(inv, merchant.Name),
		to:             to,
		cc:             req.CC,
		senderName:     merchant.Name,
		replyTo:        merchant.BillingDetails.ReplyToEmail(),
		idempotencyKey: req.IdempotencyKey,
	})
	if err != nil && req.IdempotencyKey != nil && ierr.IsAlreadyExists(err) {
		// Lost a race with a concurrent retry on the same key.
		replayed, replayErr := s.findInvoiceEmailReplay(types.WithForceWriter(ctx), invoiceID, req.IdempotencyKey)
		if replayErr != nil {
			return nil, replayErr
		}
		if replayed != nil {
			return dto.NewEmailLogResponse(replayed), nil
		}
	}
	if err != nil {
		return nil, err
	}
	return dto.NewEmailLogResponse(e), nil
}

// findInvoiceEmailReplay returns the email already sent with key, or nil when the key is unused.
// A key used for another invoice is refused.
func (s *emailNotificationService) findInvoiceEmailReplay(ctx context.Context, invoiceID string, key *string) (*emaillog.EmailLog, error) {
	if key == nil {
		return nil, nil
	}
	existing, err := s.EmailLogRepo.GetByIdempotencyKey(ctx, *key)
	if ierr.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if existing.TemplateKey != types.EmailTemplateInvoiceFinalized {
		return nil, ierr.NewError("idempotency key used for another email").
			WithHint("This idempotency key was already used for a different email; send with a new key").
			Mark(ierr.ErrValidation)
	}
	if existing.EntityID != invoiceID {
		return nil, ierr.NewError("idempotency key used for another invoice").
			WithHint("This idempotency key was already used to email another invoice").
			WithReportableDetails(map[string]any{"idempotency_key": *key, "invoice_id": invoiceID}).
			Mark(ierr.ErrValidation)
	}
	return existing, nil
}

func (s *emailNotificationService) SendAutoInvoiceEmail(ctx context.Context, invoiceID string) error {
	if !s.Config.Email.IsProviderConfigured() {
		return nil
	}
	cfg, err := GetSetting[settings.EmailNotificationConfig](ctx, NewSettingsService(s.ServiceParams).(*settingsService), types.SettingKeyEmailNotificationConfig)
	if err != nil {
		return err
	}
	if !cfg.AutoSends(types.SystemEntityTypeInvoice) {
		return nil
	}

	// The invoice, and on onboarding flows its customer, can be moments old; read both from the primary.
	inv, err := s.InvoiceRepo.Get(types.WithForceWriter(ctx), invoiceID)
	if err != nil {
		return err
	}
	if inv.InvoiceStatus != types.InvoiceStatusFinalized {
		s.Logger.Info(ctx, "automatic invoice email not sent: invoice is not finalized", "invoice_id", invoiceID, "invoice_status", inv.InvoiceStatus)
		return nil
	}
	cust, err := s.CustomerRepo.Get(types.WithForceWriter(ctx), inv.CustomerID)
	if err != nil {
		return err
	}
	merchant, err := invoiceMerchant(ctx, s.ServiceParams, inv)
	if err != nil {
		return err
	}

	out := outgoingEmail{
		entityType:  types.SystemEntityTypeInvoice,
		entityID:    inv.ID,
		customerID:  inv.CustomerID,
		templateKey: types.EmailTemplateInvoiceFinalized,
		trigger:     types.EmailTriggerAuto,
		subject:     invoiceEmailSubject(inv, merchant.Name),
		to:          cust.EmailRecipients(types.EmailTypeInvoice),
		senderName:  merchant.Name,
		replyTo:     merchant.BillingDetails.ReplyToEmail(),
	}
	if inv.Total.IsZero() {
		out.skipReason = "Invoice total is zero"
	}

	_, err = s.queue(ctx, out)
	if ierr.IsAlreadyExists(err) {
		s.Logger.Info(ctx, "automatic invoice email already recorded", "invoice_id", invoiceID)
		return nil
	}
	return err
}

func (s *emailNotificationService) ListInvoiceEmails(ctx context.Context, invoiceID string) (*dto.ListEmailLogsResponse, error) {
	if _, err := s.InvoiceRepo.Get(ctx, invoiceID); err != nil {
		return nil, err
	}

	filter := types.NewEmailLogFilter()
	filter.EntityType = types.SystemEntityTypeInvoice
	filter.EntityIDs = []string{invoiceID}
	return s.ListEmails(ctx, filter)
}

func (s *emailNotificationService) ListEmails(ctx context.Context, filter *types.EmailLogFilter) (*dto.ListEmailLogsResponse, error) {
	if filter.QueryFilter == nil {
		filter.QueryFilter = types.NewDefaultQueryFilter()
	}
	if err := filter.Validate(); err != nil {
		return nil, err
	}

	items, err := s.EmailLogRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	total, err := s.EmailLogRepo.Count(ctx, filter)
	if err != nil {
		return nil, err
	}

	resp := types.NewListResponse(lo.Map(items, func(e *emaillog.EmailLog, _ int) *dto.EmailLogResponse {
		return dto.NewEmailLogResponse(e)
	}), total, filter.GetLimit(), filter.GetOffset())
	return &resp, nil
}

// canSendMailboxEmails reports whether connected mailboxes can send and receive replies in this deployment.
// Connected mailboxes use Nylas rather than email.provider, so they do not depend on FLEXPRICE_EMAIL_PROVIDER.
func canSendMailboxEmails(params ServiceParams) bool {
	return params.Config.Email.Enabled && params.NylasClient != nil && params.Config.Email.Nylas.WebhookSecret != ""
}

func requireEnvironmentEmailsEnabled(ctx context.Context, params ServiceParams) error {
	cfg, err := GetSetting[settings.EmailNotificationConfig](ctx, NewSettingsService(params).(*settingsService), types.SettingKeyEmailNotificationConfig)
	if err != nil {
		return err
	}
	if !cfg.Enabled {
		return ierr.NewError("emails are disabled for this environment").
			WithHint("Enable emails in this environment's settings to send them").
			Mark(ierr.ErrInvalidOperation)
	}
	return nil
}

// requireCustomerEmailsEnabled gates platform customer emails, which require email.provider.
func requireCustomerEmailsEnabled(ctx context.Context, params ServiceParams) error {
	if !params.Config.Email.IsProviderConfigured() {
		return ierr.NewError("customer emails are disabled").
			WithHint("Emails to customers are not enabled in this deployment").
			Mark(ierr.ErrInvalidOperation)
	}
	return requireEnvironmentEmailsEnabled(ctx, params)
}

// requireMailboxEmailsEnabled gates emails sent through a connected Nylas mailbox (reminders and console replies).
// It honours the deployment and environment email switches without requiring email.provider (Resend/local).
func requireMailboxEmailsEnabled(ctx context.Context, params ServiceParams) error {
	if !params.Config.Email.Enabled {
		return ierr.NewError("customer emails are disabled").
			WithHint("Emails to customers are not enabled in this deployment").
			Mark(ierr.ErrInvalidOperation)
	}
	return requireEnvironmentEmailsEnabled(ctx, params)
}

// queue checks the sender and recipients and records the email as queued for DispatchEmails.
// An automatic email that cannot be sent is recorded as skipped, with the reason; one with no
// Reply-To is not recorded at all and returns a nil email.
func (s *emailNotificationService) queue(ctx context.Context, out outgoingEmail) (*emaillog.EmailLog, error) {
	if out.mailbox != nil {
		if err := requireMailboxEmailsEnabled(ctx, s.ServiceParams); err != nil {
			return nil, err
		}
	} else {
		if err := requireCustomerEmailsEnabled(ctx, s.ServiceParams); err != nil {
			return nil, err
		}
	}

	t, err := s.TenantRepo.GetByID(ctx, types.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	to := normalizeRecipients(out.to)
	replyTo := lo.CoalesceOrEmpty(out.replyTo, t.BillingDetails.ReplyToEmail())
	if out.mailbox != nil {
		// Replies land in the connected mailbox, where the Nylas webhook threads them onto the invoice.
		replyTo = utils.MapString(out.mailbox.Metadata, types.MailboxMetaEmailAddress)
	}
	auto := out.trigger == types.EmailTriggerAuto

	switch {
	case replyTo == "" && auto:
		s.Logger.Info(ctx, "automatic email not sent: no reply-to email", "entity_id", out.entityID)
		return nil, nil
	case out.skipReason != "":
	case len(to) == 0 && auto:
		out.skipReason = "Customer has no email address"
	case len(to) == 0:
		return nil, ierr.NewError("no email recipient").
			WithHint("Add an email address to the customer, or enter one to send to").
			Mark(ierr.ErrValidation)
	case replyTo == "":
		return nil, ierr.NewError("tenant has no reply-to email").
			WithHint("Add a billing or help email in your business settings so customers can reply").
			Mark(ierr.ErrInvalidOperation)
	}

	cc := normalizeRecipients(out.cc)
	metadata := lo.Assign(types.Metadata{}, out.metadata)
	var (
		from         string
		provider     types.EmailProvider
		connectionID *string
	)
	if out.mailbox != nil {
		from = (&mail.Address{Name: lo.CoalesceOrEmpty(utils.MapString(out.mailbox.Metadata, types.MailboxMetaDisplayName), out.senderName, t.Name), Address: replyTo}).String()
		provider = types.EmailProviderNylas
		connectionID = lo.ToPtr(out.mailbox.ID)
	} else {
		from = senderAddress(s.Config.Email.SenderLocalPart, s.Config.Email.SenderDomain, t.ID, lo.CoalesceOrEmpty(out.senderName, t.Name))
		provider = s.EmailProvider.Name()
	}

	e := &emaillog.EmailLog{
		ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EMAIL_LOG),
		EnvironmentID:  types.GetEnvironmentID(ctx),
		EntityType:     out.entityType,
		EntityID:       out.entityID,
		CustomerID:     out.customerID,
		TemplateKey:    out.templateKey,
		Trigger:        out.trigger,
		FromAddress:    from,
		ReplyTo:        replyTo,
		ToAddresses:    to,
		CCAddresses:    cc,
		Subject:        out.subject,
		Provider:       provider,
		DeliveryStatus: types.EmailDeliveryStatusQueued,
		IdempotencyKey: out.idempotencyKey,
		Metadata:       metadata,
		Direction:      types.EmailDirectionOutbound,
		ConnectionID:   connectionID,
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	if out.skipReason != "" {
		e.DeliveryStatus = types.EmailDeliveryStatusSkipped
		e.StatusReason = lo.ToPtr(out.skipReason)
		if err := s.EmailLogRepo.Create(ctx, e); err != nil {
			return nil, err
		}
		s.Logger.Info(ctx, "email skipped", "email_log_id", e.ID, "entity_id", e.EntityID, "reason", out.skipReason)
		return e, nil
	}
	if err := s.EmailLogRepo.Create(ctx, e); err != nil {
		return nil, err
	}

	s.Logger.Info(ctx, "email queued", "email_log_id", e.ID, "entity_id", e.EntityID, "template_key", e.TemplateKey)
	return e, nil
}

func (s *emailNotificationService) DeliverEmail(ctx context.Context, emailLogID string, allowMissingAttachments bool) error {
	e, err := s.EmailLogRepo.Get(types.WithForceWriter(ctx), emailLogID)
	if err != nil {
		return err
	}
	if e.DeliveryStatus != types.EmailDeliveryStatusQueued {
		return nil
	}

	// The mailbox check comes first: a mailbox that disconnected during a long rate-limit wait fails the email
	// instead of waiting it out.
	if e.Provider == types.EmailProviderNylas {
		if err := s.failIfMailboxUnusable(ctx, e); err != nil {
			return err
		}
	}
	if e.Provider == types.EmailProviderNylas && mailboxBackingOff(e) {
		return errMailboxBackoff
	}
	composed, err := s.compose(ctx, e, allowMissingAttachments)
	if err != nil {
		return s.failIfPermanent(ctx, e, err)
	}
	if e.Provider == types.EmailProviderNylas {
		return s.deliverFromMailbox(ctx, e, composed)
	}
	if s.EmailProvider == nil {
		return ierr.NewError("email provider is not configured").
			WithHint("Configure an email provider to send platform emails").
			Mark(ierr.ErrServiceUnavailable)
	}

	// The row stays locked from the final status check until the status is recorded, so a cancel or skip cannot land
	// between the provider accepting the email and the log saying so. If this process dies in between, nothing is
	// committed: the email stays queued and the provider's idempotency key (the log id) stops a second send.
	var sendErr, stopped error
	sent := false
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := s.lockForSend(txCtx, e.ID, false, &stopped)
		if err != nil || cur == nil {
			return err
		}
		res, err := s.EmailProvider.Send(txCtx, email.OutboundEmail{
			IdempotencyKey: e.ID,
			From:           e.FromAddress,
			ReplyTo:        e.ReplyTo,
			To:             e.ToAddresses,
			CC:             e.CCAddresses,
			Subject:        e.Subject,
			HTML:           composed.content.HTML,
			Text:           composed.content.Text,
			Attachments:    composed.attachments,
			Headers:        map[string]string{"Message-ID": fmt.Sprintf("<%s@%s>", e.ID, s.Config.Email.SenderDomain)},
			Tags: map[string]string{
				emailtypes.TagTenantID:      e.TenantID,
				emailtypes.TagEnvironmentID: e.EnvironmentID,
				emailtypes.TagEmailLogID:    e.ID,
				emailtypes.TagRegion:        s.Config.Email.RegionTag,
			},
		})
		if err != nil {
			sendErr = err
			return nil
		}
		sent = true
		b := emaillog.NewEmailLogBuilder(cur)
		if cur.ProviderMessageID == nil && res.ProviderMessageID != "" {
			b = b.WithProviderMessageID(res.ProviderMessageID)
		}
		if cur.SentAt == nil {
			b = b.WithSentAt(clock.Now())
		}
		b = b.WithDeliveryStatus(types.EmailDeliveryStatusSent)
		for k, v := range composed.metadata {
			b = b.WithMetadata(k, v)
		}
		return s.EmailLogRepo.Update(txCtx, b.Build())
	})
	if err != nil {
		return err
	}
	if sendErr == nil {
		sendErr = stopped
	}
	if sendErr != nil {
		return s.failIfPermanent(ctx, e, sendErr)
	}
	if !sent {
		return nil
	}

	s.Logger.Info(ctx, "email sent", "email_log_id", e.ID, "provider", e.Provider)
	return nil
}

func (s *emailNotificationService) MarkEmailFailed(ctx context.Context, emailLogID string, reason string) error {
	return s.transition(ctx, emailLogID, func(cur *emaillog.EmailLog) *emaillog.EmailLog {
		if cur.DeliveryStatus != types.EmailDeliveryStatusQueued {
			return nil
		}
		return emaillog.NewEmailLogBuilder(cur).
			WithDeliveryStatus(types.EmailDeliveryStatusFailed).
			WithStatusReason(reason).
			Build()
	})
}

func (s *emailNotificationService) HandleDeliveryWebhook(ctx context.Context, provider types.EmailProvider, body []byte, header http.Header) error {
	if provider != s.EmailProvider.Name() {
		return ierr.NewErrorf("email provider %s is not configured", provider).
			WithHint("This deployment does not accept delivery events from this provider").
			Mark(ierr.ErrNotFound)
	}
	events, err := s.EmailProvider.ParseEvents(ctx, body, header)
	if err != nil {
		return err
	}
	for _, ev := range events {
		if err := s.recordDeliveryEvent(ctx, ev); err != nil {
			return err
		}
	}
	return nil
}

// recordDeliveryEvent applies one delivery event to its email, scoped to the tenant in its tags.
func (s *emailNotificationService) recordDeliveryEvent(ctx context.Context, ev email.DeliveryEvent) error {
	if ev.Region != s.Config.Email.RegionTag {
		s.Logger.Info(ctx, "email delivery event dropped", "reason", "other_region", "region", ev.Region, "provider_message_id", ev.ProviderMessageID)
		return nil
	}
	if ev.TenantID == "" || ev.EnvironmentID == "" || ev.EmailLogID == "" {
		s.Logger.Info(ctx, "email delivery event dropped", "reason", "missing_tags", "provider_message_id", ev.ProviderMessageID)
		return nil
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = clock.Now()
	}

	ctx = types.SetTenantID(ctx, ev.TenantID)
	ctx = types.SetEnvironmentID(ctx, ev.EnvironmentID)
	applied := false
	err := s.transition(ctx, ev.EmailLogID, func(cur *emaillog.EmailLog) *emaillog.EmailLog {
		next := applyDeliveryEvent(cur, ev)
		applied = next != nil
		return next
	})
	if ierr.IsNotFound(err) {
		s.Logger.Info(ctx, "email delivery event dropped", "reason", "unknown_email", "email_log_id", ev.EmailLogID, "provider_message_id", ev.ProviderMessageID)
		return nil
	}
	if err != nil {
		return err
	}
	if !applied {
		s.Logger.Info(ctx, "email delivery event dropped", "reason", "stale_or_other_message", "email_log_id", ev.EmailLogID, "status", ev.Status)
		return nil
	}

	s.Logger.Info(ctx, "email delivery event recorded", "email_log_id", ev.EmailLogID, "status", ev.Status)
	return nil
}

// applyDeliveryEvent is the email after a delivery event, or nil when the event changes nothing:
// a stale or repeated status, an event from before delivery, or an event for a different provider message.
func applyDeliveryEvent(cur *emaillog.EmailLog, ev email.DeliveryEvent) *emaillog.EmailLog {
	if cur.ProviderMessageID != nil && *cur.ProviderMessageID != ev.ProviderMessageID {
		return nil
	}
	if cur.DeliveredAt != nil && ev.OccurredAt.Before(*cur.DeliveredAt) {
		return nil
	}
	if !cur.DeliveryStatus.CanMoveTo(ev.Status) {
		return nil
	}

	b := emaillog.NewEmailLogBuilder(cur).WithDeliveryStatus(ev.Status)
	if cur.ProviderMessageID == nil {
		b = b.WithProviderMessageID(ev.ProviderMessageID)
	}
	if ev.Reason != "" {
		b = b.WithStatusReason(ev.Reason)
	}
	switch ev.Status {
	case types.EmailDeliveryStatusSent:
		if cur.SentAt == nil {
			b = b.WithSentAt(ev.OccurredAt)
		}
	case types.EmailDeliveryStatusDelivered:
		b = b.WithDeliveredAt(ev.OccurredAt)
	}
	return b.Build()
}

// transition changes an email log under a row lock, so the email dispatcher and delivery events
// cannot overwrite each other. change returns nil to leave the email as it is.
func (s *emailNotificationService) transition(ctx context.Context, id string, change func(*emaillog.EmailLog) *emaillog.EmailLog) error {
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		cur, err := s.EmailLogRepo.GetForUpdate(txCtx, id)
		if err != nil {
			return err
		}
		next := change(cur)
		if next == nil {
			return nil
		}
		return s.EmailLogRepo.Update(txCtx, next)
	})
}

// compose renders an email log with its email type's composer. A mailbox email too large to send with its PDF
// inline, once the body is counted, is composed again with the PDF linked instead.
func (s *emailNotificationService) compose(ctx context.Context, e *emaillog.EmailLog, allowMissingAttachments bool) (*composedEmail, error) {
	composed, err := s.composeAs(ctx, e, allowMissingAttachments, false)
	if err != nil || e.Provider != types.EmailProviderNylas || len(composed.attachments) == 0 || nylas.Fits(outboundFor(e, composed)) {
		return composed, err
	}
	return s.composeAs(ctx, e, allowMissingAttachments, true)
}

func (s *emailNotificationService) composeAs(ctx context.Context, e *emaillog.EmailLog, allowMissingAttachments, linkPDF bool) (*composedEmail, error) {
	switch e.TemplateKey {
	case types.EmailTemplateInvoiceFinalized:
		return s.composeInvoiceEmail(ctx, e, allowMissingAttachments, linkPDF)
	case types.EmailTemplateInvoicePaymentReminder:
		return s.composeReminderEmail(ctx, e, linkPDF)
	default:
		return nil, ierr.NewErrorf("no composer for email template %s", e.TemplateKey).
			WithHint("This email type cannot be sent").
			Mark(ierr.ErrValidation)
	}
}

// failIfPermanent marks the email failed when retrying cannot help, and returns err either way.
func (s *emailNotificationService) failIfPermanent(ctx context.Context, e *emaillog.EmailLog, err error) error {
	if !ierr.IsValidation(err) && !ierr.IsInvalidOperation(err) && !ierr.IsNotFound(err) {
		return err
	}
	reason := errors.FlattenHints(err)
	if reason == "" {
		reason = "The email could not be delivered"
	}
	s.Logger.Error(ctx, "email failed permanently", "error", err, "email_log_id", e.ID)
	if markErr := s.MarkEmailFailed(ctx, e.ID, reason); markErr != nil {
		return markErr
	}
	return ierr.WithError(err).WithHint(reason).Mark(ierr.ErrValidation)
}

// senderAddress is the tenant's From address on the shared sending domain, shown under senderName.
func senderAddress(localPart, domain, tenantID, senderName string) string {
	return (&mail.Address{
		Name:    senderName,
		Address: fmt.Sprintf("%s+%s@%s", localPart, strings.ToLower(tenantID), domain),
	}).String()
}

// normalizeRecipients trims and lowercases addresses and drops blanks and repeats, keeping order.
func normalizeRecipients(addrs []string) []string {
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		a = strings.ToLower(strings.TrimSpace(a))
		if a != "" && !lo.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out
}
