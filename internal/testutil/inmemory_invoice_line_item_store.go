package testutil

import (
	"context"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/flexprice/flexprice/internal/domain/invoice"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// InMemoryInvoiceLineItemStore implements invoice.LineItemRepository for testing.
type InMemoryInvoiceLineItemStore struct {
	mu   sync.RWMutex
	data map[string]*invoice.InvoiceLineItem

	// invoiceStore is set by InMemoryInvoiceStore.SetLineItemStore.
	invoiceStore *InMemoryInvoiceStore
}

func NewInMemoryInvoiceLineItemStore() *InMemoryInvoiceLineItemStore {
	return &InMemoryInvoiceLineItemStore{data: make(map[string]*invoice.InvoiceLineItem)}
}

func (s *InMemoryInvoiceLineItemStore) Create(ctx context.Context, item *invoice.InvoiceLineItem) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.data[item.ID]; exists {
		return ierr.NewError("invoice line item already exists").Mark(ierr.ErrAlreadyExists)
	}
	cp := *item
	s.data[item.ID] = &cp
	return nil
}

func (s *InMemoryInvoiceLineItemStore) CreateBulk(ctx context.Context, items []*invoice.InvoiceLineItem) error {
	for _, item := range items {
		if err := s.Create(ctx, item); err != nil {
			return err
		}
	}
	return nil
}

func (s *InMemoryInvoiceLineItemStore) Get(ctx context.Context, id string) (*invoice.InvoiceLineItem, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	item, ok := s.data[id]
	if !ok {
		return nil, ierr.NewError("invoice line item not found").Mark(ierr.ErrNotFound)
	}
	cp := *item
	return &cp, nil
}

func (s *InMemoryInvoiceLineItemStore) Update(ctx context.Context, item *invoice.InvoiceLineItem) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.data[item.ID]; !exists {
		return ierr.NewError("invoice line item not found").Mark(ierr.ErrNotFound)
	}
	cp := *item
	s.data[item.ID] = &cp
	return nil
}

func lineOffProduct(ctx context.Context, line *invoice.InvoiceLineItem, filter *types.InvoiceLineItemFilter, productID string) bool {
	if !CheckTenantFilter(ctx, line.TenantID) || !CheckEnvironmentFilter(ctx, line.EnvironmentID) || line.Status != types.StatusPublished {
		return false
	}
	if line.Amount.IsZero() || lo.FromPtr(line.ProductID) == productID {
		return false
	}
	if len(filter.InvoiceIDs) > 0 && !lo.Contains(filter.InvoiceIDs, line.InvoiceID) {
		return false
	}
	if line.CommitmentID != nil && line.SubscriptionLineItemID == nil {
		return lo.Contains(filter.CommitmentIDs, *line.CommitmentID)
	}
	return line.PriceID != nil && lo.Contains(filter.PriceIDs, *line.PriceID)
}

func (s *InMemoryInvoiceLineItemStore) ListInvoicesNotOnProduct(ctx context.Context, filter *types.InvoiceLineItemFilter, productID string) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var invoiceIDs []string
	for _, line := range s.data {
		if lineOffProduct(ctx, line, filter, productID) {
			invoiceIDs = append(invoiceIDs, line.InvoiceID)
		}
	}
	return lo.Uniq(invoiceIDs), nil
}

func (s *InMemoryInvoiceLineItemStore) SetProduct(ctx context.Context, filter *types.InvoiceLineItemFilter, productID string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for id, line := range s.data {
		if !lineOffProduct(ctx, line, filter, productID) {
			continue
		}
		cp := *line
		cp.ProductID = &productID
		s.data[id] = &cp
		ids = append(ids, id)
	}
	return ids, nil
}

func (s *InMemoryInvoiceLineItemStore) Delete(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, exists := s.data[id]
	if !exists {
		return ierr.NewError("invoice line item not found").Mark(ierr.ErrNotFound)
	}
	cp := *item
	cp.Status = types.StatusDeleted
	s.data[id] = &cp
	return nil
}

func (s *InMemoryInvoiceLineItemStore) ListByInvoiceID(ctx context.Context, invoiceID string) ([]*invoice.InvoiceLineItem, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var result []*invoice.InvoiceLineItem
	for _, item := range s.data {
		if item.InvoiceID == invoiceID && item.Status == types.StatusPublished {
			cp := *item
			result = append(result, &cp)
		}
	}
	// Stable order: map iteration is random in Go. Match a predictable ordering so service code
	// that iterates line items (e.g. sequential credit application) behaves deterministically in tests.
	sort.Slice(result, func(i, j int) bool {
		return result[i].ID < result[j].ID
	})
	return result, nil
}

func (s *InMemoryInvoiceLineItemStore) List(ctx context.Context, filter *types.InvoiceLineItemFilter) ([]*invoice.InvoiceLineItem, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var result []*invoice.InvoiceLineItem
	for _, item := range s.data {
		if filter != nil && len(filter.InvoiceIDs) > 0 {
			found := false
			for _, id := range filter.InvoiceIDs {
				if item.InvoiceID == id {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		if filter != nil && len(filter.SubscriptionIDs) > 0 {
			// nil SubscriptionID never matches a subscription ID filter
			if item.SubscriptionID == nil {
				continue
			}
			found := false
			for _, id := range filter.SubscriptionIDs {
				if *item.SubscriptionID == id {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		if filter != nil && len(filter.EntityIDs) > 0 && !lo.Contains(filter.EntityIDs, lo.FromPtr(item.EntityID)) {
			continue
		}
		if filter != nil && filter.EntityType != nil && lo.FromPtr(item.EntityType) != *filter.EntityType {
			continue
		}
		result = append(result, item)
	}
	return result, nil
}

// Mirrors the SQL predicate except for the invoice join: the SQL counts a line
// only when its invoice is published and DRAFT or FINALIZED, and this store holds
// no invoices. Tenant/environment scoping is enforced, so a test that leaks a
// line item across scopes fails here the way it would in production.
func (s *InMemoryInvoiceLineItemStore) GetBilledAmountsBySubscriptionLineItem(
	ctx context.Context,
	subscriptionLineItemIDs []string,
	asOf time.Time,
) (map[string]*invoice.BilledAmounts, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)

	wanted := make(map[string]bool, len(subscriptionLineItemIDs))
	for _, id := range subscriptionLineItemIDs {
		wanted[id] = true
	}

	charged := make(map[string]decimal.Decimal)
	credited := make(map[string]decimal.Decimal)
	for _, item := range s.data {
		if item.Status != types.StatusPublished || item.SubscriptionLineItemID == nil {
			continue
		}
		if item.TenantID != tenantID || item.EnvironmentID != environmentID {
			continue
		}
		id := *item.SubscriptionLineItemID
		if !wanted[id] {
			continue
		}
		// Service period must contain asOf: period_start <= asOf < period_end.
		if item.PeriodStart == nil || item.PeriodEnd == nil ||
			item.PeriodStart.After(asOf) || !item.PeriodEnd.After(asOf) {
			continue
		}
		if item.Amount.IsPositive() {
			charged[id] = charged[id].Add(item.Amount.Sub(item.LineItemDiscount).Sub(item.InvoiceLevelDiscount))
		} else if item.Amount.IsNegative() {
			credited[id] = credited[id].Add(item.Amount.Neg())
		}
	}

	results := make(map[string]*invoice.BilledAmounts, len(charged)+len(credited))
	for id := range charged {
		results[id] = invoice.NewBilledAmounts(charged[id], credited[id])
	}
	for id := range credited {
		if _, ok := results[id]; !ok {
			results[id] = invoice.NewBilledAmounts(charged[id], credited[id])
		}
	}
	return results, nil
}

func (s *InMemoryInvoiceLineItemStore) GetRoundingDifferences(
	ctx context.Context,
	req invoice.RoundingDifferencesRequest,
) (map[string]decimal.Decimal, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	differences := make(map[string]decimal.Decimal)
	for _, item := range s.data {
		periodStarts, wanted := req.PeriodStartsByLineItemID[lo.FromPtr(item.SubscriptionLineItemID)]
		if !wanted || item.RoundingDifference == nil || item.Status != types.StatusPublished ||
			item.InvoiceID == req.ExcludeInvoiceID || !lo.Contains(req.SubscriptionIDs, lo.FromPtr(item.SubscriptionID)) {
			continue
		}
		if item.TenantID != types.GetTenantID(ctx) || item.EnvironmentID != types.GetEnvironmentID(ctx) {
			continue
		}
		if item.PeriodStart == nil || slices.ContainsFunc(periodStarts, item.PeriodStart.Equal) {
			continue
		}
		if s.invoiceStore != nil {
			inv, err := s.invoiceStore.InMemoryStore.Get(ctx, item.InvoiceID)
			if err != nil || inv.InvoiceStatus == types.InvoiceStatusVoided || inv.Status != types.StatusPublished {
				continue
			}
		}

		differences[*item.SubscriptionLineItemID] = differences[*item.SubscriptionLineItemID].Add(*item.RoundingDifference)
	}
	return differences, nil
}

func (s *InMemoryInvoiceLineItemStore) GetRevenueByCustomer(
	_ context.Context,
	periodStart, periodEnd time.Time,
	customerIDs []string,
) ([]invoice.RevenueByCustomerRow, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	custFilter := make(map[string]bool, len(customerIDs))
	for _, id := range customerIDs {
		custFilter[id] = true
	}

	// key = customerID | priceType | currency
	agg := make(map[string]decimal.Decimal)
	for _, item := range s.data {
		if item.Status != types.StatusPublished {
			continue
		}
		if item.PeriodStart != nil && item.PeriodStart.Before(periodStart) {
			continue
		}
		if item.PeriodEnd != nil && !item.PeriodEnd.Before(periodEnd) {
			continue
		}
		if len(custFilter) > 0 && !custFilter[item.CustomerID] {
			continue
		}
		pt := "FIXED"
		if item.PriceType != nil {
			pt = *item.PriceType
		}
		cur := item.Currency
		if cur == "" {
			cur = "usd"
		}
		key := item.CustomerID + "|" + pt + "|" + cur
		agg[key] = agg[key].Add(item.Amount)
	}

	var results []invoice.RevenueByCustomerRow
	for key, amount := range agg {
		parts := splitN3(key, "|")
		results = append(results, invoice.RevenueByCustomerRow{
			CustomerID: parts[0],
			PriceType:  parts[1],
			Currency:   parts[2],
			Amount:     amount,
		})
	}
	return results, nil
}

func (s *InMemoryInvoiceLineItemStore) GetVoiceMinutesByCustomer(
	_ context.Context,
	periodStart, periodEnd time.Time,
	meterID string,
	customerIDs []string,
) ([]invoice.VoiceMinutesRow, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	custFilter := make(map[string]bool, len(customerIDs))
	for _, id := range customerIDs {
		custFilter[id] = true
	}

	agg := make(map[string]decimal.Decimal)
	for _, item := range s.data {
		if item.Status != types.StatusPublished {
			continue
		}
		if item.MeterID == nil || *item.MeterID != meterID {
			continue
		}
		if item.PeriodStart != nil && item.PeriodStart.Before(periodStart) {
			continue
		}
		if item.PeriodEnd != nil && !item.PeriodEnd.Before(periodEnd) {
			continue
		}
		if len(custFilter) > 0 && !custFilter[item.CustomerID] {
			continue
		}
		agg[item.CustomerID] = agg[item.CustomerID].Add(item.Quantity)
	}

	var results []invoice.VoiceMinutesRow
	for custID, usageMs := range agg {
		results = append(results, invoice.VoiceMinutesRow{
			CustomerID: custID,
			UsageMs:    usageMs,
		})
	}
	return results, nil
}

func truncateLineItemPeriodUTC(t time.Time, dateTruncPart string) time.Time {
	t = t.UTC()
	switch dateTruncPart {
	case "month":
		return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	case "day":
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	default:
		return t
	}
}

// GetRevenueTimeSeries implements invoice.LineItemRepository for tests (UTC buckets).
func (s *InMemoryInvoiceLineItemStore) GetRevenueTimeSeries(
	_ context.Context,
	periodStart, periodEnd time.Time,
	dateTruncPart string,
	customerIDs []string,
) ([]invoice.RevenueTimeSeriesRow, error) {
	if dateTruncPart != "day" && dateTruncPart != "month" {
		return nil, ierr.NewError("invalid date_trunc granularity").Mark(ierr.ErrValidation)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	custFilter := make(map[string]bool, len(customerIDs))
	for _, id := range customerIDs {
		custFilter[id] = true
	}

	type pair struct {
		w  time.Time
		pt string
	}
	agg := make(map[pair]decimal.Decimal)

	for _, item := range s.data {
		if item.Status != types.StatusPublished {
			continue
		}
		if item.PeriodStart != nil && item.PeriodStart.Before(periodStart) {
			continue
		}
		if item.PeriodEnd != nil && !item.PeriodEnd.Before(periodEnd) {
			continue
		}
		if len(custFilter) > 0 && !custFilter[item.CustomerID] {
			continue
		}
		if item.PeriodStart == nil {
			continue
		}
		pt := "FIXED"
		if item.PriceType != nil {
			pt = *item.PriceType
		}
		ws := truncateLineItemPeriodUTC(*item.PeriodStart, dateTruncPart)
		p := pair{w: ws, pt: pt}
		agg[p] = agg[p].Add(item.Amount)
	}

	results := make([]invoice.RevenueTimeSeriesRow, 0, len(agg))
	for k, amount := range agg {
		results = append(results, invoice.RevenueTimeSeriesRow{
			WindowStart: k.w,
			PriceType:   k.pt,
			Amount:      amount,
		})
	}
	sort.Slice(results, func(i, j int) bool {
		if !results[i].WindowStart.Equal(results[j].WindowStart) {
			return results[i].WindowStart.Before(results[j].WindowStart)
		}
		return results[i].PriceType < results[j].PriceType
	})
	return results, nil
}

// GetVoiceMinutesTimeSeries implements invoice.LineItemRepository for tests (UTC buckets).
func (s *InMemoryInvoiceLineItemStore) GetVoiceMinutesTimeSeries(
	_ context.Context,
	periodStart, periodEnd time.Time,
	meterID, dateTruncPart string,
	customerIDs []string,
) ([]invoice.VoiceMinutesTimeSeriesRow, error) {
	if dateTruncPart != "day" && dateTruncPart != "month" {
		return nil, ierr.NewError("invalid date_trunc granularity").Mark(ierr.ErrValidation)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	custFilter := make(map[string]bool, len(customerIDs))
	for _, id := range customerIDs {
		custFilter[id] = true
	}

	agg := make(map[time.Time]decimal.Decimal)
	for _, item := range s.data {
		if item.Status != types.StatusPublished {
			continue
		}
		if item.MeterID == nil || *item.MeterID != meterID {
			continue
		}
		if item.PeriodStart != nil && item.PeriodStart.Before(periodStart) {
			continue
		}
		if item.PeriodEnd != nil && !item.PeriodEnd.Before(periodEnd) {
			continue
		}
		if len(custFilter) > 0 && !custFilter[item.CustomerID] {
			continue
		}
		if item.PeriodStart == nil {
			continue
		}
		ws := truncateLineItemPeriodUTC(*item.PeriodStart, dateTruncPart)
		agg[ws] = agg[ws].Add(item.Quantity)
	}

	results := make([]invoice.VoiceMinutesTimeSeriesRow, 0, len(agg))
	for ws, usage := range agg {
		results = append(results, invoice.VoiceMinutesTimeSeriesRow{
			WindowStart: ws,
			UsageMs:     usage,
		})
	}
	sort.Slice(results, func(i, j int) bool {
		return results[i].WindowStart.Before(results[j].WindowStart)
	})
	return results, nil
}

// splitN3 splits s on sep into exactly 3 parts (customerID, priceType, currency).
func splitN3(s, sep string) [3]string {
	first := -1
	second := -1
	for i := 0; i < len(s); i++ {
		if s[i] == sep[0] {
			if first == -1 {
				first = i
			} else {
				second = i
				break
			}
		}
	}
	if first == -1 {
		return [3]string{s, "", ""}
	}
	if second == -1 {
		return [3]string{s[:first], s[first+1:], ""}
	}
	return [3]string{s[:first], s[first+1 : second], s[second+1:]}
}

func (s *InMemoryInvoiceLineItemStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data = make(map[string]*invoice.InvoiceLineItem)
}
