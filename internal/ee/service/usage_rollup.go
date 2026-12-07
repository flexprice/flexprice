package service

import (
	"context"
	"fmt"
	"slices"
	"sort"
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

// UsageRollupService keeps the per-customer flag that puts a customer's wallet reads on the usage rollup path,
// and serves that path its plan and addon prices and usage quantities.
type UsageRollupService interface {
	// ClearEligibility clears, in ctx's transaction, the flag of every customer whose billing a write to the entity
	// can change, so their next wallet read evaluates it again. Failures are logged, never returned: callers are
	// writes that must not fail on this.
	ClearEligibility(ctx context.Context, entity UsageRollupEntity, entityID string)
	// LineItemsChanged drops the cached line items of the subscriptions and recomputes their customers' checkpointed
	// segments, after their line items changed. Failures are logged, never returned.
	LineItemsChanged(ctx context.Context, subscriptionIDs []string)
	// IsUsageRollupEligible reports whether this read of sub is on the usage rollup path: a wallet read, for a tenant
	// with the usage rollup enabled, and a customer whose flag is set.
	IsUsageRollupEligible(ctx context.Context, sub *subscription.Subscription, source types.UsageSource) bool
	// UsageLineItems returns sub's usage line items in its current period with their prices and meters, through
	// the cache. Call it only for a subscription on the usage rollup path.
	UsageLineItems(ctx context.Context, sub *subscription.Subscription) (*usageRollupLineItems, error)
	// PeriodQuantities returns sub's current-period usage of each segment with usage. Call it only for a
	// subscription on the usage rollup path.
	PeriodQuantities(ctx context.Context, sub *subscription.Subscription, segments []meterSegment, meters map[string]*meter.Meter) (map[meterSegment]decimal.Decimal, error)
}

// UsageRollupEntity is the kind of entity whose write changes which customers are on the usage rollup path.
type UsageRollupEntity string

const (
	UsageRollupSubscription UsageRollupEntity = "subscription"
	UsageRollupPlan         UsageRollupEntity = "plan"
	UsageRollupAddon        UsageRollupEntity = "addon"
)

type usageRollupIneligibleReason string

const (
	usageRollupIneligibleNotStandalone usageRollupIneligibleReason = "not_standalone"
	usageRollupIneligibleCommitment    usageRollupIneligibleReason = "commitment"
	usageRollupIneligibleGrant         usageRollupIneligibleReason = "grant"
	usageRollupIneligibleEntitlement   usageRollupIneligibleReason = "entitlement"
	usageRollupIneligibleMeter         usageRollupIneligibleReason = "meter"
	usageRollupIneligiblePriceUnit     usageRollupIneligibleReason = "price_unit"
)

const (
	// usageRollupCacheTTL bounds how long a change no refresh caught can leave stale cached prices or addons.
	usageRollupCacheTTL = 10 * time.Minute
	// usageRollupEligibilityTTL bounds how long a cached flag outlives a write that cleared it.
	usageRollupEligibilityTTL = time.Hour
	// usageSnapshotTTL backs up the checkpoint job, which drops a period's snapshot after updating it.
	usageSnapshotTTL = time.Hour
	// usageSegmentRecomputeTimeout bounds a recompute after a subscription write.
	usageSegmentRecomputeTimeout = 2 * time.Minute
)

// Outcomes of a wallet read for a tenant that reads from the usage rollup, recorded on usage_rollup.reads.
const (
	usageRollupReadServed     = "fast"
	usageRollupReadIneligible = "ineligible"
	usageRollupReadError      = "error"
)

// Outcomes of comparing a shadow tenant's wallet balance on both paths, recorded on usage_rollup.shadow_reads.
const (
	usageRollupShadowMatch      = "match"
	usageRollupShadowMismatch   = "mismatch"
	usageRollupShadowIneligible = "ineligible"
	usageRollupShadowError      = "error"
)

// usageRollupShadowReadKey marks a context whose wallet read takes the usage rollup path for a shadow tenant.
type usageRollupShadowReadKey struct{}

func withUsageRollupShadowRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, usageRollupShadowReadKey{}, true)
}

// customerAndAddons is the subscription's external customer ID and the addons active in its current period,
// cached per subscription and period. Exported fields: it is stored as JSON.
type customerAndAddons struct {
	ExternalCustomerID string   `json:"external_customer_id"`
	AddonIDs           []string `json:"addon_ids"`
}

// usageRollupLineItems is a subscription's usage line items in its current period, with their prices and meters
// by ID. Exported fields: it is stored as JSON.
type usageRollupLineItems struct {
	PeriodStart time.Time                            `json:"period_start"`
	LineItems   []*subscription.SubscriptionLineItem `json:"line_items"`
	Prices      map[string]*price.Price              `json:"prices"`
	Meters      map[string]*meter.Meter              `json:"meters"`
}

// usageSnapshot is a period's checkpoint: the time its totals run to and its segment rows. Exported fields: it is
// stored as JSON.
type usageSnapshot struct {
	AggregatedUntil time.Time          `json:"aggregated_until"`
	Rows            []usageSnapshotRow `json:"rows"`
}

// usageSnapshotRow is one meter's checkpointed total of the segment starting at SegmentStart.
type usageSnapshotRow struct {
	MeterID      string          `json:"meter_id"`
	SegmentStart time.Time       `json:"segment_start"`
	Total        decimal.Decimal `json:"total"`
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
	// Callers clear after their write commits; a client gone mid-request must not leave the flag set.
	ctx = context.WithoutCancel(ctx)
	customerIDs, subscriptionIDs, err := s.eligibilityCustomers(ctx, entity, entityID)
	if err != nil {
		s.Logger.Error(ctx, "usage rollup: failed to resolve customers to clear", "error", err, "entity", entity, "entity_id", entityID)
		return
	}
	if err := s.CustomerRepo.ClearUsageRollupEligible(ctx, customerIDs); err != nil {
		s.Logger.Error(ctx, "usage rollup: failed to clear eligibility", "error", err, "entity", entity, "entity_id", entityID)
		return
	}
	if s.RedisCache == nil {
		return
	}
	// Dropped after commit, so a read in between can't cache the old flag or line items again. A subscription
	// write may have changed its line items behind the watermark, so its segments are recomputed too.
	afterCommit := func() {
		for _, customerID := range customerIDs {
			s.RedisCache.ForceCacheDelete(ctx, usageRollupEligibilityKey(ctx, customerID))
		}
		for _, subscriptionID := range subscriptionIDs {
			s.RedisCache.ForceCacheDelete(ctx, usageRollupLineItemsKey(ctx, subscriptionID))
		}
		if entity == UsageRollupSubscription {
			s.lineItemsChangedAsync(ctx, subscriptionIDs)
		}
	}
	if !types.RegisterPostCommit(ctx, afterCommit) {
		afterCommit()
	}
}

func (s *usageRollupService) LineItemsChanged(ctx context.Context, subscriptionIDs []string) {
	if !s.usageRollupEnabled(ctx) || len(subscriptionIDs) == 0 {
		return
	}
	if s.RedisCache != nil {
		for _, subscriptionID := range subscriptionIDs {
			s.RedisCache.ForceCacheDelete(ctx, usageRollupLineItemsKey(ctx, subscriptionID))
		}
	}
	filter := types.NewNoLimitSubscriptionFilter()
	filter.SubscriptionIDs = subscriptionIDs
	filter.SubscriptionStatus = []types.SubscriptionStatus{types.SubscriptionStatusActive, types.SubscriptionStatusTrialing}
	subs, err := s.SubRepo.List(ctx, filter)
	if err == nil {
		customerIDs := lo.Uniq(lo.Map(subs, func(sub *subscription.Subscription, _ int) string { return sub.CustomerID }))
		err = NewUsageCheckpointService(s.ServiceParams).RecomputeCustomerSegments(ctx, customerIDs)
	}
	if err != nil {
		// The customers stay on the old line items' prices for the checkpointed part of the period until the next
		// change or the period ends.
		metrics.RecordCounter(ctx, metrics.UsageSegmentRecomputes, int64(len(subscriptionIDs)), metrics.L(metrics.KeyOutcome, "error"))
		s.Logger.Error(ctx, "usage rollup: failed to recompute segments after a line item change", "error", err,
			"subscription_ids", subscriptionIDs)
	}
}

// lineItemsChangedAsync runs LineItemsChanged off the request: it reads ClickHouse, which a subscription write
// must not wait for.
func (s *usageRollupService) lineItemsChangedAsync(ctx context.Context, subscriptionIDs []string) {
	detached, cancel := context.WithTimeout(types.WithoutDBTransaction(context.WithoutCancel(ctx)), usageSegmentRecomputeTimeout)
	// The recompute outlives the request, so it works on its own copy of the config.
	params := s.ServiceParams
	if params.Config != nil {
		cfg := *params.Config
		params.Config = &cfg
	}
	recompute := &usageRollupService{ServiceParams: params}
	go func() {
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				s.Logger.Error(detached, "usage rollup: panic recomputing segments", "error", fmt.Sprintf("%v", r),
					"subscription_ids", subscriptionIDs)
			}
		}()
		recompute.LineItemsChanged(detached, subscriptionIDs)
	}()
}

// eligibilityCustomers returns the customers whose billing a write to the entity can change, and their
// subscriptions it touches.
func (s *usageRollupService) eligibilityCustomers(ctx context.Context, entity UsageRollupEntity, entityID string) ([]string, []string, error) {
	switch entity {
	case UsageRollupSubscription:
		sub, err := s.SubRepo.Get(ctx, entityID)
		if err != nil {
			return nil, nil, err
		}
		return []string{sub.CustomerID}, []string{sub.ID}, nil
	case UsageRollupPlan:
		subs, err := s.SubRepo.List(ctx, &types.SubscriptionFilter{
			QueryFilter:        types.NewNoLimitQueryFilter(),
			PlanID:             entityID,
			SubscriptionStatus: []types.SubscriptionStatus{types.SubscriptionStatusActive, types.SubscriptionStatusTrialing},
		})
		if err != nil {
			return nil, nil, err
		}
		return lo.Uniq(lo.Map(subs, func(sub *subscription.Subscription, _ int) string { return sub.CustomerID })),
			lo.Map(subs, func(sub *subscription.Subscription, _ int) string { return sub.ID }), nil
	case UsageRollupAddon:
		// An addon has few prices, so its live line items are few per subscription and carry the customer.
		filter := types.NewNoLimitSubscriptionLineItemFilter()
		filter.EntityIDs = []string{entityID}
		filter.ActiveFilter = true
		filter.CurrentPeriodStart = lo.ToPtr(clock.Now())
		lineItems, err := s.SubscriptionLineItemRepo.List(ctx, filter)
		if err != nil {
			return nil, nil, err
		}
		return lo.Uniq(lo.Map(lineItems, func(li *subscription.SubscriptionLineItem, _ int) string { return li.CustomerID })),
			lo.Uniq(lo.Map(lineItems, func(li *subscription.SubscriptionLineItem, _ int) string { return li.SubscriptionID })), nil
	default:
		return nil, nil, fmt.Errorf("usage rollup: unknown eligibility entity %q", entity)
	}
}

// usageRollupEnabled reports whether the tenant in ctx writes usage rollup; eligibility is kept only for those.
func (s *usageRollupService) usageRollupEnabled(ctx context.Context) bool {
	return s.Config != nil && s.Config.UsageRollup.IsEnabledForTenant(types.GetTenantID(ctx))
}

func usageRollupEligibilityKey(ctx context.Context, customerID string) string {
	return cache.GenerateKey(ctx, cache.PrefixUsageRollupEligibility, customerID)
}

func customerAndAddonsKey(ctx context.Context, sub *subscription.Subscription) string {
	return cache.GenerateKey(ctx, cache.PrefixUsageRollupCustomerAddons, sub.ID, sub.CurrentPeriodStart.Unix())
}

func usageRollupLineItemsKey(ctx context.Context, subscriptionID string) string {
	return cache.GenerateKey(ctx, cache.PrefixUsageRollupLineItems, subscriptionID)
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

// subscriptionIneligibleReason checks one subscription: its shape and commitments, then its usage line items, then
// the entitlements on its plan, addons and itself.
func (s *usageRollupService) subscriptionIneligibleReason(ctx context.Context, sub *subscription.Subscription) (usageRollupIneligibleReason, error) {
	if sub.SubscriptionType != types.SubscriptionTypeStandalone || lo.FromPtr(sub.ParentSubscriptionID) != "" {
		return usageRollupIneligibleNotStandalone, nil
	}
	if reason, err := s.commitmentReason(ctx, sub); err != nil || reason != "" {
		return reason, err
	}
	addonIDs, err := s.activeAddonIDs(ctx, sub)
	if err != nil {
		return "", err
	}
	lineItems, reason, err := s.lineItemReason(ctx, sub)
	if err != nil || reason != "" {
		return reason, err
	}
	return s.entitlementReason(ctx, sub, append([]string{sub.PlanID, sub.ID}, addonIDs...), lineItems.Meters)
}

// commitmentReason rejects a subscription with a commitment in its current period: billing nets usage against it,
// including a commitment terminated mid-period, up to its termination.
func (s *usageRollupService) commitmentReason(ctx context.Context, sub *subscription.Subscription) (usageRollupIneligibleReason, error) {
	if sub.HasCommitment() {
		return usageRollupIneligibleCommitment, nil
	}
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

// activeAddonIDs returns the addons associated with sub in its current period.
func (s *usageRollupService) activeAddonIDs(ctx context.Context, sub *subscription.Subscription) ([]string, error) {
	associations, err := NewAddonService(s.ServiceParams).GetActiveAddonAssociation(ctx, dto.GetActiveAddonAssociationRequest{
		EntityID:   sub.ID,
		EntityType: types.AddonAssociationEntityTypeSubscription,
		StartDate:  lo.ToPtr(sub.CurrentPeriodStart),
		EndDate:    lo.ToPtr(sub.CurrentPeriodEnd),
	})
	if err != nil {
		return nil, err
	}
	return lo.Uniq(lo.Map(associations.Items, func(a *dto.AddonAssociationResponse, _ int) string { return a.AddonID })), nil
}

// lineItemReason loads sub's usage line items in its current period and rejects one billing nets against a
// commitment, prices in a price unit, or whose meter the usage rollup can't hold.
func (s *usageRollupService) lineItemReason(ctx context.Context, sub *subscription.Subscription) (*usageRollupLineItems, usageRollupIneligibleReason, error) {
	lineItems, err := s.loadUsageLineItems(ctx, sub)
	if err != nil {
		return nil, "", err
	}
	for _, li := range lineItems.LineItems {
		switch {
		case li.HasAnyCommitment():
			return nil, usageRollupIneligibleCommitment, nil
		case li.PriceUnit != nil:
			return nil, usageRollupIneligiblePriceUnit, nil
		}
		p, m := lineItems.Prices[li.PriceID], lineItems.Meters[li.MeterID]
		if p == nil || m == nil || !usagerollup.SupportsAggregation(m.Aggregation.Type) || price.IsBucketed(p, m) || keepsRunningAggregate(m) {
			return nil, usageRollupIneligibleMeter, nil
		}
	}
	return lineItems, "", nil
}

// entitlementReason rejects a subscription whose usage an entitlement changes: a subscription or group grant, or a
// metered feature on a charged meter. It checks the enabled entitlements of entityIDs and the grants billing
// applies to the current period, which outlive an entitlement disabled or deleted mid-period.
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

func (s *usageRollupService) IsUsageRollupEligible(ctx context.Context, sub *subscription.Subscription, source types.UsageSource) bool {
	if source != types.UsageSourceWallet || !readsUsageRollup(ctx, s.Config) {
		return false
	}
	eligible, err := s.isEligible(ctx, sub.CustomerID)
	if err != nil {
		s.Logger.Error(ctx, "usage rollup: failed to read eligibility, reading Postgres and ClickHouse", "error", err, "customer_id", sub.CustomerID)
		return false
	}
	return eligible
}

// readsUsageRollup reports whether wallet reads in ctx take the usage rollup path: an enabled tenant, or a shadow
// tenant's comparison read.
func readsUsageRollup(ctx context.Context, cfg *config.Configuration) bool {
	if cfg == nil {
		return false
	}
	shadowRead, _ := ctx.Value(usageRollupShadowReadKey{}).(bool)
	usageRollup := cfg.UsageRollup
	return shadowRead || (usageRollup.Enabled && slices.Contains(usageRollup.EnabledTenants, types.GetTenantID(ctx)))
}

// isEligible reads the flag from the cache, then Postgres, and evaluates it when a write has cleared it.
func (s *usageRollupService) isEligible(ctx context.Context, customerID string) (bool, error) {
	key := usageRollupEligibilityKey(ctx, customerID)
	if cached, found := s.RedisCache.ForceCacheGet(ctx, key); found {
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
	s.RedisCache.ForceCacheSet(ctx, key, *saved, usageRollupEligibilityTTL)
	return *saved, nil
}

func (s *usageRollupService) UsageLineItems(ctx context.Context, sub *subscription.Subscription) (*usageRollupLineItems, error) {
	key := usageRollupLineItemsKey(ctx, sub.ID)
	if cached, found := s.RedisCache.ForceCacheGet(ctx, key); found {
		// A cached entry from before the period rolled over is read afresh.
		if lineItems, ok := cache.UnmarshalCacheValue[usageRollupLineItems](cached); ok && lineItems.PeriodStart.Equal(sub.CurrentPeriodStart) {
			return lineItems, nil
		}
	}
	lineItems, err := s.loadUsageLineItems(ctx, sub)
	if err != nil {
		return nil, err
	}
	s.RedisCache.ForceCacheSet(ctx, key, lineItems, usageRollupCacheTTL)
	return lineItems, nil
}

// loadUsageLineItems reads from Postgres sub's usage line items live in its current period, with their prices
// (ended ones included) and meters.
func (s *usageRollupService) loadUsageLineItems(ctx context.Context, sub *subscription.Subscription) (*usageRollupLineItems, error) {
	filter := types.NewNoLimitSubscriptionLineItemFilter()
	filter.SubscriptionIDs = []string{sub.ID}
	filter.ActiveFilter = true
	filter.CurrentPeriodStart = lo.ToPtr(sub.CurrentPeriodStart)
	items, err := s.SubscriptionLineItemRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	lineItems := &usageRollupLineItems{PeriodStart: sub.CurrentPeriodStart, Prices: make(map[string]*price.Price), Meters: make(map[string]*meter.Meter)}
	for _, li := range items {
		if li.PriceType == types.PRICE_TYPE_USAGE && li.MeterID != "" && li.StartDate.Before(sub.CurrentPeriodEnd) {
			lineItems.LineItems = append(lineItems.LineItems, li)
		}
	}
	if len(lineItems.LineItems) == 0 {
		return lineItems, nil
	}
	priceFilter := types.NewNoLimitPriceFilter()
	priceFilter.PriceIDs = lo.Uniq(lo.Map(lineItems.LineItems, func(li *subscription.SubscriptionLineItem, _ int) string { return li.PriceID }))
	priceFilter.AllowExpiredPrices = true
	priceFilter.Expand = lo.ToPtr(string(types.ExpandMeters))
	list, err := NewPriceService(s.ServiceParams).GetPrices(ctx, priceFilter)
	if err != nil {
		return nil, err
	}
	for _, p := range list.Items {
		lineItems.Prices[p.ID] = p.Price
		if p.Meter != nil {
			lineItems.Meters[p.MeterID] = p.Meter.ToMeter()
		}
	}
	return lineItems, nil
}

// cachedCustomerAndAddons reads the subscription's external customer ID and active addons through the cache.
// The key holds the period, so a rollover reads them afresh; within a period an addon change makes the
// customer ineligible.
func (s *usageRollupService) cachedCustomerAndAddons(ctx context.Context, sub *subscription.Subscription) (*customerAndAddons, error) {
	key := customerAndAddonsKey(ctx, sub)
	if cached, found := s.RedisCache.ForceCacheGet(ctx, key); found {
		if value, ok := cache.UnmarshalCacheValue[customerAndAddons](cached); ok {
			return value, nil
		}
	}
	cust, err := s.CustomerRepo.Get(ctx, sub.CustomerID)
	if err != nil {
		return nil, err
	}
	addonIDs, err := s.activeAddonIDs(ctx, sub)
	if err != nil {
		return nil, err
	}
	value := &customerAndAddons{ExternalCustomerID: cust.ExternalID, AddonIDs: addonIDs}
	s.RedisCache.ForceCacheSet(ctx, key, value, usageRollupCacheTTL)
	return value, nil
}

// PeriodQuantities reads the checkpoint rows, then ClickHouse for any range neither the checkpoint nor Redis holds,
// then Redis, adding each total to the meter's segment that holds it.
func (s *usageRollupService) PeriodQuantities(
	ctx context.Context,
	sub *subscription.Subscription,
	segments []meterSegment,
	meters map[string]*meter.Meter,
) (map[meterSegment]decimal.Decimal, error) {
	customerAndAddons, err := s.cachedCustomerAndAddons(ctx, sub)
	if err != nil {
		return nil, err
	}
	snapshot, err := s.periodSnapshot(ctx, sub.CustomerID, sub.CurrentPeriodStart)
	if err != nil {
		return nil, err
	}
	from := sub.CurrentPeriodStart
	if !snapshot.AggregatedUntil.IsZero() {
		from = snapshot.AggregatedUntil
	}
	now := clock.Now()
	end, ongoing := now, sub.CurrentPeriodEnd.After(now)
	if !ongoing {
		end = sub.CurrentPeriodEnd
	}

	quantities := make(map[meterSegment]decimal.Decimal)
	// add folds usage at t into the meter's segment holding t: MAX keeps the higher value, SUM and COUNT add.
	add := func(meterID string, t time.Time, quantity decimal.Decimal) {
		m, charged := meters[meterID]
		segment, found := lo.Find(segments, func(seg meterSegment) bool {
			return seg.meterID == meterID && !t.Before(seg.start) && t.Before(seg.end)
		})
		if !charged || !found {
			return
		}
		stored, hasStored := quantities[segment]
		if hasStored && m.Aggregation.Type == types.AggregationMax {
			quantities[segment] = decimal.Max(stored, quantity)
			return
		}
		quantities[segment] = stored.Add(quantity)
	}

	// A row the recompute has not yet split after a line item change counts toward the segment it starts in.
	for _, row := range snapshot.Rows {
		add(row.MeterID, row.SegmentStart, row.Total)
	}
	// Hours past the checkpoint but before the cutoff (the job hasn't reached this customer yet, or
	// missed a run) are still in Redis; read them there instead of ClickHouse. The checkpoint replaces
	// them with ClickHouse's totals when it lands.
	usageRollup := s.Config.UsageRollup
	redisFrom := usageRollup.Cutoff(now)
	if !snapshot.AggregatedUntil.IsZero() && !snapshot.AggregatedUntil.Before(usageRollup.OldestRedisHour(now)) {
		redisFrom = lo.Earliest(redisFrom, snapshot.AggregatedUntil)
	}
	clickhouseWindows, hours := planUsageReads(from, end, redisFrom, ongoing)
	metersByAggregation := make(map[types.AggregationType][]string)
	for meterID, m := range meters {
		metersByAggregation[m.Aggregation.Type] = append(metersByAggregation[m.Aggregation.Type], meterID)
	}
	var boundaries []time.Time
	for _, seg := range segments {
		boundaries = append(boundaries, seg.start, seg.end)
	}
	for _, window := range clickhouseWindows {
		for _, piece := range splitWindow(window, boundaries) {
			metrics.RecordCounter(ctx, metrics.UsageRollupGapQueries, 1)
			for aggregation, meterIDs := range metersByAggregation {
				totals, err := s.MeterUsageRepo.GetUsageByCustomerAndMeter(ctx, &events.MeterUsageQueryParams{
					TenantID:            types.GetTenantID(ctx),
					EnvironmentID:       types.GetEnvironmentID(ctx),
					ExternalCustomerIDs: []string{customerAndAddons.ExternalCustomerID},
					MeterIDs:            meterIDs,
					AggregationType:     aggregation,
					UseFinal:            true,
					StartTime:           piece.start,
					EndTime:             piece.end,
				})
				if err != nil {
					return nil, err
				}
				for _, total := range totals {
					add(total.MeterID, piece.start, total.Quantity)
				}
			}
		}
	}
	hourlyUsage, err := s.HourlyUsageRepo.ListCustomerHourlyUsage(ctx, customerAndAddons.ExternalCustomerID, hours)
	if err != nil {
		return nil, err
	}
	// Redis cannot split an hour, so the hour holding a boundary counts toward the segment it starts in.
	for _, b := range hourlyUsage {
		add(b.MeterID, b.Hour, b.Quantity)
	}
	return quantities, nil
}

// splitWindow cuts w at every boundary strictly inside it, so no piece crosses a segment edge.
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
func planUsageReads(from, end, cutoff time.Time, ongoing bool) ([]usageWindow, []time.Time) {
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
func (s *usageRollupService) periodSnapshot(ctx context.Context, customerID string, periodStart time.Time) (*usageSnapshot, error) {
	key := usageSnapshotKey(ctx, customerID, periodStart)
	if cached, found := s.RedisCache.ForceCacheGet(ctx, key); found {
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
	rows, err := s.MeterUsageCheckpointRepo.ListPeriodTotals(ctx, customerID, periodStart)
	if err != nil {
		return nil, err
	}
	snapshot.Rows = lo.Map(rows, func(row *meterusagecheckpoint.MeterUsageCheckpoint, _ int) usageSnapshotRow {
		return usageSnapshotRow{MeterID: row.MeterID, SegmentStart: lo.FromPtr(row.SegmentStart).UTC(), Total: row.Total}
	})
	s.RedisCache.ForceCacheSet(ctx, key, snapshot, usageSnapshotTTL)
	return snapshot, nil
}
