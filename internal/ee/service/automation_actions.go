package service

import (
	"context"
	"encoding/json"
	"net/mail"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/automation"
	"github.com/flexprice/flexprice/internal/domain/emaillog"
	ierr "github.com/flexprice/flexprice/internal/errors"
	workflowModels "github.com/flexprice/flexprice/internal/temporal/models"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// Action names.
const (
	ActionSendInvoiceReminder = "send_invoice_reminder"
	ActionSendEmail           = "send_email"
	ActionNotifyTeam          = "notify_team"
	ActionCreateWallet        = "create_wallet"
	ActionCreateSubscription  = "create_subscription"
	ActionUpdateMetadata      = "update_metadata"
)

// Effect outcomes recorded on step results.
const (
	OutcomeQueued  = "queued"
	OutcomeCreated = "created"
	OutcomeUpdated = "updated"
)

// actionRun is everything an executor needs for one step on one record.
type actionRun struct {
	Step      *automation.Step
	Resource  string
	TargetID  string
	Facts     automation.Facts
	Outputs   map[string]map[string]any
	ResultID  string
	EffectKey string
	// ApprovedAt is when the effect was allowed: the review decision, or the first attempt. It is stable
	// across retries so owning services can deduplicate on it.
	ApprovedAt time.Time
}

func (r actionRun) input(name string) string {
	s := automation.InputString(r.Step.Inputs, name)
	if s == "" {
		return ""
	}
	return automation.Render(s, r.Facts, r.Outputs)
}

func (r actionRun) number(name string) (decimal.Decimal, bool) {
	raw, ok := r.Step.Inputs[name]
	if !ok {
		return decimal.Zero, false
	}
	var d decimal.Decimal
	if err := json.Unmarshal(raw, &d); err != nil {
		return decimal.Zero, false
	}
	return d, true
}

// actionEffect is what an executor did.
type actionEffect struct {
	Outcome string
	Ref     map[string]interface{}
	Output  map[string]any
	// SkipReason means the record no longer qualifies; nothing happened.
	SkipReason string
}

type actionExecutor interface {
	Spec() automation.ActionSpec
	// Unavailable explains why the action cannot run in this deployment, or returns "".
	Unavailable(ctx context.Context) string
	Execute(ctx context.Context, run actionRun) (actionEffect, error)
}

// prechecker is an action that can tell from the record alone that it no longer applies, so the record is
// skipped before anyone is asked to review it.
type prechecker interface {
	Precheck(f automation.Facts) (skipReason string)
}

func emailInputs() []automation.InputSpec {
	return []automation.InputSpec{
		{Name: "subject", Label: "Subject", Type: automation.FieldString, Required: true, Template: true},
		{Name: "body", Label: "Message", Type: automation.FieldString, Required: true, Template: true},
	}
}

func emailUnavailable(ctx context.Context, p ServiceParams) string {
	if !p.Config.Email.IsProviderConfigured() {
		return "Emails are not available in this deployment."
	}
	cfg, err := GetSetting[types.EmailNotificationConfig](NewSettingsService(p).(*settingsService), ctx, types.SettingKeyEmailNotificationConfig)
	if err == nil && !cfg.Enabled {
		return "Emails are turned off for this environment. Turn them on in Settings."
	}
	return ""
}

// ── send_invoice_reminder ────────────────────────────────────────────────────

type sendInvoiceReminder struct{ p ServiceParams }

func (a sendInvoiceReminder) Spec() automation.ActionSpec {
	return automation.ActionSpec{
		Name: ActionSendInvoiceReminder, Label: "Send payment reminder",
		Description:    "Emails the invoice's billing contact a payment reminder with a link to the invoice. It is not sent if the invoice is paid by then.",
		Resources:      []string{ResourceInvoice},
		SupportsReview: true,
		Inputs:         emailInputs(),
	}
}

func (a sendInvoiceReminder) Unavailable(ctx context.Context) string {
	return emailUnavailable(ctx, a.p)
}

func invoiceOwed(f automation.Facts) bool {
	remaining, _ := f["invoice.amount_remaining"].(automation.Money)
	return f["invoice.status"] == string(types.InvoiceStatusFinalized) &&
		f["invoice.payment_status"] != string(types.PaymentStatusSucceeded) &&
		remaining.Amount.IsPositive()
}

func (a sendInvoiceReminder) Precheck(f automation.Facts) string {
	if !invoiceOwed(f) {
		return "settled"
	}
	return ""
}

func (a sendInvoiceReminder) Execute(ctx context.Context, run actionRun) (actionEffect, error) {
	if reason := a.Precheck(run.Facts); reason != "" {
		return actionEffect{SkipReason: reason}, nil
	}
	customerID := customerIDOf(run.Resource, run.Facts)
	return emailCustomer(ctx, a.p, customerID, types.EmailTypeInvoicePaymentReminder, func(to []string) (*emaillog.EmailLog, error) {
		return NewEmailNotificationService(a.p).QueueReminderEmail(ctx, ReminderEmail{
			InvoiceID:  run.TargetID,
			CustomerID: customerID,
			ReminderID: run.ResultID,
			Recipients: to,
			Subject:    run.input("subject"),
			Body:       run.input("body"),
			ApprovedAt: run.ApprovedAt,
		})
	})
}

// emailCustomer queues an email to the customer's contacts for emailType and records it as the effect.
func emailCustomer(ctx context.Context, p ServiceParams, customerID string, emailType types.EmailType, queue func(to []string) (*emaillog.EmailLog, error)) (actionEffect, error) {
	c, err := p.CustomerRepo.Get(ctx, customerID)
	if err != nil {
		return actionEffect{}, err
	}
	to := c.EmailRecipients(emailType)
	if len(to) == 0 {
		return actionEffect{}, ierr.NewError("customer has no email address").
			WithHint("The customer has no email address.").
			Mark(ierr.ErrValidation)
	}
	return queuedEffect(queue(to))
}

// queuedEffect records a queued email as a step's effect; a nil email means the tenant cannot send one.
func queuedEffect(e *emaillog.EmailLog, err error) (actionEffect, error) {
	if err != nil {
		return actionEffect{}, err
	}
	if e == nil {
		return actionEffect{}, ierr.NewError("email not queued").
			WithHint("The tenant has no reply-to email, so the message could not be sent.").
			Mark(ierr.ErrInvalidOperation)
	}
	return actionEffect{
		Outcome: OutcomeQueued,
		Ref:     map[string]interface{}{"type": "email", "email_log_id": e.ID, "to": e.ToAddresses},
		Output:  map[string]any{"email_log_id": e.ID},
	}, nil
}

// ── send_email ───────────────────────────────────────────────────────────────

type sendEmail struct{ p ServiceParams }

func (a sendEmail) Spec() automation.ActionSpec {
	return automation.ActionSpec{
		Name: ActionSendEmail, Label: "Email the customer",
		Description:    "Emails the record's customer. Sent at most once a day per record.",
		Resources:      []string{ResourceInvoice, ResourceCustomer, ResourceSubscription},
		SupportsReview: true, Repeating: true,
		Inputs: emailInputs(),
	}
}

func (a sendEmail) Unavailable(ctx context.Context) string { return emailUnavailable(ctx, a.p) }

func customerIDOf(resource string, f automation.Facts) string {
	id, _ := f[resource+".customer.id"].(string)
	if resource == ResourceCustomer {
		id, _ = f["customer.id"].(string)
	}
	return id
}

func entityTypeOf(resource string) types.SystemEntityType {
	switch resource {
	case ResourceInvoice:
		return types.SystemEntityTypeInvoice
	case ResourceSubscription:
		return types.SystemEntityTypeSubscription
	}
	return types.SystemEntityTypeCustomer
}

func (a sendEmail) Execute(ctx context.Context, run actionRun) (actionEffect, error) {
	customerID := customerIDOf(run.Resource, run.Facts)
	emailType := types.EmailTypeInvoice
	if run.Resource == ResourceInvoice {
		emailType = types.EmailTypeInvoicePaymentReminder
	}
	return emailCustomer(ctx, a.p, customerID, emailType, func(to []string) (*emaillog.EmailLog, error) {
		return queuePlaybookEmail(ctx, a.p, run, customerID, to)
	})
}

func queuePlaybookEmail(ctx context.Context, p ServiceParams, run actionRun, customerID string, to []string) (*emaillog.EmailLog, error) {
	return NewEmailNotificationService(p).QueuePlaybookEmail(ctx, PlaybookEmail{
		EntityType: entityTypeOf(run.Resource),
		EntityID:   run.TargetID,
		CustomerID: customerID,
		Recipients: to,
		Subject:    run.input("subject"),
		Body:       run.input("body"),
		Key:        "playbook:" + run.EffectKey,
		ResultID:   run.ResultID,
	})
}

// ── notify_team ──────────────────────────────────────────────────────────────

type notifyTeam struct{ p ServiceParams }

func (a notifyTeam) Spec() automation.ActionSpec {
	return automation.ActionSpec{
		Name: ActionNotifyTeam, Label: "Notify a teammate",
		Description: "Emails a person on your team, for example to escalate a case. Sent at most once a day per record.",
		Resources:   []string{ResourceInvoice, ResourceCustomer, ResourceSubscription},
		Repeating:   true,
		Inputs: append([]automation.InputSpec{
			{Name: "to", Label: "Email address", Type: automation.FieldString, Required: true},
		}, emailInputs()...),
	}
}

func (a notifyTeam) Unavailable(ctx context.Context) string { return emailUnavailable(ctx, a.p) }

func (a notifyTeam) Execute(ctx context.Context, run actionRun) (actionEffect, error) {
	to := strings.TrimSpace(run.input("to"))
	if _, err := mail.ParseAddress(to); err != nil {
		return actionEffect{}, ierr.NewError("invalid email address").
			WithHintf("%q is not an email address.", to).
			Mark(ierr.ErrValidation)
	}
	return queuedEffect(queuePlaybookEmail(ctx, a.p, run, customerIDOf(run.Resource, run.Facts), []string{to}))
}

// ── create_wallet ────────────────────────────────────────────────────────────

type createWallet struct{ p ServiceParams }

func (a createWallet) Spec() automation.ActionSpec {
	return automation.ActionSpec{
		Name: ActionCreateWallet, Label: "Create a wallet",
		Description: "Creates a prepaid wallet for the customer, optionally with free credits. Happens once per customer.",
		Resources:   []string{ResourceCustomer},
		Inputs: []automation.InputSpec{
			{Name: "currency", Label: "Currency", Type: automation.FieldString, Required: true},
			{Name: "initial_credits", Label: "Free credits", Type: automation.FieldNumber},
		},
	}
}

func (a createWallet) Unavailable(context.Context) string { return "" }

func (a createWallet) Execute(ctx context.Context, run actionRun) (actionEffect, error) {
	credits, _ := run.number("initial_credits")
	cfg := &workflowModels.CreateWalletActionConfig{
		Action:               workflowModels.WorkflowActionCreateWallet,
		Currency:             strings.ToLower(run.input("currency")),
		ConversionRate:       decimal.NewFromInt(1),
		InitialCreditsToLoad: credits,
	}
	if err := cfg.Validate(); err != nil {
		return actionEffect{}, err
	}
	req, err := cfg.ToDTO(&workflowModels.WorkflowActionParams{CustomerID: run.TargetID, Currency: cfg.Currency})
	if err != nil {
		return actionEffect{}, err
	}
	walletReq, ok := req.(*dto.CreateWalletRequest)
	if !ok {
		return actionEffect{}, ierr.NewError("unexpected wallet request").Mark(ierr.ErrInternal)
	}
	w, err := NewWalletService(a.p).CreateWallet(ctx, walletReq)
	if err != nil {
		return actionEffect{}, err
	}
	return actionEffect{
		Outcome: OutcomeCreated,
		Ref:     map[string]interface{}{"type": "wallet", "wallet_id": w.ID},
		Output:  map[string]any{"wallet_id": w.ID},
	}, nil
}

// ── create_subscription ──────────────────────────────────────────────────────

type createSubscription struct{ p ServiceParams }

func (a createSubscription) Spec() automation.ActionSpec {
	return automation.ActionSpec{
		Name: ActionCreateSubscription, Label: "Subscribe to a plan",
		Description: "Subscribes the customer to a plan, billed monthly from today. Happens once per customer.",
		Resources:   []string{ResourceCustomer},
		Inputs: []automation.InputSpec{
			{Name: "plan_id", Label: "Plan ID", Type: automation.FieldString, Required: true},
			{Name: "currency", Label: "Currency", Type: automation.FieldString, Required: true},
		},
	}
}

func (a createSubscription) Unavailable(context.Context) string { return "" }

func (a createSubscription) Execute(ctx context.Context, run actionRun) (actionEffect, error) {
	cfg := &workflowModels.CreateSubscriptionActionConfig{
		Action: workflowModels.WorkflowActionCreateSubscription,
		PlanID: run.input("plan_id"),
	}
	if err := cfg.Validate(); err != nil {
		return actionEffect{}, err
	}
	approved := run.ApprovedAt
	req, err := cfg.ToDTO(&workflowModels.WorkflowActionParams{
		CustomerID: run.TargetID, Currency: strings.ToLower(run.input("currency")), EventTimestamp: &approved,
	})
	if err != nil {
		return actionEffect{}, err
	}
	subReq, ok := req.(*dto.CreateSubscriptionRequest)
	if !ok {
		return actionEffect{}, ierr.NewError("unexpected subscription request").Mark(ierr.ErrInternal)
	}
	sub, err := NewSubscriptionService(a.p).CreateSubscription(ctx, *subReq)
	if err != nil {
		return actionEffect{}, err
	}
	return actionEffect{
		Outcome: OutcomeCreated,
		Ref:     map[string]interface{}{"type": "subscription", "subscription_id": sub.ID},
		Output:  map[string]any{"subscription_id": sub.ID},
	}, nil
}

// ── update_metadata ──────────────────────────────────────────────────────────

type updateMetadata struct{ p ServiceParams }

func (a updateMetadata) Spec() automation.ActionSpec {
	return automation.ActionSpec{
		Name: ActionUpdateMetadata, Label: "Tag the customer",
		Description: "Sets a metadata key on the customer, for example to mark a segment. Other keys are kept.",
		Resources:   []string{ResourceInvoice, ResourceCustomer, ResourceSubscription},
		Repeating:   true,
		Inputs: []automation.InputSpec{
			{Name: "key", Label: "Key", Type: automation.FieldString, Required: true},
			{Name: "value", Label: "Value", Type: automation.FieldString, Required: true, Template: true},
		},
	}
}

func (a updateMetadata) Unavailable(context.Context) string { return "" }

func (a updateMetadata) Execute(ctx context.Context, run actionRun) (actionEffect, error) {
	customerID := customerIDOf(run.Resource, run.Facts)
	c, err := a.p.CustomerRepo.Get(ctx, customerID)
	if err != nil {
		return actionEffect{}, err
	}
	key, value := strings.TrimSpace(run.input("key")), run.input("value")
	if key == "" {
		return actionEffect{}, ierr.NewError("metadata key is required").Mark(ierr.ErrValidation)
	}
	md := lo.Assign(map[string]string{}, c.Metadata, map[string]string{key: value})
	if _, err := NewCustomerService(a.p).UpdateCustomer(ctx, customerID, dto.UpdateCustomerRequest{Metadata: md}); err != nil {
		return actionEffect{}, err
	}
	return actionEffect{
		Outcome: OutcomeUpdated,
		Ref:     map[string]interface{}{"type": "customer", "customer_id": customerID, "key": key, "value": value},
		Output:  map[string]any{"key": key, "value": value},
	}, nil
}

func automationActions(p ServiceParams) map[string]actionExecutor {
	list := []actionExecutor{
		sendInvoiceReminder{p}, sendEmail{p}, notifyTeam{p}, createWallet{p}, createSubscription{p}, updateMetadata{p},
	}
	return lo.SliceToMap(list, func(a actionExecutor) (string, actionExecutor) { return a.Spec().Name, a })
}

// automationCatalog adapts the registered resources and actions to the DSL's Catalog, checking availability
// for the context's environment.
type automationCatalog struct {
	ctx       context.Context
	resources map[string]resourceAdapter
	actions   map[string]actionExecutor
}

func (c automationCatalog) Resource(name string) (automation.ResourceSpec, bool) {
	r, ok := c.resources[name]
	if !ok {
		return automation.ResourceSpec{}, false
	}
	return r.Spec(), true
}

func (c automationCatalog) Action(name string) (automation.ActionSpec, bool) {
	a, ok := c.actions[name]
	if !ok {
		return automation.ActionSpec{}, false
	}
	return a.Spec(), true
}

func (c automationCatalog) ActionAvailable(name string) string {
	a, ok := c.actions[name]
	if !ok {
		return "This action is not available."
	}
	return a.Unavailable(c.ctx)
}
