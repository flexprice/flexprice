package collections

import (
	"context"
	"strings"
	"time"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	collectionsdomain "github.com/flexprice/flexprice/internal/domain/collections"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/playbook"
	"github.com/flexprice/flexprice/internal/types"
)

const (
	// previewInvoiceLimit is how many open overdue invoices, largest balance first, the preview matches.
	previewInvoiceLimit = 200
	// previewDays is how far ahead a preview timeline runs.
	previewDays = 365
	// previewDraftID stands in for a new Playbook in the preview's match order.
	previewDraftID = "draft"
)

// PreviewPlaybook shows what a draft config would do without saving anything: which open overdue invoices it would
// take, with the draft in its place in the match order, and the run it would play for each sample scenario.
func (s *playbookService) PreviewPlaybook(ctx context.Context, req dto.PreviewPlaybookRequest) (*dto.PreviewPlaybookResponse, error) {
	if err := requireCollectionsEnabled(ctx, s.ServiceParams); err != nil {
		return nil, err
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	cfg, _, err := parsePlaybookConfig(req.Config)
	if err != nil {
		return nil, err
	}

	candidates, draftID, err := s.previewCandidates(ctx, req.PlaybookID, cfg)
	if err != nil {
		return nil, err
	}
	matched, sample, err := s.previewMatches(ctx, candidates, draftID)
	if err != nil {
		return nil, err
	}

	start := types.UTCDay(clock.Now())
	sample.row.DueDate = &start
	mailer, err := s.newPreviewMailer(ctx, sample)
	if err != nil {
		return nil, err
	}

	timelines := make([]dto.PreviewTimeline, 0, len(req.Scenarios()))
	for _, sc := range req.Scenarios() {
		simulated := playbook.Simulate(cfg, playbook.NewState(start, time.UTC.String()), playbook.ScenarioScript(cfg, sc), start.AddDate(0, 0, previewDays))
		entries, err := mailer.entries(cfg, simulated)
		if err != nil {
			return nil, err
		}
		timelines = append(timelines, dto.PreviewTimeline{
			Scenario: sc,
			Entries:  entries,
		})
	}
	return &dto.PreviewPlaybookResponse{
		MatchedInvoices: matched,
		SampleInvoice:   sample.response(),
		Timelines:       timelines,
	}, nil
}

// previewSample is the invoice and customer the preview writes its emails for.
type previewSample struct {
	row      collectionsdomain.InvoiceWithReminder
	customer *customer.Customer
}

// builtInPreviewSample stands in when no open overdue invoice matches, so a new Playbook still shows its emails.
func builtInPreviewSample() previewSample {
	amount := decimal.NewFromInt(12500)
	return previewSample{
		row: collectionsdomain.InvoiceWithReminder{
			InvoiceNumber:   "INV-0042",
			Currency:        "usd",
			AmountTotal:     amount,
			AmountRemaining: amount,
		},
		customer: &customer.Customer{
			Name:  "Acme Analytics",
			Email: "billing@acme.example",
		},
	}
}

func newPreviewSample(inv *invoice.Invoice, c *customer.Customer) previewSample {
	return previewSample{
		row: collectionsdomain.InvoiceWithReminder{
			InvoiceID:       inv.ID,
			InvoiceNumber:   lo.CoalesceOrEmpty(lo.FromPtr(inv.InvoiceNumber), inv.ID),
			CustomerID:      inv.CustomerID,
			Currency:        inv.Currency,
			AmountTotal:     inv.Total,
			AmountRemaining: inv.AmountRemaining,
		},
		customer: c,
	}
}

func (p previewSample) response() dto.PreviewSampleInvoice {
	return dto.PreviewSampleInvoice{
		InvoiceID:     p.row.InvoiceID,
		InvoiceNumber: p.row.InvoiceNumber,
		CustomerName:  p.customer.Name,
		CustomerEmail: p.customer.Email,
		AmountDue:     p.row.AmountRemaining,
		Currency:      p.row.Currency,
		DueDate:       lo.FromPtr(p.row.DueDate),
	}
}

// previewMailer writes the email of each simulated step for the sample invoice, with the renderer live steps use.
type previewMailer struct {
	reminders   *reminderService
	tenant      string
	sample      previewSample
	attachments []string
}

func (s *playbookService) newPreviewMailer(ctx context.Context, sample previewSample) (*previewMailer, error) {
	emailCfg, err := service.GetSetting[settings.EmailNotificationConfig](ctx, service.NewSettingsService(s.ServiceParams), types.SettingKeyEmailNotificationConfig)
	if err != nil {
		return nil, err
	}
	attachments := []string{}
	if emailCfg.AttachInvoicePDF {
		attachments = append(attachments, sample.row.InvoiceNumber+".pdf")
	}

	reminders := &reminderService{ServiceParams: s.ServiceParams}
	return &previewMailer{
		reminders:   reminders,
		tenant:      reminders.tenantName(ctx),
		sample:      sample,
		attachments: attachments,
	}, nil
}

// entries adds to each email entry the email its step would send on the entry's date.
func (m *previewMailer) entries(cfg playbook.Config, simulated []playbook.TimelineEntry) ([]dto.PreviewEntry, error) {
	stepsByID := lo.KeyBy(cfg.Steps, func(step playbook.Step) string { return step.StepID })

	out := make([]dto.PreviewEntry, 0, len(simulated))
	for _, entry := range simulated {
		step, isStep := stepsByID[entry.StepID]
		if entry.Kind != playbook.EntryKindEmail || !isStep {
			out = append(out, dto.PreviewEntry{TimelineEntry: entry})
			continue
		}

		email, err := m.email(step, entry)
		if err != nil {
			return nil, err
		}
		out = append(out, dto.PreviewEntry{
			TimelineEntry: entry,
			Email:         email,
		})
	}
	return out, nil
}

func (m *previewMailer) email(step playbook.Step, entry playbook.TimelineEntry) (*dto.PreviewEmail, error) {
	rc := reminderCtx{
		now:    entry.At,
		tenant: m.tenant,
	}
	mail, err := m.reminders.renderStep(m.sample.row, m.sample.customer, rc, step.Tone, entry.MissedPromiseDate)
	if err != nil {
		return nil, err
	}

	recipients := m.sample.customer.EmailRecipients(types.EmailTypeInvoicePaymentReminder)
	return &dto.PreviewEmail{
		ToName:      m.sample.customer.Name,
		ToEmail:     strings.Join(recipients, ", "),
		Subject:     mail.subject,
		Body:        mail.body,
		Attachments: m.attachments,
		Delivery:    lo.Ternary(entry.NeedsApproval, types.PlaybookApprovalModeAsk, types.PlaybookApprovalModeAuto),
	}, nil
}

// previewCandidates is the enabled Playbooks in match order with the draft spliced in: in place of the Playbook
// being edited, or just above the catch-all for a new one. It reads only, so a catch-all not seeded yet is left out;
// it would come after the draft either way.
func (s *playbookService) previewCandidates(ctx context.Context, editing string, cfg playbook.Config) ([]playbook.Candidate, string, error) {
	defs, err := s.listPlaybookDefinitions(ctx)
	if err != nil {
		return nil, "", err
	}
	stored, err := s.readPlaybooks(ctx, defs)
	if err != nil {
		return nil, "", err
	}

	draftID := lo.Ternary(editing != "", editing, previewDraftID)
	draft := playbook.Candidate{
		PlaybookID: draftID,
		Config:     cfg,
	}
	if editing != "" && !lo.ContainsBy(stored, func(p storedPlaybook) bool { return p.def.ID == editing }) {
		return nil, "", playbookNotFound(editing)
	}

	out := make([]playbook.Candidate, 0, len(stored)+1)
	placed := false
	for _, p := range stored {
		switch {
		case p.def.ID == editing:
			out, placed = append(out, draft), true
			continue
		case p.def.IsDefault && !placed:
			out, placed = append(out, draft), true
		}
		if p.def.Enabled {
			out = append(out, playbook.Candidate{
				PlaybookID: p.def.ID,
				VersionID:  p.version.ID,
				IsDefault:  p.def.IsDefault,
				Config:     p.config,
			})
		}
	}
	if !placed {
		out = append(out, draft)
	}
	return out, draftID, nil
}

// previewMatches is the open overdue invoices, largest balance first, whose first matching Playbook is the draft, and
// the sample the preview writes its emails for: the first of them, else the built-in one.
func (s *playbookService) previewMatches(ctx context.Context, candidates []playbook.Candidate, draftID string) ([]dto.PreviewMatchedInvoice, previewSample, error) {
	sample := builtInPreviewSample()
	invoices, customers, methods, err := s.previewInvoices(ctx)
	if err != nil {
		return nil, sample, err
	}

	matched := []dto.PreviewMatchedInvoice{}
	for _, inv := range invoices {
		c := customers[inv.CustomerID]
		if c == nil {
			continue
		}
		hit, ok, err := playbook.MatchPlaybook(candidates, playbookSubject(inv, c, methods[lo.FromPtr(inv.SubscriptionID)]))
		if err != nil {
			return nil, sample, err
		}
		if !ok || hit.PlaybookID != draftID {
			continue
		}
		if len(matched) == 0 {
			sample = newPreviewSample(inv, c)
		}
		matched = append(matched, dto.PreviewMatchedInvoice{
			InvoiceID:     inv.ID,
			InvoiceNumber: lo.FromPtr(inv.InvoiceNumber),
			CustomerName:  c.Name,
			AmountDue:     inv.AmountDue,
			Currency:      inv.Currency,
		})
	}
	return matched, sample, nil
}

// previewInvoices reads the open overdue invoices the preview matches, their customers, and the collection method
// of each invoice's subscription.
func (s *playbookService) previewInvoices(ctx context.Context) ([]*invoice.Invoice, map[string]*customer.Customer, map[string]string, error) {
	rows, _, err := s.CollectionsRepo.ListInvoicesWithReminders(ctx,
		collectionsdomain.Query{AsOf: clock.Now()}, collectionsdomain.InvoiceFilter{Column: types.CollectionsColumnOverdue}, 0, previewInvoiceLimit)
	if err != nil || len(rows) == 0 {
		return nil, nil, nil, err
	}

	filter := types.NewNoLimitInvoiceFilter()
	filter.InvoiceIDs = lo.Map(rows, func(r collectionsdomain.InvoiceWithReminder, _ int) string { return r.InvoiceID })
	list, err := s.InvoiceRepo.List(ctx, filter)
	if err != nil {
		return nil, nil, nil, err
	}
	byID := lo.KeyBy(list, func(inv *invoice.Invoice) string { return inv.ID })
	invoices := make([]*invoice.Invoice, 0, len(rows))
	for _, r := range rows {
		if inv, ok := byID[r.InvoiceID]; ok {
			invoices = append(invoices, inv)
		}
	}

	customers, err := lookupCustomers(ctx, s.CustomerRepo, customerIDs(rows))
	if err != nil {
		return nil, nil, nil, err
	}
	methods, err := s.collectionMethods(ctx, invoices)
	if err != nil {
		return nil, nil, nil, err
	}
	return invoices, customers, methods, nil
}

// collectionMethods maps each invoice's subscription to its collection method.
func (s *playbookService) collectionMethods(ctx context.Context, invoices []*invoice.Invoice) (map[string]string, error) {
	ids := lo.Uniq(lo.FilterMap(invoices, func(inv *invoice.Invoice, _ int) (string, bool) {
		return lo.FromPtr(inv.SubscriptionID), inv.SubscriptionID != nil
	}))
	methods := map[string]string{}
	if len(ids) == 0 {
		return methods, nil
	}
	filter := types.NewNoLimitSubscriptionFilter()
	filter.SubscriptionIDs = ids
	subs, err := s.SubRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	for _, sub := range subs {
		methods[sub.ID] = string(sub.CollectionMethod)
	}
	return methods, nil
}
