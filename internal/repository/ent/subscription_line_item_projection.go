package ent

import (
	"context"
	"encoding/json"
	"time"

	"entgo.io/ent/dialect/sql"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/meter"
	"github.com/flexprice/flexprice/ent/plan"
	"github.com/flexprice/flexprice/ent/predicate"
	"github.com/flexprice/flexprice/ent/price"
	sub "github.com/flexprice/flexprice/ent/subscription"
	"github.com/flexprice/flexprice/ent/subscriptionlineitem"
	domainprice "github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// loadLineItemsFromPlanPrices reads one set of rate versions per plan, even on a page of subscriptions.
// from is the service window's lower bound, never the wall clock.
func loadLineItemsFromPlanPrices(ctx context.Context, client *ent.Client, owners []*subscription.Subscription, from *time.Time) error {
	span, ctx := startRepositorySpanWithContext(ctx, "subscription_line_item", "load_line_items_from_plan_prices", map[string]any{
		"tenant_id":          types.GetTenantID(ctx),
		"environment_id":     types.GetEnvironmentID(ctx),
		"subscription_count": len(owners),
	})
	defer FinishSpan(span)

	planNames := map[string]string{}
	for _, owner := range owners {
		if owner.PricingMode == types.SubscriptionPricingLatest {
			planNames[owner.PlanID] = ""
		}
	}

	if len(planNames) == 0 {
		SetSpanSuccess(span)
		return nil
	}

	tenant, env := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	planIDs := lo.Keys(planNames)
	query := client.Price.Query().Where(
		price.TenantID(tenant), price.EnvironmentID(env),
		price.Status(string(types.StatusPublished)),
		price.EntityType(types.PRICE_ENTITY_TYPE_PLAN),
		price.EntityIDIn(planIDs...),
	)
	if from != nil && !from.IsZero() {
		query = query.Where(price.Or(price.EndDateIsNil(), price.EndDateGT(*from)))
	}

	rows, err := query.All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).WithHint("Failed to load plan price schedule").Mark(ierr.ErrDatabase)
	}

	if len(rows) > 0 {
		planRows, err := client.Plan.Query().Where(
			plan.TenantID(tenant), plan.EnvironmentID(env),
			plan.Status(string(types.StatusPublished)),
			plan.IDIn(planIDs...),
		).
			Select(plan.FieldID, plan.FieldName).
			All(ctx)
		if err != nil {
			SetSpanError(span, err)
			return ierr.WithError(err).WithHint("Failed to load charge plans").Mark(ierr.ErrDatabase)
		}

		for _, p := range planRows {
			planNames[p.ID] = p.Name
		}
	}

	pricesByPlan := map[string][]*domainprice.Price{}
	meterNames := map[string]string{}
	for _, row := range rows {
		p := domainprice.FromEnt(row)
		pricesByPlan[p.EntityID] = append(pricesByPlan[p.EntityID], p)
		if p.MeterID != "" {
			meterNames[p.MeterID] = ""
		}
	}

	if len(meterNames) > 0 {
		meterRows, err := client.Meter.Query().Where(
			meter.TenantID(tenant), meter.EnvironmentID(env),
			meter.Status(string(types.StatusPublished)),
			meter.IDIn(lo.Keys(meterNames)...),
		).
			Select(meter.FieldID, meter.FieldName).
			All(ctx)
		if err != nil {
			SetSpanError(span, err)
			return ierr.WithError(err).WithHint("Failed to load charge meters").Mark(ierr.ErrDatabase)
		}

		for _, m := range meterRows {
			meterNames[m.ID] = m.Name
		}
	}

	closed, err := loadClosedPlanCharges(ctx, client, owners, from)
	if err != nil {
		SetSpanError(span, err)
		return err
	}

	for i, owner := range owners {
		if owner.PricingMode != types.SubscriptionPricingLatest {
			continue
		}

		items, err := owner.LineItemsFromPlanPrices(pricesByPlan[owner.PlanID], planNames[owner.PlanID], meterNames)
		if err != nil {
			SetSpanError(span, err)
			return err
		}
		items = append(closed[owner.ID], items...)
		owners[i] = subscription.NewSubscriptionBuilder(owner).WithLineItems(items).Build()
	}

	SetSpanSuccess(span)
	return nil
}

// closedByPlanChange matches the stored rows that keep the ID they had while they were resolved from
// plan prices. Every other plan row of a Latest subscription is a copy kept by sync.
func closedByPlanChange() predicate.SubscriptionLineItem {
	return func(lines *sql.Selector) {
		lines.Where(sql.HasPrefix(lines.C(subscriptionlineitem.FieldID), subscription.ProjectedLineItemIDPrefix))
	}
}

// loadClosedPlanCharges reads the charges that plan changes ended, by subscription. The plans they
// came from no longer drive the subscription, so later edits there cannot reprice what was used.
// A plan change can commit after owners were loaded. The charges it ended started under the owner's plan,
// which still projects them, so only charges from before that plan are returned.
func loadClosedPlanCharges(ctx context.Context, client *ent.Client, owners []*subscription.Subscription, from *time.Time) (map[string][]*subscription.SubscriptionLineItem, error) {
	planStarts := make(map[string]time.Time)
	for _, owner := range owners {
		if owner.PricingMode == types.SubscriptionPricingLatest && owner.PlanStartedAt != nil {
			planStarts[owner.ID] = *owner.PlanStartedAt
		}
	}
	if len(planStarts) == 0 {
		return nil, nil
	}
	ids := lo.Keys(planStarts)

	span, ctx := startRepositorySpanWithContext(ctx, "subscription_line_item", "load_closed_plan_charges", map[string]any{
		"tenant_id":          types.GetTenantID(ctx),
		"environment_id":     types.GetEnvironmentID(ctx),
		"subscription_count": len(ids),
	})
	defer FinishSpan(span)

	tenant, env := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	query := client.SubscriptionLineItem.Query().Where(
		subscriptionlineitem.TenantID(tenant), subscriptionlineitem.EnvironmentID(env),
		subscriptionlineitem.Status(string(types.StatusPublished)),
		subscriptionlineitem.SubscriptionIDIn(ids...),
		closedByPlanChange(),
	)
	if from != nil && !from.IsZero() {
		query = query.Where(subscriptionlineitem.EndDateGT(*from))
	}

	rows, err := query.Order(ent.Asc(subscriptionlineitem.FieldStartDate, subscriptionlineitem.FieldID)).All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to load charges from earlier plans").Mark(ierr.ErrDatabase)
	}

	rows = lo.Filter(rows, func(row *ent.SubscriptionLineItem, _ int) bool {
		return lo.FromPtr(row.StartDate).Before(planStarts[row.SubscriptionID])
	})

	// The price may have been archived since: it still rates the usage it covered.
	priceIDs := lo.Uniq(lo.Map(rows, func(row *ent.SubscriptionLineItem, _ int) string { return row.PriceID }))
	rates, err := client.Price.Query().Where(price.TenantID(tenant), price.EnvironmentID(env), price.IDIn(priceIDs...)).All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to load prices from earlier plans").Mark(ierr.ErrDatabase)
	}

	ratesByID := lo.KeyBy(rates, func(rate *ent.Price) string { return rate.ID })
	closed := make(map[string][]*subscription.SubscriptionLineItem, len(ids))
	for _, row := range rows {
		rate := ratesByID[row.PriceID]
		if rate == nil {
			err := ierr.NewError("missing price for an earlier plan charge").
				WithHint("Restore the price history before reading this subscription.").
				WithReportableDetails(map[string]any{"subscription_id": row.SubscriptionID, "price_id": row.PriceID}).
				Mark(ierr.ErrDatabase)
			SetSpanError(span, err)
			return nil, err
		}

		item := subscription.SubscriptionLineItemFromEnt(row)
		item.Price = domainprice.FromEnt(rate)
		closed[row.SubscriptionID] = append(closed[row.SubscriptionID], item)
	}

	SetSpanSuccess(span)
	return closed, nil
}

// Resolve the requested ID against the scoped subscription before exposing its history.
func (r *subscriptionLineItemRepository) lookupProjectedLineItem(ctx context.Context, ownerID, id string) (*subscription.SubscriptionLineItem, []*subscription.SubscriptionLineItem, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "subscription_line_item", "lookup_projected_line_item", map[string]any{
		"subscription_id": ownerID,
		"line_item_id":    id,
	})
	defer FinishSpan(span)

	f := types.NewNoLimitSubscriptionLineItemFilter()
	f.SubscriptionIDs = []string{ownerID}
	owners, err := r.listLatestSubscriptionsWithLineItems(ctx, f)
	if err != nil {
		SetSpanError(span, err)
		return nil, nil, err
	}

	if len(owners) == 1 {
		for _, item := range owners[0].LineItems {
			if item.ID == id {
				SetSpanSuccess(span)
				return item, owners[0].LineItems, nil
			}
		}
	}

	err = ierr.NewError("subscription line item not found").Mark(ierr.ErrNotFound)
	SetSpanError(span, err)
	return nil, nil, err
}

func latestSubscriptionQuery(ctx context.Context, c *ent.Client, f *types.SubscriptionLineItemFilter) *ent.SubscriptionQuery {
	tenant, env := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	q := c.Subscription.Query().Where(
		sub.TenantID(tenant),
		sub.EnvironmentID(env),
		sub.Status(string(types.StatusPublished)),
		sub.PricingModeEQ(types.SubscriptionPricingLatest),
	)
	if len(f.SubscriptionIDs) > 0 {
		q.Where(sub.IDIn(f.SubscriptionIDs...))
	}

	if len(f.CustomerIDs) > 0 {
		q.Where(sub.CustomerIDIn(f.CustomerIDs...))
	}

	if len(f.EntityIDs) > 0 {
		q.Where(sub.Or(sub.PlanIDIn(f.EntityIDs...), hasClosedPlanCharge(ctx, f)))
	}

	if len(f.Currencies) > 0 {
		q.Where(sub.CurrencyIn(f.Currencies...))
	}

	if periods := f.SubscriptionBillingPeriods(); len(periods) > 0 {
		q.Where(sub.BillingPeriodIn(periods...))
	}

	if f.FiltersSubscriptionsByPrice() {
		q.Where(sub.Or(matchesPlanPriceFilter(ctx, f), hasClosedPlanCharge(ctx, f)))
	}

	return q
}

// hasClosedPlanCharge finds subscriptions by a plan, price or meter they were billed on before a plan change.
func hasClosedPlanCharge(ctx context.Context, f *types.SubscriptionLineItemFilter) predicate.Subscription {
	where := []predicate.SubscriptionLineItem{
		subscriptionlineitem.TenantID(types.GetTenantID(ctx)),
		subscriptionlineitem.EnvironmentID(types.GetEnvironmentID(ctx)),
		subscriptionlineitem.Status(string(types.StatusPublished)),
		closedByPlanChange(),
	}
	if len(f.EntityIDs) > 0 {
		where = append(where, subscriptionlineitem.EntityIDIn(f.EntityIDs...))
	}
	if len(f.PriceIDs) > 0 {
		where = append(where, subscriptionlineitem.PriceIDIn(f.PriceIDs...))
	}
	if len(f.MeterIDs) > 0 {
		where = append(where, subscriptionlineitem.MeterIDIn(f.MeterIDs...))
	}

	return sub.And(sub.PlanStartedAtNotNil(), sub.HasLineItemsWith(where...))
}

// Mirror Subscription.MatchesPlanPrice before paginating line-item searches and ARR recomputations.
func matchesPlanPriceFilter(ctx context.Context, f *types.SubscriptionLineItemFilter) predicate.Subscription {
	tenant, env := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)

	return func(sel *sql.Selector) {
		rates := sel.New().Select(price.FieldEntityID).From(sql.Table(price.Table))
		price.TenantID(tenant)(rates)
		price.EnvironmentID(env)(rates)
		price.Status(string(types.StatusPublished))(rates)
		price.EntityType(types.PRICE_ENTITY_TYPE_PLAN)(rates)

		if len(f.PriceIDs) > 0 {
			price.IDIn(f.PriceIDs...)(rates)
		}
		if len(f.MeterIDs) > 0 {
			price.MeterIDIn(f.MeterIDs...)(rates)
		}

		rates.Where(sql.ColumnsEQ(rates.C(price.FieldEntityID), sel.C(sub.FieldPlanID)))
		rates.Where(sql.ColumnsEQ(sql.Lower(rates.C(price.FieldCurrency)), sql.Lower(sel.C(sub.FieldCurrency))))

		priceCount := "GREATEST(" + rates.C(price.FieldBillingPeriodCount) + ", 1)"
		subCount := "GREATEST(" + sel.C(sub.FieldBillingPeriodCount) + ", 1)"
		sameSchedule := sql.And(
			sql.ColumnsEQ(rates.C(price.FieldBillingPeriod), sel.C(sub.FieldBillingPeriod)),
			sql.ColumnsEQ(priceCount, subCount),
		)
		rates.Where(sql.Or(sql.EQ(rates.C(price.FieldBillingPeriod), types.BILLING_PERIOD_ONETIME), sameSchedule))
		sel.Where(sql.Exists(rates))
	}
}

// Fetch one extra owner to reject a broad search before loading any price schedules.
// A line limit cannot bound this work when none of the projected charges match.
func (r *subscriptionLineItemRepository) listLatestSubscriptionsWithLineItems(ctx context.Context, f *types.SubscriptionLineItemFilter) ([]*subscription.Subscription, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "subscription_line_item", "list_latest_subscriptions_with_line_items", map[string]any{
		"subscription_count": len(f.SubscriptionIDs),
		"tenant_id":          types.GetTenantID(ctx),
		"environment_id":     types.GetEnvironmentID(ctx),
	})
	defer FinishSpan(span)

	if !f.IncludesProjectedLineItems() {
		SetSpanSuccess(span)
		return nil, nil
	}

	c := r.client.Reader(ctx)
	q := latestSubscriptionQuery(ctx, c, f)
	if len(f.SubscriptionLineItemIDs) > 0 {
		var ownerIDs []string
		for _, id := range f.SubscriptionLineItemIDs {
			if ownerID := subscription.ProjectedLineItemOwnerID(id); ownerID != "" {
				ownerIDs = append(ownerIDs, ownerID)
			}
		}
		if len(ownerIDs) == 0 {
			SetSpanSuccess(span)
			return nil, nil
		}
		q.Where(sub.IDIn(lo.Uniq(ownerIDs)...))
	}

	rows, err := q.Limit(types.MaxSubscriptionsPerProjection+1).
		Select(
			sub.FieldID, sub.FieldCustomerID, sub.FieldPlanID, sub.FieldPricingMode,
			sub.FieldTenantID, sub.FieldEnvironmentID, sub.FieldStatus, sub.FieldCurrency,
			sub.FieldCreatedAt, sub.FieldCreatedBy, sub.FieldUpdatedAt, sub.FieldUpdatedBy,
			sub.FieldStartDate, sub.FieldEndDate, sub.FieldTimezone, sub.FieldPlanStartedAt, sub.FieldCurrentPeriodStart,
			sub.FieldBillingPeriod, sub.FieldBillingPeriodCount, sub.FieldBillingAnchor, sub.FieldProrationBehavior,
		).All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to load plan-priced subscriptions").Mark(ierr.ErrDatabase)
	}

	if len(rows) == 0 {
		SetSpanSuccess(span)
		return nil, nil
	}

	if err := types.ValidateLineItemProjectionScope(len(rows)); err != nil {
		SetSpanError(span, err)
		return nil, err
	}

	owners := subscription.FromEntList(rows)
	from, err := earliestBillingPeriodStart(owners, f)
	if err != nil {
		SetSpanError(span, err)
		return nil, err
	}

	if err := loadLineItemsFromPlanPrices(ctx, c, owners, from); err != nil {
		SetSpanError(span, err)
		return nil, err
	}

	SetSpanSuccess(span)
	return owners, nil
}

func earliestBillingPeriodStart(owners []*subscription.Subscription, f *types.SubscriptionLineItemFilter) (*time.Time, error) {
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

// Sync still maintains stored usage rows during rollout. Hide them before
// combining stored and projected lines so they cannot be counted or billed twice.
func visibleStoredLineItem(ctx context.Context) predicate.SubscriptionLineItem {
	tenant, env := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	return func(lines *sql.Selector) {
		owners := sql.Table(sub.Table)
		latest := lines.New().Select(owners.C(sub.FieldID)).From(owners).
			Where(sql.ColumnsEQ(owners.C(sub.FieldID), lines.C(subscriptionlineitem.FieldSubscriptionID)))
		sub.TenantID(tenant)(latest)
		sub.EnvironmentID(env)(latest)
		sub.PricingModeEQ(types.SubscriptionPricingLatest)(latest)
		lines.Where(sql.NotExists(latest))
	}
}

// Use a single relation for cross-subscription searches. PostgreSQL applies the
// same predicates, ordering and page boundary to real and projected rows.
func withProjectedLineItems(ctx context.Context, query SubscriptionLineItemQuery, items []*subscription.SubscriptionLineItem) (SubscriptionLineItemQuery, error) {
	if len(items) == 0 {
		return query.Where(visibleStoredLineItem(ctx)), nil
	}

	type record struct {
		subscription.SubscriptionLineItem
		EndDate *time.Time `json:"end_date"`
	}

	records := make([]record, len(items))
	for i, item := range items {
		records[i].SubscriptionLineItem = *item
		records[i].Price = nil
		records[i].Meter = nil
		if !item.EndDate.IsZero() {
			records[i].EndDate = &item.EndDate
		}
	}

	data, err := json.Marshal(records)
	if err != nil {
		return nil, ierr.WithError(err).WithHint("Failed to prepare plan charges").Mark(ierr.ErrDatabase)
	}

	recordsJSON := string(data)
	tenant, env := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	return query.Where(func(sel *sql.Selector) {
		stored := sel.New().From(sql.Table(subscriptionlineitem.Table))
		subscriptionlineitem.TenantID(tenant)(stored)
		subscriptionlineitem.EnvironmentID(env)(stored)
		visibleStoredLineItem(ctx)(stored)
		projected := sel.New().FromExpr(sql.ExprFunc(func(b *sql.Builder) {
			b.WriteString("jsonb_populate_recordset(NULL::subscription_line_items, ").Arg(recordsJSON).WriteString("::jsonb)")
		}))
		sel.From(stored.UnionAll(projected).As(subscriptionlineitem.Table))
	}), nil
}
