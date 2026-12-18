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
	span := StartRepositorySpan(ctx, "subscription_line_item", "load_plan_lines", map[string]any{
		"tenant_id": types.GetTenantID(ctx), "environment_id": types.GetEnvironmentID(ctx), "subscription_count": len(owners),
	})
	defer FinishSpan(span)

	plans := map[string]string{}
	for _, owner := range owners {
		if owner.PricingMode == types.SubscriptionPricingLatest {
			plans[owner.PlanID] = ""
		}
	}
	if len(plans) == 0 {
		SetSpanSuccess(span)
		return nil
	}
	tenant, env := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	ids := lo.Keys(plans)
	planRows, err := client.Plan.Query().
		Where(plan.TenantID(tenant), plan.EnvironmentID(env), plan.IDIn(ids...), plan.Status(string(types.StatusPublished))).
		Select(plan.FieldID, plan.FieldName).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).WithHint("Failed to load charge plans").Mark(ierr.ErrDatabase)
	}
	for _, p := range planRows {
		plans[p.ID] = p.Name
	}
	query := client.Price.Query().Where(
		price.TenantID(tenant),
		price.EnvironmentID(env),
		price.Status(string(types.StatusPublished)),
		price.EntityType(types.PRICE_ENTITY_TYPE_PLAN),
		price.EntityIDIn(ids...),
	)
	if from != nil && !from.IsZero() {
		query = query.Where(price.Or(price.EndDateIsNil(), price.EndDateGT(*from)))
	}
	rows, err := query.All(ctx)
	if err != nil {
		SetSpanError(span, err)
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
		meterRows, err := client.Meter.Query().
			Where(meter.TenantID(tenant), meter.EnvironmentID(env), meter.IDIn(lo.Keys(meters)...), meter.Status(string(types.StatusPublished))).
			Select(meter.FieldID, meter.FieldName).
			All(ctx)
		if err != nil {
			SetSpanError(span, err)
			return ierr.WithError(err).WithHint("Failed to load charge meters").Mark(ierr.ErrDatabase)
		}
		for _, m := range meterRows {
			meters[m.ID] = m.Name
		}
	}
	for i, owner := range owners {
		if owner.PricingMode != types.SubscriptionPricingLatest {
			continue
		}
		items, err := owner.ResolvePlanLines(prices[owner.PlanID], plans[owner.PlanID], meters)
		if err != nil {
			SetSpanError(span, err)
			return err
		}
		owners[i] = subscription.NewSubscriptionBuilder(owner).WithLineItems(items).Build()
	}
	SetSpanSuccess(span)
	return nil
}

// Resolve the requested ID against the scoped subscription before exposing its history.
func (r *subscriptionLineItemRepository) lookupPlanLine(ctx context.Context, ownerID, id string) (*subscription.SubscriptionLineItem, []*subscription.SubscriptionLineItem, error) {
	span := StartRepositorySpan(ctx, "subscription_line_item", "lookup_plan_line", map[string]any{"subscription_id": ownerID, "line_item_id": id})
	defer FinishSpan(span)
	f := types.NewNoLimitSubscriptionLineItemFilter()
	f.SubscriptionIDs = []string{ownerID}
	items, err := r.findPlanLines(ctx, f)
	if err != nil {
		SetSpanError(span, err)
		return nil, nil, err
	}
	for _, item := range items {
		if item.ID == id {
			SetSpanSuccess(span)
			return item, items, nil
		}
	}
	err = ierr.NewError("subscription line item not found").Mark(ierr.ErrNotFound)
	SetSpanError(span, err)
	return nil, nil, err
}

func planLineOwners(ctx context.Context, c *ent.Client, f *types.SubscriptionLineItemFilter) *ent.SubscriptionQuery {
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
	if periods := f.PlanLineOwnerPeriods(); len(periods) > 0 {
		q.Where(sub.BillingPeriodIn(periods...))
	}
	if len(f.SubscriptionIDs) == 0 && len(f.SubscriptionLineItemIDs) == 0 && (len(f.PriceIDs) > 0 || len(f.MeterIDs) > 0) {
		q.Where(func(sel *sql.Selector) {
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
			sel.Where(sql.In(sel.C(sub.FieldPlanID), rates))
		})
	}
	return q
}

// Fetch one extra owner to reject a broad search before loading any price schedules.
// A line limit cannot bound this work when none of the projected charges match.
func (r *subscriptionLineItemRepository) findPlanLines(ctx context.Context, f *types.SubscriptionLineItemFilter) ([]*subscription.SubscriptionLineItem, error) {
	span := StartRepositorySpan(ctx, "subscription_line_item", "find_plan_lines", map[string]any{
		"subscription_ids": f.SubscriptionIDs, "tenant_id": types.GetTenantID(ctx), "environment_id": types.GetEnvironmentID(ctx),
	})
	defer FinishSpan(span)
	if len(f.AddonAssociationIDs) > 0 || f.EntityType != nil && *f.EntityType != types.SubscriptionLineItemEntityTypePlan ||
		f.GetStatus() != "" && f.GetStatus() != string(types.StatusPublished) {
		SetSpanSuccess(span)
		return nil, nil
	}
	c := r.client.Reader(ctx)
	q := planLineOwners(ctx, c, f)
	rows, err := q.Limit(types.PlanLineOwnerLimit + 1).All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return nil, ierr.WithError(err).WithHint("Failed to load plan-priced subscriptions").Mark(ierr.ErrDatabase)
	}
	if len(rows) == 0 {
		SetSpanSuccess(span)
		return nil, nil
	}
	if err := types.ValidatePlanLineScope(len(rows)); err != nil {
		SetSpanError(span, err)
		return nil, err
	}
	owners := subscription.FromEntList(rows)
	from, err := planReadStart(owners, f)
	if err != nil {
		SetSpanError(span, err)
		return nil, err
	}
	if err := loadPlanLines(ctx, c, owners, from); err != nil {
		SetSpanError(span, err)
		return nil, err
	}
	var found []*subscription.SubscriptionLineItem
	for _, owner := range owners {
		for _, item := range owner.LineItems {
			if item.MatchesPlanFilter(f) {
				found = append(found, item)
			}
		}
	}
	SetSpanSuccess(span)
	return found, nil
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

func needsChargeSearch(f *types.SubscriptionLineItemFilter) bool {
	return len(f.Filters) > 0 || len(f.Sort) > 0 || f.GetSort() != "created_at" && f.GetSort() != "id" && f.GetSort() != ""
}

// Use a single relation for cross-subscription searches. PostgreSQL applies the
// same predicates, ordering and page boundary to real and projected rows.
func withPlanLines(ctx context.Context, query SubscriptionLineItemQuery, items []*subscription.SubscriptionLineItem) (SubscriptionLineItemQuery, error) {
	if len(items) == 0 {
		return query, nil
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
	tenant, env := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	return query.Where(func(sel *sql.Selector) {
		stored := sel.New().From(sql.Table(subscriptionlineitem.Table))
		subscriptionlineitem.TenantID(tenant)(stored)
		subscriptionlineitem.EnvironmentID(env)(stored)
		projected := sel.New().FromExpr(sql.ExprFunc(func(b *sql.Builder) {
			b.WriteString("jsonb_populate_recordset(NULL::subscription_line_items, ").Arg(string(data)).WriteString("::jsonb)")
		}))
		sel.From(stored.UnionAll(projected).As(subscriptionlineitem.Table))
	}), nil
}
