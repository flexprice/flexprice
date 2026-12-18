package ent

import (
	"context"
	"encoding/json"
	"time"

	"entgo.io/ent/dialect/sql"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/meter"
	"github.com/flexprice/flexprice/ent/plan"
	"github.com/flexprice/flexprice/ent/price"
	sub "github.com/flexprice/flexprice/ent/subscription"
	"github.com/flexprice/flexprice/ent/subscriptionlineitem"
	domainprice "github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// loadPlanLines reads one set of rate versions per plan, even on a page of subscriptions.
// from is the service window's lower bound, never the wall clock.
func loadPlanLines(ctx context.Context, client *ent.Client, owners []*subscription.Subscription, from *time.Time) error {
	plans := map[string]string{}
	for _, owner := range owners {
		if owner.PricingMode == types.SubscriptionPricingLatest {
			plans[owner.PlanID] = ""
		}
	}
	if len(plans) == 0 {
		return nil
	}
	tenant, env := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	ids := lo.Keys(plans)
	planRows, err := client.Plan.Query().Where(plan.TenantID(tenant), plan.EnvironmentID(env), plan.IDIn(ids...)).Select(plan.FieldID, plan.FieldName).All(ctx)
	if err != nil {
		return ierr.WithError(err).WithHint("Failed to load charge plans").Mark(ierr.ErrDatabase)
	}
	for _, p := range planRows {
		plans[p.ID] = p.Name
	}
	query := client.Price.Query().Where(price.TenantID(tenant), price.EnvironmentID(env), price.EntityType(types.PRICE_ENTITY_TYPE_PLAN), price.EntityIDIn(ids...), price.Status(string(types.StatusPublished)))
	if from != nil && !from.IsZero() {
		query = query.Where(price.Or(price.EndDateIsNil(), price.EndDateGT(*from)))
	}
	rows, err := query.All(ctx)
	if err != nil {
		return ierr.WithError(err).WithHint("Failed to load plan price schedule").Mark(ierr.ErrDatabase)
	}
	prices := map[string][]*domainprice.Price{}
	meters := map[string]string{}
	for _, row := range rows {
		p := domainprice.FromEnt(row)
		prices[p.EntityID] = append(prices[p.EntityID], p)
		if p.MeterID != "" {
			meters[p.MeterID] = ""
		}
	}
	if len(meters) > 0 {
		meterRows, err := client.Meter.Query().Where(meter.TenantID(tenant), meter.EnvironmentID(env), meter.IDIn(lo.Keys(meters)...)).Select(meter.FieldID, meter.FieldName).All(ctx)
		if err != nil {
			return ierr.WithError(err).WithHint("Failed to load charge meters").Mark(ierr.ErrDatabase)
		}
		for _, m := range meterRows {
			meters[m.ID] = m.Name
		}
	}
	for _, owner := range owners {
		if owner.PricingMode != types.SubscriptionPricingLatest {
			continue
		}
		items, err := owner.ResolvePlanLines(prices[owner.PlanID], plans[owner.PlanID], meters)
		if err != nil {
			return err
		}
		owner.LineItems = items
	}
	return nil
}

func (r *subscriptionLineItemRepository) planLineHistory(ctx context.Context, id string) ([]*subscription.SubscriptionLineItem, error) {
	f := types.NewNoLimitSubscriptionLineItemFilter()
	f.SubscriptionIDs = []string{subscription.PlanLineOwner(id)}
	items, _, err := r.findPlanLines(ctx, f)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		if item.ID == id {
			root := item.Price.GetRootPriceID()
			return lo.Filter(items, func(i *subscription.SubscriptionLineItem, _ int) bool { return i.Price.GetRootPriceID() == root }), nil
		}
	}
	return nil, ierr.NewError("subscription line item not found").Mark(ierr.ErrNotFound)
}

func planLineOwners(ctx context.Context, c *ent.Client, f *types.SubscriptionLineItemFilter) *ent.SubscriptionQuery {
	tenant, env := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	q := c.Subscription.Query().Where(sub.TenantID(tenant), sub.EnvironmentID(env), sub.Status(string(types.StatusPublished)), sub.PricingModeEQ(types.SubscriptionPricingLatest))
	if len(f.SubscriptionIDs) > 0 {
		q.Where(sub.IDIn(f.SubscriptionIDs...))
	}
	if len(f.SubscriptionLineItemIDs) > 0 {
		owners := []string{}
		for _, id := range f.SubscriptionLineItemIDs {
			if owner := subscription.PlanLineOwner(id); owner != "" {
				owners = append(owners, owner)
			}
		}
		q.Where(sub.IDIn(owners...))
	}
	if len(f.CustomerIDs) > 0 {
		q.Where(sub.CustomerIDIn(f.CustomerIDs...))
	}
	if len(f.EntityIDs) > 0 {
		q.Where(sub.PlanIDIn(f.EntityIDs...))
	}
	if len(f.Currencies) > 0 {
		q.Where(sub.CurrencyIn(f.Currencies...))
	}
	return q
}

// findPlanLines keeps global searches bounded by one owner page plus the requested
// prefix. Billing supplies subscription IDs and never walks a plan's subscribers.
func (r *subscriptionLineItemRepository) findPlanLines(ctx context.Context, f *types.SubscriptionLineItemFilter) ([]*subscription.SubscriptionLineItem, int, error) {
	if len(f.AddonAssociationIDs) > 0 || f.EntityType != nil && *f.EntityType != types.SubscriptionLineItemEntityTypePlan ||
		f.GetStatus() != "" && f.GetStatus() != string(types.StatusPublished) {
		return nil, 0, nil
	}
	c := r.client.Writer(ctx)
	q := planLineOwners(ctx, c, f)
	if err := narrowChargePlans(ctx, c, q, f); err != nil {
		return nil, 0, err
	}
	base := q.Clone()
	const batch = 500
	var found []*subscription.SubscriptionLineItem
	count := 0
	for {
		rows, err := q.Clone().Order(ent.Asc(sub.FieldID)).Limit(batch).All(ctx)
		if err != nil {
			return nil, 0, ierr.WithError(err).WithHint("Failed to load plan-priced subscriptions").Mark(ierr.ErrDatabase)
		}
		if len(rows) == 0 {
			break
		}
		owners := subscription.FromEntList(rows)
		from, err := planReadStart(owners, f)
		if err != nil {
			return nil, 0, err
		}
		if err := loadPlanLines(ctx, c, owners, from); err != nil {
			return nil, 0, err
		}
		previous := len(found)
		found = appendMatchingCharges(found, owners, f)
		if needsChargeSearch(f) && len(found) > previous {
			found, err = r.searchCharges(ctx, found, f)
			if err != nil {
				return nil, 0, err
			}
		}
		count += len(found) - previous
		if !f.IsUnlimited() && len(found) > f.GetLimit()+f.GetOffset() {
			if !needsChargeSearch(f) {
				subscription.SortPlanLines(found, f)
			}
			found = found[:f.GetLimit()+f.GetOffset()]
		}
		if len(rows) < batch {
			break
		}
		q = base.Clone().Where(sub.IDGT(rows[len(rows)-1].ID))
	}
	return found, count, nil
}

func narrowChargePlans(ctx context.Context, c *ent.Client, q *ent.SubscriptionQuery, f *types.SubscriptionLineItemFilter) error {
	if len(f.SubscriptionIDs) > 0 || len(f.SubscriptionLineItemIDs) > 0 || len(f.PriceIDs) == 0 && len(f.MeterIDs) == 0 {
		return nil
	}
	pq := c.Price.Query().Where(price.TenantID(types.GetTenantID(ctx)), price.EnvironmentID(types.GetEnvironmentID(ctx)), price.EntityType(types.PRICE_ENTITY_TYPE_PLAN))
	if len(f.PriceIDs) > 0 {
		pq.Where(price.IDIn(f.PriceIDs...))
	}
	if len(f.MeterIDs) > 0 {
		pq.Where(price.MeterIDIn(f.MeterIDs...))
	}
	ids, err := pq.Select(price.FieldEntityID).Strings(ctx)
	if err != nil {
		return ierr.WithError(err).Mark(ierr.ErrDatabase)
	}
	q.Where(sub.PlanIDIn(ids...))
	return nil
}

func planReadStart(owners []*subscription.Subscription, f *types.SubscriptionLineItemFilter) (*time.Time, error) {
	if !f.ActiveFilter || f.CurrentPeriodStart == nil {
		return nil, nil
	}
	lower := *f.CurrentPeriodStart
	for _, owner := range owners {
		grid, err := types.NewBillingPeriodGrid(owner.BillingAnchor, owner.BillingPeriod, max(owner.BillingPeriodCount, 1), owner.Timezone)
		if err != nil {
			return nil, err
		}
		if t := types.FullBillingPeriod(*f.CurrentPeriodStart, grid).Start; t.Before(lower) {
			lower = t
		}
	}
	return &lower, nil
}

func appendMatchingCharges(found []*subscription.SubscriptionLineItem, owners []*subscription.Subscription, f *types.SubscriptionLineItemFilter) []*subscription.SubscriptionLineItem {
	for _, owner := range owners {
		for _, item := range owner.LineItems {
			if item.MatchesPlanFilter(f) {
				found = append(found, item)
			}
		}
	}
	return found
}

func needsChargeSearch(f *types.SubscriptionLineItemFilter) bool {
	return len(f.Filters) > 0 || len(f.Sort) > 0 || f.GetSort() != "created_at" && f.GetSort() != "id" && f.GetSort() != ""
}

// Run the existing DSL over a bounded page of projected records so nulls,
// decimal comparisons and text ordering use the same rules as stored rows.
func (r *subscriptionLineItemRepository) searchCharges(ctx context.Context, items []*subscription.SubscriptionLineItem, f *types.SubscriptionLineItemFilter) ([]*subscription.SubscriptionLineItem, error) {
	type record struct {
		subscription.SubscriptionLineItem
		EndDate *time.Time `json:"end_date"`
	}
	records := make([]record, len(items))
	byID := make(map[string]*subscription.SubscriptionLineItem, len(items))
	for i, item := range items {
		byID[item.ID] = item
		records[i].SubscriptionLineItem = *item
		records[i].Price = nil
		records[i].Meter = nil
		if !item.EndDate.IsZero() {
			records[i].EndDate = &item.EndDate
		}
	}
	data, err := json.Marshal(records)
	if err != nil {
		return nil, ierr.WithError(err).Mark(ierr.ErrDatabase)
	}
	query := r.client.Writer(ctx).SubscriptionLineItem.Query().Unique(false)
	query = ApplyBaseFilters(ctx, query, f, r.queryOpts)
	query = ApplySorting(query, f, r.queryOpts)
	query, err = r.queryOpts.applyEntityQueryOptions(ctx, &types.SubscriptionLineItemFilter{Filters: f.Filters, Sort: f.Sort}, query)
	if err != nil {
		return nil, err
	}
	query = r.queryOpts.ApplySortFilter(query, subscriptionlineitem.FieldID, f.GetOrder())
	// Replace the source last, after Ent has resolved all qualified column names.
	query.Order(func(s *sql.Selector) {
		s.FromExpr(sql.ExprFunc(func(b *sql.Builder) {
			b.WriteString("jsonb_populate_recordset(NULL::subscription_line_items, ").Arg(string(data)).WriteString("::jsonb) AS subscription_line_items")
		}))
	})
	ids, err := query.Select(subscriptionlineitem.FieldID).Strings(ctx)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to search plan charges").Mark(ierr.ErrDatabase)
	}
	result := make([]*subscription.SubscriptionLineItem, 0, len(ids))
	for _, id := range ids {
		result = append(result, byID[id])
	}
	return result, nil
}
