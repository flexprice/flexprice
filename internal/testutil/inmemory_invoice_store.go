package testutil

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/domain/invoice"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// InMemoryInvoiceStore implements invoice.Repository
type InMemoryInvoiceStore struct {
	*InMemoryStore[*invoice.Invoice]
	lineItemStore *InMemoryInvoiceLineItemStore

	// accessLog records the order of Get / GetForUpdate calls per invoice so
	// tests can assert lock-before-read ordering.
	accessMu  sync.Mutex
	accessLog map[string][]string

	// BeforeGetForUpdate, when set, runs immediately before a row lock is taken.
	// It lets a test land a concurrent commit inside the read-then-lock window
	// that real callers race against.
	BeforeGetForUpdate func(id string)
}

// NewInMemoryInvoiceStore creates a new in-memory invoice store
func NewInMemoryInvoiceStore() *InMemoryInvoiceStore {
	return &InMemoryInvoiceStore{
		InMemoryStore: NewInMemoryStore[*invoice.Invoice](),
		accessLog:     make(map[string][]string),
	}
}

// SetLineItemStore wires the line item store for cross-store operations
func (s *InMemoryInvoiceStore) SetLineItemStore(lineItemStore *InMemoryInvoiceLineItemStore) {
	s.lineItemStore = lineItemStore
}

// Helper to copy invoice
// clonePtr returns a pointer to a copy of *p, or nil, so stored records are not aliased.
func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func copyInvoice(inv *invoice.Invoice) *invoice.Invoice {
	if inv == nil {
		return nil
	}

	// Deep copy line items
	lineItems := make([]*invoice.InvoiceLineItem, 0, len(inv.LineItems))
	for _, item := range inv.LineItems {
		if item == nil {
			continue
		}
		lineItems = append(lineItems, &invoice.InvoiceLineItem{
			ID:                          item.ID,
			InvoiceID:                   item.InvoiceID,
			CustomerID:                  item.CustomerID,
			SubscriptionID:              item.SubscriptionID,
			EntityID:                    item.EntityID,
			EntityType:                  item.EntityType,
			PlanDisplayName:             item.PlanDisplayName,
			PriceID:                     item.PriceID,
			PriceType:                   item.PriceType,
			MeterID:                     item.MeterID,
			MeterDisplayName:            item.MeterDisplayName,
			PriceUnitID:                 item.PriceUnitID,
			PriceUnit:                   item.PriceUnit,
			PriceUnitAmount:             item.PriceUnitAmount,
			DisplayName:                 item.DisplayName,
			Amount:                      item.Amount,
			Quantity:                    item.Quantity,
			Currency:                    item.Currency,
			PeriodStart:                 item.PeriodStart,
			PeriodEnd:                   item.PeriodEnd,
			Metadata:                    item.Metadata,
			CommitmentInfo:              item.CommitmentInfo,
			CustomCurrency:              item.CustomCurrency,
			FxConversion:                clonePtr(item.FxConversion),
			PrepaidCreditsApplied:       item.PrepaidCreditsApplied,
			LineItemDiscount:            item.LineItemDiscount,
			InvoiceLevelDiscount:        item.InvoiceLevelDiscount,
			AdjustedEntitlementQuantity: item.AdjustedEntitlementQuantity,
			SubscriptionLineItemID:      item.SubscriptionLineItemID,
			CommitmentID:                item.CommitmentID,
			BillingInstalmentID:         item.BillingInstalmentID,
			ProductID:                   item.ProductID,
			ParentLineItemID:            item.ParentLineItemID,
			EnvironmentID:               item.EnvironmentID,
			BaseModel:                   item.BaseModel,
		})
	}

	return &invoice.Invoice{
		ID:                         inv.ID,
		CustomerID:                 inv.CustomerID,
		SubscriptionID:             inv.SubscriptionID,
		SubscriptionCustomerID:     inv.SubscriptionCustomerID,
		InvoiceType:                inv.InvoiceType,
		InvoiceStatus:              inv.InvoiceStatus,
		PaymentStatus:              inv.PaymentStatus,
		Currency:                   inv.Currency,
		AmountDue:                  inv.AmountDue,
		AmountPaid:                 inv.AmountPaid,
		CustomCurrency:             inv.CustomCurrency,
		FxConversion:               clonePtr(inv.FxConversion),
		BillingEntity:              inv.BillingEntity,
		BillingEntityID:            inv.BillingEntityID,
		Subtotal:                   inv.Subtotal,
		Total:                      inv.Total,
		TotalTax:                   inv.TotalTax,
		TotalDiscount:              inv.TotalDiscount,
		AmountRemaining:            inv.AmountRemaining,
		AdjustmentAmount:           inv.AdjustmentAmount,
		RefundedAmount:             inv.RefundedAmount,
		TotalPrepaidCreditsApplied: inv.TotalPrepaidCreditsApplied,
		InvoiceNumber:              inv.InvoiceNumber,
		IdempotencyKey:             inv.IdempotencyKey,
		BillingSequence:            inv.BillingSequence,
		Description:                inv.Description,
		DueDate:                    inv.DueDate,
		PaidAt:                     inv.PaidAt,
		VoidedAt:                   inv.VoidedAt,
		FinalizedAt:                inv.FinalizedAt,
		IssueDate:                  inv.IssueDate,
		BillingPeriod:              inv.BillingPeriod,
		PeriodStart:                inv.PeriodStart,
		PeriodEnd:                  inv.PeriodEnd,
		InvoicePDFURL:              inv.InvoicePDFURL,
		BillingReason:              inv.BillingReason,
		LineItems:                  lineItems,
		Metadata:                   inv.Metadata,
		Version:                    inv.Version,
		TaxExemptionReasonCode:     inv.TaxExemptionReasonCode,
		EnvironmentID:              inv.EnvironmentID,
		RecalculatedInvoiceID:      inv.RecalculatedInvoiceID,
		LastComputedAt:             inv.LastComputedAt,
		OverdueAt:                  inv.OverdueAt,
		SourceType:                 inv.SourceType,
		IsManuallyEdited:           inv.IsManuallyEdited,
		BaseModel:                  inv.BaseModel,
	}
}

func (s *InMemoryInvoiceStore) Create(ctx context.Context, inv *invoice.Invoice) error {
	if inv == nil {
		return ierr.NewError("invoice cannot be nil").
			WithHint("Invoice cannot be nil").
			Mark(ierr.ErrValidation)
	}

	// Set environment ID from context if not already set
	if inv.EnvironmentID == "" {
		inv.EnvironmentID = types.GetEnvironmentID(ctx)
	}

	return s.InMemoryStore.Create(ctx, inv.ID, copyInvoice(inv))
}

func (s *InMemoryInvoiceStore) CreateWithLineItems(ctx context.Context, inv *invoice.Invoice) error {
	if err := s.Create(ctx, inv); err != nil {
		return err
	}
	if s.lineItemStore != nil {
		for _, item := range inv.LineItems {
			// Ensure InvoiceID is set on each line item (mirrors real DB behaviour)
			if item.InvoiceID == "" {
				item.InvoiceID = inv.ID
			}
			if err := s.lineItemStore.Create(ctx, item); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *InMemoryInvoiceStore) AddLineItems(ctx context.Context, invoiceID string, items []*invoice.InvoiceLineItem) error {
	inv, err := s.Get(ctx, invoiceID)
	if err != nil {
		return err
	}
	// Copy and add each line item
	for _, item := range items {
		itemCopy := copyInvoice(&invoice.Invoice{LineItems: []*invoice.InvoiceLineItem{item}}).LineItems[0]
		itemCopy.InvoiceID = invoiceID
		inv.LineItems = append(inv.LineItems, itemCopy)
		if s.lineItemStore != nil {
			_ = s.lineItemStore.Create(ctx, itemCopy)
		}
	}
	return s.Update(ctx, inv)
}

func (s *InMemoryInvoiceStore) RemoveLineItems(ctx context.Context, invoiceID string, itemIDs []string) error {
	inv, err := s.Get(ctx, invoiceID)
	if err != nil {
		return err
	}

	inv.LineItems = lo.Filter(inv.LineItems, func(item *invoice.InvoiceLineItem, _ int) bool {
		return !lo.Contains(itemIDs, item.ID)
	})

	// Also mark items as deleted in the dedicated line item store (mirrors real DB behaviour
	// where RemoveLineItems sets status=deleted rather than hard-deleting).
	if s.lineItemStore != nil {
		for _, id := range itemIDs {
			if err := s.lineItemStore.Delete(ctx, id); err != nil {
				// Ignore not-found errors; item may not exist in lineItemStore
				continue
			}
		}
	}

	return s.Update(ctx, inv)
}

func (s *InMemoryInvoiceStore) Get(ctx context.Context, id string) (*invoice.Invoice, error) {
	s.recordAccess(id, "get")
	inv, err := s.InMemoryStore.Get(ctx, id)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("invoice get failed").Mark(ierr.ErrDatabase)
	}
	return copyInvoice(inv), nil
}

func (s *InMemoryInvoiceStore) GetWithoutLineItems(ctx context.Context, id string) (*invoice.Invoice, error) {
	inv, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	inv.LineItems = nil
	return inv, nil
}

func (s *InMemoryInvoiceStore) LockForUpdate(context.Context, []string) error { return nil }

// GetForUpdate returns the invoice; the in-memory store has no row locking, so
// it cannot provide real mutual exclusion (that is SELECT ... FOR UPDATE in
// Postgres). It records the access so tests can assert that a code path takes
// the lock *before* it reads mutable invoice state.
//
// Mirrors the real ent repository's GetForUpdate, which fetches published line
// items via ListByInvoiceID and populates the result's LineItems field.
func (s *InMemoryInvoiceStore) GetForUpdate(ctx context.Context, id string) (*invoice.Invoice, error) {
	if hook := s.BeforeGetForUpdate; hook != nil {
		hook(id)
	}
	s.recordAccess(id, "get_for_update")
	inv, err := s.InMemoryStore.Get(ctx, id)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("invoice get failed").Mark(ierr.ErrDatabase)
	}
	result := copyInvoice(inv)
	if s.lineItemStore != nil {
		lineItems, err := s.lineItemStore.ListByInvoiceID(ctx, id)
		if err != nil {
			return nil, ierr.WithError(err).WithHint("failed to get invoice line items").Mark(ierr.ErrDatabase)
		}
		result.LineItems = lineItems
	}
	return result, nil
}

func (s *InMemoryInvoiceStore) recordAccess(id, kind string) {
	s.accessMu.Lock()
	defer s.accessMu.Unlock()
	if s.accessLog == nil {
		s.accessLog = make(map[string][]string)
	}
	s.accessLog[id] = append(s.accessLog[id], kind)
}

// InvoiceAccessLog returns the ordered read operations recorded for an invoice,
// each entry either "get" or "get_for_update".
func (s *InMemoryInvoiceStore) InvoiceAccessLog(id string) []string {
	s.accessMu.Lock()
	defer s.accessMu.Unlock()
	return append([]string(nil), s.accessLog[id]...)
}

// ResetInvoiceAccessLog clears the recorded reads for an invoice.
func (s *InMemoryInvoiceStore) ResetInvoiceAccessLog(id string) {
	s.accessMu.Lock()
	defer s.accessMu.Unlock()
	delete(s.accessLog, id)
}

func (s *InMemoryInvoiceStore) Update(ctx context.Context, inv *invoice.Invoice) error {
	if inv == nil {
		return ierr.NewError("invoice cannot be nil").WithHint("invoice cannot be nil").Mark(ierr.ErrValidation)
	}

	updated := copyInvoice(inv)
	// The ent repository never clears custom_currency, so a caller that did not load it
	// leaves the stored value in place. Match that here or the double hides the bug.
	if updated.CustomCurrency == nil {
		if existing, err := s.InMemoryStore.Get(ctx, inv.ID); err == nil {
			updated.CustomCurrency = existing.CustomCurrency
		}
	}
	// fx_conversion is frozen at finalize and never cleared; preserve it like custom_currency.
	if updated.FxConversion == nil {
		if existing, err := s.InMemoryStore.Get(ctx, inv.ID); err == nil {
			updated.FxConversion = existing.FxConversion
		}
	}
	if updated.BillingEntity == nil {
		if existing, err := s.InMemoryStore.Get(ctx, inv.ID); err == nil {
			updated.BillingEntity = existing.BillingEntity
		}
	}
	return s.InMemoryStore.Update(ctx, inv.ID, updated)
}

func (s *InMemoryInvoiceStore) UpdateDraftInvoicePeriod(ctx context.Context, id string, periodEnd, issueDate time.Time, billingReason string, idempotencyKey string) error {
	inv, err := s.InMemoryStore.Get(ctx, id)
	if err != nil {
		return err
	}
	if inv.InvoiceStatus != types.InvoiceStatusDraft && inv.InvoiceStatus != types.InvoiceStatusSkipped {
		return ierr.NewError("draft invoice not found").WithHint("Only a draft invoice can have its period moved").Mark(ierr.ErrNotFound)
	}
	updated := copyInvoice(inv)
	updated.PeriodEnd = &periodEnd
	updated.IssueDate = &issueDate
	updated.BillingReason = billingReason
	updated.IdempotencyKey = &idempotencyKey
	return s.InMemoryStore.Update(ctx, id, updated)
}

// Delete marks the invoice and its line items deleted, matching the ent repository, which soft
// deletes both and leaves the rows readable. This double used to hard-delete, so any assertion that
// an orphaned draft had been cleaned up passed whether or not the code did anything.
func (s *InMemoryInvoiceStore) Delete(ctx context.Context, id string) error {
	inv, err := s.InMemoryStore.Get(ctx, id)
	if err != nil {
		return err
	}

	inv.Status = types.StatusDeleted
	for _, item := range inv.LineItems {
		item.Status = types.StatusDeleted
		if s.lineItemStore != nil {
			_ = s.lineItemStore.Delete(ctx, item.ID)
		}
	}

	return s.InMemoryStore.Update(ctx, id, inv)
}

func (s *InMemoryInvoiceStore) List(ctx context.Context, filter *types.InvoiceFilter) ([]*invoice.Invoice, error) {
	sortFn := invoiceSortFn
	if filter != nil && len(filter.Sort) > 0 && filter.Sort[0].Field == "period_end" {
		desc := filter.Sort[0].Direction == types.SortDirectionDesc
		sortFn = func(i, j *invoice.Invoice) bool {
			a, b := lo.FromPtr(i.PeriodEnd), lo.FromPtr(j.PeriodEnd)
			if desc {
				return a.After(b)
			}
			return a.Before(b)
		}
	}
	return s.InMemoryStore.List(ctx, filter, invoiceFilterFn, sortFn)
}

func (s *InMemoryInvoiceStore) ListFinalizationCandidates(ctx context.Context, afterID string, limit int) ([]*invoice.Invoice, error) {
	candidate := func(_ context.Context, inv *invoice.Invoice, _ interface{}) bool {
		earlyCycle := inv.BillingReason == string(types.InvoiceBillingReasonSubscriptionCycle) &&
			inv.LastComputedAt != nil && inv.PeriodEnd != nil && inv.LastComputedAt.Before(*inv.PeriodEnd)
		return inv.Status == types.StatusPublished &&
			inv.InvoiceStatus == types.InvoiceStatusDraft &&
			inv.LastComputedAt != nil &&
			inv.ID > afterID &&
			inv.BillingReason != string(types.InvoiceBillingReasonSubscriptionCreate) &&
			!earlyCycle
	}
	byID := func(a, b *invoice.Invoice) bool { return a.ID < b.ID }
	items, err := s.InMemoryStore.List(ctx, nil, candidate, byID)
	if err != nil {
		return nil, err
	}
	return items[:min(limit, len(items))], nil
}

func newlyOverdue(inv *invoice.Invoice, dueAfter, now time.Time) bool {
	return inv.Status == types.StatusPublished &&
		inv.InvoiceStatus == types.InvoiceStatusFinalized &&
		inv.OverdueAt == nil &&
		inv.DueDate != nil && !inv.DueDate.Before(dueAfter) && inv.DueDate.Before(now) &&
		inv.PaymentStatus != types.PaymentStatusSucceeded && inv.PaymentStatus != types.PaymentStatusOverpaid &&
		inv.AmountRemaining.IsPositive()
}

func (s *InMemoryInvoiceStore) ListEnvironmentsWithNewlyOverdueInvoices(ctx context.Context, dueAfter, now time.Time) ([]types.TenantEnvironment, error) {
	match := func(_ context.Context, inv *invoice.Invoice, _ interface{}) bool {
		return newlyOverdue(inv, dueAfter, now)
	}
	items, err := s.InMemoryStore.List(ctx, nil, match, nil)
	if err != nil {
		return nil, err
	}

	var envs []types.TenantEnvironment
	for _, inv := range items {
		env := types.TenantEnvironment{
			TenantID:      inv.TenantID,
			EnvironmentID: inv.EnvironmentID,
		}
		if !lo.Contains(envs, env) {
			envs = append(envs, env)
		}
	}
	return envs, nil
}

func (s *InMemoryInvoiceStore) MarkOverdue(ctx context.Context, dueAfter, now time.Time, limit int) ([]*invoice.Invoice, error) {
	match := func(ctx context.Context, inv *invoice.Invoice, _ interface{}) bool {
		return inv.TenantID == types.GetTenantID(ctx) && inv.EnvironmentID == types.GetEnvironmentID(ctx) && newlyOverdue(inv, dueAfter, now)
	}
	byDueDate := func(a, b *invoice.Invoice) bool { return a.DueDate.Before(*b.DueDate) }
	items, err := s.InMemoryStore.List(ctx, nil, match, byDueDate)
	if err != nil {
		return nil, err
	}

	marked := make([]*invoice.Invoice, 0, min(limit, len(items)))
	for _, inv := range items[:min(limit, len(items))] {
		updated := copyInvoice(inv)
		updated.OverdueAt = lo.ToPtr(now)
		if err := s.InMemoryStore.Update(ctx, updated.ID, updated); err != nil {
			return nil, err
		}
		marked = append(marked, copyInvoice(updated))
	}
	return marked, nil
}

func (s *InMemoryInvoiceStore) Count(ctx context.Context, filter *types.InvoiceFilter) (int, error) {
	return s.InMemoryStore.Count(ctx, filter, invoiceFilterFn)
}

// AssignDefaultBillingEntities needs the raw SQL join; it is covered by e2e only.
func (s *InMemoryInvoiceStore) AssignDefaultBillingEntities(ctx context.Context, limit int) (int, error) {
	return 0, ierr.NewError("not supported by the in-memory invoice store").Mark(ierr.ErrNotImplemented)
}

func (s *InMemoryInvoiceStore) GetByIdempotencyKey(ctx context.Context, key string) (*invoice.Invoice, error) {
	filter := types.NewNoLimitInvoiceFilter()
	// The repository looks the key up across every status, SKIPPED included.
	filter.InvoiceStatus = []types.InvoiceStatus{
		types.InvoiceStatusDraft,
		types.InvoiceStatusFinalized,
		types.InvoiceStatusVoided,
		types.InvoiceStatusSkipped,
	}
	invoices, err := s.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	for _, inv := range invoices {
		// Exclude voided invoices to match PostgreSQL behaviour (WHERE invoice_status != 'VOIDED')
		if inv.InvoiceStatus == types.InvoiceStatusVoided {
			continue
		}
		if inv.IdempotencyKey != nil && *inv.IdempotencyKey == key {
			return copyInvoice(inv), nil
		}
	}

	return nil, ierr.NewError("invoice not found").WithHint("invoice not found").Mark(ierr.ErrNotFound)
}

func (s *InMemoryInvoiceStore) ExistsForPeriod(ctx context.Context, subscriptionID string, periodStart, periodEnd time.Time, billingReason string) (bool, error) {
	filter := types.NewNoLimitInvoiceFilter()
	filter.SubscriptionID = subscriptionID
	invoices, err := s.List(ctx, filter)
	if err != nil {
		return false, err
	}

	for _, inv := range invoices {
		// Exclude voided invoices to match PostgreSQL partial index:
		// UNIQUE (subscription_id, period_start, period_end) WHERE invoice_status != 'VOIDED'
		if inv.InvoiceStatus == types.InvoiceStatusVoided {
			continue
		}
		if billingReason != "" && inv.BillingReason != billingReason {
			continue
		}
		if inv.PeriodStart != nil && inv.PeriodEnd != nil {
			if (periodStart.Equal(*inv.PeriodStart) || periodStart.After(*inv.PeriodStart)) &&
				(periodEnd.Equal(*inv.PeriodEnd) || periodEnd.Before(*inv.PeriodEnd)) {
				return true, nil
			}
		}
	}

	return false, nil
}

func (s *InMemoryInvoiceStore) GetForPeriod(ctx context.Context, subscriptionID string, periodStart, periodEnd time.Time, billingReason string) (*invoice.Invoice, error) {
	filter := types.NewNoLimitInvoiceFilter()
	filter.SubscriptionID = subscriptionID
	// The repository looks the period up across every status, SKIPPED included.
	filter.InvoiceStatus = []types.InvoiceStatus{
		types.InvoiceStatusDraft,
		types.InvoiceStatusFinalized,
		types.InvoiceStatusVoided,
		types.InvoiceStatusSkipped,
	}
	invoices, err := s.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	for _, inv := range invoices {
		if inv.InvoiceStatus == types.InvoiceStatusVoided {
			continue
		}
		if billingReason != "" && inv.BillingReason != billingReason {
			continue
		}
		if inv.PeriodStart != nil && inv.PeriodEnd != nil &&
			periodStart.Equal(*inv.PeriodStart) && periodEnd.Equal(*inv.PeriodEnd) {
			return copyInvoice(inv), nil
		}
	}

	return nil, ierr.NewError("invoice not found").WithHint("invoice not found for period").Mark(ierr.ErrNotFound)
}

func (s *InMemoryInvoiceStore) GetNextInvoiceNumber(ctx context.Context, invoiceConfig *types.InvoiceConfig, prefix string) (string, error) {
	filter := types.NewNoLimitInvoiceFilter()
	invoices, err := s.List(ctx, filter)
	if err != nil {
		return "", err
	}

	maxNum := 0
	for _, inv := range invoices {
		if inv.InvoiceNumber != nil {
			var num int
			_, err := fmt.Sscanf(*inv.InvoiceNumber, "INV-%d", &num)
			if err == nil && num > maxNum {
				maxNum = num
			}
		}
	}

	return fmt.Sprintf("INV-%08d", maxNum+1), nil
}

func (s *InMemoryInvoiceStore) GetNextBillingSequence(ctx context.Context, subscriptionID string) (int, error) {
	filter := types.NewNoLimitInvoiceFilter()
	filter.SubscriptionID = subscriptionID
	invoices, err := s.List(ctx, filter)
	if err != nil {
		return 0, err
	}

	maxSeq := 0
	for _, inv := range invoices {
		if inv.BillingSequence != nil && *inv.BillingSequence > maxSeq {
			maxSeq = *inv.BillingSequence
		}
	}

	return maxSeq + 1, nil
}

func (s *InMemoryInvoiceStore) GetInvoicesForExport(ctx context.Context, tenantID, envID string, startTime, endTime time.Time, limit, offset int, customerIDs []string) ([]*invoice.Invoice, error) {
	filter := types.NewNoLimitInvoiceFilter()
	invoices, err := s.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	// Filter by criteria
	var result []*invoice.Invoice
	for _, inv := range invoices {
		if inv.TenantID == tenantID && inv.EnvironmentID == envID &&
			inv.Status == types.StatusPublished &&
			(customerIDs == nil || lo.Contains(customerIDs, inv.CustomerID)) &&
			!inv.CreatedAt.Before(startTime) && !inv.CreatedAt.After(endTime) {
			result = append(result, copyInvoice(inv))
		}
	}

	// Apply pagination
	if offset >= len(result) {
		return []*invoice.Invoice{}, nil
	}
	end := offset + limit
	if end > len(result) {
		end = len(result)
	}
	return result[offset:end], nil
}

// invoiceFilterFn implements filtering logic for invoices
func invoiceFilterFn(ctx context.Context, inv *invoice.Invoice, filter interface{}) bool {
	if inv == nil {
		return false
	}

	f, ok := filter.(*types.InvoiceFilter)
	if !ok {
		return true // No filter applied
	}

	// Check tenant ID
	if tenantID, ok := ctx.Value(types.CtxTenantID).(string); ok {
		if inv.TenantID != tenantID {
			return false
		}
	}

	// Apply environment filter
	if !CheckEnvironmentFilter(ctx, inv.EnvironmentID) {
		return false
	}

	if len(f.InvoiceIDs) > 0 && !lo.Contains(f.InvoiceIDs, inv.ID) {
		return false
	}

	// A CONTAINS on invoice_number, case-insensitively as the SQL's ILIKE.
	for _, cond := range f.Filters {
		if cond != nil && lo.FromPtr(cond.Field) == "invoice_number" && lo.FromPtr(cond.Operator) == types.CONTAINS && cond.Value != nil &&
			!strings.Contains(strings.ToLower(lo.FromPtr(inv.InvoiceNumber)), strings.ToLower(lo.FromPtr(cond.Value.String))) {
			return false
		}
	}

	// Filter by customer ID
	if f.CustomerID != "" && inv.CustomerID != f.CustomerID {
		return false
	}

	// Filter by subscription customer IDs (parent / invoiced-to subscription customer)
	if len(f.SubscriptionCustomerIDs) > 0 {
		subCust := ""
		if inv.SubscriptionCustomerID != nil {
			subCust = *inv.SubscriptionCustomerID
		}
		if !lo.Contains(f.SubscriptionCustomerIDs, subCust) {
			return false
		}
	}

	// Filter by subscription ID
	if f.SubscriptionID != "" {
		if inv.SubscriptionID == nil || *inv.SubscriptionID != f.SubscriptionID {
			return false
		}
	}

	// Filter by invoice type
	if f.InvoiceType != "" && inv.InvoiceType != f.InvoiceType {
		return false
	}

	// Filter by currency
	if f.Currency != "" && inv.Currency != f.Currency {
		return false
	}

	// Filter by invoice status — mirrors repository default: when no explicit status
	// filter is set, exclude SKIPPED invoices (zero-dollar drafts with no financial data).
	if len(f.InvoiceStatus) > 0 {
		if !lo.Contains(f.InvoiceStatus, inv.InvoiceStatus) {
			return false
		}
	} else if inv.InvoiceStatus == types.InvoiceStatusSkipped {
		return false
	}

	// Filter by payment status
	if len(f.PaymentStatus) > 0 && !lo.Contains(f.PaymentStatus, inv.PaymentStatus) {
		return false
	}

	// Filter by billing reason
	if f.BillingReason != "" && inv.BillingReason != string(f.BillingReason) {
		return false
	}

	// Filter by due amount
	if f.AmountDueGt != nil && inv.AmountDue.LessThanOrEqual(*f.AmountDueGt) {
		return false
	}

	// Filter by amount remaining
	if f.AmountRemainingGt != nil && inv.AmountRemaining.LessThanOrEqual(*f.AmountRemainingGt) {
		return false
	}

	// Mirror InvoiceQueryOptions.ApplyStatusFilter: an unset status leaves out archived and deleted invoices.
	if f.Status == nil && (inv.Status == types.StatusArchived || inv.Status == types.StatusDeleted) {
		return false
	}
	if f.Status != nil && inv.Status != *f.Status {
		return false
	}

	// Filter by time range
	if f.TimeRangeFilter != nil && (f.TimeRangeFilter.StartTime != nil || f.TimeRangeFilter.EndTime != nil) {
		// Matches the ent repository: the invoice's period lies inside the range.
		if f.TimeRangeFilter.StartTime != nil {
			if inv.PeriodStart == nil || inv.PeriodStart.Before(*f.TimeRangeFilter.StartTime) {
				return false
			}
		}
		if f.TimeRangeFilter.EndTime != nil {
			if inv.PeriodEnd == nil || inv.PeriodEnd.After(*f.TimeRangeFilter.EndTime) {
				return false
			}
		}
	}

	// Filter by period_start_gte (periodStart >= value)
	if f.FinalizedAtGTE != nil {
		if inv.FinalizedAt == nil || inv.FinalizedAt.Before(*f.FinalizedAtGTE) {
			return false
		}
	}
	if f.VoidedAtGTE != nil {
		if inv.VoidedAt == nil || inv.VoidedAt.Before(*f.VoidedAtGTE) {
			return false
		}
	}
	if f.PeriodStartGTE != nil {
		if inv.PeriodStart == nil || inv.PeriodStart.Before(*f.PeriodStartGTE) {
			return false
		}
	}

	// Filter by period_start_lte (periodStart <= value)
	if f.PeriodStartLTE != nil {
		if inv.PeriodStart == nil || inv.PeriodStart.After(*f.PeriodStartLTE) {
			return false
		}
	}

	if f.UpdatedAtGTE != nil && inv.UpdatedAt.Before(*f.UpdatedAtGTE) {
		return false
	}

	// Filter by period_end_gte (periodEnd >= value)
	if f.PeriodEndGTE != nil {
		if inv.PeriodEnd == nil || inv.PeriodEnd.Before(*f.PeriodEndGTE) {
			return false
		}
	}

	// Filter by period_end_lte (periodEnd <= value)
	if f.PeriodEndLTE != nil {
		if inv.PeriodEnd == nil || inv.PeriodEnd.After(*f.PeriodEndLTE) {
			return false
		}
	}

	// Filter by period_start_lt (periodStart < value)
	if f.PeriodStartLT != nil {
		if inv.PeriodStart == nil || !inv.PeriodStart.Before(*f.PeriodStartLT) {
			return false
		}
	}

	// Filter by period_end_gt (periodEnd > value)
	if f.PeriodEndGT != nil {
		if inv.PeriodEnd == nil || !inv.PeriodEnd.After(*f.PeriodEndGT) {
			return false
		}
	}

	return true
}

// invoiceSortFn implements sorting logic for invoices
func invoiceSortFn(i, j *invoice.Invoice) bool {
	if i == nil || j == nil {
		return false
	}
	return i.CreatedAt.After(j.CreatedAt)
}

// GetRevenueTrend returns revenue trend data grouped by time windows
func (s *InMemoryInvoiceStore) GetRevenueTrend(ctx context.Context, windowCount int) ([]types.RevenueTrendWindow, error) {
	filter := types.NewNoLimitInvoiceFilter()
	filter.InvoiceStatus = []types.InvoiceStatus{types.InvoiceStatusFinalized}
	filter.PaymentStatus = []types.PaymentStatus{types.PaymentStatusSucceeded, types.PaymentStatusOverpaid}

	invoices, err := s.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	// Group invoices by currency and time window
	now := time.Now().UTC()
	windows := make([]types.RevenueTrendWindow, 0)

	// For each window
	for i := 0; i < windowCount; i++ {
		// Calculate window start/end (assuming MONTH window size)
		// Use AddDate to properly handle year boundaries when subtracting months
		windowStart := now.AddDate(0, -i, 0)
		windowStart = time.Date(windowStart.Year(), windowStart.Month(), 1, 0, 0, 0, 0, time.UTC)
		windowEnd := windowStart.AddDate(0, 1, 0).Add(-time.Nanosecond)

		// Get unique currencies
		currencies := make(map[string]bool)
		for _, inv := range invoices {
			if inv.Currency != "" {
				currencies[inv.Currency] = true
			}
		}

		// For each currency, calculate revenue in this window
		for currency := range currencies {
			totalRevenue := decimal.Zero
			for _, inv := range invoices {
				if inv.Currency == currency && inv.FinalizedAt != nil && inv.IssueDate != nil {
					issueTime := *inv.IssueDate
					if (issueTime.Equal(windowStart) || issueTime.After(windowStart)) &&
						(issueTime.Equal(windowEnd) || issueTime.Before(windowEnd)) {
						totalRevenue = totalRevenue.Add(inv.Total)
					}
				}
			}

			windows = append(windows, types.RevenueTrendWindow{
				WindowIndex: i,
				WindowStart: windowStart,
				WindowEnd:   windowEnd,
				Revenue:     totalRevenue.String(),
				Currency:    currency,
			})
		}
	}

	return windows, nil
}

// GetInvoicePaymentStatus returns invoice payment status counts
func (s *InMemoryInvoiceStore) GetInvoicePaymentStatus(ctx context.Context) (*types.InvoicePaymentStatus, error) {
	filter := types.NewNoLimitInvoiceFilter()
	invoices, err := s.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	status := &types.InvoicePaymentStatus{
		Pending:   0,
		Succeeded: 0,
		Failed:    0,
	}

	for _, inv := range invoices {
		switch inv.PaymentStatus {
		case types.PaymentStatusPending:
			status.Pending++
		case types.PaymentStatusSucceeded:
			status.Succeeded++
		case types.PaymentStatusFailed:
			status.Failed++
		}
	}

	return status, nil
}

// UpdateLineItem updates a single line item with credit adjustment information
func (s *InMemoryInvoiceStore) UpdateLineItem(ctx context.Context, item *invoice.InvoiceLineItem) error {
	if item == nil {
		return ierr.NewError("line item cannot be nil").
			WithHint("Line item cannot be nil").
			Mark(ierr.ErrValidation)
	}

	// Find the invoice containing this line item
	inv, err := s.Get(ctx, item.InvoiceID)
	if err != nil {
		return err
	}

	// Find and update the line item
	found := false
	for i, lineItem := range inv.LineItems {
		if lineItem.ID == item.ID {
			// Update the line item fields
			inv.LineItems[i].PrepaidCreditsApplied = item.PrepaidCreditsApplied
			inv.LineItems[i].LineItemDiscount = item.LineItemDiscount
			inv.LineItems[i].InvoiceLevelDiscount = item.InvoiceLevelDiscount
			inv.LineItems[i].Metadata = item.Metadata
			inv.LineItems[i].Status = item.Status
			inv.LineItems[i].UpdatedAt = time.Now().UTC()
			inv.LineItems[i].UpdatedBy = types.GetUserID(ctx)
			found = true
			break
		}
	}

	if !found {
		return ierr.NewError("line item not found").
			WithHint("Line item not found in invoice").
			WithReportableDetails(map[string]interface{}{
				"line_item_id": item.ID,
				"invoice_id":   item.InvoiceID,
			}).
			Mark(ierr.ErrNotFound)
	}

	// Update the invoice with the modified line item
	return s.Update(ctx, inv)
}

// ListPendingInvoicesByProvider is a no-op in the in-memory store (requires a JOIN with connections).
func (s *InMemoryInvoiceStore) ListPendingInvoicesByProvider(_ context.Context, _ types.SecretProvider) ([]invoice.PendingProviderInvoice, error) {
	return nil, nil
}

// Clear removes all invoices from the store, and also clears the associated line item store if set.
func (s *InMemoryInvoiceStore) Clear() {
	s.InMemoryStore.Clear()
	if s.lineItemStore != nil {
		s.lineItemStore.Clear()
	}
}

// searchedIDs mirrors the ent repository's search subquery: this tenant and environment's published invoices whose
// number contains q.
func (s *InMemoryInvoiceStore) searchedIDs(ctx context.Context, q string) []string {
	q = strings.ToLower(q)
	matches := func(ctx context.Context, inv *invoice.Invoice, _ interface{}) bool {
		return inv.TenantID == types.GetTenantID(ctx) && inv.EnvironmentID == types.GetEnvironmentID(ctx) &&
			inv.Status == types.StatusPublished && inv.InvoiceNumber != nil && strings.Contains(strings.ToLower(*inv.InvoiceNumber), q)
	}
	invoices, _ := s.InMemoryStore.List(ctx, nil, matches, nil)
	return lo.Map(invoices, func(inv *invoice.Invoice, _ int) string { return inv.ID })
}
