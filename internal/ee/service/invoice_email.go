package service

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/tenant"
	"github.com/flexprice/flexprice/internal/email"
	"github.com/flexprice/flexprice/internal/email/render"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

const (
	// maxEmailAttachmentBytes keeps the Base64-encoded PDF under Resend's 40 MB email limit.
	maxEmailAttachmentBytes = 25 << 20
	// maxInvoiceEmailLines keeps long invoices short; the hosted invoice has every line.
	maxInvoiceEmailLines = 10
)

// Metadata keys on an invoice email's log.
const (
	emailMetaPDF = "pdf"

	emailPDFAttached     = "attached"
	emailPDFInvoiceLink  = "invoice_link"
	emailPDFProviderLink = "billing_provider_link"
	emailPDFTooLarge     = "too_large"
	emailPDFDisabled     = "disabled"
	emailPDFUnavailable  = "unavailable"
)

func (s *invoiceService) SendInvoiceEmail(ctx context.Context, invoiceID string, req *dto.SendInvoiceEmailRequest) (*dto.EmailLogResponse, error) {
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

	e, err := NewEmailNotificationService(s.ServiceParams).Queue(ctx, OutgoingEmail{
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
func (s *invoiceService) findInvoiceEmailReplay(ctx context.Context, invoiceID string, key *string) (*emaillog.EmailLog, error) {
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
	if existing.EntityID != invoiceID {
		return nil, ierr.NewError("idempotency key used for another invoice").
			WithHint("This idempotency key was already used to email another invoice").
			WithReportableDetails(map[string]any{"idempotency_key": *key, "invoice_id": invoiceID}).
			Mark(ierr.ErrValidation)
	}
	return existing, nil
}

func (s *invoiceService) SendAutoInvoiceEmail(ctx context.Context, invoiceID string) error {
	if !s.Config.Email.IsProviderConfigured() {
		return nil
	}
	cfg, err := GetSetting[types.EmailNotificationConfig](NewSettingsService(s.ServiceParams).(*settingsService), ctx, types.SettingKeyEmailNotificationConfig)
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

	out := OutgoingEmail{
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

	_, err = NewEmailNotificationService(s.ServiceParams).Queue(ctx, out)
	if ierr.IsAlreadyExists(err) {
		s.Logger.Info(ctx, "automatic invoice email already recorded", "invoice_id", invoiceID)
		return nil
	}
	return err
}

// emailFinalizedInvoice sends the automatic email for the invoice in an invoice-finalized event.
func (s *invoiceService) emailFinalizedInvoice(ctx context.Context, event types.WebhookEvent) error {
	var payload webhookDto.InternalInvoiceEvent
	if err := json.Unmarshal(event.Payload, &payload); err != nil || payload.InvoiceID == "" {
		s.Logger.Error(ctx, "invalid invoice payload, dropping auto email", "error", err, "event_id", event.ID)
		return nil
	}
	return s.SendAutoInvoiceEmail(ctx, payload.InvoiceID)
}

func (s *invoiceService) ListInvoiceEmails(ctx context.Context, invoiceID string) (*dto.ListEmailLogsResponse, error) {
	if _, err := s.InvoiceRepo.Get(ctx, invoiceID); err != nil {
		return nil, err
	}

	filter := types.NewEmailLogFilter()
	filter.EntityType = types.SystemEntityTypeInvoice
	filter.EntityIDs = []string{invoiceID}
	return NewEmailNotificationService(s.ServiceParams).ListEmails(ctx, filter)
}

func (s *invoiceService) composeInvoiceEmail(ctx context.Context, e *emaillog.EmailLog, allowMissingAttachments bool) (*composedEmail, error) {
	inv, err := s.GetInvoice(ctx, e.EntityID)
	if err != nil {
		return nil, err
	}
	if inv.InvoiceStatus != types.InvoiceStatusFinalized {
		return nil, ierr.NewError("invoice is no longer finalized").
			WithHint("The invoice was voided before the email was sent").
			Mark(ierr.ErrInvalidOperation)
	}
	if err := s.WithHostedInvoiceURLs(ctx, inv); err != nil {
		return nil, err
	}

	merchant, err := invoiceMerchant(ctx, s.ServiceParams, &inv.Invoice)
	if err != nil {
		return nil, err
	}

	paidWith, err := s.invoicePaidWith(ctx, inv.ID)
	if err != nil {
		return nil, err
	}

	view := invoiceEmailView(inv, merchant, paidWith, clock.Now())
	composed := &composedEmail{metadata: map[string]string{}}

	if err := s.attachInvoiceFile(ctx, e, inv, &view, composed, allowMissingAttachments); err != nil {
		return nil, err
	}

	if composed.content, err = render.InvoiceFinalized(view); err != nil {
		return nil, err
	}
	return composed, nil
}

// attachInvoiceFile adds the invoice PDF to an email as the environment's settings say. A PDF that cannot be produced
// is a retryable error, until the email has waited long enough (allowMissing) and goes out without it.
func (s *invoiceService) attachInvoiceFile(ctx context.Context, e *emaillog.EmailLog, inv *dto.InvoiceResponse, view *render.Invoice, composed *composedEmail, allowMissing bool) error {
	cfg, err := GetSetting[types.EmailNotificationConfig](NewSettingsService(s.ServiceParams).(*settingsService), ctx, types.SettingKeyEmailNotificationConfig)
	if err != nil {
		return err
	}
	if !cfg.AttachInvoicePDF {
		composed.metadata[emailMetaPDF] = emailPDFDisabled
		return nil
	}
	if err := attachInvoicePDF(ctx, s, &inv.Invoice, view, composed); err != nil {
		if !allowMissing {
			return ierr.WithError(errAttachmentUnavailable).
				WithMessagef("invoice pdf: %v", err).
				WithHint("The invoice PDF could not be produced").
				Mark(ierr.ErrServiceUnavailable)
		}
		s.Logger.Info(ctx, "sending invoice email without its pdf", "email_log_id", e.ID, "invoice_id", inv.ID, "reason", err.Error())
		composed.metadata[emailMetaPDF] = emailPDFUnavailable
	}
	return nil
}

// attachInvoicePDF attaches Flexprice's stored PDF, or links the invoice's own PDF; a billing
// provider's expiring link and PDFs over the size cap are left out.
func attachInvoicePDF(ctx context.Context, invoiceSvc *invoiceService, inv *invoice.Invoice, view *render.Invoice, composed *composedEmail) error {
	src, err := invoiceSvc.pdfSource(ctx, inv, false)
	if err != nil {
		return err
	}
	switch {
	case lo.FromPtr(inv.InvoicePDFURL) != "":
		view.PDFURL = src.url
		composed.metadata[emailMetaPDF] = emailPDFInvoiceLink
		return nil
	case src.url != "":
		composed.metadata[emailMetaPDF] = emailPDFProviderLink
		return nil
	}

	data := src.data
	if data == nil {
		if data, err = src.store.Download(ctx, src.key); err != nil {
			return err
		}
	}
	if len(data) > maxEmailAttachmentBytes {
		composed.metadata[emailMetaPDF] = emailPDFTooLarge
		return nil
	}
	composed.attachments = []email.Attachment{{Filename: view.Number + ".pdf", Content: data}}
	composed.metadata[emailMetaPDF] = emailPDFAttached
	view.PDFAttached = true
	return nil
}

// invoicePaidWith names how the invoice was last paid, as the hosted invoice page does.
func (s *invoiceService) invoicePaidWith(ctx context.Context, invoiceID string) (string, error) {
	filter := types.NewNoLimitPaymentFilter()
	filter.DestinationType = lo.ToPtr(string(types.PaymentDestinationTypeInvoice))
	filter.DestinationID = lo.ToPtr(invoiceID)
	payments, err := NewPaymentService(s.ServiceParams).ListPayments(ctx, filter)
	if err != nil {
		return "", err
	}

	var last *dto.PaymentResponse
	for _, p := range payments.Items {
		if p.PaymentStatus == types.PaymentStatusSucceeded && p.SucceededAt != nil &&
			(last == nil || p.SucceededAt.After(*last.SucceededAt)) {
			last = p
		}
	}
	if last == nil {
		return "", nil
	}
	if last.PaymentMethodType == types.PaymentMethodTypePaymentLink && lo.FromPtr(last.PaymentGateway) != "" {
		return words(lo.FromPtr(last.PaymentGateway)), nil
	}
	return words(string(last.PaymentMethodType)), nil
}

// invoiceMerchant is who issued the invoice: its billing entity, else the tenant.
func invoiceMerchant(ctx context.Context, params ServiceParams, inv *invoice.Invoice) (*tenant.Tenant, error) {
	t, err := params.TenantRepo.GetByID(ctx, types.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	billingEntity, err := NewInvoiceService(params).GetInvoiceBillingEntity(ctx, inv)
	if err != nil {
		return nil, err
	}
	if billingEntity != nil {
		return billingEntityAsTenant(t, billingEntity), nil
	}
	return t, nil
}

func invoiceEmailSubject(inv *invoice.Invoice, merchantName string) string {
	return "Invoice " + invoiceNumber(inv) + " from " + merchantName
}

func invoiceNumber(inv *invoice.Invoice) string {
	if n := lo.FromPtr(inv.InvoiceNumber); n != "" {
		return n
	}
	return inv.ID
}

// invoiceEmailView lays the invoice out as the hosted invoice page does, in one column.
func invoiceEmailView(inv *dto.InvoiceResponse, merchant *tenant.Tenant, paidWith string, now time.Time) render.Invoice {
	money := func(d decimal.Decimal) string { return formatMoney(d, inv.Currency) }
	state := invoiceEmailState(inv, now)

	v := render.Invoice{
		Merchant:     merchant.Name,
		ContactEmail: merchant.BillingDetails.ReplyToEmail(),
		Number:       invoiceNumber(&inv.Invoice),
		State:        state,
		ViewURL:      inv.HostedInvoiceURL,
		InvoiceDate:  formatDay(lo.CoalesceOrEmpty(inv.IssueDate, inv.FinalizedAt, &inv.CreatedAt)),
		Subtotal:     money(inv.Subtotal),
		Total:        money(inv.Total),
	}
	if inv.Customer != nil && inv.Customer.Customer != nil {
		v.BilledTo = customerDisplayName(inv.Customer.Customer)
	}

	switch state {
	case render.InvoiceStatePaid:
		v.Amount = money(inv.Total)
		if inv.PaidAt != nil {
			v.When = "Paid " + formatDay(inv.PaidAt)
			if paidWith != "" {
				v.When += " with " + paidWith
			}
		}
	case render.InvoiceStateOverdue:
		v.Amount = money(inv.AmountRemaining)
		v.When = "Overdue since " + formatDay(inv.DueDate)
		v.AmountDue = v.Amount
	default:
		v.Amount = money(inv.AmountRemaining)
		if inv.DueDate != nil {
			v.When = "Due " + formatDay(inv.DueDate)
		}
		v.AmountDue = v.Amount
	}
	if state != render.InvoiceStatePaid && !inv.AmountPaid.IsZero() {
		v.AmountPaid = money(inv.AmountPaid)
	}

	if !inv.TotalDiscount.IsZero() {
		v.Adjustments = append(v.Adjustments, render.Row{Label: "Discounts", Amount: "−" + money(inv.TotalDiscount)})
	}
	if !inv.TotalPrepaidCreditsApplied.IsZero() {
		v.Adjustments = append(v.Adjustments, render.Row{Label: "Prepaid credits", Amount: "−" + money(inv.TotalPrepaidCreditsApplied)})
	}
	v.Adjustments = append(v.Adjustments, invoiceTaxRows(inv, money)...)

	v.Groups, v.ChargeCount, v.MoreCharges = invoiceChargeGroups(inv.LineItems, money)
	return v
}

// invoiceEmailState is the hosted invoice page's badge: paid once nothing is owed, overdue
// the calendar day (UTC) after the due date.
func invoiceEmailState(inv *dto.InvoiceResponse, now time.Time) render.InvoiceState {
	switch inv.PaymentStatus {
	case types.PaymentStatusSucceeded, types.PaymentStatusOverpaid, types.PaymentStatusRefunded, types.PaymentStatusPartiallyRefunded:
		return render.InvoiceStatePaid
	}
	if inv.PaymentStatus != types.PaymentStatusProcessing && !inv.AmountRemaining.IsPositive() {
		return render.InvoiceStatePaid
	}
	if inv.DueDate != nil && dayUTC(now).After(dayUTC(*inv.DueDate)) {
		return render.InvoiceStateOverdue
	}
	return render.InvoiceStateDue
}

// invoiceChargeGroups groups charged lines by plan or add-on in first-seen order (as the portal's
// toGroups), keeping the first maxInvoiceEmailLines lines; group totals count every line. Amounts are
// gross: discounts and credits are summary rows, so groups add up to the subtotal.
func invoiceChargeGroups(items []*dto.InvoiceLineItemResponse, money func(decimal.Decimal) string) ([]render.ChargeGroup, int, int) {
	type group struct {
		name  string
		total decimal.Decimal
		lines []render.ChargeLine
	}
	var groups []*group
	shown, count := 0, 0

	for _, li := range items {
		if li == nil || li.Amount.IsZero() {
			continue
		}
		count++
		name := lo.CoalesceOrEmpty(lo.FromPtr(li.DisplayName), lo.FromPtr(li.MeterDisplayName), "Charge")
		groupName := lo.FromPtr(li.PlanDisplayName)
		if groupName == "" {
			groupName = "Other charges"
			if lo.FromPtr(li.EntityType) == string(types.InvoiceLineItemEntityTypeAddon) {
				groupName = name
			}
		}
		g, ok := lo.Find(groups, func(g *group) bool { return g.name == groupName })
		if !ok {
			g = &group{name: groupName}
			groups = append(groups, g)
		}
		g.total = g.total.Add(li.Amount)
		if shown < maxInvoiceEmailLines {
			g.lines = append(g.lines, render.ChargeLine{Name: name, Detail: chargeDetail(li, money), Amount: money(li.Amount)})
			shown++
		}
	}

	out := make([]render.ChargeGroup, 0, len(groups))
	for _, g := range groups {
		out = append(out, render.ChargeGroup{Name: g.name, Total: money(g.total), Lines: g.lines})
	}
	return out, count, count - shown
}

// chargeDetail is "$100.00 each" or "$100.00 × 3" for a fixed charge and "1,800 used" for usage.
func chargeDetail(li *dto.InvoiceLineItemResponse, money func(decimal.Decimal) string) string {
	if lo.FromPtr(li.PriceType) == string(types.PRICE_TYPE_USAGE) || li.Quantity.IsZero() {
		return groupDigits(li.Quantity.String()) + " used"
	}
	unit := money(li.Amount.Div(li.Quantity))
	if li.Quantity.Equal(decimal.NewFromInt(1)) {
		return unit + " each"
	}
	return unit + " × " + groupDigits(li.Quantity.String())
}

func invoiceTaxRows(inv *dto.InvoiceResponse, money func(decimal.Decimal) string) []render.Row {
	var rows []render.Row
	for _, t := range inv.Taxes {
		if t == nil || t.TaxAmount.IsZero() {
			continue
		}
		label := "Tax"
		if t.TaxRate != nil && t.TaxRate.TaxRate != nil {
			label = lo.CoalesceOrEmpty(t.TaxRate.Name, label)
			if p := t.TaxRate.PercentageValue; p != nil {
				label += " (" + p.String() + "%)"
			}
		}
		rows = append(rows, render.Row{Label: label, Amount: money(t.TaxAmount)})
	}
	if len(rows) == 0 && !inv.TotalTax.IsZero() {
		rows = append(rows, render.Row{Label: "Tax", Amount: money(inv.TotalTax)})
	}
	return rows
}

// formatMoney is "$1,297.92": the currency's symbol, or its code and a space when it has none.
func formatMoney(amount decimal.Decimal, currency string) string {
	sign := ""
	if amount.IsNegative() {
		sign = "-"
	}
	symbol := types.GetCurrencySymbol(currency)
	if strings.EqualFold(symbol, currency) {
		symbol += " "
	}
	return sign + symbol + groupDigits(amount.Abs().StringFixed(types.GetCurrencyPrecision(currency)))
}

// groupDigits puts thousands separators in a plain decimal string: 1234567.5 → 1,234,567.5.
func groupDigits(n string) string {
	whole, frac, hasFrac := strings.Cut(n, ".")
	var b strings.Builder
	for i, r := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	if hasFrac {
		b.WriteString("." + frac)
	}
	return b.String()
}

func formatDay(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format("2 Jan 2006")
}

func dayUTC(t time.Time) time.Time {
	return t.UTC().Truncate(24 * time.Hour)
}

func customerDisplayName(c *customer.Customer) string {
	return lo.CoalesceOrEmpty(c.Name, c.ExternalID)
}

// words turns an enum such as PAYMENT_LINK or stripe into "Payment link" or "Stripe".
func words(s string) string {
	s = strings.ToLower(strings.ReplaceAll(s, "_", " "))
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
