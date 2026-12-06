package service

import (
	"context"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/domain/automation"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// Resource types Playbooks can select.
const (
	ResourceInvoice      = "invoice"
	ResourceCustomer     = "customer"
	ResourceSubscription = "subscription"
)

// automationRecord is one candidate: its ID, when it was created, and its facts.
type automationRecord struct {
	ID        string
	CreatedAt time.Time
	Facts     automation.Facts
}

// resourceAdapter selects and reloads records of one resource type for the context's tenant and environment.
type resourceAdapter interface {
	Spec() automation.ResourceSpec
	// Page returns records in creation order, offset by offset. A short page means the end.
	Page(ctx context.Context, offset, limit int, now time.Time) ([]automationRecord, error)
	// Load reloads one record's current facts; found is false when it no longer exists.
	Load(ctx context.Context, id string, now time.Time) (automation.Facts, bool, error)
}

func customerFields(prefix string) []automation.FieldSpec {
	return []automation.FieldSpec{
		{Path: prefix + "id", Label: "Customer ID", Type: automation.FieldString},
		{Path: prefix + "name", Label: "Customer name", Type: automation.FieldString},
		{Path: prefix + "email", Label: "Customer email", Type: automation.FieldString},
		{Path: prefix + "external_id", Label: "Customer external ID", Type: automation.FieldString},
		{Path: prefix + "segment", Label: "Customer segment", Type: automation.FieldString},
		{Path: prefix + "created_at", Label: "Customer created", Type: automation.FieldTime},
		{Path: prefix + "days_since_created", Label: "Days since customer was created", Type: automation.FieldNumber},
	}
}

func customerFacts(prefix string, c *customer.Customer, now time.Time, f automation.Facts) {
	if c == nil {
		return
	}
	f[prefix+"id"] = c.ID
	f[prefix+"name"] = c.Name
	f[prefix+"email"] = c.Email
	f[prefix+"external_id"] = c.ExternalID
	f[prefix+"created_at"] = c.CreatedAt
	f[prefix+"days_since_created"] = decimal.NewFromInt(int64(types.CalendarDaysBetween(c.CreatedAt, now)))
	for k, v := range c.Metadata {
		f[prefix+"metadata."+k] = v
	}
	if seg, ok := c.Metadata["segment"]; ok {
		f[prefix+"segment"] = seg
	}
}

func money(amount decimal.Decimal, currency string) automation.Money {
	return automation.Money{Amount: amount, Currency: strings.ToUpper(currency)}
}

// loadCustomers reads the customers of a page in one query.
func loadCustomers(ctx context.Context, repo customer.Repository, ids []string) (map[string]*customer.Customer, error) {
	ids = lo.Uniq(lo.Compact(ids))
	if len(ids) == 0 {
		return map[string]*customer.Customer{}, nil
	}
	filter := types.NewNoLimitCustomerFilter()
	filter.CustomerIDs = ids
	list, err := repo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	return lo.SliceToMap(list, func(c *customer.Customer) (string, *customer.Customer) { return c.ID, c }), nil
}

// ── invoices ─────────────────────────────────────────────────────────────────

type invoiceAdapter struct{ p ServiceParams }

func (a invoiceAdapter) Spec() automation.ResourceSpec {
	statuses := []string{string(types.InvoiceStatusDraft), string(types.InvoiceStatusFinalized), string(types.InvoiceStatusVoided), string(types.InvoiceStatusSkipped)}
	payments := []string{
		string(types.PaymentStatusInitiated), string(types.PaymentStatusPending), string(types.PaymentStatusProcessing),
		string(types.PaymentStatusSucceeded), string(types.PaymentStatusOverpaid), string(types.PaymentStatusFailed),
		string(types.PaymentStatusRefunded), string(types.PaymentStatusVoided),
	}
	fields := []automation.FieldSpec{
		{Path: "invoice.id", Label: "Invoice ID", Type: automation.FieldString},
		{Path: "invoice.number", Label: "Invoice number", Type: automation.FieldString},
		{Path: "invoice.status", Label: "Invoice status", Type: automation.FieldEnum, Options: statuses},
		{Path: "invoice.payment_status", Label: "Payment status", Type: automation.FieldEnum, Options: payments},
		{Path: "invoice.invoice_type", Label: "Invoice type", Type: automation.FieldEnum, Options: []string{"SUBSCRIPTION", "ONE_OFF", "CREDIT"}},
		{Path: "invoice.currency", Label: "Currency", Type: automation.FieldString},
		{Path: "invoice.total", Label: "Original total", Type: automation.FieldMoney},
		{Path: "invoice.amount_due", Label: "Amount due", Type: automation.FieldMoney},
		{Path: "invoice.amount_paid", Label: "Amount paid", Type: automation.FieldMoney},
		{Path: "invoice.amount_remaining", Label: "Remaining balance", Type: automation.FieldMoney},
		{Path: "invoice.due_date", Label: "Due date", Type: automation.FieldTime},
		{Path: "invoice.days_overdue", Label: "Days overdue", Type: automation.FieldNumber},
		{Path: "invoice.days_until_due", Label: "Days until due", Type: automation.FieldNumber},
		{Path: "invoice.created_at", Label: "Invoice created", Type: automation.FieldTime},
		{Path: "invoice.subscription_id", Label: "Subscription ID", Type: automation.FieldString},
	}
	fields = append(fields, customerFields("invoice.customer.")...)
	return automation.ResourceSpec{
		Name: ResourceInvoice, Label: "Invoice", Fields: fields,
		MetadataPrefixes: []string{"invoice.metadata.", "invoice.customer.metadata."},
		Events: []string{
			string(types.WebhookEventInvoiceUpdateFinalized),
			string(types.WebhookEventInvoicePaymentOverdue),
			string(types.WebhookEventInvoiceUpdatePayment),
		},
	}
}

func invoiceFacts(inv *invoice.Invoice, c *customer.Customer, now time.Time) automation.Facts {
	f := automation.Facts{
		"invoice.id":               inv.ID,
		"invoice.number":           lo.FromPtr(inv.InvoiceNumber),
		"invoice.status":           string(inv.InvoiceStatus),
		"invoice.payment_status":   string(inv.PaymentStatus),
		"invoice.invoice_type":     string(inv.InvoiceType),
		"invoice.currency":         strings.ToUpper(inv.Currency),
		"invoice.total":            money(inv.Total, inv.Currency),
		"invoice.amount_due":       money(inv.AmountDue, inv.Currency),
		"invoice.amount_paid":      money(inv.AmountPaid, inv.Currency),
		"invoice.amount_remaining": money(inv.AmountRemaining, inv.Currency),
		"invoice.created_at":       inv.CreatedAt,
		"invoice.subscription_id":  lo.FromPtr(inv.SubscriptionID),
	}
	if inv.DueDate != nil {
		days := types.CalendarDaysBetween(*inv.DueDate, now)
		f["invoice.due_date"] = *inv.DueDate
		f["invoice.days_overdue"] = decimal.NewFromInt(int64(days))
		f["invoice.days_until_due"] = decimal.NewFromInt(int64(-days))
	}
	for k, v := range inv.Metadata {
		f["invoice.metadata."+k] = v
	}
	customerFacts("invoice.customer.", c, now, f)
	return f
}

func (a invoiceAdapter) Page(ctx context.Context, offset, limit int, now time.Time) ([]automationRecord, error) {
	filter := types.NewInvoiceFilter()
	filter.QueryFilter.Limit = lo.ToPtr(limit)
	filter.QueryFilter.Offset = lo.ToPtr(offset)
	filter.QueryFilter.Sort = lo.ToPtr("created_at")
	filter.QueryFilter.Order = lo.ToPtr("asc")
	filter.SkipLineItems = true
	list, err := a.p.InvoiceRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	customers, err := loadCustomers(ctx, a.p.CustomerRepo, lo.Map(list, func(i *invoice.Invoice, _ int) string { return i.CustomerID }))
	if err != nil {
		return nil, err
	}
	return lo.Map(list, func(i *invoice.Invoice, _ int) automationRecord {
		return automationRecord{ID: i.ID, CreatedAt: i.CreatedAt, Facts: invoiceFacts(i, customers[i.CustomerID], now)}
	}), nil
}

func (a invoiceAdapter) Load(ctx context.Context, id string, now time.Time) (automation.Facts, bool, error) {
	inv, err := a.p.InvoiceRepo.Get(types.WithForceWriter(ctx), id)
	if ierr.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	c, err := a.p.CustomerRepo.Get(ctx, inv.CustomerID)
	if err != nil && !ierr.IsNotFound(err) {
		return nil, false, err
	}
	return invoiceFacts(inv, c, now), true, nil
}

// ── customers ────────────────────────────────────────────────────────────────

type customerAdapter struct{ p ServiceParams }

func (a customerAdapter) Spec() automation.ResourceSpec {
	return automation.ResourceSpec{
		Name: ResourceCustomer, Label: "Customer", Fields: customerFields("customer."),
		MetadataPrefixes: []string{"customer.metadata."},
		Events:           []string{string(types.WebhookEventCustomerCreated), string(types.WebhookEventCustomerUpdated)},
	}
}

func (a customerAdapter) Page(ctx context.Context, offset, limit int, now time.Time) ([]automationRecord, error) {
	filter := types.NewCustomerFilter()
	filter.QueryFilter.Limit = lo.ToPtr(limit)
	filter.QueryFilter.Offset = lo.ToPtr(offset)
	filter.QueryFilter.Sort = lo.ToPtr("created_at")
	filter.QueryFilter.Order = lo.ToPtr("asc")
	list, err := a.p.CustomerRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	return lo.Map(list, func(c *customer.Customer, _ int) automationRecord {
		f := automation.Facts{}
		customerFacts("customer.", c, now, f)
		return automationRecord{ID: c.ID, CreatedAt: c.CreatedAt, Facts: f}
	}), nil
}

func (a customerAdapter) Load(ctx context.Context, id string, now time.Time) (automation.Facts, bool, error) {
	c, err := a.p.CustomerRepo.Get(types.WithForceWriter(ctx), id)
	if ierr.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	f := automation.Facts{}
	customerFacts("customer.", c, now, f)
	return f, true, nil
}

// ── subscriptions ────────────────────────────────────────────────────────────

type subscriptionAdapter struct{ p ServiceParams }

func (a subscriptionAdapter) Spec() automation.ResourceSpec {
	statuses := []string{
		string(types.SubscriptionStatusActive), string(types.SubscriptionStatusPaused), string(types.SubscriptionStatusCancelled),
		string(types.SubscriptionStatusIncomplete), string(types.SubscriptionStatusTrialing), string(types.SubscriptionStatusDraft),
	}
	fields := []automation.FieldSpec{
		{Path: "subscription.id", Label: "Subscription ID", Type: automation.FieldString},
		{Path: "subscription.status", Label: "Subscription status", Type: automation.FieldEnum, Options: statuses},
		{Path: "subscription.currency", Label: "Currency", Type: automation.FieldString},
		{Path: "subscription.plan_id", Label: "Plan ID", Type: automation.FieldString},
		{Path: "subscription.start_date", Label: "Start date", Type: automation.FieldTime},
		{Path: "subscription.current_period_end", Label: "Current period end", Type: automation.FieldTime},
		{Path: "subscription.days_until_period_end", Label: "Days until period end", Type: automation.FieldNumber},
		{Path: "subscription.cancel_at_period_end", Label: "Cancels at period end", Type: automation.FieldBool},
	}
	fields = append(fields, customerFields("subscription.customer.")...)
	return automation.ResourceSpec{
		Name: ResourceSubscription, Label: "Subscription", Fields: fields,
		MetadataPrefixes: []string{"subscription.metadata.", "subscription.customer.metadata."},
		Events:           []string{string(types.WebhookEventSubscriptionCreated), string(types.WebhookEventSubscriptionUpdated)},
	}
}

func subscriptionFacts(s *subscription.Subscription, c *customer.Customer, now time.Time) automation.Facts {
	f := automation.Facts{
		"subscription.id":                    s.ID,
		"subscription.status":                string(s.SubscriptionStatus),
		"subscription.currency":              strings.ToUpper(s.Currency),
		"subscription.plan_id":               s.PlanID,
		"subscription.start_date":            s.StartDate,
		"subscription.current_period_end":    s.CurrentPeriodEnd,
		"subscription.days_until_period_end": decimal.NewFromInt(int64(types.CalendarDaysBetween(now, s.CurrentPeriodEnd))),
		"subscription.cancel_at_period_end":  s.CancelAtPeriodEnd,
	}
	for k, v := range s.Metadata {
		f["subscription.metadata."+k] = v
	}
	customerFacts("subscription.customer.", c, now, f)
	return f
}

func (a subscriptionAdapter) Page(ctx context.Context, offset, limit int, now time.Time) ([]automationRecord, error) {
	filter := types.NewSubscriptionFilter()
	filter.QueryFilter.Limit = lo.ToPtr(limit)
	filter.QueryFilter.Offset = lo.ToPtr(offset)
	filter.QueryFilter.Sort = lo.ToPtr("created_at")
	filter.QueryFilter.Order = lo.ToPtr("asc")
	list, err := a.p.SubRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	customers, err := loadCustomers(ctx, a.p.CustomerRepo, lo.Map(list, func(s *subscription.Subscription, _ int) string { return s.CustomerID }))
	if err != nil {
		return nil, err
	}
	return lo.Map(list, func(s *subscription.Subscription, _ int) automationRecord {
		return automationRecord{ID: s.ID, CreatedAt: s.CreatedAt, Facts: subscriptionFacts(s, customers[s.CustomerID], now)}
	}), nil
}

func (a subscriptionAdapter) Load(ctx context.Context, id string, now time.Time) (automation.Facts, bool, error) {
	s, err := a.p.SubRepo.Get(types.WithForceWriter(ctx), id)
	if ierr.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	c, err := a.p.CustomerRepo.Get(ctx, s.CustomerID)
	if err != nil && !ierr.IsNotFound(err) {
		return nil, false, err
	}
	return subscriptionFacts(s, c, now), true, nil
}

func automationAdapters(p ServiceParams) map[string]resourceAdapter {
	return map[string]resourceAdapter{
		ResourceInvoice:      invoiceAdapter{p},
		ResourceCustomer:     customerAdapter{p},
		ResourceSubscription: subscriptionAdapter{p},
	}
}
