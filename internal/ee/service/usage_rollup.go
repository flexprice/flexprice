package service

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/meterusagecheckpoint"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/usagerollup"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/metrics"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// UsageRollupService decides which wallet and analytics reads can use checkpointed and hourly usage.
type UsageRollupService interface {
	// ClearEligibility clears, in ctx's transaction, the flag of every customer whose billing a write to the entity
	// can change, so their next wallet read evaluates it again. Failures are logged, never returned: callers are
	// writes that must not fail on this.
	ClearEligibility(ctx context.Context, entity UsageRollupEntity, entityID string)
	// IsUsageRollupEligible checks the prices and meters resolved for this read.
	IsUsageRollupEligible(ctx context.Context, usage *SubscriptionMeterUsage, source types.UsageSource) bool
	// PeriodQuantities returns sub's current-period usage of each line item window with usage. Call it only for a
	// subscription on the usage rollup path.
	PeriodQuantities(ctx context.Context, sub *subscription.Subscription, lineItemWindows []lineItemWindow, meters map[string]*meter.Meter) (map[lineItemWindow]decimal.Decimal, error)
}

// UsageRollupEntity is the kind of entity whose write changes which customers are on the usage rollup path.
type UsageRollupEntity string

const (
	UsageRollupSubscription     UsageRollupEntity = "subscription"
	UsageRollupPlan             UsageRollupEntity = "plan"
	UsageRollupPlanEntitlements UsageRollupEntity = "plan_entitlements"
	UsageRollupAddon            UsageRollupEntity = "addon"
)

type usageRollupIneligibleReason string

const (
	usageRollupIneligibleNotStandalone usageRollupIneligibleReason = "not_standalone"
	usageRollupIneligibleCommitment    usageRollupIneligibleReason = "commitment"
	usageRollupIneligibleGrant         usageRollupIneligibleReason = "grant"
	usageRollupIneligibleEntitlement   usageRollupIneligibleReason = "entitlement"
	usageRollupIneligibleMeter         usageRollupIneligibleReason = "meter"
	usageRollupIneligiblePriceUnit     usageRollupIneligibleReason = "price_unit"
	usageRollupIneligibleOverride      usageRollupIneligibleReason = "override"
	usageRollupIneligibleBackdated     usageRollupIneligibleReason = "backdated"
)

const (
	// usageRollupEligibilityTTL bounds how long a cached flag outlives a write that cleared it.
	usageRollupEligibilityTTL = time.Hour
	// usageSnapshotTTL backs up the checkpoint job, which drops a period's snapshot after updating it.
	usageSnapshotTTL = time.Hour
)

// Outcomes of a wallet or analytics read for a tenant that reads from the usage rollup, recorded on usage_rollup.reads.
const (
	usageRollupReadServed     = "fast"
	usageRollupReadIneligible = "ineligible"
	usageRollupReadError      = "error"
)

// Outcomes of comparing a wallet balance on both paths, recorded on usage_rollup.shadow_reads.
const (
	usageRollupShadowMatch      = "match"
	usageRollupShadowMismatch   = "mismatch"
	usageRollupShadowIneligible = "ineligible"
	usageRollupShadowError      = "error"
)

// Where a compared balance was read: an inline shadow read, or a sampled read in the benchmark consumer.
const (
	usageRollupComparisonShadow    = "shadow"
	usageRollupComparisonBenchmark = "benchmark"
)

// usageRollupPathKey forces the wallet reads in a context onto the usage rollup path (true) or the old path
// (false), whatever the tenant's config says.
type usageRollupPathKey struct{}

func withUsageRollupPath(ctx context.Context, rollup bool) context.Context {
	return context.WithValue(ctx, usageRollupPathKey{}, rollup)
}

// usageRollupLineItems is a subscription's usage line items in its current period, with their prices and meters
// by ID.
type usageRollupLineItems struct {
	lineItems []*subscription.SubscriptionLineItem
	prices    map[string]*price.Price
	meters    map[string]*meter.Meter
}

// usageSnapshot is a period's checkpoint: the time its totals run to and its daily rows. Exported fields: it is
// stored as JSON.
type usageSnapshot struct {
	AggregatedUntil time.Time          `json:"aggregated_until"`
	Rows            []usageSnapshotRow `json:"rows"`
}

// usageSnapshotRow is one meter's checkpointed total over [StartTime, EndTime), up to AggregatedUntil.
type usageSnapshotRow struct {
	MeterID   string          `json:"meter_id"`
	StartTime time.Time       `json:"start_time"`
	EndTime   time.Time       `json:"end_time"`
	Total     decimal.Decimal `json:"total"`
}

type usageRollupService struct {
	ServiceParams
}

// NewUsageRollupService returns the service behind the usage rollup path.
func NewUsageRollupService(params ServiceParams) UsageRollupService {
	return &usageRollupService{ServiceParams: params}
}

func (s *usageRollupService) ClearEligibility(ctx context.Context, entity UsageRollupEntity, entityID string) {
	if !s.usageRollupEnabled(ctx) {
		return
	}
	// A client gone mid-request must not leave the flag set.
	ctx = context.WithoutCancel(ctx)
	// Run after the caller's write commits, so a read in between can't cache the old flag again.
	clearEligibility := func() {
		// The caller's transaction has committed by now, so it must not be reused.
		ctx := types.WithoutDBTransaction(ctx)
		after := ""
		for {
			customerIDs, next, err := s.eligibilityCustomers(ctx, entity, entityID, after)
			if err != nil {
				s.Logger.Error(ctx, "usage rollup: failed to list customers to clear eligibility", "error", err, "entity", entity, "entity_id", entityID)
				return
			}
			if err := s.CustomerRepo.ClearUsageRollupEligible(ctx, customerIDs); err != nil {
				s.Logger.Error(ctx, "usage rollup: failed to clear eligibility", "error", err, "entity", entity, "entity_id", entityID)
				return
			}
			s.RedisCache.DeleteBulk(ctx, lo.Map(customerIDs, func(id string, _ int) string { return usageRollupEligibilityKey(ctx, id) }))
			if next == "" {
				return
			}
			after = next
		}
	}
	if !types.RegisterPostCommit(ctx, clearEligibility) {
		clearEligibility()
	}
}

// eligibilityPageSize bounds the customers cleared per Postgres write and Redis round trip.
const eligibilityPageSize = 1000

// eligibilityCustomers returns a page of the customers whose billing a write to the entity can change, and the
// cursor for the next page, "" after the last one. Pages go by row ID after the cursor, so each row is read once;
// a plan or addon can have millions of subscriptions.
func (s *usageRollupService) eligibilityCustomers(
	ctx context.Context,
	entity UsageRollupEntity,
	entityID string,
	after string,
) ([]string, string, error) {
	page := &types.QueryFilter{Limit: lo.ToPtr(eligibilityPageSize), Sort: lo.ToPtr("id"), Order: lo.ToPtr("asc")}
	switch entity {
	case UsageRollupSubscription:
		sub, err := s.SubRepo.Get(ctx, entityID)
		if err != nil {
			return nil, "", err
		}
		return []string{sub.CustomerID}, "", nil
	case UsageRollupPlan, UsageRollupPlanEntitlements:
		filter := &types.SubscriptionFilter{
			QueryFilter:        page,
			PlanID:             entityID,
			SubscriptionStatus: []types.SubscriptionStatus{types.SubscriptionStatusActive, types.SubscriptionStatusTrialing},
			IDAfter:            after,
		}
		if entity == UsageRollupPlan {
			// Price edits only invalidate Manual customers. Plan entitlements affect both modes.
			filter.PricingMode = types.SubscriptionPricingManual
		}

		subs, err := s.SubRepo.List(ctx, filter)
		if err != nil {
			return nil, "", err
		}
		customerIDs := lo.Uniq(lo.Map(subs, func(sub *subscription.Subscription, _ int) string { return sub.CustomerID }))
		if len(subs) < eligibilityPageSize {
			return customerIDs, "", nil
		}
		return customerIDs, subs[len(subs)-1].ID, nil
	case UsageRollupAddon:
		filter := &types.SubscriptionLineItemFilter{QueryFilter: page}
		filter.EntityIDs = []string{entityID}
		filter.ActiveFilter = true
		filter.CurrentPeriodStart = lo.ToPtr(clock.Now())
		filter.IDAfter = after
		lineItems, err := s.SubscriptionLineItemRepo.List(ctx, filter)
		if err != nil {
			return nil, "", err
		}
		customerIDs := lo.Uniq(lo.Map(lineItems, func(li *subscription.SubscriptionLineItem, _ int) string { return li.CustomerID }))
		if len(lineItems) < eligibilityPageSize {
			return customerIDs, "", nil
		}
		return customerIDs, lineItems[len(lineItems)-1].ID, nil
	default:
		return nil, "", fmt.Errorf("usage rollup: unknown eligibility entity %q", entity)
	}
}

// usageRollupEnabled reports whether the tenant in ctx writes usage rollup; eligibility is kept only for those.
func (s *usageRollupService) usageRollupEnabled(ctx context.Context) bool {
	return s.Config != nil && s.Config.UsageRollup.IsEnabledForTenant(types.GetTenantID(ctx))
}

func usageRollupEligibilityKey(ctx context.Context, customerID string) string {
	return cache.GenerateKey(ctx, cache.PrefixUsageRollupEligibility, customerID)
}

// ineligibleReason evaluates the customer's active subscriptions and returns the first reason the
// customer can't be on the usage rollup path, or "" when it can.
func (s *usageRollupService) ineligibleReason(ctx context.Context, customerID string) (usageRollupIneligibleReason, error) {
	subs, err := s.SubRepo.List(ctx, &types.SubscriptionFilter{
		QueryFilter:        types.NewNoLimitQueryFilter(),
		CustomerID:         customerID,
		SubscriptionStatus: []types.SubscriptionStatus{types.SubscriptionStatusActive, types.SubscriptionStatusTrialing},
	})
	if err != nil {
		return "", err
	}
	for _, sub := range subs {
		if reason, err := s.subscriptionIneligibleReason(ctx, sub); err != nil || reason != "" {
			return reason, err
		}
	}
	return "", nil
}

func (s *usageRollupService) subscriptionIneligibleReason(ctx context.Context, sub *subscription.Subscription) (usageRollupIneligibleReason, error) {
	if sub.SubscriptionType != types.SubscriptionTypeStandalone || lo.FromPtr(sub.ParentSubscriptionID) != "" {
		return usageRollupIneligibleNotStandalone, nil
	}

	// A period that starts on a day before the subscription was created can start before the customer's first
	// checkpointed day, so neither the daily rows nor the ClickHouse read after the watermark hold its earliest usage.
	if sub.CurrentPeriodStart.UTC().Truncate(24 * time.Hour).Before(sub.CreatedAt.UTC().Truncate(24 * time.Hour)) {
		return usageRollupIneligibleBackdated, nil
	}

	if sub.HasCommitment() {
		return usageRollupIneligibleCommitment, nil
	}

	entityIDs := []string{sub.PlanID, sub.ID}
	if sub.PricingMode == types.SubscriptionPricingLatest {
		return s.entitlementReason(ctx, sub, entityIDs, nil)
	}

	if reason, err := s.commitmentReason(ctx, sub); err != nil || reason != "" {
		return reason, err
	}

	addonIDs, err := s.activeAddonIDs(ctx, sub)
	if err != nil {
		return "", err
	}
	entityIDs = append(entityIDs, addonIDs...)

	lines, err := s.loadUsageLineItems(ctx, sub)
	if err != nil {
		return "", err
	}
	if reason := lines.ineligibleReason(sub); reason != "" {
		return reason, nil
	}

	return s.entitlementReason(ctx, sub, entityIDs, lines.meters)
}

// commitmentReason rejects a subscription with a commitment in its current period: billing nets usage against it,
// including a commitment terminated mid-period, up to its termination.
func (s *usageRollupService) commitmentReason(ctx context.Context, sub *subscription.Subscription) (usageRollupIneligibleReason, error) {
	commitments, err := newCommitmentService(s.ServiceParams).ListOverlapping(ctx, sub.ID, sub.CurrentPeriodStart, sub.CurrentPeriodEnd)
	if err != nil {
		return "", err
	}
	for _, c := range commitments {
		if c.TerminatedAt == nil || c.TerminatedAt.After(sub.CurrentPeriodStart) {
			return usageRollupIneligibleCommitment, nil
		}
	}
	return "", nil
}

// activeAddonIDs returns the addons associated with sub in its current period. A cancelled addon still counts until
// its end date, as billing keeps its entitlements until then.
func (s *usageRollupService) activeAddonIDs(ctx context.Context, sub *subscription.Subscription) ([]string, error) {
	associations, err := NewAddonService(s.ServiceParams).GetActiveAddonAssociation(ctx, dto.GetActiveAddonAssociationRequest{
		EntityID:      sub.ID,
		EntityType:    types.AddonAssociationEntityTypeSubscription,
		StartDate:     lo.ToPtr(sub.CurrentPeriodStart),
		EndDate:       lo.ToPtr(sub.CurrentPeriodEnd),
		AddonStatuses: []types.AddonStatus{types.AddonStatusActive, types.AddonStatusCancelled},
	})
	if err != nil {
		return nil, err
	}
	return lo.Uniq(lo.Map(associations.Items, func(a *dto.AddonAssociationResponse, _ int) string { return a.AddonID })), nil
}

func (lines *usageRollupLineItems) ineligibleReason(sub *subscription.Subscription) usageRollupIneligibleReason {
	for _, li := range lines.lineItems {
		if _, active := newLineItemWindow(li, sub.CurrentPeriodStart, sub.CurrentPeriodEnd); !active {
			continue
		}

		switch {
		case li.HasAnyCommitment():
			return usageRollupIneligibleCommitment
		case li.PriceUnit != nil:
			return usageRollupIneligiblePriceUnit
		case li.EntityType == types.SubscriptionLineItemEntityTypeSubscription:
			return usageRollupIneligibleOverride
		}

		p, m := lines.prices[li.PriceID], lines.meters[li.MeterID]
		if p != nil && p.EntityType == types.PRICE_ENTITY_TYPE_SUBSCRIPTION {
			return usageRollupIneligibleOverride
		}
		if p == nil || m == nil || !usagerollup.SupportsAggregation(m.Aggregation.Type) ||
			price.IsBucketed(p, m) || keepsRunningAggregate(m) {
			return usageRollupIneligibleMeter
		}
	}

	return ""
}

// Grants can outlive an entitlement disabled or deleted mid-period. Check both the
// enabled entitlements and the grants billing applies to the current period.
func (s *usageRollupService) entitlementReason(
	ctx context.Context,
	sub *subscription.Subscription,
	entityIDs []string,
	meters map[string]*meter.Meter,
) (usageRollupIneligibleReason, error) {
	filter := types.NewNoLimitEntitlementFilter()
	filter.EntityIDs = entityIDs
	filter.IsEnabled = lo.ToPtr(true)
	filter.GrantScopes = []types.EntitlementGrantScopeEntityType{
		types.EntitlementGrantScopeFeature, types.EntitlementGrantScopeSubscription, types.EntitlementGrantScopeGroup,
	}
	entitlements, err := s.EntitlementRepo.List(ctx, filter)
	if err != nil {
		return "", err
	}
	var meteredFeatureIDs []string
	for _, e := range entitlements {
		if scope := e.EffectiveGrantScope(); scope == types.EntitlementGrantScopeSubscription || scope == types.EntitlementGrantScopeGroup {
			return usageRollupIneligibleEntitlement, nil
		}
		if e.FeatureType == types.FeatureTypeMetered && e.FeatureID != "" {
			meteredFeatureIDs = append(meteredFeatureIDs, e.FeatureID)
		}
	}
	grantFeatureIDs, reason, err := s.periodGrantFeatureIDs(ctx, sub)
	if err != nil || reason != "" {
		return reason, err
	}
	meteredFeatureIDs = append(meteredFeatureIDs, grantFeatureIDs...)
	if len(meteredFeatureIDs) == 0 {
		return "", nil
	}

	// Latest can start charging any of these meters without a customer cache sweep.
	if sub.PricingMode == types.SubscriptionPricingLatest {
		return usageRollupIneligibleEntitlement, nil
	}

	featureFilter := types.NewNoLimitFeatureFilter()
	featureFilter.FeatureIDs = lo.Uniq(meteredFeatureIDs)
	features, err := s.FeatureRepo.List(ctx, featureFilter)
	if err != nil {
		return "", err
	}
	for _, f := range features {
		if _, charged := meters[f.MeterID]; charged {
			return usageRollupIneligibleEntitlement, nil
		}
	}
	return "", nil
}

// periodGrantFeatureIDs reads the grants billing applies to sub's current period, with billing's filter. A
// subscription or group grant rejects sub; a feature grant returns its entitlement's feature, whatever that
// entitlement's state now.
func (s *usageRollupService) periodGrantFeatureIDs(ctx context.Context, sub *subscription.Subscription) ([]string, usageRollupIneligibleReason, error) {
	grants, err := s.EntitlementGrantRepo.List(ctx, types.NewNoLimitEntitlementGrantFilter().
		WithCustomerIDs(sub.CustomerID).
		WithSubscriptionIDs(sub.ID).
		WithCycleOverlap(sub.CurrentPeriodStart, sub.CurrentPeriodEnd))
	if err != nil {
		return nil, "", err
	}
	var featureIDs []string
	checked := make(map[string]bool, len(grants))
	for _, grant := range grants {
		if grant.ScopeEntityType != types.EntitlementGrantScopeFeature {
			return nil, usageRollupIneligibleEntitlement, nil
		}
		if checked[grant.EntitlementConfigID] {
			continue
		}
		checked[grant.EntitlementConfigID] = true
		ent, err := s.EntitlementRepo.Get(ctx, grant.EntitlementConfigID)
		if ierr.IsNotFound(err) {
			return nil, usageRollupIneligibleEntitlement, nil // can't tell which meter the grant discounts
		}
		if err != nil {
			return nil, "", err
		}
		if ent.FeatureID != "" {
			featureIDs = append(featureIDs, ent.FeatureID)
		}
	}
	return featureIDs, "", nil
}

func (s *usageRollupService) IsUsageRollupEligible(ctx context.Context, usage *SubscriptionMeterUsage, source types.UsageSource) bool {
	if (source != types.UsageSourceWallet && source != types.UsageSourceAnalytics) || !readsUsageRollup(ctx, s.Config) {
		return false
	}

	sub := usage.Subscription
	eligible, err := s.isEligible(ctx, sub.CustomerID)
	if err != nil {
		s.Logger.Error(ctx, "usage rollup: failed to read eligibility, reading Postgres and ClickHouse", "error", err, "customer_id", sub.CustomerID)
		return false
	}
	if !eligible || sub.PricingMode != types.SubscriptionPricingLatest {
		return eligible
	}

	lines := usageRollupLineItems{lineItems: sub.LineItems, prices: usage.PriceMap, meters: usage.MeterMap}
	return lines.ineligibleReason(sub) == ""
}

// readsUsageRollup reports whether reads in ctx take the usage rollup path: the path forced on ctx, else
// whether the tenant is enabled.
func readsUsageRollup(ctx context.Context, cfg *config.Configuration) bool {
	if cfg == nil {
		return false
	}
	if rollup, forced := ctx.Value(usageRollupPathKey{}).(bool); forced {
		return rollup
	}
	usageRollup := cfg.UsageRollup
	return usageRollup.Enabled && slices.Contains(usageRollup.EnabledTenants, types.GetTenantID(ctx))
}

// isEligible reads the flag from the cache, then Postgres, and evaluates it when a write has cleared it.
// TODO: clear the flag when a subscription's billing period rolls over. Until then a customer made ineligible by a
// commitment stays ineligible after it ends, and one eligible stays so when a commitment starts in a later period.
func (s *usageRollupService) isEligible(ctx context.Context, customerID string) (bool, error) {
	key := usageRollupEligibilityKey(ctx, customerID)
	if cached, found := s.RedisCache.Get(ctx, key); found {
		if eligible, ok := cache.UnmarshalCacheValue[bool](cached); ok {
			return *eligible, nil
		}
	}
	saved, err := s.CustomerRepo.GetUsageRollupEligible(ctx, customerID)
	if err != nil {
		return false, err
	}
	if saved == nil {
		reason, err := s.ineligibleReason(ctx, customerID)
		if err != nil {
			return false, err
		}
		saved = lo.ToPtr(reason == "")
		if err := s.CustomerRepo.SetUsageRollupEligible(ctx, customerID, *saved); err != nil {
			return false, err
		}
	}
	s.RedisCache.Set(ctx, key, *saved, usageRollupEligibilityTTL)
	return *saved, nil
}

// loadUsageLineItems reads sub's usage line items live in its current period, with their prices (ended ones
// included) and meters.
func (s *usageRollupService) loadUsageLineItems(ctx context.Context, sub *subscription.Subscription) (*usageRollupLineItems, error) {
	items, err := NewMeterUsageService(s.ServiceParams).ListUsageLineItems(ctx, sub, sub.CurrentPeriodStart, false)
	if err != nil {
		return nil, err
	}
	var usageLineItems []*subscription.SubscriptionLineItem
	for _, li := range items {
		if li.PriceType == types.PRICE_TYPE_USAGE && li.MeterID != "" && li.StartDate.Before(sub.CurrentPeriodEnd) {
			usageLineItems = append(usageLineItems, li)
		}
	}

	prices, meters, err := loadUsagePrices(ctx, s.ServiceParams, usageLineItems)
	if err != nil {
		return nil, err
	}
	return &usageRollupLineItems{lineItems: usageLineItems, prices: prices, meters: meters}, nil
}

// PeriodQuantities plans what to read (checkpoint rows that count whole, windows from ClickHouse, hours from Redis),
// reads it, and folds it into the line item windows.
func (s *usageRollupService) PeriodQuantities(
	ctx context.Context,
	sub *subscription.Subscription,
	lineItemWindows []lineItemWindow,
	meters map[string]*meter.Meter,
) (map[lineItemWindow]decimal.Decimal, error) {
	cust, err := s.CustomerRepo.Get(ctx, sub.CustomerID)
	if err != nil {
		return nil, err
	}
	snapshot, err := s.periodSnapshot(ctx, sub.CustomerID, sub.CurrentPeriodStart)
	if err != nil {
		return nil, err
	}

	// Plan.
	usage, clickHouseWindows := checkpointedUsage(snapshot, sub.CurrentPeriodStart.UTC(), lineItemWindows, meters)
	from := sub.CurrentPeriodStart
	if !snapshot.AggregatedUntil.IsZero() {
		from = snapshot.AggregatedUntil
	}
	now := clock.Now()
	end, ongoing := now, sub.CurrentPeriodEnd.After(now)
	if !ongoing {
		end = sub.CurrentPeriodEnd
	}

	var boundaries []time.Time
	for _, liWindow := range lineItemWindows {
		boundaries = append(boundaries, liWindow.start, liWindow.end)
	}

	// Manual lines keep their existing hour-start attribution. Latest rates take effect mid-hour.
	var priceEdges []time.Time
	if sub.PricingMode == types.SubscriptionPricingLatest {
		priceEdges = boundaries
	}

	meterIDs := lo.Keys(meters)
	gapWindows, hours := planUsageReads(from, end, s.Config.UsageRollup.Cutoff(now), ongoing, priceEdges)
	for _, window := range gapWindows {
		clickHouseWindows = append(clickHouseWindows, clickHouseWindow{window: window, meterIDs: meterIDs})
	}

	// Read.
	fromClickHouse, err := s.readClickHouse(ctx, cust.ExternalID, clickHouseWindows, boundaries, meters)
	if err != nil {
		return nil, err
	}
	fromRedis, err := s.readRedis(ctx, cust.ExternalID, hours)
	if err != nil {
		return nil, err
	}

	// Fold.
	usage = append(usage, fromClickHouse...)
	usage = append(usage, fromRedis...)
	return foldUsage(lineItemWindows, meters, usage), nil
}

// usageAt is one meter's usage, counted toward the line item windows holding at.
type usageAt struct {
	meterID  string
	at       time.Time
	quantity decimal.Decimal
}

// clickHouseWindow is a window of usage to read from ClickHouse for these meters: part of a checkpointed day the
// period start or a line item edge cuts, or the gap after the watermark.
type clickHouseWindow struct {
	window   usageWindow
	meterIDs []string
}

// checkpointedUsage splits the snapshot's daily rows: a row inside one line item window counts whole, and a row the
// period start or a line item edge cuts is returned as a ClickHouse window of its part in the period.
func checkpointedUsage(
	snapshot *usageSnapshot,
	periodStart time.Time,
	lineItemWindows []lineItemWindow,
	meters map[string]*meter.Meter,
) ([]usageAt, []clickHouseWindow) {
	var usage []usageAt
	partialMeters := make(map[usageWindow][]string)
	for _, row := range snapshot.Rows {
		if _, charged := meters[row.MeterID]; !charged {
			continue
		}
		window := usageWindow{
			start: types.LatestOf(row.StartTime, periodStart),
			end:   types.EarliestOf(row.EndTime, snapshot.AggregatedUntil),
		}
		if window.start.Equal(row.StartTime) && !window.cutBy(boundariesOf(lineItemWindows, row.MeterID)) {
			usage = append(usage, usageAt{meterID: row.MeterID, at: row.StartTime, quantity: row.Total})
			continue
		}
		partialMeters[window] = append(partialMeters[window], row.MeterID)
	}

	clickHouseWindows := make([]clickHouseWindow, 0, len(partialMeters))
	for window, meterIDs := range partialMeters {
		clickHouseWindows = append(clickHouseWindows, clickHouseWindow{window: window, meterIDs: meterIDs})
	}
	return usage, clickHouseWindows
}

// readClickHouse reads the customer's usage in each window, cut at line item edges. Pieces with the same aggregation
// and meters, which do not overlap, share one query with a time range per piece. It reads without FINAL: the result
// is read again on every request, so a duplicate not merged yet is a short overcount.
func (s *usageRollupService) readClickHouse(
	ctx context.Context,
	externalCustomerID string,
	clickHouseWindows []clickHouseWindow,
	boundaries []time.Time,
	meters map[string]*meter.Meter,
) ([]usageAt, error) {
	queries := make(map[string]*events.MeterUsageQueryParams)
	for _, w := range clickHouseWindows {
		meterIDsByAggregation := lo.GroupBy(w.meterIDs, func(meterID string) types.AggregationType {
			return meters[meterID].Aggregation.Type
		})
		for _, piece := range splitWindow(w.window, boundaries) {
			// meter_usage timestamps are whole seconds and ClickHouse compares against whole seconds, so a piece
			// within one second holds no usage.
			if !piece.end.Truncate(time.Second).After(piece.start.Truncate(time.Second)) {
				continue
			}
			for aggregation, meterIDs := range meterIDsByAggregation {
				sort.Strings(meterIDs)
				key := string(aggregation) + "|" + strings.Join(meterIDs, ",")
				if queries[key] == nil {
					queries[key] = &events.MeterUsageQueryParams{
						TenantID:           types.GetTenantID(ctx),
						EnvironmentID:      types.GetEnvironmentID(ctx),
						ExternalCustomerID: externalCustomerID,
						MeterIDs:           meterIDs,
						AggregationType:    aggregation,
					}
				}
				queries[key].TimeRanges = append(queries[key].TimeRanges, events.TimeRange{Start: piece.start, End: piece.end})
			}
		}
	}

	var usage []usageAt
	for _, params := range queries {
		metrics.RecordCounter(ctx, metrics.UsageRollupGapQueries, 1)
		totals, err := s.MeterUsageRepo.GetUsageByRanges(ctx, params)
		if err != nil {
			return nil, err
		}
		for _, total := range totals {
			usage = append(usage, usageAt{meterID: total.MeterID, at: params.TimeRanges[total.Range].Start, quantity: total.Quantity})
		}
	}
	return usage, nil
}

// readRedis returns the customer's usage in the Redis hours. Redis cannot split an hour, so an hour holding a line
// item edge counts toward the window it starts in.
func (s *usageRollupService) readRedis(ctx context.Context, externalCustomerID string, hours []time.Time) ([]usageAt, error) {
	hourlyUsage, err := s.HourlyUsageRepo.ListCustomerHourlyUsage(ctx, externalCustomerID, hours)
	if err != nil {
		return nil, err
	}
	usage := make([]usageAt, 0, len(hourlyUsage))
	for _, hour := range hourlyUsage {
		usage = append(usage, usageAt{meterID: hour.MeterID, at: hour.Hour, quantity: hour.Quantity})
	}
	return usage, nil
}

// foldUsage adds each usage into every window of its meter holding it: a plan and an addon line item on one meter
// each bill it. MAX keeps the higher value, SUM and COUNT add.
func foldUsage(lineItemWindows []lineItemWindow, meters map[string]*meter.Meter, usage []usageAt) map[lineItemWindow]decimal.Decimal {
	quantities := make(map[lineItemWindow]decimal.Decimal)
	for _, u := range usage {
		m, charged := meters[u.meterID]
		if !charged {
			continue
		}
		for _, liWindow := range lineItemWindows {
			if liWindow.meterID != u.meterID || u.at.Before(liWindow.start) || !u.at.Before(liWindow.end) {
				continue
			}
			stored, hasStored := quantities[liWindow]
			if hasStored && m.Aggregation.Type == types.AggregationMax {
				quantities[liWindow] = decimal.Max(stored, u.quantity)
				continue
			}
			quantities[liWindow] = stored.Add(u.quantity)
		}
	}
	return quantities
}

// cutBy reports whether any of the times falls strictly inside the window.
func (w usageWindow) cutBy(times []time.Time) bool {
	return lo.ContainsBy(times, func(t time.Time) bool { return t.After(w.start) && t.Before(w.end) })
}

// boundariesOf returns the starts and ends of the meter's line item windows.
func boundariesOf(lineItemWindows []lineItemWindow, meterID string) []time.Time {
	var boundaries []time.Time
	for _, liWindow := range lineItemWindows {
		if liWindow.meterID == meterID {
			boundaries = append(boundaries, liWindow.start, liWindow.end)
		}
	}
	return boundaries
}

// splitWindow cuts w at every boundary strictly inside it, so no piece crosses a line item edge.
func splitWindow(w usageWindow, boundaries []time.Time) []usageWindow {
	sorted := lo.Uniq(boundaries)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Before(sorted[j]) })
	pieces := make([]usageWindow, 0, 1)
	start := w.start
	for _, b := range sorted {
		if b.After(start) && b.Before(w.end) {
			pieces = append(pieces, usageWindow{start: start, end: b})
			start = b
		}
	}
	return append(pieces, usageWindow{start: start, end: w.end})
}

// planUsageReads splits [from, end) into ranges read from ClickHouse and whole hours read from Redis.
// Redis holds hours from the cutoff on; ClickHouse reads what is before the cutoff and any partial hour
// at either edge, whose Redis hour also holds usage outside the period. An ongoing period's current hour is
// read from Redis, as it holds nothing after now.
func planUsageReads(from, end, cutoff time.Time, ongoing bool, boundaries []time.Time) ([]usageWindow, []time.Time) {
	if !end.After(from) {
		return nil, nil
	}
	firstHour := ceilHour(lo.Latest(from, cutoff))
	afterLastHour := end.Truncate(time.Hour)
	if ongoing {
		afterLastHour = ceilHour(end)
	}
	if !afterLastHour.After(firstHour) {
		return []usageWindow{{start: from, end: end}}, nil
	}

	var clickhouse []usageWindow
	if from.Before(firstHour) {
		clickhouse = append(clickhouse, usageWindow{start: from, end: firstHour})
	}
	if afterLastHour.Before(end) {
		clickhouse = append(clickhouse, usageWindow{start: afterLastHour, end: end})
	}
	var hours []time.Time
	for hour := firstHour; hour.Before(afterLastHour); hour = hour.Add(time.Hour) {
		// A Redis total cannot be attributed to two different prices in the same hour.
		window := usageWindow{start: hour, end: types.EarliestOf(hour.Add(time.Hour), end)}
		if window.cutBy(boundaries) {
			clickhouse = append(clickhouse, window)
			continue
		}
		hours = append(hours, hour)
	}
	return clickhouse, hours
}

func ceilHour(t time.Time) time.Time {
	floor := t.Truncate(time.Hour)
	if floor.Equal(t) {
		return t
	}
	return floor.Add(time.Hour)
}

func usageSnapshotKey(ctx context.Context, customerID string, periodStart time.Time) string {
	return cache.GenerateKey(ctx, cache.PrefixUsageSnapshot, customerID, periodStart.Unix())
}

// periodSnapshot reads a period's checkpoint through the snapshot cache. A period with no checkpoint has a zero
// AggregatedUntil.
// TODO: read the watermark and the rows from one state. A checkpoint committed between the two reads counts its
// hour twice, and the snapshot can stay cached until it expires.
func (s *usageRollupService) periodSnapshot(ctx context.Context, customerID string, periodStart time.Time) (*usageSnapshot, error) {
	key := usageSnapshotKey(ctx, customerID, periodStart)
	if cached, found := s.RedisCache.Get(ctx, key); found {
		if snapshot, ok := cache.UnmarshalCacheValue[usageSnapshot](cached); ok {
			return snapshot, nil
		}
	}
	watermarks, err := s.MeterUsageCheckpointRepo.ListMeterUsageCheckpointWatermarks(ctx, []string{customerID})
	if err != nil {
		return nil, err
	}
	snapshot := &usageSnapshot{}
	// At most one row (unique per customer); none means never checkpointed. A watermark from before this period
	// means nothing of it is counted yet: totals start at the period start.
	if len(watermarks) > 0 {
		snapshot.AggregatedUntil = types.LatestOf(watermarks[0].AggregatedUntil, periodStart)
	}
	if snapshot.AggregatedUntil.After(periodStart) {
		rows, err := s.MeterUsageCheckpointRepo.ListDailyTotals(ctx, customerID, periodStart, snapshot.AggregatedUntil)
		if err != nil {
			return nil, err
		}
		snapshot.Rows = lo.Map(rows, func(row meterusagecheckpoint.DailyTotal, _ int) usageSnapshotRow {
			return usageSnapshotRow{MeterID: row.MeterID, StartTime: row.StartTime, EndTime: row.EndTime, Total: row.Quantity}
		})
	}
	s.RedisCache.Set(ctx, key, snapshot, usageSnapshotTTL)
	return snapshot, nil
}
