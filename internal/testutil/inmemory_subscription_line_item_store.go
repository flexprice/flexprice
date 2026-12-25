package testutil

import (
	"cmp"
	"context"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// InMemorySubscriptionLineItemStore implements subscription.LineItemRepository
type InMemorySubscriptionLineItemStore struct {
	prices        *InMemoryPriceStore
	subscriptions *InMemorySubscriptionStore
	*InMemoryStore[*subscription.SubscriptionLineItem]
}

// NewInMemorySubscriptionLineItemStore creates a new in-memory subscription line item store
func NewInMemorySubscriptionLineItemStore() *InMemorySubscriptionLineItemStore {
	return &InMemorySubscriptionLineItemStore{
		InMemoryStore: NewInMemoryStore[*subscription.SubscriptionLineItem](),
	}
}

// lineItemFilterFn implements filtering logic for subscription line items
func lineItemFilterFn(ctx context.Context, item *subscription.SubscriptionLineItem, filter interface{}) bool {
	if item == nil {
		return false
	}

	f, ok := filter.(*types.SubscriptionLineItemFilter)
	if !ok {
		return true // No filter applied
	}

	// Check tenant ID
	if tenantID, ok := ctx.Value(types.CtxTenantID).(string); ok {
		if item.TenantID != tenantID {
			return false
		}
	}

	// Apply environment filter
	if !CheckEnvironmentFilter(ctx, item.EnvironmentID) {
		return false
	}

	// Filter by subscription IDs
	if len(f.SubscriptionIDs) > 0 && !lo.Contains(f.SubscriptionIDs, item.SubscriptionID) {
		return false
	}

	// Filter by subscription line item IDs
	if len(f.SubscriptionLineItemIDs) > 0 && !lo.Contains(f.SubscriptionLineItemIDs, item.ID) {
		return false
	}

	// Without this the store returns every line on the subscription when a caller
	// asks for one attachment's lines, so plan lines get swept into addon work.
	if len(f.AddonAssociationIDs) > 0 &&
		(item.AddonAssociationID == nil || !lo.Contains(f.AddonAssociationIDs, *item.AddonAssociationID)) {
		return false
	}

	// Filter by entity type (when set)
	if f.EntityType != nil && item.EntityType != *f.EntityType {
		return false
	}

	if f.IDAfter != "" && item.ID <= f.IDAfter {
		return false
	}

	// Filter by entity IDs (when set)
	if len(f.EntityIDs) > 0 {
		if !lo.Contains(f.EntityIDs, item.EntityID) {
			return false
		}
		// When EntityType is not set, legacy behavior: only match plan line items
		if f.EntityType == nil && item.EntityType != types.SubscriptionLineItemEntityTypePlan {
			return false
		}
	}

	// Filter by price IDs
	if len(f.PriceIDs) > 0 && !lo.Contains(f.PriceIDs, item.PriceID) {
		return false
	}

	// Filter by meter IDs
	if len(f.MeterIDs) > 0 && !lo.Contains(f.MeterIDs, item.MeterID) {
		return false
	}

	committed := item.PriceType == "" || item.CommitmentAmount != nil || item.CommitmentQuantity != nil || item.HasCommitmentTimeBuckets()
	if len(f.PriceTypes) > 0 && !lo.Contains(f.PriceTypes, item.PriceType) && !(f.IncludeCommitted && committed) {
		return false
	}

	// Filter by currencies
	if len(f.Currencies) > 0 && !lo.Contains(f.Currencies, item.Currency) {
		return false
	}

	// Filter by billing periods
	if len(f.BillingPeriods) > 0 && !lo.Contains(f.BillingPeriods, string(item.BillingPeriod)) {
		return false
	}

	if string(item.Status) != cmp.Or(f.GetStatus(), string(types.StatusPublished)) {
		return false
	}

	// Match ent applyActiveLineItemFilter: published, EndDate nil or EndDate >= reference
	if f.ActiveFilter && f.CurrentPeriodStart != nil {
		if item.Status != types.StatusPublished {
			return false
		}
		if !item.EndDate.IsZero() && item.EndDate.Before(*f.CurrentPeriodStart) {
			return false
		}
	}

	return true
}

// lineItemSortFn implements sorting logic for subscription line items (oldest first, consistent with CreateWithLineItems order).
func lineItemSortFn(i, j *subscription.SubscriptionLineItem) bool {
	if i == nil || j == nil {
		return false
	}
	if i.CreatedAt.Equal(j.CreatedAt) {
		return i.ID < j.ID
	}
	return i.CreatedAt.Before(j.CreatedAt)
}

// Create creates a new subscription line item
func (s *InMemorySubscriptionLineItemStore) Create(ctx context.Context, item *subscription.SubscriptionLineItem) error {
	if item == nil {
		return ierr.NewError("subscription line item cannot be nil").
			WithHint("Subscription line item data is required").
			Mark(ierr.ErrValidation)
	}

	// Set environment ID from context if not already set
	if item.EnvironmentID == "" {
		item.EnvironmentID = types.GetEnvironmentID(ctx)
	}

	err := s.InMemoryStore.Create(ctx, item.ID, item)
	if err != nil {
		if ierr.IsAlreadyExists(err) {
			return ierr.WithError(err).
				WithHint("A subscription line item with this ID already exists").
				WithReportableDetails(map[string]interface{}{
					"line_item_id": item.ID,
				}).
				Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).
			WithHint("Failed to create subscription line item").
			WithReportableDetails(map[string]interface{}{
				"line_item_id": item.ID,
			}).
			Mark(ierr.ErrDatabase)
	}
	return nil
}

func (s *InMemorySubscriptionLineItemStore) matchesStoredLine(ctx context.Context, item *subscription.SubscriptionLineItem, filter any) bool {
	if !lineItemFilterFn(ctx, item, filter) {
		return false
	}
	if s.subscriptions == nil {
		return true
	}

	owner, err := s.subscriptions.InMemoryStore.Get(ctx, item.SubscriptionID)
	return err != nil || owner.PricingMode != types.SubscriptionPricingLatest
}

// Get retrieves a subscription line item by ID
func (s *InMemorySubscriptionLineItemStore) Get(ctx context.Context, id string) (*subscription.SubscriptionLineItem, error) {
	if owner := subscription.ProjectedLineItemOwnerID(id); owner != "" && s.subscriptions != nil {
		sub, err := s.subscriptions.Get(ctx, owner)
		if err != nil {
			return nil, err
		}

		// A subscription moved to Manual keeps the charges its plan changes closed as ordinary rows.
		if sub.PricingMode == types.SubscriptionPricingLatest {
			lines, err := s.lineItemsFromPlanPrices(ctx, sub)
			if err != nil {
				return nil, err
			}

			for _, line := range lines {
				if line.ID == id {
					return line, nil
				}
			}
		}
	}

	item, err := s.InMemoryStore.Get(ctx, id)
	if err != nil {
		if ierr.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHint("Subscription line item not found").
				WithReportableDetails(map[string]interface{}{
					"line_item_id": id,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to retrieve subscription line item").
			WithReportableDetails(map[string]interface{}{
				"line_item_id": id,
			}).
			Mark(ierr.ErrDatabase)
	}

	if !s.matchesStoredLine(ctx, item, nil) {
		return nil, ierr.NewError("subscription line item not found").Mark(ierr.ErrNotFound)
	}

	return item, nil
}

// GetForUpdate has no lock to take: the in-memory store already serializes access. It returns a copy, as the
// database returns a fresh row, so the caller's edits reach the store only through Update.
func (s *InMemorySubscriptionLineItemStore) GetForUpdate(ctx context.Context, id string) (*subscription.SubscriptionLineItem, error) {
	if subscription.ProjectedLineItemOwnerID(id) != "" {
		return nil, types.SubscriptionPricingLatest.RequireManual(types.ManualLineChanges)
	}

	item, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	row := *item
	return &row, nil
}

// Update updates a subscription line item
func (s *InMemorySubscriptionLineItemStore) Update(ctx context.Context, item *subscription.SubscriptionLineItem) error {
	if item == nil {
		return ierr.NewError("subscription line item cannot be nil").
			WithHint("Subscription line item data is required").
			Mark(ierr.ErrValidation)
	}
	err := s.InMemoryStore.Update(ctx, item.ID, item)
	if err != nil {
		if ierr.IsNotFound(err) {
			return ierr.WithError(err).
				WithHint("Subscription line item not found").
				WithReportableDetails(map[string]interface{}{
					"line_item_id": item.ID,
				}).
				Mark(ierr.ErrNotFound)
		}
		return ierr.WithError(err).
			WithHint("Failed to update subscription line item").
			WithReportableDetails(map[string]interface{}{
				"line_item_id": item.ID,
			}).
			Mark(ierr.ErrDatabase)
	}
	return nil
}

// BulkTerminate terminates all subscription line items for a subscription up to a given date
func (s *InMemorySubscriptionLineItemStore) BulkTerminate(ctx context.Context, subscriptionID string, effectiveDate time.Time) (int, error) {
	f := types.NewNoLimitSubscriptionLineItemFilter()
	f.SubscriptionIDs = []string{subscriptionID}
	items, err := s.InMemoryStore.List(ctx, f, lineItemFilterFn, nil)
	if err != nil {
		return 0, ierr.WithError(err).
			WithHint("Failed to list subscription line items").
			Mark(ierr.ErrDatabase)
	}

	affected := 0
	for _, item := range items {
		if item.Status != types.StatusPublished {
			continue
		}
		if !item.StartDate.IsZero() && item.StartDate.After(effectiveDate) {
			continue
		}
		if !item.EndDate.IsZero() && item.EndDate.Before(effectiveDate) {
			continue
		}

		affected++
		item.EndDate = effectiveDate
		if err := s.Update(ctx, item); err != nil {
			return 0, ierr.WithError(err).
				WithHint("Failed to update subscription line item").
				WithReportableDetails(map[string]interface{}{
					"line_item_id": item.ID,
				}).
				Mark(ierr.ErrDatabase)
		}
	}
	return affected, nil
}

func (s *InMemorySubscriptionLineItemStore) ArchivePlanCopies(ctx context.Context, subscriptionID string) error {
	f := types.NewNoLimitSubscriptionLineItemFilter()
	f.SubscriptionIDs = []string{subscriptionID}
	f.EntityType = lo.ToPtr(types.SubscriptionLineItemEntityTypePlan)
	items, err := s.InMemoryStore.List(ctx, f, lineItemFilterFn, nil)
	if err != nil {
		return err
	}

	for _, item := range items {
		if item.Status != types.StatusPublished || subscription.ProjectedLineItemOwnerID(item.ID) != "" {
			continue
		}
		archived := subscription.NewSubscriptionLineItemBuilder(item).WithStatus(types.StatusArchived).Build()
		if err := s.Update(ctx, archived); err != nil {
			return err
		}
	}
	return nil
}

// Delete deletes a subscription line item
func (s *InMemorySubscriptionLineItemStore) Delete(ctx context.Context, id string) error {
	err := s.InMemoryStore.Delete(ctx, id)
	if err != nil {
		if ierr.IsNotFound(err) {
			return ierr.WithError(err).
				WithHint("Subscription line item not found").
				WithReportableDetails(map[string]interface{}{
					"line_item_id": id,
				}).
				Mark(ierr.ErrNotFound)
		}
		return ierr.WithError(err).
			WithHint("Failed to delete subscription line item").
			WithReportableDetails(map[string]interface{}{
				"line_item_id": id,
			}).
			Mark(ierr.ErrDatabase)
	}
	return nil
}

// CreateBulk creates multiple subscription line items in bulk
func (s *InMemorySubscriptionLineItemStore) CreateBulk(ctx context.Context, items []*subscription.SubscriptionLineItem) error {
	if len(items) == 0 {
		return nil
	}

	for _, item := range items {
		if err := s.Create(ctx, item); err != nil {
			return ierr.WithError(err).
				WithHint("Failed to create subscription line items in bulk").
				WithReportableDetails(map[string]interface{}{
					"count": len(items),
				}).
				Mark(ierr.ErrDatabase)
		}
	}
	return nil
}

func (s *InMemorySubscriptionLineItemStore) lineItemsFromPlanPrices(ctx context.Context, sub *subscription.Subscription) ([]*subscription.SubscriptionLineItem, error) {
	filter := types.NewNoLimitPriceFilter().
		WithEntityType(types.PRICE_ENTITY_TYPE_PLAN).
		WithEntityIDs([]string{sub.PlanID}).
		WithAllowExpiredPrices(true)
	prices, err := s.prices.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	return s.projectLineItems(ctx, sub, prices)
}

func (s *InMemorySubscriptionLineItemStore) projectLineItems(ctx context.Context, sub *subscription.Subscription, prices []*price.Price) ([]*subscription.SubscriptionLineItem, error) {
	closed, err := s.closedPlanCharges(ctx, sub)
	if err != nil {
		return nil, err
	}

	lines, err := sub.LineItemsFromPlanPrices(prices, "", nil)
	return append(closed, lines...), err
}

// closedPlanCharges mirrors the ent loader: the charges plan changes ended, rated by the price they had.
func (s *InMemorySubscriptionLineItemStore) closedPlanCharges(ctx context.Context, sub *subscription.Subscription) ([]*subscription.SubscriptionLineItem, error) {
	if sub.PlanStartedAt == nil {
		return nil, nil
	}

	f := types.NewNoLimitSubscriptionLineItemFilter()
	f.SubscriptionIDs = []string{sub.ID}
	rows, err := s.InMemoryStore.List(ctx, f, lineItemFilterFn, nil)
	if err != nil {
		return nil, err
	}

	var closed []*subscription.SubscriptionLineItem
	for _, row := range rows {
		if row.Status != types.StatusPublished || subscription.ProjectedLineItemOwnerID(row.ID) == "" || !row.StartDate.Before(*sub.PlanStartedAt) {
			continue
		}
		rate, err := s.prices.InMemoryStore.Get(ctx, row.PriceID)
		if err != nil {
			return nil, err
		}
		item := *row
		item.Price = rate
		closed = append(closed, &item)
	}

	slices.SortFunc(closed, func(a, b *subscription.SubscriptionLineItem) int {
		return cmp.Or(a.StartDate.Compare(b.StartDate), strings.Compare(a.ID, b.ID))
	})
	return closed, nil
}

// ListBySubscription retrieves all line items for a subscription
func (s *InMemorySubscriptionLineItemStore) ListBySubscription(ctx context.Context, sub *subscription.Subscription) ([]*subscription.SubscriptionLineItem, error) {
	if sub.PricingMode == types.SubscriptionPricingLatest {
		lines, err := s.lineItemsFromPlanPrices(ctx, sub)
		if err != nil {
			return nil, err
		}

		return sub.LineItemsSincePeriodStart(lines), nil
	}

	filter := &types.SubscriptionLineItemFilter{
		SubscriptionIDs: []string{sub.ID},
	}
	return s.List(ctx, filter)
}

// ListLineage mirrors the ent recursive walk: predecessor pointers up, successor pointers down,
// column first with metadata fallback, within the anchor's subscription.
func (s *InMemorySubscriptionLineItemStore) ListLineage(ctx context.Context, id string) ([]*subscription.SubscriptionLineItem, error) {
	anchor, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	pointer := func(col *string, metadata map[string]string, key string) string {
		if col != nil {
			return *col
		}
		return metadata[key]
	}

	seen := map[string]*subscription.SubscriptionLineItem{anchor.ID: anchor}
	walk := func(next func(*subscription.SubscriptionLineItem) string) {
		cur := anchor
		for depth := 0; depth < 100; depth++ {
			nextID := next(cur)
			if nextID == "" || seen[nextID] != nil {
				return
			}
			item, err := s.Get(ctx, nextID)
			if err != nil || item.SubscriptionID != anchor.SubscriptionID {
				return
			}
			seen[nextID] = item
			cur = item
		}
	}
	walk(func(li *subscription.SubscriptionLineItem) string {
		return pointer(li.PredecessorLineItemID, li.Metadata, types.SubscriptionLineItemMetadataKeyPredecessorID)
	})
	walk(func(li *subscription.SubscriptionLineItem) string {
		return pointer(li.SuccessorLineItemID, li.Metadata, types.SubscriptionLineItemMetadataKeySuccessorID)
	})

	items := lo.Filter(lo.Values(seen), func(li *subscription.SubscriptionLineItem, _ int) bool {
		return li.Status != types.StatusDeleted || li.ID == anchor.ID
	})
	sort.SliceStable(items, func(i, j int) bool {
		if !items[i].StartDate.Equal(items[j].StartDate) {
			return items[i].StartDate.Before(items[j].StartDate)
		}
		return lineItemSortFn(items[i], items[j])
	})
	return items, nil
}

// List retrieves subscription line items based on filter
func (s *InMemorySubscriptionLineItemStore) List(ctx context.Context, filter *types.SubscriptionLineItemFilter) ([]*subscription.SubscriptionLineItem, error) {
	derived, err := s.projectedLineItems(ctx, filter)
	if err != nil {
		return nil, err
	}
	if len(derived) > 0 {
		copyFilter := *filter
		copyFilter.QueryFilter = types.NewNoLimitQueryFilter()
		if filter.QueryFilter != nil {
			copyFilter.Status = filter.Status
		}

		stored, err := s.InMemoryStore.List(ctx, &copyFilter, s.matchesStoredLine, lineItemSortFn)
		if err != nil {
			return nil, err
		}

		items := append(stored, derived...)
		return subscription.PaginateLineItems(items, filter), nil
	}

	sortFn := lineItemSortFn
	if filter != nil && filter.QueryFilter != nil && filter.GetSort() == "id" {
		sortFn = func(i, j *subscription.SubscriptionLineItem) bool { return i.ID < j.ID }
	}

	items, err := s.InMemoryStore.List(ctx, filter, s.matchesStoredLine, sortFn)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to list subscription line items").
			Mark(ierr.ErrDatabase)
	}
	return items, nil
}

// SubscriptionIDsWithWindowedCommitment mirrors the ent repository: published
// line items carrying a windowed commitment, by subscription.
func (s *InMemorySubscriptionLineItemStore) SubscriptionIDsWithWindowedCommitment(ctx context.Context) ([]string, error) {
	filter := types.NewNoLimitSubscriptionLineItemFilter()
	filter.ActiveFilter = false
	if filter.QueryFilter != nil {
		filter.QueryFilter.Status = lo.ToPtr(types.StatusPublished)
	}

	items, err := s.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	seen := map[string]struct{}{}
	var ids []string
	for _, li := range items {
		if !li.CommitmentWindowed {
			continue
		}
		if _, ok := seen[li.SubscriptionID]; ok {
			continue
		}
		seen[li.SubscriptionID] = struct{}{}
		ids = append(ids, li.SubscriptionID)
	}
	return ids, nil
}

// GetDistinctCustomerIDsWithCommitmentTrueUp returns distinct customer IDs from published
// line items where commitment_true_up_enabled is true.
func (s *InMemorySubscriptionLineItemStore) GetDistinctCustomerIDsWithCommitmentTrueUp(ctx context.Context) ([]string, error) {
	filter := types.NewNoLimitSubscriptionLineItemFilter()
	filter.ActiveFilter = false
	if filter.QueryFilter != nil {
		filter.QueryFilter.Status = lo.ToPtr(types.StatusPublished)
	}

	items, err := s.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	seen := make(map[string]struct{})
	var customerIDs []string
	for _, item := range items {
		// HasTrueUpEnabled() covers bucket-level true-up too (mirrors the ent SQL).
		if !item.HasTrueUpEnabled() {
			continue
		}
		if _, ok := seen[item.CustomerID]; ok {
			continue
		}
		seen[item.CustomerID] = struct{}{}
		customerIDs = append(customerIDs, item.CustomerID)
	}
	return customerIDs, nil
}

func (s *InMemorySubscriptionLineItemStore) ListWithCount(ctx context.Context, filter *types.SubscriptionLineItemFilter) ([]*subscription.SubscriptionLineItem, int, error) {
	items, err := s.List(ctx, filter)
	if err != nil {
		return nil, 0, err
	}

	count, err := s.Count(ctx, filter)
	return items, count, err
}

func (s *InMemorySubscriptionLineItemStore) Count(ctx context.Context, filter *types.SubscriptionLineItemFilter) (int, error) {
	derived, err := s.projectedLineItems(ctx, filter)
	if err != nil {
		return 0, err
	}

	count, err := s.InMemoryStore.Count(ctx, filter, s.matchesStoredLine)
	if err != nil {
		return 0, ierr.WithError(err).
			WithHint("Failed to count subscription line items").
			Mark(ierr.ErrDatabase)
	}

	return count + len(derived), nil
}

// Clear clears all subscription line items from the store
func (s *InMemorySubscriptionLineItemStore) Clear() {
	s.InMemoryStore.Clear()
}

// ListByCustomer retrieves all line items for a customer
func (s *InMemorySubscriptionLineItemStore) ListByCustomer(ctx context.Context, customerID string) ([]*subscription.SubscriptionLineItem, error) {
	filter := &types.SubscriptionLineItemFilter{
		EntityIDs: []string{customerID},
	}
	return s.List(ctx, filter)
}

// GetByPriceID retrieves all line items for a price
func (s *InMemorySubscriptionLineItemStore) GetByPriceID(ctx context.Context, priceID string) ([]*subscription.SubscriptionLineItem, error) {
	filter := &types.SubscriptionLineItemFilter{
		PriceIDs: []string{priceID},
	}
	return s.List(ctx, filter)
}

// GetByPlanID retrieves all line items for a plan
func (s *InMemorySubscriptionLineItemStore) GetByPlanID(ctx context.Context, planID string) ([]*subscription.SubscriptionLineItem, error) {
	filter := &types.SubscriptionLineItemFilter{
		EntityIDs: []string{planID},
	}
	return s.List(ctx, filter)
}

func (s *InMemorySubscriptionLineItemStore) listLatestSubscriptions(ctx context.Context, f *types.SubscriptionLineItemFilter) ([]*subscription.Subscription, error) {
	if s.subscriptions == nil || f == nil || !f.IncludesProjectedLineItems() {
		return nil, nil
	}

	var ratesByPlan map[string][]*price.Price
	if f.FiltersSubscriptionsByPrice() {
		prices, err := s.prices.List(ctx, &types.PriceFilter{
			QueryFilter:        types.NewNoLimitPublishedQueryFilter(),
			EntityType:         lo.ToPtr(types.PRICE_ENTITY_TYPE_PLAN),
			PriceIDs:           f.PriceIDs,
			MeterIDs:           f.MeterIDs,
			AllowExpiredPrices: true,
		})
		if err != nil {
			return nil, err
		}
		ratesByPlan = lo.GroupBy(prices, func(rate *price.Price) string { return rate.EntityID })
	}

	owners, err := s.subscriptions.List(ctx, &types.SubscriptionFilter{
		QueryFilter:     types.NewNoLimitPublishedQueryFilter(),
		PricingMode:     types.SubscriptionPricingLatest,
		SubscriptionIDs: f.SubscriptionIDs,
	})
	if err != nil {
		return nil, err
	}

	periods := f.SubscriptionBillingPeriods()
	ownerIDs := make(map[string]bool)
	for _, id := range f.SubscriptionLineItemIDs {
		ownerIDs[subscription.ProjectedLineItemOwnerID(id)] = true
	}

	billedBefore := make(map[string]bool)
	for _, owner := range owners {
		closed, err := s.closedPlanCharges(ctx, owner)
		if err != nil {
			return nil, err
		}
		billedBefore[owner.ID] = slices.ContainsFunc(closed, func(li *subscription.SubscriptionLineItem) bool {
			return li.MatchesProjectionFilter(f)
		})
	}

	owners = slices.DeleteFunc(owners, func(owner *subscription.Subscription) bool {
		return !billedBefore[owner.ID] && ratesByPlan != nil && !slices.ContainsFunc(ratesByPlan[owner.PlanID], owner.MatchesPlanPrice) ||
			len(ownerIDs) > 0 && !ownerIDs[owner.ID] ||
			len(periods) > 0 && !slices.Contains(periods, owner.BillingPeriod) ||
			len(f.CustomerIDs) > 0 && !slices.Contains(f.CustomerIDs, owner.CustomerID) ||
			!billedBefore[owner.ID] && len(f.EntityIDs) > 0 && !slices.Contains(f.EntityIDs, owner.PlanID) ||
			len(f.Currencies) > 0 && !slices.Contains(f.Currencies, owner.Currency)
	})
	return owners, types.ValidateLineItemProjectionScope(len(owners))
}

func (s *InMemorySubscriptionLineItemStore) projectedLineItems(ctx context.Context, f *types.SubscriptionLineItemFilter) ([]*subscription.SubscriptionLineItem, error) {
	owners, err := s.listLatestSubscriptions(ctx, f)
	if err != nil || len(owners) == 0 {
		return nil, err
	}

	planIDs := lo.Map(owners, func(sub *subscription.Subscription, _ int) string { return sub.PlanID })
	filter := types.NewNoLimitPriceFilter().
		WithEntityType(types.PRICE_ENTITY_TYPE_PLAN).
		WithEntityIDs(lo.Uniq(planIDs)).
		WithAllowExpiredPrices(true)
	rates, err := s.prices.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	ratesByPlan := lo.GroupBy(rates, func(rate *price.Price) string { return rate.EntityID })
	var result []*subscription.SubscriptionLineItem
	for _, owner := range owners {
		items, err := s.projectLineItems(ctx, owner, ratesByPlan[owner.PlanID])
		if err != nil {
			return nil, err
		}

		for _, item := range items {
			if lineItemFilterFn(ctx, item, f) && item.MatchesProjectionFilter(f) {
				result = append(result, item)
			}
		}
	}

	return result, nil
}
