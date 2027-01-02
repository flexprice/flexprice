package testutil

import (
	"context"
	"sort"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// InMemorySubscriptionStore implements subscription.Repository
type InMemorySubscriptionStore struct {
	*InMemoryStore[*subscription.Subscription]
	entitlements      *InMemoryEntitlementStore
	addonAssociations *InMemoryAddonAssociationStore

	lineItems     map[string][]*subscription.SubscriptionLineItem // map[subscriptionID][]lineItems (initial batch from CreateWithLineItems)
	lineItemStore *InMemorySubscriptionLineItemStore              // optional: when set, GetWithLineItems merges in line items created via SubscriptionLineItemRepo.Create
	invoiceStore  *InMemoryInvoiceStore                           // optional: when set, MarkOverdueGatedSubscriptionsIncomplete checks invoices
	customerStore *InMemoryCustomerStore                          // optional: when set, MarkOverdueGatedSubscriptionsIncomplete reads customer grace overrides
	settingsStore *InMemorySettingsStore                          // optional: when set, ListEnvironmentsForAutoCancellation reads environment settings
	pauses        map[string][]*subscription.SubscriptionPause    // map[subscriptionID][]pauses
	pauseByID     map[string]*subscription.SubscriptionPause      // map[pauseID]pause
}

func NewInMemorySubscriptionStore() *InMemorySubscriptionStore {
	return &InMemorySubscriptionStore{
		entitlements:      NewInMemoryEntitlementStore(),
		addonAssociations: NewInMemoryAddonAssociationStore(),

		InMemoryStore: NewInMemoryStore[*subscription.Subscription](),
		lineItems:     make(map[string][]*subscription.SubscriptionLineItem),
		pauses:        make(map[string][]*subscription.SubscriptionPause),
		pauseByID:     make(map[string]*subscription.SubscriptionPause),
	}
}

// subscriptionFilterFn implements filtering logic for subscriptions
func subscriptionFilterFn(_ context.Context, sub *subscription.Subscription, filter interface{}) bool {
	if sub == nil {
		return false
	}

	f, ok := filter.(*types.SubscriptionFilter)
	if !ok || f == nil {
		return true
	}

	// Filter by customer ID
	if f.CustomerID != "" && sub.CustomerID != f.CustomerID {
		return false
	}

	if f.PriceCurrency != "" && !types.IsMatchingCurrency(f.PriceCurrency, sub.Currency) {
		return false
	}
	if f.PricePeriodCount > 0 && f.PricePeriodCount != max(sub.BillingPeriodCount, 1) {
		return false
	}
	if f.PricingMode != "" && sub.PricingMode.Default() != f.PricingMode {
		return false
	}

	// Filter by plan ID
	if f.PlanID != "" && sub.PlanID != f.PlanID {
		return false
	}

	if f.IDAfter != "" && sub.ID <= f.IDAfter {
		return false
	}

	if len(f.SubscriptionIDs) > 0 && !lo.Contains(f.SubscriptionIDs, sub.ID) {
		return false
	}

	if len(f.InvoicingCustomerIDs) > 0 && !lo.Contains(f.InvoicingCustomerIDs, lo.FromPtr(sub.InvoicingCustomerID)) {
		return false
	}

	// Filter by parent subscription IDs
	if len(f.ParentSubscriptionIDs) > 0 {
		if sub.ParentSubscriptionID == nil || !lo.Contains(f.ParentSubscriptionIDs, *sub.ParentSubscriptionID) {
			return false
		}
	}

	// Filter by subscription type
	if len(f.SubscriptionTypes) > 0 && !lo.Contains(f.SubscriptionTypes, sub.SubscriptionType) {
		return false
	}

	// Filter by subscription status
	if len(f.SubscriptionStatus) > 0 && !lo.Contains(f.SubscriptionStatus, sub.SubscriptionStatus) {
		return false
	}

	return matchesSubscriptionSchedule(sub, f)
}

func matchesSubscriptionSchedule(sub *subscription.Subscription, f *types.SubscriptionFilter) bool {
	if len(f.BillingCadence) > 0 && !lo.Contains(f.BillingCadence, sub.BillingCadence) {
		return false
	}

	// Filter by billing period
	if len(f.BillingPeriod) > 0 && !lo.Contains(f.BillingPeriod, sub.BillingPeriod) {
		return false
	}

	if f.EffectiveDateForUpdate != nil {
		d := *f.EffectiveDateForUpdate
		periodEnded := !sub.CurrentPeriodEnd.After(d)
		cancelEffective := sub.CancelAt != nil && !sub.CancelAt.After(d)
		if !periodEnded && !cancelEffective {
			return false
		}
	}

	if f.TrialEndDueLTE != nil {
		d := *f.TrialEndDueLTE
		if sub.TrialEnd == nil || sub.TrialEnd.After(d) {
			return false
		}
	}

	if f.EffectiveDateForUpdate == nil && f.TimeRangeFilter != nil {
		if f.StartTime != nil && sub.CreatedAt.Before(*f.StartTime) {
			return false
		}
		if f.EndTime != nil && sub.CreatedAt.After(*f.EndTime) {
			return false
		}
	}

	// Filter by active at
	if f.ActiveAt != nil {
		if sub.SubscriptionStatus != types.SubscriptionStatusActive {
			return false
		}
		if sub.StartDate.After(*f.ActiveAt) {
			return false
		}
		if sub.EndDate != nil && sub.EndDate.Before(*f.ActiveAt) {
			return false
		}
	}

	return true
}

// subscriptionSortFn implements sorting logic for subscriptions
func subscriptionSortFn(i, j *subscription.Subscription) bool {
	if i == nil || j == nil {
		return false
	}
	return i.CreatedAt.After(j.CreatedAt)
}

// subscriptionSortFor returns ID order when the filter asks for it, which key paging needs, and newest first otherwise.
func subscriptionSortFor(filter *types.SubscriptionFilter) SortFunc[*subscription.Subscription] {
	if filter != nil && filter.QueryFilter != nil && filter.GetSort() == "id" {
		return func(i, j *subscription.Subscription) bool { return i.ID < j.ID }
	}
	return subscriptionSortFn
}

func (s *InMemorySubscriptionStore) Create(ctx context.Context, sub *subscription.Subscription) error {
	if sub == nil {
		return ierr.NewError("subscription cannot be nil").
			WithHint("Subscription data is required").
			Mark(ierr.ErrValidation)
	}

	// Set environment ID from context if not already set
	if sub.EnvironmentID == "" {
		sub.EnvironmentID = types.GetEnvironmentID(ctx)
	}

	if sub.SubscriptionStatus == types.SubscriptionStatusActive && sub.ActivatedAt == nil {
		sub.ActivatedAt = lo.ToPtr(clock.Now())
	}

	err := s.InMemoryStore.Create(ctx, sub.ID, sub)
	if err != nil {
		if ierr.IsAlreadyExists(err) {
			return ierr.WithError(err).
				WithHint("A subscription with this ID already exists").
				WithReportableDetails(map[string]interface{}{
					"subscription_id": sub.ID,
				}).
				Mark(ierr.ErrAlreadyExists)
		}
		return ierr.WithError(err).
			WithHint("Failed to create subscription").
			WithReportableDetails(map[string]interface{}{
				"subscription_id": sub.ID,
			}).
			Mark(ierr.ErrDatabase)
	}
	return nil
}

func (s *InMemorySubscriptionStore) Get(ctx context.Context, id string) (*subscription.Subscription, error) {
	sub, err := s.InMemoryStore.Get(ctx, id)
	if err != nil {
		if ierr.IsNotFound(err) {
			return nil, ierr.WithError(err).
				WithHint("Subscription not found").
				WithReportableDetails(map[string]interface{}{
					"subscription_id": id,
				}).
				Mark(ierr.ErrNotFound)
		}
		return nil, ierr.WithError(err).
			WithHint("Failed to retrieve subscription").
			WithReportableDetails(map[string]interface{}{
				"subscription_id": id,
			}).
			Mark(ierr.ErrDatabase)
	}
	// Hand back a copy. The real repository returns a fresh row per read, and callers
	// mutate what they read — activateDraftSubscription writes straight to it — so
	// returning the stored pointer races every concurrent reader. Attaching line items
	// below is itself such a write.
	subCopy := copySubscription(sub)
	if items, ok := s.lineItems[id]; ok {
		subCopy.LineItems = append([]*subscription.SubscriptionLineItem(nil), items...)
	}
	return subCopy, nil
}

// copySubscription returns a read-safe copy: value fields plus the metadata map callers write through.
func copySubscription(sub *subscription.Subscription) *subscription.Subscription {
	if sub == nil {
		return nil
	}
	out := *sub
	if sub.Metadata != nil {
		out.Metadata = make(map[string]string, len(sub.Metadata))
		for k, v := range sub.Metadata {
			out.Metadata[k] = v
		}
	}
	return &out
}

// GetTimezone returns the timezone of the scoped subscription.
func (s *InMemorySubscriptionStore) GetTimezone(ctx context.Context, id string) (string, error) {
	sub, err := s.Get(ctx, id)
	if err != nil {
		return "", err
	}
	return sub.Timezone, nil
}

// GetForUpdate matches Get; in-memory store has no row locks.
func (s *InMemorySubscriptionStore) GetForUpdate(ctx context.Context, id string) (*subscription.Subscription, error) {
	return s.Get(ctx, id)
}

func (s *InMemorySubscriptionStore) subscriptionFilter(ctx context.Context, f *types.SubscriptionFilter) (FilterFunc[*subscription.Subscription], error) {
	var granted, attached map[string]bool
	if f != nil && f.HasSubscriptionGrant {
		filter := types.NewNoLimitEntitlementFilter().WithEntityType(types.ENTITLEMENT_ENTITY_TYPE_SUBSCRIPTION)
		filter.GrantScopes = []types.EntitlementGrantScopeEntityType{types.EntitlementGrantScopeSubscription}
		configs, err := s.entitlements.List(ctx, filter)
		if err != nil {
			return nil, err
		}

		granted = make(map[string]bool, len(configs))
		for _, config := range configs {
			if config.Status == types.StatusPublished {
				granted[config.EntityID] = true
			}
		}
	}

	if f != nil && f.AddonID != "" {
		filter := types.NewNoLimitAddonAssociationFilter()
		filter.AddonIDs = []string{f.AddonID}
		filter.EntityType = lo.ToPtr(types.AddonAssociationEntityTypeSubscription)
		associations, err := s.addonAssociations.List(ctx, filter)
		if err != nil {
			return nil, err
		}

		attached = make(map[string]bool, len(associations))
		for _, association := range associations {
			if association.Status == types.StatusPublished {
				attached[association.EntityID] = true
			}
		}
	}

	return func(ctx context.Context, sub *subscription.Subscription, filter interface{}) bool {
		if sub == nil || sub.TenantID != types.GetTenantID(ctx) || sub.EnvironmentID != types.GetEnvironmentID(ctx) {
			return false
		}
		if (granted != nil || attached != nil) && sub.Status != types.StatusPublished {
			return false
		}

		return (granted == nil || granted[sub.ID]) && (attached == nil || attached[sub.ID]) &&
			subscriptionFilterFn(ctx, sub, filter)
	}, nil
}

func (s *InMemorySubscriptionStore) List(ctx context.Context, filter *types.SubscriptionFilter) ([]*subscription.Subscription, error) {
	matches, err := s.subscriptionFilter(ctx, filter)
	if err != nil {
		return nil, err
	}

	subs, err := s.InMemoryStore.List(ctx, filter, matches, subscriptionSortFor(filter))
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to list subscriptions").
			Mark(ierr.ErrDatabase)
	}
	// Attach line items to each subscription. Mirror GetWithLineItems:
	// when lineItemStore is wired (the standard test setup wires it via
	// SetLineItemStore), source from it so line items added via the
	// SubscriptionLineItemRepo are visible here too. Falls back to the
	// initial-batch map populated by CreateWithLineItems.
	for i, sub := range subs {
		// Same copy-on-read contract as Get; attaching line items below is a write.
		sub = copySubscription(sub)
		subs[i] = sub

		// Like the ent repository, line items load only on request.
		if filter == nil || !filter.WithLineItems {
			sub.LineItems = nil
			continue
		}

		if s.lineItemStore != nil {
			liFilter := types.NewNoLimitSubscriptionLineItemFilter()
			liFilter.SubscriptionIDs = []string{sub.ID}
			liFilter.ActiveFilter = true
			liFilter.CurrentPeriodStart = &sub.CurrentPeriodStart
			items, lerr := s.lineItemStore.List(ctx, liFilter)
			if lerr != nil {
				return nil, lerr
			}
			sub.LineItems = items
			continue
		}
		if items, ok := s.lineItems[sub.ID]; ok {
			sub.LineItems = items
		}
	}
	return subs, nil
}

func (s *InMemorySubscriptionStore) ListByCustomerID(ctx context.Context, customerID string) ([]*subscription.Subscription, error) {
	// Create a filter with customer ID
	filter := &types.SubscriptionFilter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		CustomerID:  customerID,
		SubscriptionStatus: []types.SubscriptionStatus{
			types.SubscriptionStatusActive,
			types.SubscriptionStatusTrialing,
		},
		WithLineItems: true,
	}

	// Use the existing List method
	return s.List(ctx, filter)
}

func (s *InMemorySubscriptionStore) ListByIDs(ctx context.Context, ids []string) ([]*subscription.Subscription, error) {
	allSubs, err := s.ListAll(ctx, &types.SubscriptionFilter{
		QueryFilter: types.NewNoLimitQueryFilter(),
	})
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to list subscriptions").
			Mark(ierr.ErrDatabase)
	}

	// Filter the subscriptions by IDs
	return lo.Filter(allSubs, func(sub *subscription.Subscription, _ int) bool {
		return lo.Contains(ids, sub.ID)
	}), nil
}
func (s *InMemorySubscriptionStore) Count(ctx context.Context, filter *types.SubscriptionFilter) (int, error) {
	matches, err := s.subscriptionFilter(ctx, filter)
	if err != nil {
		return 0, err
	}

	count, err := s.InMemoryStore.Count(ctx, filter, matches)
	if err != nil {
		return 0, ierr.WithError(err).
			WithHint("Failed to count subscriptions").
			Mark(ierr.ErrDatabase)
	}
	return count, nil
}

func (s *InMemorySubscriptionStore) Activate(ctx context.Context, sub *subscription.Subscription) error {
	sub.SubscriptionStatus = types.SubscriptionStatusActive
	sub.ActivatedAt = lo.CoalesceOrEmpty(sub.ActivatedAt, lo.ToPtr(clock.Now()))
	return s.Update(ctx, sub)
}

func (s *InMemorySubscriptionStore) Update(ctx context.Context, sub *subscription.Subscription) error {
	if sub == nil {
		return ierr.NewError("subscription cannot be nil").
			WithHint("Subscription data is required").
			Mark(ierr.ErrValidation)
	}

	// The ent repository does not write plan_id here (see UpdatePlan); a double
	// that did would hide a caller writing a stale plan back.
	existing, getErr := s.InMemoryStore.Get(ctx, sub.ID)
	if getErr == nil && existing != nil && sub.ActivatedAt == nil {
		sub.ActivatedAt = existing.ActivatedAt
	}
	stored := *sub
	if getErr == nil && existing != nil {
		stored.PlanID = existing.PlanID
	}

	err := s.InMemoryStore.Update(ctx, sub.ID, &stored)
	if err != nil {
		if ierr.IsNotFound(err) {
			return ierr.WithError(err).
				WithHint("Subscription not found").
				WithReportableDetails(map[string]interface{}{
					"subscription_id": sub.ID,
				}).
				Mark(ierr.ErrNotFound)
		}
		return ierr.WithError(err).
			WithHint("Failed to update subscription").
			WithReportableDetails(map[string]interface{}{
				"subscription_id": sub.ID,
			}).
			Mark(ierr.ErrDatabase)
	}
	return nil
}

func (s *InMemorySubscriptionStore) UpdatePlan(ctx context.Context, id string, planID string) error {
	if planID == "" {
		return ierr.NewError("plan_id is required").
			WithHint("A subscription cannot be moved to an empty plan").
			Mark(ierr.ErrValidation)
	}

	sub, err := s.Get(ctx, id)
	if err != nil {
		return err
	}

	updated := *sub
	updated.PlanID = planID
	return s.InMemoryStore.Update(ctx, id, &updated)
}

// Delete archives the subscription, matching the ent repository, which flips status to archived and
// leaves the row and its line items in place. This double used to hard-delete both, which made
// every archival assertion pass vacuously — a deleted row simply stopped appearing in List.
func (s *InMemorySubscriptionStore) Delete(ctx context.Context, id string) error {
	sub, err := s.InMemoryStore.Get(ctx, id)
	if err != nil {
		if ierr.IsNotFound(err) {
			return ierr.WithError(err).
				WithHint("Subscription not found").
				WithReportableDetails(map[string]interface{}{
					"subscription_id": id,
				}).
				Mark(ierr.ErrNotFound)
		}
		return ierr.WithError(err).
			WithHint("Failed to delete subscription").
			WithReportableDetails(map[string]interface{}{
				"subscription_id": id,
			}).
			Mark(ierr.ErrDatabase)
	}

	sub.Status = types.StatusArchived
	return s.InMemoryStore.Update(ctx, id, sub)
}

// ListAll returns all subscriptions without pagination
// ListAll drops pagination and keeps every other field, matching the ent
// repository. Copying fields by hand here silently ignored CustomerIDs,
// SubscriptionIDs and WithLineItems.
func (s *InMemorySubscriptionStore) ListAll(ctx context.Context, filter *types.SubscriptionFilter) ([]*subscription.Subscription, error) {
	if filter == nil {
		filter = &types.SubscriptionFilter{}
	}
	filter.QueryFilter = types.NewNoLimitQueryFilter()
	return s.List(ctx, filter)
}

// GetSubscriptionsForBillingPeriodUpdate returns subscriptions across all tenants for billing-period jobs.
func (s *InMemorySubscriptionStore) GetSubscriptionsForBillingPeriodUpdate(ctx context.Context, filter *types.SubscriptionFilter) ([]*subscription.Subscription, error) {
	return s.listForMaintenance(ctx, filter)
}

func (s *InMemorySubscriptionStore) listForMaintenance(ctx context.Context, filter *types.SubscriptionFilter) ([]*subscription.Subscription, error) {
	if filter == nil {
		filter = types.NewNoLimitSubscriptionFilter()
	}

	subs, err := s.InMemoryStore.List(ctx, filter, subscriptionFilterFn, subscriptionSortFor(filter))
	if err != nil {
		return nil, err
	}
	for i, sub := range subs {
		subs[i] = copySubscription(sub)
	}
	return subs, nil
}

// CreateWithLineItems creates a subscription with its line items
func (s *InMemorySubscriptionStore) CreateWithLineItems(ctx context.Context, sub *subscription.Subscription, items []*subscription.SubscriptionLineItem) error {
	if sub.PricingMode == types.SubscriptionPricingLatest && len(items) > 0 {
		return sub.PricingMode.RequireManual(types.ManualLineChanges)
	}
	if err := s.Create(ctx, sub); err != nil {
		return err
	}
	s.lineItems[sub.ID] = items
	sub.LineItems = items
	// Mirror DB behavior: line items must be visible to SubscriptionLineItemRepo (e.g. billing reload).
	if s.lineItemStore != nil {
		for _, item := range items {
			if item == nil {
				continue
			}
			if item.SubscriptionID == "" {
				item.SubscriptionID = sub.ID
			}
			if item.ID == "" {
				item.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM)
			}
			if err := s.lineItemStore.Create(ctx, item); err != nil {
				return err
			}
		}
	}
	return nil
}

// SetLineItemStore sets the line item store so GetWithLineItems can return line items added via SubscriptionLineItemRepo.Create (e.g. AddSubscriptionLineItem).
func (s *InMemorySubscriptionStore) SetLineItemStore(store *InMemorySubscriptionLineItemStore) {
	s.lineItemStore = store
}

// GetWithLineItems gets a subscription with its line items.
// When lineItemStore is set, line items come from SubscriptionLineItemRepo only (mirrors DB + supports Update).
// Otherwise returns the batch from CreateWithLineItems.
func (s *InMemorySubscriptionStore) GetWithLineItems(ctx context.Context, id string) (*subscription.Subscription, []*subscription.SubscriptionLineItem, error) {
	// Get already returns a copy, so assigning LineItems below is safe.
	sub, err := s.Get(ctx, id)
	if err != nil {
		return nil, nil, err
	}

	if s.lineItemStore != nil {
		filter := types.NewNoLimitSubscriptionLineItemFilter()
		filter.SubscriptionIDs = []string{id}
		filter.ActiveFilter = true
		filter.CurrentPeriodStart = &sub.CurrentPeriodStart
		items, lerr := s.lineItemStore.List(ctx, filter)
		if lerr != nil {
			return nil, nil, lerr
		}
		sub.LineItems = items
		return sub, items, nil
	}
	items := s.lineItems[id]
	if items == nil {
		items = []*subscription.SubscriptionLineItem{}
	}
	sub.LineItems = items
	return sub, items, nil
}

// CreatePause creates a new subscription pause
func (s *InMemorySubscriptionStore) CreatePause(ctx context.Context, pause *subscription.SubscriptionPause) error {
	if pause == nil {
		return ierr.NewError("pause cannot be nil").
			WithHint("Pause data is required").
			Mark(ierr.ErrValidation)
	}

	// Set environment ID from context if not already set
	if pause.EnvironmentID == "" {
		pause.EnvironmentID = types.GetEnvironmentID(ctx)
	}

	// Store the pause
	s.pauseByID[pause.ID] = pause

	// Add to subscription's pauses
	s.pauses[pause.SubscriptionID] = append(s.pauses[pause.SubscriptionID], pause)

	return nil
}

// GetPause gets a subscription pause by ID
func (s *InMemorySubscriptionStore) GetPause(ctx context.Context, id string) (*subscription.SubscriptionPause, error) {
	pause, ok := s.pauseByID[id]
	if !ok {
		return nil, ierr.NewError("pause not found").
			WithHint("Pause not found").
			WithReportableDetails(map[string]interface{}{
				"id": id,
			}).
			Mark(ierr.ErrNotFound)
	}
	return pause, nil
}

// UpdatePause updates a subscription pause
func (s *InMemorySubscriptionStore) UpdatePause(ctx context.Context, pause *subscription.SubscriptionPause) error {
	if pause == nil {
		return ierr.NewError("pause cannot be nil").
			WithHint("Pause data is required").
			Mark(ierr.ErrValidation)
	}

	// Check if pause exists
	_, ok := s.pauseByID[pause.ID]
	if !ok {
		return ierr.NewError("pause not found").
			WithHint("Pause not found").
			WithReportableDetails(map[string]interface{}{
				"id": pause.ID,
			}).
			Mark(ierr.ErrNotFound)
	}

	// Update the pause
	s.pauseByID[pause.ID] = pause

	// Update in subscription's pauses
	for i, p := range s.pauses[pause.SubscriptionID] {
		if p.ID == pause.ID {
			s.pauses[pause.SubscriptionID][i] = pause
			break
		}
	}

	return nil
}

// ListPauses lists all pauses for a subscription
func (s *InMemorySubscriptionStore) ListPauses(ctx context.Context, subscriptionID string) ([]*subscription.SubscriptionPause, error) {
	pauses := s.pauses[subscriptionID]
	return pauses, nil
}

// GetWithPauses gets a subscription with its pauses
func (s *InMemorySubscriptionStore) GetWithPauses(ctx context.Context, id string) (*subscription.Subscription, []*subscription.SubscriptionPause, error) {
	sub, err := s.Get(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	pauses := s.pauses[id]
	sub.Pauses = pauses
	return sub, pauses, nil
}

// ListSubscriptionsDueForRenewal retrieves all active subscriptions that are due for renewal in 24 hours
func (s *InMemorySubscriptionStore) ListSubscriptionsDueForRenewal(ctx context.Context, referenceTime time.Time) ([]*subscription.Subscription, error) {
	referenceTime = referenceTime.UTC()
	targetTime := referenceTime.Add(24 * time.Hour)
	windowStart := targetTime.Add(-15 * time.Minute)

	filter := &types.SubscriptionFilter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		SubscriptionStatus: []types.SubscriptionStatus{
			types.SubscriptionStatusActive,
		},
	}

	allSubs, err := s.listForMaintenance(ctx, filter)
	if err != nil {
		return nil, err
	}

	return lo.Filter(allSubs, func(sub *subscription.Subscription, _ int) bool {
		return !sub.CurrentPeriodEnd.Before(windowStart) && sub.CurrentPeriodEnd.Before(targetTime) && !sub.CancelAtPeriodEnd
	}), nil
}

// GetRecentSubscriptionsByPlan returns subscription counts grouped by plan for last 7 days
func (s *InMemorySubscriptionStore) GetRecentSubscriptionsByPlan(ctx context.Context) ([]types.SubscriptionPlanCount, error) {
	now := time.Now().UTC()
	sevenDaysAgo := now.AddDate(0, 0, -7)

	// Get all subscriptions created in last 7 days
	filter := &types.SubscriptionFilter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		TimeRangeFilter: &types.TimeRangeFilter{
			StartTime: lo.ToPtr(sevenDaysAgo),
			EndTime:   lo.ToPtr(now),
		},
	}

	subscriptions, err := s.ListAll(ctx, filter)
	if err != nil {
		return nil, err
	}

	// Group by plan
	planCounts := make(map[string]*types.SubscriptionPlanCount)
	for _, sub := range subscriptions {
		if sub.PlanID == "" {
			continue
		}

		if pc, exists := planCounts[sub.PlanID]; exists {
			pc.Count++
		} else {
			planCounts[sub.PlanID] = &types.SubscriptionPlanCount{
				PlanID:   sub.PlanID,
				PlanName: sub.PlanID, // Use PlanID as PlanName since we don't have plan data in test store
				Count:    1,
			}
		}
	}

	// Convert map to slice
	result := make([]types.SubscriptionPlanCount, 0, len(planCounts))
	for _, pc := range planCounts {
		result = append(result, *pc)
	}

	return result, nil
}

// GetSubscriptionsWithAutoInvoiceThreshold returns active subscriptions where
// auto_invoice_threshold is set on the subscription (see subscription.Repository).
func (s *InMemorySubscriptionStore) GetSubscriptionsWithAutoInvoiceThreshold(ctx context.Context, limit, offset int) ([]*subscription.Subscription, error) {
	all, err := s.listForMaintenance(ctx, &types.SubscriptionFilter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		SubscriptionStatus: []types.SubscriptionStatus{
			types.SubscriptionStatusActive,
		},
	})
	if err != nil {
		return nil, err
	}

	var results []*subscription.Subscription
	for _, sub := range all {
		if sub.SubscriptionType != types.SubscriptionTypeStandalone || sub.Status != types.StatusPublished {
			continue
		}
		if sub.AutoInvoiceThreshold != nil && sub.AutoInvoiceThreshold.GreaterThan(decimal.Zero) {
			results = append(results, sub)
		}
	}

	// Apply offset and limit
	if offset >= len(results) {
		return []*subscription.Subscription{}, nil
	}
	results = results[offset:]
	if limit > 0 && len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

// SetInvoiceStore lets MarkOverdueGatedSubscriptionsIncomplete see invoices, mirroring the ent repository's join.
func (s *InMemorySubscriptionStore) SetInvoiceStore(store *InMemoryInvoiceStore) {
	s.invoiceStore = store
}

// SetCustomerStore lets MarkOverdueGatedSubscriptionsIncomplete resolve customer grace overrides.
func (s *InMemorySubscriptionStore) SetCustomerStore(store *InMemoryCustomerStore) {
	s.customerStore = store
}

// SetSettingsStore lets ListEnvironmentsForAutoCancellation read environment settings.
func (s *InMemorySubscriptionStore) SetSettingsStore(store *InMemorySettingsStore) {
	s.settingsStore = store
}

func (s *InMemorySubscriptionStore) ListEnvironmentsWithGatedActiveSubscriptions(ctx context.Context) ([]types.TenantEnvironment, error) {
	subs, err := s.InMemoryStore.List(ctx, nil, nil, nil)
	if err != nil {
		return nil, err
	}

	envs := lo.FilterMap(subs, func(sub *subscription.Subscription, _ int) (types.TenantEnvironment, bool) {
		return types.TenantEnvironment{TenantID: sub.TenantID, EnvironmentID: sub.EnvironmentID}, isGatedActive(sub)
	})
	return lo.Uniq(envs), nil
}

func (s *InMemorySubscriptionStore) ListEnvironmentsForAutoCancellation(ctx context.Context) ([]types.TenantEnvironment, error) {
	autoCancels := func(o *types.SettingsOverride) bool {
		return o != nil && o.SubscriptionConfig != nil && lo.FromPtr(o.SubscriptionConfig.AutoCancellationEnabled)
	}
	subs, err := s.InMemoryStore.List(ctx, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	envs := lo.FilterMap(subs, func(sub *subscription.Subscription, _ int) (types.TenantEnvironment, bool) {
		return types.TenantEnvironment{TenantID: sub.TenantID, EnvironmentID: sub.EnvironmentID},
			sub.Status == types.StatusPublished && autoCancels(sub.Settings)
	})
	if s.settingsStore != nil {
		configs, err := s.settingsStore.ListAllTenantEnvSettingsByKey(ctx, types.SettingKeySubscriptionConfig)
		if err != nil {
			return nil, err
		}
		for _, c := range configs {
			enabled, _ := c.Config["auto_cancellation_enabled"].(bool)
			if !enabled {
				continue
			}
			envs = append(envs, types.TenantEnvironment{TenantID: c.TenantID, EnvironmentID: c.EnvironmentID})
		}
	}
	if s.customerStore != nil {
		customers, err := s.customerStore.InMemoryStore.List(ctx, nil, nil, nil)
		if err != nil {
			return nil, err
		}
		envs = append(envs, lo.FilterMap(customers, func(c *customer.Customer, _ int) (types.TenantEnvironment, bool) {
			return types.TenantEnvironment{TenantID: c.TenantID, EnvironmentID: c.EnvironmentID},
				c.Status == types.StatusPublished && autoCancels(c.Settings)
		})...)
	}
	return lo.Uniq(envs), nil
}

func (s *InMemorySubscriptionStore) MarkOverdueGatedSubscriptionsIncomplete(ctx context.Context, asOf time.Time, graceDays int) ([]string, error) {
	if s.invoiceStore == nil {
		return nil, nil
	}
	tenantID, environmentID := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)

	invoices, err := s.invoiceStore.InMemoryStore.List(ctx, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	dueDates := make(map[string][]time.Time)
	for _, inv := range invoices {
		if inv.TenantID != tenantID || inv.EnvironmentID != environmentID || inv.SubscriptionID == nil || inv.DueDate == nil {
			continue
		}
		if inv.Status != types.StatusPublished ||
			inv.InvoiceType != types.InvoiceTypeSubscription ||
			inv.InvoiceStatus != types.InvoiceStatusFinalized ||
			inv.BillingReason != string(types.InvoiceBillingReasonSubscriptionCycle) ||
			!lo.Contains([]types.PaymentStatus{types.PaymentStatusPending, types.PaymentStatusFailed}, inv.PaymentStatus) ||
			!inv.AmountRemaining.IsPositive() {
			continue
		}
		if inv.DueDate.After(asOf) {
			continue
		}
		dueDates[*inv.SubscriptionID] = append(dueDates[*inv.SubscriptionID], *inv.DueDate)
	}

	subs, err := s.InMemoryStore.List(ctx, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, sub := range subs {
		if sub.TenantID != tenantID || sub.EnvironmentID != environmentID || !isGatedActive(sub) {
			continue
		}
		windowStart := asOf.AddDate(0, 0, -s.graceDays(ctx, sub, graceDays))
		if !lo.ContainsBy(dueDates[sub.ID], func(due time.Time) bool { return due.After(windowStart) }) {
			continue
		}
		updated := *sub
		updated.SubscriptionStatus = types.SubscriptionStatusIncomplete
		updated.UpdatedAt = asOf
		if err := s.InMemoryStore.Update(ctx, sub.ID, &updated); err != nil {
			return nil, err
		}
		ids = append(ids, sub.ID)
	}
	return ids, nil
}

func (s *InMemorySubscriptionStore) ListIDsForARRScope(ctx context.Context, scope types.ARRComputeScope, scopeID, cursor string, limit int) ([]string, error) {
	tenantID := types.GetTenantID(ctx)
	envID := types.GetEnvironmentID(ctx)

	all, err := s.InMemoryStore.List(ctx, nil, nil, nil)
	if err != nil {
		return nil, err
	}

	var ids []string
	for _, sub := range all {
		if sub == nil || sub.TenantID != tenantID || sub.EnvironmentID != envID {
			continue
		}
		if sub.Status != types.StatusPublished {
			continue
		}
		if cursor != "" && sub.ID <= cursor {
			continue
		}
		if !s.matchesARRScope(ctx, sub, scope, scopeID) {
			continue
		}
		ids = append(ids, sub.ID)
	}

	switch scope {
	case types.ARRComputeScopeCustomer, types.ARRComputeScopePlan, types.ARRComputeScopeAddon, types.ARRComputeScopePrice, types.ARRComputeScopeEnvironment:
	default:
		return nil, ierr.NewErrorf("unsupported ARR compute scope: %s", scope).
			WithHint("Scope must be customer, plan, addon, price, or environment").
			Mark(ierr.ErrValidation)
	}

	sort.Strings(ids)
	if limit > 0 && len(ids) > limit {
		ids = ids[:limit]
	}
	return ids, nil
}

func (s *InMemorySubscriptionStore) matchesARRScope(ctx context.Context, sub *subscription.Subscription, scope types.ARRComputeScope, scopeID string) bool {
	switch scope {
	case types.ARRComputeScopeCustomer:
		return sub.CustomerID == scopeID && sub.SubscriptionStatus != types.SubscriptionStatusDraft
	case types.ARRComputeScopePlan:
		return sub.PlanID == scopeID &&
			sub.SubscriptionStatus != types.SubscriptionStatusDraft &&
			sub.SubscriptionStatus != types.SubscriptionStatusCancelled
	case types.ARRComputeScopeAddon:
		if sub.SubscriptionStatus == types.SubscriptionStatusDraft || sub.SubscriptionStatus == types.SubscriptionStatusCancelled {
			return false
		}
		return s.hasAddonLineItem(ctx, sub.ID, scopeID)
	case types.ARRComputeScopePrice:
		if sub.SubscriptionStatus == types.SubscriptionStatusDraft {
			return false
		}
		return s.hasPriceLineItem(ctx, sub.ID, scopeID)
	case types.ARRComputeScopeEnvironment:
		return sub.SubscriptionStatus != types.SubscriptionStatusDraft
	default:
		return false
	}
}

func (s *InMemorySubscriptionStore) hasAddonLineItem(ctx context.Context, subID, addonID string) bool {
	items := s.lineItems[subID]
	if s.lineItemStore != nil {
		filter := types.NewNoLimitSubscriptionLineItemFilter()
		filter.SubscriptionIDs = []string{subID}
		if loaded, err := s.lineItemStore.List(ctx, filter); err == nil {
			items = loaded
		}
	}
	for _, li := range items {
		if li == nil || li.Status != types.StatusPublished {
			continue
		}
		if li.EntityType == types.SubscriptionLineItemEntityTypeAddon && li.EntityID == addonID {
			return true
		}
	}
	return false
}

func (s *InMemorySubscriptionStore) hasPriceLineItem(ctx context.Context, subID, priceID string) bool {
	items := s.lineItems[subID]
	if s.lineItemStore != nil {
		filter := types.NewNoLimitSubscriptionLineItemFilter()
		filter.SubscriptionIDs = []string{subID}
		if loaded, err := s.lineItemStore.List(ctx, filter); err == nil {
			items = loaded
		}
	}
	for _, li := range items {
		if li == nil || li.Status != types.StatusPublished {
			continue
		}
		if li.PriceID == priceID {
			return true
		}
	}
	return false
}

// graceDays mirrors the ent query's COALESCE: subscription override, then customer override, then the environment value.
func (s *InMemorySubscriptionStore) graceDays(ctx context.Context, sub *subscription.Subscription, envGraceDays int) int {
	if sub.Settings != nil && sub.Settings.SubscriptionConfig != nil && sub.Settings.SubscriptionConfig.GracePeriodDays != nil {
		return *sub.Settings.SubscriptionConfig.GracePeriodDays
	}
	if s.customerStore != nil {
		if cust, err := s.customerStore.Get(ctx, sub.CustomerID); err == nil &&
			cust.Settings != nil && cust.Settings.SubscriptionConfig != nil && cust.Settings.SubscriptionConfig.GracePeriodDays != nil {
			return *cust.Settings.SubscriptionConfig.GracePeriodDays
		}
	}
	return envGraceDays
}

func isGatedActive(sub *subscription.Subscription) bool {
	return sub.Status == types.StatusPublished &&
		sub.SubscriptionStatus == types.SubscriptionStatusActive &&
		types.PaymentBehavior(sub.PaymentBehavior).IsIncompleteType()
}

// Clear removes all data from the store
func (s *InMemorySubscriptionStore) Clear() {
	// Clear the base subscription store
	s.InMemoryStore.Clear()

	// Clear line items
	s.lineItems = make(map[string][]*subscription.SubscriptionLineItem)

	// Clear pauses
	s.pauses = make(map[string][]*subscription.SubscriptionPause)
	s.pauseByID = make(map[string]*subscription.SubscriptionPause)
}
