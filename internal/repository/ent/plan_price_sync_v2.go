package ent

import (
	"context"
	"fmt"
	"strings"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/lib/pq"
	"github.com/samber/lo"

	"github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/ent/predicate"
	"github.com/flexprice/flexprice/ent/price"
	"github.com/flexprice/flexprice/ent/subscription"
	"github.com/flexprice/flexprice/ent/subscriptionlineitem"
	"github.com/flexprice/flexprice/internal/domain/planpricesync"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

// CurrentPlanSequence returns max(prices.sequence) for the plan's published,
// non-fixed prices. 0 means no qualifying prices.
func (r *planPriceSyncRepository) CurrentPlanSequence(
	ctx context.Context,
	planID string,
) (int64, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "plan_price_sync_v2", "current_plan_sequence", map[string]any{
		"plan_id": planID,
	})
	defer FinishSpan(span)

	if planID == "" {
		err := ierr.NewError("plan_id is required").Mark(ierr.ErrValidation)
		SetSpanError(span, err)
		return 0, err
	}

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)

	query := fmt.Sprintf(`
		SELECT COALESCE(MAX(sequence), 0)
		FROM prices
		WHERE tenant_id = $1
		  AND environment_id = $2
		  AND status = '%s'
		  AND entity_type = '%s'
		  AND entity_id = $3
		  AND type = '%s'
	`,
		string(types.StatusPublished),
		string(types.PRICE_ENTITY_TYPE_PLAN),
		string(types.PRICE_TYPE_USAGE),
	)

	rows, err := r.client.Reader(ctx).QueryContext(ctx, query, tenantID, environmentID, planID)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).
			WithHint("Failed to read current plan sequence").
			Mark(ierr.ErrDatabase)
	}
	defer rows.Close()

	var seq int64
	if rows.Next() {
		if scanErr := rows.Scan(&seq); scanErr != nil {
			SetSpanError(span, scanErr)
			return 0, ierr.WithError(scanErr).
				WithHint("Failed to scan plan sequence").
				Mark(ierr.ErrDatabase)
		}
	}
	if err := rows.Err(); err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).WithHint("Failed to read plan sequence").Mark(ierr.ErrDatabase)
	}
	SetSpanSuccess(span)
	return seq, nil
}

// ListPlanLineItemsToCreateV2 returns missing (sub, price) pairs narrowed by
// sequence: only prices whose sequence is greater than each candidate sub's
// synced_price_sequence are considered. Pagination is driven by stamping —
// once subs are stamped to TargetSeq they fall out of the
// `synced_price_sequence < TargetSeq` filter on the next call. No cursor.
func (r *planPriceSyncRepository) ListPlanLineItemsToCreateV2(
	ctx context.Context,
	p planpricesync.ListPlanLineItemsToCreateV2Params,
) (items []planpricesync.PlanLineItemCreationDelta, staleSubIDs []string, err error) {
	span, ctx := startRepositorySpanWithContext(ctx, "plan_price_sync_v2", "list_plan_line_items_to_create", map[string]interface{}{
		"plan_id":    p.PlanID,
		"target_seq": p.TargetSeq,
		"limit":      p.Limit,
	})
	defer FinishSpan(span)

	if p.PlanID == "" {
		err := ierr.NewError("plan_id is required").Mark(ierr.ErrValidation)
		SetSpanError(span, err)
		return nil, nil, err
	}
	limit := p.Limit
	if limit <= 0 {
		limit = DEFAULT_LIMIT
	}

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)

	// Two result sets in one round trip:
	//   kind='pair' — actual missing pair
	//   kind='sub'  — one row per stale sub in the page (for stamping;
	//                 includes subs that produced no pairs)
	query := fmt.Sprintf(`
		WITH stale_subs AS (
			SELECT id, customer_id, currency, billing_period, billing_period_count,
			       start_date, synced_price_sequence
			FROM subscriptions
			WHERE tenant_id = $1
			  AND environment_id = $2
			  AND status = '%s'
			  AND plan_id = $3
			  AND subscription_status IN ('%s','%s', '%s', '%s')
			  AND subscription_type IN (%s)
			  AND pricing_mode = $6
			  AND synced_price_sequence < $4
			-- Order matches the (plan_id, synced_price_sequence, id) partial index key so
			-- LIMIT $5 becomes an index range scan that stops after $5 rows instead of a
			-- Top-N sort over every stale sub in the plan.
			ORDER BY synced_price_sequence, id
			LIMIT $5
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
			FROM stale_subs s
			JOIN plan_prices p
			  ON  p.currency             = s.currency
			  AND p.billing_period       = s.billing_period
			  AND p.billing_period_count = s.billing_period_count
			  AND p.sequence             > s.synced_price_sequence
			WHERE (p.end_date IS NULL OR s.start_date <= p.end_date)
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
		SELECT 'sub'::text  AS kind, id, '', '' FROM stale_subs
	`,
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
		tenantID, environmentID, p.PlanID, p.TargetSeq, limit, types.SubscriptionPricingManual,
	)
	if qerr != nil {
		SetSpanError(span, qerr)
		return nil, nil, ierr.WithError(qerr).
			WithHint("Failed to list V2 plan line items to create").
			Mark(ierr.ErrDatabase)
	}
	defer rows.Close()

	for rows.Next() {
		var kind, sub, price, customer string
		if scanErr := rows.Scan(&kind, &sub, &price, &customer); scanErr != nil {
			SetSpanError(span, scanErr)
			return nil, nil, ierr.WithError(scanErr).
				WithHint("Failed to scan V2 sync row").
				Mark(ierr.ErrDatabase)
		}
		switch kind {
		case "pair":
			items = append(items, planpricesync.PlanLineItemCreationDelta{
				SubscriptionID: sub,
				PriceID:        price,
				CustomerID:     customer,
			})
		case "sub":
			staleSubIDs = append(staleSubIDs, sub)
		}
	}
	if rerr := rows.Err(); rerr != nil {
		SetSpanError(span, rerr)
		return nil, nil, ierr.WithError(rerr).
			WithHint("Failed to iterate V2 sync rows").
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return items, staleSubIDs, nil
}

// TerminatePlanPricesLineItemsV2 sets end_date on live plan-derived line
// items belonging to the given subs whose usage price has been ended. Fixed
// prices stay on existing subs, matching ListPlanLineItemsToCreateV2. Scoping to
// the page's sub set bounds the UPDATE so we don't lock thousands of rows
// in a single statement. Idempotent via `li.end_date IS NULL`.
func (r *planPriceSyncRepository) TerminatePlanPricesLineItemsV2(
	ctx context.Context,
	p planpricesync.TerminatePlanPricesLineItemsV2Params,
) (int, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "plan_price_sync_v2", "terminate_line_items", map[string]interface{}{
		"plan_id":   p.PlanID,
		"sub_count": len(p.SubIDs),
	})
	defer FinishSpan(span)

	if p.PlanID == "" {
		err := ierr.NewError("plan_id is required").Mark(ierr.ErrValidation)
		SetSpanError(span, err)
		return 0, err
	}
	if len(p.SubIDs) == 0 {
		SetSpanSuccess(span)
		return 0, nil
	}

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)
	userID := types.GetUserID(ctx)

	// Only prices ended after each sub's synced_price_sequence: ending a price bumps its sequence,
	// so older ended prices were already applied when the sub was last stamped.
	query := fmt.Sprintf(`
		UPDATE subscription_line_items li
		SET end_date   = GREATEST(COALESCE(li.start_date, p.end_date), p.end_date),
		    updated_at = NOW(),
		    updated_by = $4
		FROM subscriptions s, prices p
		WHERE s.tenant_id        = $1
		  AND s.environment_id   = $2
		  AND s.pricing_mode = $6
		  AND s.id               = ANY($5)
		  AND p.tenant_id        = $1
		  AND p.environment_id   = $2
		  AND p.entity_id        = $3
		  AND p.entity_type      = '%s'
		  AND p.type             = '%s'
		  AND p.end_date IS NOT NULL
		  AND p.sequence         > s.synced_price_sequence
		  AND li.tenant_id       = $1
		  AND li.environment_id  = $2
		  AND li.status          = '%s'
		  AND li.entity_type     = '%s'
		  AND li.end_date IS NULL
		  AND li.subscription_id = s.id
		  AND li.price_id        = p.id
	`,
		string(types.PRICE_ENTITY_TYPE_PLAN),
		string(types.PRICE_TYPE_USAGE),
		string(types.StatusPublished),
		string(types.SubscriptionLineItemEntityTypePlan),
	)

	result, qerr := r.client.Writer(ctx).ExecContext(
		ctx, query,
		tenantID, environmentID, p.PlanID, userID, pq.Array(p.SubIDs), types.SubscriptionPricingManual,
	)
	if qerr != nil {
		SetSpanError(span, qerr)
		return 0, ierr.WithError(qerr).
			WithHint("Failed to terminate V2 plan line items").
			Mark(ierr.ErrDatabase)
	}
	n, err := result.RowsAffected()
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).Mark(ierr.ErrDatabase)
	}

	// Same rule for a sub's marked-up copies: the line item ends with the plan price the copy was made from,
	// including a line already bounded by a later subscription end date.
	markupRows, err := r.endMarkedUpPlanLines(ctx, p)
	if err != nil {
		SetSpanError(span, err)
		return 0, err
	}

	SetSpanSuccess(span)
	return int(n) + markupRows, nil
}

// endMarkedUpPlanLines ends the line items on the subscriptions' marked-up copies of the plan's ended prices.
// As for plan line items, only prices newer than a subscription's synced sequence count.
func (r *planPriceSyncRepository) endMarkedUpPlanLines(
	ctx context.Context,
	p planpricesync.TerminatePlanPricesLineItemsV2Params,
) (int, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "plan_price_sync_v2", "end_marked_up_plan_lines", map[string]any{
		"plan_id": p.PlanID, "sub_count": len(p.SubIDs),
	})
	defer FinishSpan(span)

	tenantID, environmentID := types.GetTenantID(ctx), types.GetEnvironmentID(ctx)
	reader := r.client.Reader(ctx)

	subs, err := reader.Subscription.Query().
		Where(
			subscription.TenantID(tenantID),
			subscription.EnvironmentID(environmentID),
			subscription.Status(string(types.StatusPublished)),
			subscription.PlanID(p.PlanID),
			subscription.PricingModeEQ(types.SubscriptionPricingManual),
			subscription.IDIn(p.SubIDs...),
		).
		Select(subscription.FieldID, subscription.FieldSyncedPriceSequence).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).WithHint("Failed to load subscriptions to sync").Mark(ierr.ErrDatabase)
	}
	if len(subs) == 0 {
		SetSpanSuccess(span)
		return 0, nil
	}
	syncedSequence := lo.SliceToMap(subs, func(s *ent.Subscription) (string, int64) { return s.ID, s.SyncedPriceSequence })
	minSequence := lo.Min(lo.Values(syncedSequence))

	prices, err := reader.Price.Query().
		Where(
			price.TenantID(tenantID),
			price.EnvironmentID(environmentID),
			price.EntityType(types.PRICE_ENTITY_TYPE_PLAN),
			price.EntityID(p.PlanID),
			price.EndDateNotNil(),
			price.SequenceGT(minSequence),
		).
		Select(price.FieldID, price.FieldEndDate, price.FieldSequence).
		All(ctx)
	if err != nil {
		SetSpanError(span, err)
		return 0, ierr.WithError(err).WithHint("Failed to load ended plan prices").Mark(ierr.ErrDatabase)
	}
	ended := make(map[string]endedSourcePrice, len(prices))
	for _, ep := range prices {
		ended[ep.ID] = endedSourcePrice{EndDate: *ep.EndDate, Sequence: ep.Sequence}
	}

	n, err := endLinesOnMarkedUpCopies(ctx, reader, r.client.Writer(ctx), ended,
		[]predicate.SubscriptionLineItem{
			subscriptionlineitem.EntityType(types.InvoiceLineItemEntityType(types.SubscriptionLineItemEntityTypePlan)),
			subscriptionlineitem.SubscriptionIDIn(lo.Keys(syncedSequence)...),
		},
		func(li *ent.SubscriptionLineItem, source endedSourcePrice) bool {
			return source.Sequence > syncedSequence[li.SubscriptionID]
		},
	)
	if err != nil {
		SetSpanError(span, err)
		return 0, err
	}
	SetSpanSuccess(span)
	return n, nil
}

// CountUnsyncedSubscriptions returns how many of the plan's subscriptions are
// stale relative to targetSeq. Uses the same eligibility filter as the
// `stale_subs` CTE in ListPlanLineItemsToCreateV2 (published, active/
// trialing/draft/incomplete, subscription types that own plan line items),
// scanned via the same partial index, but with no LIMIT/paging.
func (r *planPriceSyncRepository) CountUnsyncedSubscriptions(
	ctx context.Context,
	planID string,
	targetSeq int64,
) (int64, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "plan_price_sync_v2", "count_unsynced_subscriptions", map[string]interface{}{
		"plan_id":    planID,
		"target_seq": targetSeq,
	})
	defer FinishSpan(span)

	if planID == "" {
		err := ierr.NewError("plan_id is required").Mark(ierr.ErrValidation)
		SetSpanError(span, err)
		return 0, err
	}

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)

	query := fmt.Sprintf(`
		SELECT COUNT(*)
		FROM subscriptions
		WHERE tenant_id = $1
		  AND environment_id = $2
		  AND status = '%s'
		  AND plan_id = $3
		  AND subscription_status IN ('%s','%s', '%s', '%s')
		  AND subscription_type IN (%s)
		  AND pricing_mode = $5
		  AND synced_price_sequence < $4
	`,
		string(types.StatusPublished),
		string(types.SubscriptionStatusActive),
		string(types.SubscriptionStatusTrialing),
		string(types.SubscriptionStatusDraft),
		string(types.SubscriptionStatusIncomplete),
		strings.Join(lo.Map(types.SubscriptionTypesWithLineItems, func(t types.SubscriptionType, _ int) string { return fmt.Sprintf("'%s'", string(t)) }), ","),
	)

	rows, qerr := r.client.Reader(ctx).QueryContext(ctx, query, tenantID, environmentID, planID, targetSeq, types.SubscriptionPricingManual)
	if qerr != nil {
		SetSpanError(span, qerr)
		return 0, ierr.WithError(qerr).
			WithHint("Failed to count unsynced subscriptions").
			Mark(ierr.ErrDatabase)
	}
	defer rows.Close()

	var count int64
	if rows.Next() {
		if scanErr := rows.Scan(&count); scanErr != nil {
			SetSpanError(span, scanErr)
			return 0, ierr.WithError(scanErr).
				WithHint("Failed to scan unsynced subscription count").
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

// ReanchorSubSyncedSequence sets synced_price_sequence in either direction
// (StampSubsAsSynced is forward-only and cannot express a lower target sequence).
func (r *planPriceSyncRepository) ReanchorSubSyncedSequence(
	ctx context.Context,
	subscriptionID string,
	seq int64,
) error {
	span, ctx := startRepositorySpanWithContext(ctx, "plan_price_sync_v2", "reanchor_sub_sequence", map[string]interface{}{
		"subscription_id": subscriptionID,
		"seq":             seq,
	})
	defer FinishSpan(span)

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)
	userID := types.GetUserID(ctx)

	if _, err := r.client.Writer(ctx).Subscription.Update().
		Where(
			subscription.ID(subscriptionID),
			subscription.TenantID(tenantID),
			subscription.EnvironmentID(environmentID),
			subscription.PricingModeEQ(types.SubscriptionPricingManual),
		).
		SetSyncedPriceSequence(seq).
		SetUpdatedAt(clock.Now()).
		SetUpdatedBy(userID).
		SaveReturning(ctx); err != nil {
		SetSpanError(span, err)
		return ierr.WithError(err).
			WithHint("Failed to re-anchor subscription price sequence").
			WithReportableDetails(map[string]any{"subscription_id": subscriptionID, "seq": seq}).
			Mark(ierr.ErrDatabase)
	}

	SetSpanSuccess(span)
	return nil
}

// StampSubsAsSynced sets synced_price_sequence on the given subs. Forward-only
// (uses GREATEST so a concurrent newer stamp from a different worker isn't
// overwritten).
func (r *planPriceSyncRepository) StampSubsAsSynced(
	ctx context.Context,
	p planpricesync.StampSubsAsSyncedParams,
) (int, error) {
	span, ctx := startRepositorySpanWithContext(ctx, "plan_price_sync_v2", "stamp_subs", map[string]interface{}{
		"target_seq": p.TargetSeq,
		"sub_count":  len(p.SubIDs),
	})
	defer FinishSpan(span)

	if len(p.SubIDs) == 0 {
		SetSpanSuccess(span)
		return 0, nil
	}

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)
	userID := types.GetUserID(ctx)

	query := `
		UPDATE subscriptions
		SET synced_price_sequence = GREATEST(synced_price_sequence, $3),
		    updated_at = NOW(),
		    updated_by = $4
		WHERE tenant_id      = $1
		  AND environment_id = $2
		  AND pricing_mode = $6
		  AND id = ANY($5)
		  AND synced_price_sequence < $3
	`

	result, qerr := r.client.Writer(ctx).ExecContext(
		ctx, query,
		tenantID, environmentID, p.TargetSeq, userID, pq.Array(p.SubIDs), types.SubscriptionPricingManual,
	)
	if qerr != nil {
		SetSpanError(span, qerr)
		return 0, ierr.WithError(qerr).
			WithHint("Failed to stamp subs as synced").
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
