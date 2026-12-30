package ent

import (
	"context"
	"fmt"
	"strings"

	"github.com/lib/pq"
	"github.com/samber/lo"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/predicate"
	"github.com/flexprice/flexprice/ent/price"
	"github.com/flexprice/flexprice/ent/subscription"
	"github.com/flexprice/flexprice/ent/subscriptionlineitem"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/planpricesync"
	"github.com/flexprice/flexprice/internal/domain/planversion"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// The plan version publish queries copy the V2 price sync queries in plan_price_sync_v2.go, which stay
// as they are. They target subs on an earlier version or below this version's price_sequence, cap a
// price's sequence at that price_sequence, add only prices still active at the publish (ending a price
// moves its sequence into later windows), and also set plan_version when stamping.

// ListPlanVersionLineItemsToCreate returns one page of the subscriptions a publish of p.Version
// targets and the missing (sub, price) pairs among them. Pagination is driven by stamping: stamped
// subs fall out of the target filter on the next call. No cursor.
func (r *planPriceSyncRepository) ListPlanVersionLineItemsToCreate(
	ctx context.Context,
	p planpricesync.ListPlanVersionLineItemsToCreateParams,
) (items []planpricesync.PlanLineItemCreationDelta, targetSubIDs []string, err error) {
	if p.Version == nil || p.Version.PlanID == "" {
		return nil, nil, ierr.NewError("plan version is required").Mark(ierr.ErrValidation)
	}
	limit := p.Limit
	if limit <= 0 {
		limit = DEFAULT_LIMIT
	}

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)

	span, ctx := startRepositorySpanWithContext(ctx, "plan_price_sync_v2", "list_plan_version_line_items_to_create", map[string]interface{}{
		"plan_id":        p.Version.PlanID,
		"version":        p.Version.Version,
		"price_sequence": p.Version.PriceSequence,
		"limit":          limit,
	})
	defer FinishSpan(span)

	// Two result sets in one round trip:
	//   kind='pair' — actual missing pair
	//   kind='sub'  — one row per target sub in the page (for stamping;
	//                 includes subs that produced no pairs)
	query := fmt.Sprintf(planVersionLineItemsToCreateQuery,
		string(types.StatusPublished),
		string(types.SubscriptionStatusActive),
		string(types.SubscriptionStatusTrialing),
		string(types.SubscriptionStatusDraft),
		string(types.SubscriptionStatusIncomplete),
		// Sub types that own plan line items. Inherited is excluded by design
		strings.Join(lo.Map(types.SubscriptionTypesWithLineItems, func(t types.SubscriptionType, _ int) string { return fmt.Sprintf("'%s'", string(t)) }), ","),
		string(types.StatusPublished),
		string(types.PRICE_ENTITY_TYPE_PLAN),
		string(types.PRICE_TYPE_USAGE),
		string(types.StatusPublished),
		string(types.PRICE_ENTITY_TYPE_SUBSCRIPTION),
		string(types.PriceOverrideSourceMarkup),
		string(types.StatusPublished),
		string(types.PRICE_ENTITY_TYPE_SUBSCRIPTION),
		string(types.PriceOverrideSourceMarkup),
		string(types.StatusPublished),
		string(types.SubscriptionLineItemEntityTypePlan),
	)

	rows, qerr := r.client.Reader(ctx).QueryContext(
		ctx, query,
		tenantID, environmentID, p.Version.PlanID, p.Version.Version, p.Version.PriceSequence, limit, clock.Now(),
	)
	if qerr != nil {
		SetSpanError(span, qerr)
		return nil, nil, ierr.WithError(qerr).
			WithHint("Failed to list plan version line items to create").
			Mark(ierr.ErrDatabase)
	}
	defer rows.Close()

	for rows.Next() {
		var kind, sub, priceID, customer string
		if scanErr := rows.Scan(&kind, &sub, &priceID, &customer); scanErr != nil {
			SetSpanError(span, scanErr)
			return nil, nil, ierr.WithError(scanErr).
				WithHint("Failed to scan plan version publish row").
				Mark(ierr.ErrDatabase)
		}
		switch kind {
		case "pair":
			items = append(items, planpricesync.PlanLineItemCreationDelta{
				SubscriptionID: sub,
				PriceID:        priceID,
				CustomerID:     customer,
			})
		case "sub":
			targetSubIDs = append(targetSubIDs, sub)
		}
	}
	if rerr := rows.Err(); rerr != nil {
		SetSpanError(span, rerr)
		return nil, nil, ierr.WithError(rerr).
			WithHint("Failed to iterate plan version publish rows").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return items, targetSubIDs, nil
}

// TerminatePlanVersionLineItems sets end_date on live plan-derived line items belonging to the
// given subs whose usage price was ended up to the version's price_sequence. Idempotent via
// `li.end_date IS NULL`.
func (r *planPriceSyncRepository) TerminatePlanVersionLineItems(
	ctx context.Context,
	p planpricesync.TerminatePlanVersionLineItemsParams,
) (int, error) {
	if p.Version == nil || p.Version.PlanID == "" {
		return 0, ierr.NewError("plan version is required").Mark(ierr.ErrValidation)
	}
	if len(p.SubIDs) == 0 {
		return 0, nil
	}

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)
	userID := types.GetUserID(ctx)

	span, ctx := startRepositorySpanWithContext(ctx, "plan_price_sync_v2", "terminate_plan_version_line_items", map[string]interface{}{
		"plan_id":        p.Version.PlanID,
		"version":        p.Version.Version,
		"price_sequence": p.Version.PriceSequence,
		"sub_count":      len(p.SubIDs),
	})
	defer FinishSpan(span)

	// Only prices ended after each sub's synced_price_sequence: ending a price bumps its sequence,
	// so older ended prices were already applied when the sub was last stamped.
	query := fmt.Sprintf(`
		UPDATE subscription_line_items li
		SET end_date   = GREATEST(COALESCE(li.start_date, p.end_date), p.end_date),
		    updated_at = NOW(),
		    updated_by = $4
		FROM subscriptions s, prices p, prices lp
		WHERE s.tenant_id        = $1
		  AND s.environment_id   = $2
		  AND s.id               = ANY($5)
		  AND p.tenant_id        = $1
		  AND p.environment_id   = $2
		  AND p.entity_id        = $3
		  AND p.entity_type      = '%s'
		  AND p.type             = '%s'
		  AND p.end_date IS NOT NULL
		  AND p.sequence         > s.synced_price_sequence
		  AND p.sequence        <= $6
		  AND li.tenant_id       = $1
		  AND li.environment_id  = $2
		  AND li.status          = '%s'
		  AND li.entity_type     = '%s'
		  AND li.end_date IS NULL
		  AND li.subscription_id = s.id
		  AND lp.tenant_id       = $1
		  AND lp.environment_id  = $2
		  AND lp.id              = li.price_id
		  AND lp.entity_type     = '%s'
		  -- The line bills p's charge: p itself, or an older price of it the sub kept through a New contracts
		  -- version. A newer price of the charge is its replacement and stays open.
		  AND COALESCE(NULLIF(lp.parent_price_id, ''), lp.id) = COALESCE(NULLIF(p.parent_price_id, ''), p.id)
		  AND (lp.id = p.id OR lp.sequence <= s.synced_price_sequence)
	`,
		string(types.PRICE_ENTITY_TYPE_PLAN),
		string(types.PRICE_TYPE_USAGE),
		string(types.StatusPublished),
		string(types.SubscriptionLineItemEntityTypePlan),
		string(types.PRICE_ENTITY_TYPE_PLAN),
	)

	result, qerr := r.client.Writer(ctx).ExecContext(
		ctx, query,
		tenantID, environmentID, p.Version.PlanID, userID, pq.Array(p.SubIDs), p.Version.PriceSequence,
	)
	if qerr != nil {
		SetSpanError(span, qerr)
		return 0, ierr.WithError(qerr).
			WithHint("Failed to terminate plan version line items").
			Mark(ierr.ErrDatabase)
	}
	n, err := result.RowsAffected()
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).Mark(ierr.ErrDatabase)
	}

	// Same rule for a sub's marked-up copies: the line item ends with the plan price the copy was made from,
	// including a line already bounded by a later subscription end date.
	markupRows, err := r.endPlanVersionMarkedUpLines(ctx, p)
	if err != nil {
		SetSpanError(span, err)
		return int(n) + markupRows, err
	}

	SetSpanSuccess(span)
	return int(n) + markupRows, nil
}

// endPlanVersionMarkedUpLines ends the line items on the subscriptions' marked-up copies of ended
// plan prices. As for plan line items, only prices newer than a subscription's synced sequence and
// up to the version's price_sequence count.
func (r *planPriceSyncRepository) endPlanVersionMarkedUpLines(
	ctx context.Context,
	p planpricesync.TerminatePlanVersionLineItemsParams,
) (int, error) {
	tenantID, environmentID := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	reader := r.client.Reader(ctx)

	subs, err := reader.Subscription.Query().
		Where(
			subscription.TenantID(tenantID),
			subscription.EnvironmentID(environmentID),
			subscription.IDIn(p.SubIDs...),
		).
		Select(subscription.FieldID, subscription.FieldSyncedPriceSequence).
		All(ctx)
	if err != nil {
		return 0, ierr.WithError(err).WithHint("Failed to load subscriptions to publish to").Mark(ierr.ErrDatabase)
	}
	if len(subs) == 0 {
		return 0, nil
	}
	syncedSequence := lo.SliceToMap(subs, func(s *ent.Subscription) (string, int64) { return s.ID, s.SyncedPriceSequence })
	minSequence := lo.Min(lo.Values(syncedSequence))

	prices, err := reader.Price.Query().
		Where(
			price.TenantID(tenantID),
			price.EnvironmentID(environmentID),
			price.EntityType(types.PRICE_ENTITY_TYPE_PLAN),
			price.EntityID(p.Version.PlanID),
			price.EndDateNotNil(),
			price.SequenceGT(minSequence),
			price.SequenceLTE(p.Version.PriceSequence),
		).
		Select(price.FieldID, price.FieldEndDate, price.FieldSequence, price.FieldParentPriceID).
		All(ctx)
	if err != nil {
		return 0, ierr.WithError(err).WithHint("Failed to load ended plan prices").Mark(ierr.ErrDatabase)
	}
	if len(prices) == 0 {
		return 0, nil
	}
	ended := make(map[string]endedSourcePrice, len(prices))
	endedByCharge := make(map[string]endedSourcePrice, len(prices))
	for _, ep := range prices {
		ended[ep.ID] = endedSourcePrice{EndDate: *ep.EndDate, Sequence: ep.Sequence}
		endedByCharge[lo.CoalesceOrEmpty(lo.FromPtr(ep.ParentPriceID), ep.ID)] = ended[ep.ID]
	}

	// A copy of an older price of the same charge, kept through a New contracts version, ends with the charge.
	keptPrices, err := reader.Price.Query().
		Where(
			price.TenantID(tenantID),
			price.EnvironmentID(environmentID),
			price.EntityType(types.PRICE_ENTITY_TYPE_PLAN),
			price.EntityID(p.Version.PlanID),
			price.EndDateNotNil(),
			price.SequenceLTE(minSequence),
			price.Or(price.IDIn(lo.Keys(endedByCharge)...), price.ParentPriceIDIn(lo.Keys(endedByCharge)...)),
		).
		Select(price.FieldID, price.FieldParentPriceID).
		All(ctx)
	if err != nil {
		return 0, ierr.WithError(err).WithHint("Failed to load kept plan prices").Mark(ierr.ErrDatabase)
	}
	for _, kp := range keptPrices {
		ended[kp.ID] = endedByCharge[lo.CoalesceOrEmpty(lo.FromPtr(kp.ParentPriceID), kp.ID)]
	}

	return endLinesOnMarkedUpCopies(ctx, reader, r.client.Writer(ctx), ended,
		[]predicate.SubscriptionLineItem{
			subscriptionlineitem.EntityType(types.InvoiceLineItemEntityType(types.SubscriptionLineItemEntityTypePlan)),
			subscriptionlineitem.SubscriptionIDIn(p.SubIDs...),
		},
		func(li *ent.SubscriptionLineItem, source endedSourcePrice) bool {
			return source.Sequence > syncedSequence[li.SubscriptionID]
		},
	)
}

// StampSubsAsPublished moves the given subs to the version and raises their synced_price_sequence
// to its price_sequence. Forward-only: a sub already on the version at its price_sequence, or on a
// later version, is left alone, so a retried page is safe.
func (r *planPriceSyncRepository) StampSubsAsPublished(
	ctx context.Context,
	p planpricesync.StampSubsAsPublishedParams,
) (int, error) {
	if p.Version == nil || p.Version.PlanID == "" {
		return 0, ierr.NewError("plan version is required").Mark(ierr.ErrValidation)
	}
	if len(p.SubIDs) == 0 {
		return 0, nil
	}

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)
	userID := types.GetUserID(ctx)

	span, ctx := startRepositorySpanWithContext(ctx, "plan_price_sync_v2", "stamp_subs_as_published", map[string]interface{}{
		"plan_id":        p.Version.PlanID,
		"version":        p.Version.Version,
		"price_sequence": p.Version.PriceSequence,
		"sub_count":      len(p.SubIDs),
	})
	defer FinishSpan(span)

	query := `
		UPDATE subscriptions
		SET plan_version          = $3,
		    synced_price_sequence = GREATEST(synced_price_sequence, $4),
		    updated_at            = NOW(),
		    updated_by            = $5
		WHERE tenant_id      = $1
		  AND environment_id = $2
		  AND plan_id        = $6
		  AND id = ANY($7)
		  AND (plan_version < $3 OR (plan_version = $3 AND synced_price_sequence < $4))
	`

	result, qerr := r.client.Writer(ctx).ExecContext(
		ctx, query,
		tenantID, environmentID, p.Version.Version, p.Version.PriceSequence, userID, p.Version.PlanID, pq.Array(p.SubIDs),
	)
	if qerr != nil {
		SetSpanError(span, qerr)
		return 0, ierr.WithError(qerr).
			WithHint("Failed to stamp subs with the plan version").
			Mark(ierr.ErrDatabase)
	}
	n, err := result.RowsAffected()
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return int(n), nil
}

// CountSubscriptionsBehindVersion counts the subscriptions a publish of version still targets.
// Uses the same filter as the target_subs CTE in ListPlanVersionLineItemsToCreate, without paging.
func (r *planPriceSyncRepository) CountSubscriptionsBehindVersion(
	ctx context.Context,
	version *planversion.PlanVersion,
) (int64, error) {
	if version == nil || version.PlanID == "" {
		return 0, ierr.NewError("plan version is required").Mark(ierr.ErrValidation)
	}

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)

	span, ctx := startRepositorySpanWithContext(ctx, "plan_price_sync_v2", "count_subscriptions_behind_version", map[string]interface{}{
		"plan_id":        version.PlanID,
		"version":        version.Version,
		"price_sequence": version.PriceSequence,
	})
	defer FinishSpan(span)

	query := fmt.Sprintf(`
		SELECT COUNT(*)
		FROM subscriptions
		WHERE tenant_id = $1
		  AND environment_id = $2
		  AND status = '%s'
		  AND plan_id = $3
		  AND subscription_status IN ('%s','%s', '%s', '%s')
		  AND subscription_type IN (%s)
		  AND (plan_version < $4 OR (plan_version = $4 AND synced_price_sequence < $5))
	`,
		string(types.StatusPublished),
		string(types.SubscriptionStatusActive),
		string(types.SubscriptionStatusTrialing),
		string(types.SubscriptionStatusDraft),
		string(types.SubscriptionStatusIncomplete),
		strings.Join(lo.Map(types.SubscriptionTypesWithLineItems, func(t types.SubscriptionType, _ int) string { return fmt.Sprintf("'%s'", string(t)) }), ","),
	)

	rows, qerr := r.client.Reader(ctx).QueryContext(ctx, query, tenantID, environmentID, version.PlanID, version.Version, version.PriceSequence)
	if qerr != nil {
		SetSpanError(span, qerr)
		return 0, ierr.WithError(qerr).
			WithHint("Failed to count subscriptions behind the plan version").
			Mark(ierr.ErrDatabase)
	}
	defer rows.Close()

	var count int64
	if rows.Next() {
		if scanErr := rows.Scan(&count); scanErr != nil {
			SetSpanError(span, scanErr)
			return 0, ierr.WithError(scanErr).
				WithHint("Failed to scan subscriptions behind the plan version").
				Mark(ierr.ErrDatabase)
		}
	}
	if rerr := rows.Err(); rerr != nil {
		SetSpanError(span, rerr)
		return 0, ierr.WithError(rerr).Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return count, nil
}

// CountSubscriptionsByVersion counts the plan's subscriptions on each version, with the same status
// and type filter as the publish.
func (r *planPriceSyncRepository) CountSubscriptionsByVersion(
	ctx context.Context,
	planID string,
) (map[int]int64, error) {
	if planID == "" {
		return nil, ierr.NewError("plan_id is required").Mark(ierr.ErrValidation)
	}

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)

	span, ctx := startRepositorySpanWithContext(ctx, "plan_price_sync_v2", "count_subscriptions_by_version", map[string]interface{}{
		"plan_id": planID,
	})
	defer FinishSpan(span)

	query := fmt.Sprintf(`
		SELECT plan_version, COUNT(*)
		FROM subscriptions
		WHERE tenant_id = $1
		  AND environment_id = $2
		  AND status = '%s'
		  AND plan_id = $3
		  AND subscription_status IN ('%s','%s', '%s', '%s')
		  AND subscription_type IN (%s)
		GROUP BY plan_version
	`,
		string(types.StatusPublished),
		string(types.SubscriptionStatusActive),
		string(types.SubscriptionStatusTrialing),
		string(types.SubscriptionStatusDraft),
		string(types.SubscriptionStatusIncomplete),
		strings.Join(lo.Map(types.SubscriptionTypesWithLineItems, func(t types.SubscriptionType, _ int) string { return fmt.Sprintf("'%s'", string(t)) }), ","),
	)

	rows, qerr := r.client.Reader(ctx).QueryContext(ctx, query, tenantID, environmentID, planID)
	if qerr != nil {
		SetSpanError(span, qerr)
		return nil, ierr.WithError(qerr).
			WithHint("Failed to count subscriptions per plan version").
			Mark(ierr.ErrDatabase)
	}
	defer rows.Close()

	countByVersion := make(map[int]int64)
	for rows.Next() {
		var version int
		var count int64
		if scanErr := rows.Scan(&version, &count); scanErr != nil {
			SetSpanError(span, scanErr)
			return nil, ierr.WithError(scanErr).
				WithHint("Failed to scan subscription count per plan version").
				Mark(ierr.ErrDatabase)
		}
		countByVersion[version] = count
	}
	if rerr := rows.Err(); rerr != nil {
		SetSpanError(span, rerr)
		return nil, ierr.WithError(rerr).Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return countByVersion, nil
}

// planVersionLineItemsToCreateQuery is the ListPlanVersionLineItemsToCreate query. The %s are the
// status, subscription type, price type, entity type and override source values, in the order the
// method passes them.
const planVersionLineItemsToCreateQuery = `
		WITH target_subs AS (
			SELECT id, customer_id, currency, billing_period, billing_period_count,
			       start_date, synced_price_sequence
			FROM subscriptions
			WHERE tenant_id = $1
			  AND environment_id = $2
			  AND status = '%s'
			  AND plan_id = $3
			  AND subscription_status IN ('%s','%s', '%s', '%s')
			  AND subscription_type IN (%s)
			  AND (plan_version < $4 OR (plan_version = $4 AND synced_price_sequence < $5))
			-- Order matches the idx_subscriptions_plan_version key so LIMIT $6 stops the
			-- index range scan after $6 rows instead of sorting every target sub in the plan.
			ORDER BY plan_version, id
			LIMIT $6
		),
		plan_prices AS (
			SELECT id, currency, billing_period, billing_period_count,
			       parent_price_id, end_date, sequence
			FROM prices
			WHERE tenant_id = $1
			  AND environment_id = $2
			  AND status = '%s'
			  AND entity_type = '%s'
			  AND entity_id = $3
			  AND type = '%s'
		),
		pairs AS (
			SELECT s.id AS subscription_id, p.id AS price_id, s.customer_id
			FROM target_subs s
			JOIN plan_prices p
			  ON  p.currency             = s.currency
			  AND p.billing_period       = s.billing_period
			  AND p.billing_period_count = s.billing_period_count
			  AND p.sequence             > s.synced_price_sequence
			  AND p.sequence            <= $5
			WHERE (p.end_date IS NULL OR (p.end_date > $7 AND s.start_date <= p.end_date))
			  AND NOT EXISTS (
			      SELECT 1 FROM prices sp
			      WHERE sp.tenant_id = $1 AND sp.environment_id = $2
			        AND sp.status = '%s'
			        AND sp.entity_type = '%s' AND sp.entity_id = s.id
			        AND sp.override_source IS DISTINCT FROM '%s'
			        AND ( sp.parent_price_id = p.id
			           OR (NULLIF(p.parent_price_id, '') IS NOT NULL AND sp.parent_price_id = p.parent_price_id) )
			  )
			  -- A marked-up copy of this plan price already exists on the sub.
			  AND NOT EXISTS (
			      SELECT 1 FROM prices mp
			      WHERE mp.tenant_id = $1 AND mp.environment_id = $2
			        AND mp.status = '%s'
			        AND mp.entity_type = '%s' AND mp.entity_id = s.id
			        AND mp.override_source = '%s' AND mp.overridden_price_id = p.id
			  )
			  AND NOT EXISTS (
			      SELECT 1 FROM subscription_line_items li
			      WHERE li.tenant_id = $1 AND li.environment_id = $2
			        AND li.status = '%s'
			        AND li.subscription_id = s.id
			        AND li.price_id = p.id
			        AND li.entity_type = '%s'
			  )
		)
		SELECT 'pair'::text AS kind, subscription_id, price_id, customer_id FROM pairs
		UNION ALL
		SELECT 'sub'::text  AS kind, id, '', '' FROM target_subs
	`

// ReanchorSubPlanVersion sets plan_version and synced_price_sequence in either direction
// (StampSubsAsPublished is forward-only and cannot express a lower target).
func (r *planPriceSyncRepository) ReanchorSubPlanVersion(
	ctx context.Context,
	subscriptionID string,
	planVersion int,
	seq int64,
) error {
	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)
	userID := types.GetUserID(ctx)

	span, ctx := startRepositorySpanWithContext(ctx, "plan_price_sync_v2", "reanchor_sub_plan_version", map[string]interface{}{
		"subscription_id": subscriptionID,
		"plan_version":    planVersion,
		"seq":             seq,
	})
	defer FinishSpan(span)

	if _, err := r.client.Writer(ctx).Subscription.Update().
		Where(
			subscription.ID(subscriptionID),
			subscription.TenantID(tenantID),
			subscription.EnvironmentID(environmentID),
		).
		SetPlanVersion(planVersion).
		SetSyncedPriceSequence(seq).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(userID).
		SaveReturning(ctx); err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).
			WithHint("Failed to re-anchor subscription plan version").
			WithReportableDetails(map[string]any{"subscription_id": subscriptionID, "plan_version": planVersion, "seq": seq}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return nil
}
