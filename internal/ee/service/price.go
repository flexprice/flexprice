package service

import (
	"context"
	"sort"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/activity"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/entitlement"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/feature"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/priceunit"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/postgres"
	temporalService "github.com/flexprice/flexprice/internal/temporal/service"
	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

type PriceService interface {
	CreatePrice(ctx context.Context, req dto.CreatePriceRequest) (*dto.PriceResponse, error)
	CreateBulkPrice(ctx context.Context, req dto.CreateBulkPriceRequest) (*dto.CreateBulkPriceResponse, error)
	GetPrice(ctx context.Context, id string) (*dto.PriceResponse, error)
	// GetPriceHistory returns every version of a plan price, oldest first.
	GetPriceHistory(ctx context.Context, id string) (*dto.ListPricesResponse, error)
	GetPricesByPlanID(ctx context.Context, req dto.GetPricesByPlanRequest) (*dto.ListPricesResponse, error)
	GetPricesBySubscriptionID(ctx context.Context, subscriptionID string) (*dto.ListPricesResponse, error)
	GetPricesByAddonID(ctx context.Context, addonID string) (*dto.ListPricesResponse, error)
	GetPricesByCostsheetID(ctx context.Context, costsheetID string) (*dto.ListPricesResponse, error)
	GetPrices(ctx context.Context, filter *types.PriceFilter) (*dto.ListPricesResponse, error)
	UpdatePrice(ctx context.Context, id string, req dto.UpdatePriceRequest) (*dto.PriceResponse, error)
	DeletePrice(ctx context.Context, id string, req dto.DeletePriceRequest) error
	CalculateCost(ctx context.Context, price *price.Price, quantity decimal.Decimal) decimal.Decimal

	// CalculateUnitCost spreads CalculateCost evenly over quantity, so tiered and package prices
	// prorate on what they actually bill.
	// e.g. volume tiers, 12 units billed $96 → $8/unit, not the first tier's $10.
	CalculateUnitCost(ctx context.Context, price *price.Price, quantity decimal.Decimal) decimal.Decimal

	// CalculateBucketedCost calculates cost for bucketed values where each value is priced independently
	CalculateBucketedCost(ctx context.Context, price *price.Price, bucketedValues []decimal.Decimal) decimal.Decimal

	// CalculateCostFromUsageResults calculates total cost by pricing each usage result independently (e.g. per-group tiered pricing).
	CalculateCostFromUsageResults(ctx context.Context, price *price.Price, results []events.UsageResult) decimal.Decimal

	// CalculateCostWithBreakup calculates the cost for a given price and quantity
	// and returns detailed information about the calculation
	CalculateCostWithBreakup(ctx context.Context, price *price.Price, quantity decimal.Decimal, round bool) dto.CostBreakup

	GetByLookupKey(ctx context.Context, lookupKey string) (*dto.PriceResponse, error)
}

type priceService struct {
	ServiceParams
}

func NewPriceService(params ServiceParams) PriceService {
	return &priceService{ServiceParams: params}
}

// Shared locks let signups proceed together. Publication must see a concurrent
// first enrollment before it can backdate a fee or introduce incompatible terms.
func planPricingLock(ctx context.Context, planID string) postgres.LockRequest {
	return postgres.LockRequest{Key: "plan_pricing:" + types.GetTenantID(ctx) + ":" + types.GetEnvironmentID(ctx) + ":" + planID}
}

// Mirror MatchesPlanPrice under the plan lock. Drafts can still activate, and
// historical invoices must keep their rates even after cancellation.
func (s *priceService) hasLatestForPrice(ctx context.Context, rate *price.Price) (bool, error) {
	f := types.NewDefaultQueryFilter()
	f.Limit = lo.ToPtr(1)
	f.Sort = lo.ToPtr("id")
	f.Status = lo.ToPtr(types.StatusPublished)
	filter := &types.SubscriptionFilter{
		QueryFilter:        f,
		PlanID:             rate.EntityID,
		PricingMode:        types.SubscriptionPricingLatest,
		PriceCurrency:      rate.Currency,
		SubscriptionStatus: types.AllSubscriptionStatuses(),
	}

	if rate.BillingPeriod != types.BILLING_PERIOD_ONETIME {
		filter.BillingPeriod = []types.BillingPeriod{rate.BillingPeriod}
		filter.PricePeriodCount = max(1, rate.BillingPeriodCount)
	}

	subs, err := s.SubRepo.List(ctx, filter)
	return len(subs) > 0, err
}

// preparePlanPublication locks distinct plans in the same order for single and bulk writes.
func (s *priceService) preparePlanPublication(ctx context.Context, items []dto.CreatePriceRequest, prices []*price.Price) error {
	plans := make(map[string]struct{})
	usagePlans := make(map[string]struct{})
	for _, item := range items {
		if item.EntityType == types.PRICE_ENTITY_TYPE_PLAN {
			plans[item.EntityID] = struct{}{}
			if item.Type == types.PRICE_TYPE_USAGE {
				usagePlans[item.EntityID] = struct{}{}
			}
		}
	}

	ids := lo.Keys(plans)
	sort.Strings(ids)
	for _, id := range ids {
		if err := s.DB.LockWithWait(ctx, planPricingLock(ctx, id)); err != nil {
			return err
		}
		// Only usage prices are published, so a fixed price write keeps the plan on its version.
		if _, hasUsage := usagePlans[id]; !hasUsage {
			continue
		}
		if err := movePlanToNextVersion(ctx, s.ServiceParams, id); err != nil {
			return err
		}
	}

	type scope struct {
		planID, currency string
		period           types.BillingPeriod
		count            int
	}

	matches := make(map[scope]bool)
	for i := range items {
		item := &items[i]
		if item.EntityType != types.PRICE_ENTITY_TYPE_PLAN {
			continue
		}

		// ListPlanVersions counts a price as added by the first version published after its
		// created_at, so the time is taken after the lock the publish also holds.
		lockedAt := clock.Now()
		prices[i].CreatedAt = lockedAt
		prices[i].UpdatedAt = lockedAt

		key := scope{item.EntityID, item.Currency, item.BillingPeriod, item.BillingPeriodCount}
		if _, ok := matches[key]; !ok {
			latest, err := s.hasLatestForPrice(ctx, prices[i])
			if err != nil {
				return err
			}
			matches[key] = latest
		}
		if !matches[key] {
			continue
		}
		if err := subscription.ValidateLatestPlanPrice(prices[i]); err != nil {
			return err
		}

		// Replacement starts are set by UpdatePrice at the exact end of the old price.
		if item.ParentPriceID == "" {
			now := clock.Now()
			if item.StartDate != nil && item.StartDate.Before(now) {
				return types.SubscriptionPricingLatest.RequireManual(types.ManualBackdatedPrice)
			}
			if item.StartDate == nil {
				item.StartDate = &now
				prices[i].StartDate = &now
			}
		}
		if item.EndDate != nil && item.StartDate != nil && !item.EndDate.After(*item.StartDate) {
			return ierr.NewError("empty plan price interval").WithHint("End a price after it starts.").Mark(ierr.ErrValidation)
		}
	}

	return nil
}

// Re-read through the transaction after acquiring the plan lock. A cached rate
// may still look open after a concurrent edit has committed its replacement.
func (s *priceService) checkPlanTermination(ctx context.Context, rate *price.Price, effective *time.Time) (bool, error) {
	if err := s.DB.LockWithWait(ctx, planPricingLock(ctx, rate.EntityID)); err != nil {
		return false, err
	}

	fresh, err := s.PriceRepo.Get(ctx, rate.ID)
	if err != nil {
		return false, err
	}
	if fresh.EndDate != nil {
		return false, ierr.NewError("price is already terminated").
			WithHint("Cannot terminate a price that has already been terminated").
			WithReportableDetails(map[string]any{"price_id": fresh.ID, "end_date": fresh.EndDate}).
			Mark(ierr.ErrValidation)
	}

	latest, err := s.hasLatestForPrice(ctx, fresh)
	if err != nil {
		return false, err
	}
	if latest && effective != nil && effective.Before(clock.Now()) {
		return false, types.SubscriptionPricingLatest.RequireManual(types.ManualBackdatedPrice)
	}

	if fresh.Type == types.PRICE_TYPE_USAGE {
		if err := movePlanToNextVersion(ctx, s.ServiceParams, fresh.EntityID); err != nil {
			return false, err
		}
	}

	return latest, nil
}

func (s *priceService) CreatePrice(ctx context.Context, req dto.CreatePriceRequest) (*dto.PriceResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	// Validate that the entity exists based on entity type
	if !req.SkipEntityValidation {
		if err := s.validateEntityExists(ctx, req.EntityType, req.EntityID); err != nil {
			return nil, err
		}

		// Validate that the entity has less than 1000 active prices
		filter := types.NewNoLimitPriceFilter().
			WithEntityIDs([]string{req.EntityID}).
			WithStatus(types.StatusPublished).
			WithEntityType(req.EntityType)

		count, err := s.PriceRepo.Count(ctx, filter)
		if err != nil {
			return nil, err
		}
		if count >= price.MAX_ACTIVE_PRICES {
			return nil, ierr.NewError("entity has too many active prices").
				WithHint("The specified entity has too many active prices").
				WithReportableDetails(map[string]interface{}{
					"entity_id":   req.EntityID,
					"entity_type": req.EntityType,
					"count":       count,
				}).
				Mark(ierr.ErrValidation)
		}
	}

	if err := s.validateBucketSizeAgainstMeter(ctx, &req); err != nil {
		return nil, err
	}

	// Prepare price for creation (sets display name, converts to Price, applies custom price unit conversion)
	p, err := s.preparePriceForCreation(ctx, &req)
	if err != nil {
		return nil, err
	}

	// Validate group if provided
	if req.GroupID != "" {
		if err := s.validateGroup(ctx, []*price.Price{p}); err != nil {
			return nil, err
		}
	}

	if p.EntityType == types.PRICE_ENTITY_TYPE_PLAN {
		err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
			items := []dto.CreatePriceRequest{req}
			if err := s.preparePlanPublication(txCtx, items, []*price.Price{p}); err != nil {
				return err
			}
			if err := s.validateNewPriceSubscriptionEntitlementGrant(txCtx, p); err != nil {
				return err
			}
			req = items[0]
			return s.PriceRepo.Create(txCtx, p)
		})
	} else {
		if err := s.validateNewPriceSubscriptionEntitlementGrant(ctx, p); err != nil {
			return nil, err
		}
		err = s.PriceRepo.Create(ctx, p)
	}
	if err != nil {
		return nil, err
	}

	response := &dto.PriceResponse{Price: p, Warnings: req.StartDateWarnings()}

	// Sync new price to Chargebee if it belongs to a plan
	if p.EntityType == types.PRICE_ENTITY_TYPE_PLAN {
		s.syncPriceToChargebeeIfEnabled(ctx, p.ID, p.EntityID)
	}

	// Sync new price to QuickBooks if it belongs to a plan
	if p.EntityType == types.PRICE_ENTITY_TYPE_PLAN {
		s.syncPriceToQuickBooksIfEnabled(ctx, p.ID, p.EntityID)
	}
	s.markPriceSourceChanged(ctx, p)
	return response, nil
}

// preparePriceForCreation prepares a price for creation: display name, converting the
// request to a Price domain object, price unit conversion, and org currency enforcement.
// Shared by CreatePrice and CreateBulkPrice.
func (s *priceService) preparePriceForCreation(ctx context.Context, req *dto.CreatePriceRequest) (*price.Price, error) {
	// Get display name if needed (before price creation)
	s.setDisplayName(ctx, req)

	// Convert request to Price domain object
	p, err := req.ToPrice(ctx)
	if err != nil {
		return nil, err
	}

	// Validate the price domain object
	if err := p.Validate(); err != nil {
		return nil, err
	}

	if p.ProductID != "" {
		if err := NewProductService(s.ServiceParams).ValidateProduct(ctx, p.ProductID); err != nil {
			return nil, err
		}
	}

	// Validate meter for USAGE prices: must be set and must exist
	if p.Type == types.PRICE_TYPE_USAGE {
		if p.MeterID == "" {
			return nil, ierr.NewError("meter_id is required when type is USAGE").
				WithHint("Please select a metered feature to set up usage pricing").
				WithReportableDetails(map[string]interface{}{
					"type": p.Type,
				}).
				Mark(ierr.ErrValidation)
		}

		if _, err := s.MeterRepo.GetMeter(ctx, p.MeterID); err != nil {
			return nil, err
		}

		// Only a price with no parent takes its feature's product; a version or an override keeps its parent's, or none.
		if p.ProductID == "" && p.ParentPriceID == "" {
			features, err := s.FeatureRepo.GetFeaturesByMeterIDs(ctx, []string{p.MeterID})
			if err != nil {
				return nil, err
			}
			if len(features) > 0 {
				p.ProductID = features[0].ProductID
			}
		}
	}

	// Apply price unit conversion if price type is CUSTOM
	// This converts amounts/tiers and updates the Price object
	if p.PriceUnitType == types.PRICE_UNIT_TYPE_CUSTOM {
		if err := s.applyPriceUnitConversionToPrice(ctx, p); err != nil {
			return nil, err
		}
	}

	settingsSvc := NewSettingsService(s.ServiceParams).(*settingsService)
	ccCfg, err := GetSetting[types.CustomCurrencyConfig](ctx, settingsSvc, types.SettingKeyCustomCurrencyConfig)
	if err != nil {
		return nil, err
	}
	if err := ccCfg.EnforceCurrency(p.Currency); err != nil {
		return nil, err
	}

	return p, nil
}

// setDisplayName extracts the display name from the entity (plan/addon) or meter
// if SkipEntityValidation is false and DisplayName is empty.
// If SkipEntityValidation is true, it sets default names: "Recurring" for FIXED and "Usage" for USAGE.
// This should be called before price creation repository operations.
func (s *priceService) setDisplayName(ctx context.Context, req *dto.CreatePriceRequest) {
	// If display name is already set, don't override it
	if req.DisplayName != "" {
		return
	}

	// If validation is skipped, use default names
	if req.SkipEntityValidation {
		switch req.Type {
		case types.PRICE_TYPE_FIXED:
			req.DisplayName = "Recurring"
		case types.PRICE_TYPE_USAGE:
			req.DisplayName = "Usage"
		}
		return
	}

	// Extract from entity when validation is enabled
	switch req.Type {
	case types.PRICE_TYPE_FIXED:
		// For FIXED prices, extract plan/addon name
		if req.EntityType == types.PRICE_ENTITY_TYPE_PLAN {
			plan, err := s.PlanRepo.Get(ctx, req.EntityID)
			if err == nil && plan != nil {
				req.DisplayName = plan.Name
			}
		} else if req.EntityType == types.PRICE_ENTITY_TYPE_ADDON {
			addon, err := s.AddonRepo.GetByID(ctx, req.EntityID)
			if err == nil && addon != nil {
				req.DisplayName = addon.Name
			}
		}
	case types.PRICE_TYPE_USAGE:
		// For USAGE prices, extract meter name
		if req.MeterID != "" {
			meterService := NewMeterService(s.MeterRepo)
			meter, err := meterService.GetMeter(ctx, req.MeterID)
			if err == nil && meter != nil {
				req.DisplayName = meter.Name
			}
		}
	}
}

// validateEntityExists validates that the entity exists based on the entity type
func (s *priceService) validateEntityExists(ctx context.Context, entityType types.PriceEntityType, entityID string) error {
	switch entityType {
	case types.PRICE_ENTITY_TYPE_PLAN:
		plan, err := s.PlanRepo.Get(ctx, entityID)
		if err != nil || plan == nil {
			return ierr.NewError("plan not found").
				WithHint("The specified plan does not exist").
				WithReportableDetails(map[string]interface{}{
					"plan_id": entityID,
				}).
				Mark(ierr.ErrNotFound)
		}
	case types.PRICE_ENTITY_TYPE_ADDON:
		addon, err := s.AddonRepo.GetByID(ctx, entityID)
		if err != nil || addon == nil {
			return ierr.NewError("addon not found").
				WithHint("The specified addon does not exist").
				WithReportableDetails(map[string]interface{}{
					"addon_id": entityID,
				}).
				Mark(ierr.ErrNotFound)
		}
	case types.PRICE_ENTITY_TYPE_SUBSCRIPTION:
		subscription, err := s.SubRepo.Get(ctx, entityID)
		if err != nil || subscription == nil {
			return ierr.NewError("subscription not found").
				WithHint("The specified subscription does not exist").
				WithReportableDetails(map[string]interface{}{
					"subscription_id": entityID,
				}).
				Mark(ierr.ErrNotFound)
		}
		if err := subscription.PricingMode.RequireManual(types.ManualLineChanges); err != nil {
			return err
		}
	case types.PRICE_ENTITY_TYPE_COSTSHEET:
		costsheet, err := s.CostSheetRepo.GetByID(ctx, entityID)
		if err != nil || costsheet == nil {
			return ierr.NewError("costsheet not found").
				WithHint("The specified costsheet  does not exist").
				WithReportableDetails(map[string]interface{}{
					"costsheet_id": entityID,
				}).
				Mark(ierr.ErrNotFound)
		}
	default:
		return ierr.NewError("unsupported entity type").
			WithHint("The specified entity type is not supported").
			WithReportableDetails(map[string]interface{}{
				"entity_type": entityType,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// validateBulkPriceEntityLimits validates for each unique entity in the bulk request:
//  1. the entity actually exists (tenant-scoped lookup) — mirrors CreatePrice, without
//     which bulk creation would silently persist prices pointing at non-existent or
//     cross-tenant entity IDs.
//  2. the total count of existing plus new prices doesn't exceed MAX_ACTIVE_PRICES.
//
// SkipEntityValidation on the first item of an entity group opts out of both checks
// (same semantic as the single-CreatePrice path).
func (s *priceService) validateBulkPriceEntityLimits(ctx context.Context, items []dto.CreatePriceRequest) error {
	// Create a map of entityID -> entityType using lo
	entityIDToType := lo.SliceToMap(items, func(priceReq dto.CreatePriceRequest) (string, types.PriceEntityType) {
		return priceReq.EntityID, priceReq.EntityType
	})

	// Group prices by entityID to count how many prices are being added for each entity
	entityGroups := lo.GroupBy(items, func(priceReq dto.CreatePriceRequest) string {
		return priceReq.EntityID
	})

	// Validate each unique entity: existence first, then price-count limit.
	for entityID, entityType := range entityIDToType {
		// Check if we should skip validation (check first item with this entityID)
		itemsForEntity := entityGroups[entityID]

		firstItem := itemsForEntity[0]
		if firstItem.SkipEntityValidation {
			continue
		}

		// Verify the entity exists in this tenant/env before counting prices —
		// otherwise the Count below returns 0 for a non-existent entity and
		// bulk creation proceeds with an orphaned entity_id.
		if err := s.validateEntityExists(ctx, entityType, entityID); err != nil {
			return err
		}

		// Count existing active prices for this entity
		filter := types.NewNoLimitPriceFilter().
			WithEntityIDs([]string{entityID}).
			WithStatus(types.StatusPublished).
			WithEntityType(entityType)

		existingCount, err := s.PriceRepo.Count(ctx, filter)
		if err != nil {
			return err
		}

		// Count how many new prices are being added for this entity
		newPricesCount := len(entityGroups[entityID])

		// Check if adding these prices would exceed the limit
		// If existingCount + newPricesCount > MAX_ACTIVE_PRICES, reject
		// This allows exactly MAX_ACTIVE_PRICES total (e.g., 999 existing + 1 new = 1000, which is allowed)
		if existingCount+newPricesCount > price.MAX_ACTIVE_PRICES {
			return ierr.NewError("entity has too many active prices").
				WithHint("The specified entity has too many active prices").
				WithReportableDetails(map[string]interface{}{
					"entity_id":        entityID,
					"entity_type":      entityType,
					"existing_count":   existingCount,
					"new_prices_count": newPricesCount,
					"total_count":      existingCount + newPricesCount,
					"max_allowed":      price.MAX_ACTIVE_PRICES,
				}).
				Mark(ierr.ErrValidation)
		}
	}

	return nil
}

func (s *priceService) CreateBulkPrice(ctx context.Context, req dto.CreateBulkPriceRequest) (*dto.CreateBulkPriceResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	// Validate price limit for each unique entity
	if err := s.validateBulkPriceEntityLimits(ctx, req.Items); err != nil {
		return nil, err
	}

	response := &dto.CreateBulkPriceResponse{
		Items: make([]*dto.PriceResponse, 0),
	}

	if err := s.DB.WithTx(ctx, func(txCtx context.Context) error {

		prices := make([]*price.Price, 0, len(req.Items))

		for _, priceReq := range req.Items {
			// Same bucketing guards as the single-create path — otherwise bulk is a
			// hole through which a second live bucket source can be introduced.
			if err := s.validateBucketSizeAgainstMeter(txCtx, &priceReq); err != nil {
				return err
			}

			// Prepare price for creation (sets display name, converts to Price, applies custom price unit conversion)
			p, err := s.preparePriceForCreation(txCtx, &priceReq)
			if err != nil {
				return err
			}

			prices = append(prices, p)
		}

		if err := s.preparePlanPublication(txCtx, req.Items, prices); err != nil {
			return err
		}

		// Validate groups if provided
		if err := s.validateGroup(txCtx, prices); err != nil {
			return err
		}

		for _, p := range prices {
			if err := s.validateNewPriceSubscriptionEntitlementGrant(txCtx, p); err != nil {
				return err
			}
		}

		// Create prices in bulk
		if err := s.PriceRepo.CreateBulk(txCtx, prices); err != nil {
			return err
		}

		// Add successful prices to response
		for i, p := range prices {
			priceResp := &dto.PriceResponse{Price: p, Warnings: req.Items[i].StartDateWarnings()}
			response.Items = append(response.Items, priceResp)
		}

		return nil
	}); err != nil {
		return nil, err
	}

	// Sync prices to integrations if available and prices are for a plan
	s.Logger.Debug(ctx, "Bulk price sync check",
		"response_nil", response == nil,
		"response_items_count", func() int {
			if response == nil {
				return -1
			}
			return len(response.Items)
		}())

	if response != nil && len(response.Items) > 0 {
		// Use background context for sync operations to prevent request context cancellation
		// from affecting the sync process. Each sync is independent and should complete
		// regardless of whether the HTTP request times out.
		// However, we need to preserve tenant/environment context values for database queries.
		syncCtx := context.Background()
		syncCtx = context.WithValue(syncCtx, types.CtxTenantID, types.GetTenantID(ctx))
		syncCtx = context.WithValue(syncCtx, types.CtxUserID, types.GetUserID(ctx))
		syncCtx = context.WithValue(syncCtx, types.CtxEnvironmentID, types.GetEnvironmentID(ctx))
		if roles := ctx.Value(types.CtxRoles); roles != nil {
			syncCtx = context.WithValue(syncCtx, types.CtxRoles, roles)
		}

		for _, priceResp := range response.Items {
			if priceResp.Price.EntityType == types.PRICE_ENTITY_TYPE_PLAN {
				// Sync to Chargebee with background context
				s.syncPriceToChargebeeIfEnabled(syncCtx, priceResp.Price.ID, priceResp.Price.EntityID)

				// Sync to QuickBooks via Temporal workflow (async, non-blocking)
				s.syncPriceToQuickBooksIfEnabled(syncCtx, priceResp.Price.ID, priceResp.Price.EntityID)
			}
		}
	}
	// One evaluation per plan or addon, however many of its prices the batch created.
	created := lo.UniqBy(response.Items, func(p *dto.PriceResponse) string { return string(p.EntityType) + ":" + p.EntityID })
	for _, priceResp := range created {
		s.markPriceSourceChanged(ctx, priceResp.Price)
	}

	return response, nil
}

func (s *priceService) GetPrice(ctx context.Context, id string) (*dto.PriceResponse, error) {
	if id == "" {
		return nil, ierr.NewError("price_id is required").
			WithHint("Price ID is required").
			Mark(ierr.ErrValidation)
	}

	price, err := s.PriceRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	response := &dto.PriceResponse{Price: price}

	// Set entity information
	response.EntityType = price.EntityType
	response.EntityID = price.EntityID

	if price.MeterID != "" {
		meterService := NewMeterService(s.MeterRepo)
		meter, err := meterService.GetMeter(ctx, price.MeterID)
		if err != nil {
			s.Logger.Info(ctx, "failed to fetch meter", "meter_id", price.MeterID, "error", err)
			return nil, err
		}
		response.Meter = dto.ToMeterResponse(meter)

		// A meter has at most one published feature, so features[0] is unambiguous.
		features, err := s.FeatureRepo.GetFeaturesByMeterIDs(ctx, []string{price.MeterID})
		if err != nil {
			s.Logger.Info(ctx, "failed to fetch feature for reporting unit", "meter_id", price.MeterID, "error", err)
		} else if len(features) > 0 && features[0].ReportingUnit != nil {
			response.Feature = &dto.PriceFeatureResponse{ReportingUnit: features[0].ReportingUnit}
		}
	}

	if price.GroupID != "" {
		groupService := NewGroupService(s.ServiceParams)
		group, err := groupService.GetGroup(ctx, price.GroupID)
		if err != nil {
			s.Logger.Info(ctx, "failed to fetch group", "group_id", price.GroupID, "error", err)
			// Don't fail the request if group fetch fails, just continue
		} else {
			response.Group = group
		}
	}

	if price.PriceUnitType == types.PRICE_UNIT_TYPE_CUSTOM && lo.FromPtr(price.PriceUnitID) != "" {
		priceUnitService := NewPriceUnitService(s.ServiceParams)
		priceUnit, err := priceUnitService.GetPriceUnit(ctx, lo.FromPtr(price.PriceUnitID))
		if err != nil {
			s.Logger.Info(ctx, "failed to fetch price unit", "price_unit", *price.PriceUnit, "error", err)
		} else {
			response.PricingUnit = priceUnit
		}
	}

	return response, nil
}

func (s *priceService) GetPriceHistory(ctx context.Context, id string) (*dto.ListPricesResponse, error) {
	if id == "" {
		return nil, ierr.NewError("price_id is required").
			WithHint("Price ID is required").
			Mark(ierr.ErrValidation)
	}

	p, err := s.PriceRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	if p.EntityType != types.PRICE_ENTITY_TYPE_PLAN {
		return nil, ierr.NewError("price history is only available for plan prices").
			WithHint("Price history is only available for plan prices").
			WithReportableDetails(map[string]interface{}{
				"price_id":    id,
				"entity_type": p.EntityType,
			}).
			Mark(ierr.ErrValidation)
	}

	// Every version points at the root, so one level of parent_price_id covers the whole lineage.
	rootID := p.GetRootPriceID()
	versions, err := s.PriceRepo.List(ctx, types.NewNoLimitPriceFilter().
		WithParentPriceID(rootID).
		WithEntityType(types.PRICE_ENTITY_TYPE_PLAN).
		WithEntityIDs([]string{p.EntityID}).
		WithAllowExpiredPrices(true))
	if err != nil {
		return nil, err
	}

	root := p
	if rootID != p.ID {
		if root, err = s.PriceRepo.Get(ctx, rootID); err != nil {
			return nil, err
		}
	}
	versions = append(versions, root)

	sort.SliceStable(versions, func(i, j int) bool {
		a, b := versions[i], versions[j]
		if !lo.FromPtr(a.StartDate).Equal(lo.FromPtr(b.StartDate)) {
			return lo.FromPtr(a.StartDate).Before(lo.FromPtr(b.StartDate))
		}
		return a.CreatedAt.Before(b.CreatedAt)
	})

	items := lo.Map(versions, func(v *price.Price, _ int) *dto.PriceResponse { return &dto.PriceResponse{Price: v} })
	return &dto.ListPricesResponse{
		Items:      items,
		Pagination: types.NewPaginationResponse(len(items), len(items), 0),
	}, nil
}

func (s *priceService) GetPricesByPlanID(ctx context.Context, req dto.GetPricesByPlanRequest) (*dto.ListPricesResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	priceFilter := types.NewNoLimitPriceFilter().
		WithEntityIDs([]string{req.PlanID}).
		WithStatus(types.StatusPublished).
		WithEntityType(types.PRICE_ENTITY_TYPE_PLAN).
		WithAllowExpiredPrices(req.AllowExpired).
		WithExpand(string(types.ExpandMeters) + "," + string(types.ExpandGroups) + "," + string(types.ExpandPriceUnit))

	if len(req.BillingPeriods) > 0 {
		priceFilter = priceFilter.WithBillingPeriods(req.BillingPeriods)
	}

	response, err := s.GetPrices(ctx, priceFilter)
	if err != nil {
		return nil, err
	}

	return response, nil
}

// GetPricesBySubscriptionID fetches subscription-scoped prices for a specific subscription
func (s *priceService) GetPricesBySubscriptionID(ctx context.Context, subscriptionID string) (*dto.ListPricesResponse, error) {
	if subscriptionID == "" {
		return nil, ierr.NewError("subscription_id is required").
			WithHint("Subscription ID is required").
			Mark(ierr.ErrValidation)
	}

	// Use unlimited filter to fetch subscription-scoped prices only
	priceFilter := types.NewNoLimitPriceFilter().
		WithSubscriptionID(subscriptionID).
		WithEntityType(types.PRICE_ENTITY_TYPE_SUBSCRIPTION).
		WithStatus(types.StatusPublished).
		WithExpand(string(types.ExpandMeters))

	response, err := s.GetPrices(ctx, priceFilter)
	if err != nil {
		return nil, err
	}

	return response, nil
}

func (s *priceService) GetPricesByAddonID(ctx context.Context, addonID string) (*dto.ListPricesResponse, error) {

	if addonID == "" {
		return nil, ierr.NewError("addon_id is required").
			WithHint("Addon ID is required").
			Mark(ierr.ErrValidation)
	}

	priceFilter := types.NewNoLimitPriceFilter().
		WithEntityIDs([]string{addonID}).
		WithEntityType(types.PRICE_ENTITY_TYPE_ADDON).
		WithStatus(types.StatusPublished).
		WithExpand(string(types.ExpandMeters))

	response, err := s.GetPrices(ctx, priceFilter)
	if err != nil {
		return nil, err
	}

	return response, nil
}

func (s *priceService) GetPricesByCostsheetID(ctx context.Context, costsheetID string) (*dto.ListPricesResponse, error) {
	if costsheetID == "" {
		return nil, ierr.NewError("costsheet v2 id is required").
			WithHint("Plan ID is required").
			Mark(ierr.ErrValidation)
	}

	priceFilter := types.NewNoLimitPriceFilter().
		WithEntityIDs([]string{costsheetID}).
		WithStatus(types.StatusPublished).
		WithEntityType(types.PRICE_ENTITY_TYPE_COSTSHEET).
		WithExpand(string(types.ExpandMeters))

	response, err := s.GetPrices(ctx, priceFilter)
	if err != nil {
		return nil, err
	}

	return response, nil
}

func (s *priceService) GetPrices(ctx context.Context, filter *types.PriceFilter) (*dto.ListPricesResponse, error) {
	// Validate expand fields
	if err := filter.GetExpand().Validate(types.PriceExpandConfig); err != nil {
		return nil, err
	}

	// Get prices
	prices, err := s.PriceRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	priceCount := len(prices)
	if !filter.IsUnlimited() {
		priceCount, err = s.PriceRepo.Count(ctx, filter)
		if err != nil {
			return nil, err
		}
	}

	// Build response
	response := &dto.ListPricesResponse{
		Items: make([]*dto.PriceResponse, len(prices)),
		Pagination: types.NewPaginationResponse(
			priceCount,
			filter.GetLimit(),
			filter.GetOffset(),
		),
	}

	if len(prices) == 0 {
		return response, nil
	}

	// Resolve only referenced meters.
	var metersByID map[string]*dto.MeterResponse
	if filter.GetExpand().Has(types.ExpandMeters) && len(prices) > 0 {
		meterIDs := lo.Uniq(lo.FilterMap(prices, func(p *price.Price, _ int) (string, bool) {
			return p.MeterID, p.MeterID != ""
		}))

		meters, err := s.MeterRepo.ListByIDs(ctx, meterIDs)
		if err != nil {
			return nil, err
		}

		metersByID = make(map[string]*dto.MeterResponse, len(meters))
		for _, m := range meters {
			metersByID[m.ID] = dto.ToMeterResponse(m)
		}

		s.Logger.Debug(ctx, "fetched meters for prices", "count", len(meters))
	}

	// If features are requested to be expanded, fetch the metered feature (for reporting unit) per meter in one query.
	// A meter has at most one published feature, so keying by MeterID is unambiguous.
	featuresByMeterID := make(map[string]*feature.Feature)
	if filter.GetExpand().Has(types.ExpandFeatures) && len(prices) > 0 {
		meterIDs := lo.Uniq(lo.FilterMap(prices, func(p *price.Price, _ int) (string, bool) {
			return p.MeterID, p.MeterID != ""
		}))

		features, err := s.FeatureRepo.GetFeaturesByMeterIDs(ctx, meterIDs)
		if err != nil {
			s.Logger.Info(ctx, "failed to fetch features in bulk", "error", err)
		} else {
			featuresByMeterID = lo.KeyBy(features, func(f *feature.Feature) string { return f.MeterID })
		}
	}

	// Collect entity IDs based on entity type for efficient bulk fetching
	var planIDs []string
	var addonIDs []string
	var groupIDs []string
	var priceUnitIDs []string

	// Separate prices by entity type to collect IDs
	for _, p := range prices {
		if p.EntityType == types.PRICE_ENTITY_TYPE_PLAN && p.EntityID != "" {
			planIDs = append(planIDs, p.EntityID)
		} else if p.EntityType == types.PRICE_ENTITY_TYPE_ADDON && p.EntityID != "" {
			addonIDs = append(addonIDs, p.EntityID)
		}
		if p.GroupID != "" {
			groupIDs = append(groupIDs, p.GroupID)
		}
		// Collect price unit IDs for prices with custom price units
		if p.PriceUnitType == types.PRICE_UNIT_TYPE_CUSTOM && lo.FromPtr(p.PriceUnitID) != "" {
			priceUnitIDs = append(priceUnitIDs, lo.FromPtr(p.PriceUnitID))
		}
	}

	// If plans are requested to be expanded, fetch plans in bulk
	var plansByID map[string]*dto.PlanResponse
	planService := NewPlanService(s.ServiceParams)
	if filter.GetExpand().Has(types.ExpandPlan) && len(planIDs) > 0 {
		// Remove duplicates
		planIDs = lo.Uniq(planIDs)

		// Fetch plans in bulk
		planFilter := types.NewNoLimitPlanFilter()
		planFilter.PlanIDs = planIDs

		plansResponse, err := planService.GetPlans(ctx, planFilter)
		if err != nil {
			return nil, err
		}

		// Create a map for plan lookup
		plansByID = make(map[string]*dto.PlanResponse, len(plansResponse.Items))
		for _, p := range plansResponse.Items {
			plansByID[p.Plan.ID] = p
		}
	}

	// If addons are requested to be expanded, fetch addons in bulk
	var addonsByID map[string]*dto.AddonResponse
	addonService := NewAddonService(s.ServiceParams)
	if filter.GetExpand().Has(types.ExpandAddons) && len(addonIDs) > 0 {
		// Remove duplicates
		addonIDs = lo.Uniq(addonIDs)

		// Fetch addons in bulk
		addonFilter := types.NewNoLimitAddonFilter()
		addonFilter.AddonIDs = addonIDs
		addonsResponse, err := addonService.GetAddons(ctx, addonFilter)
		if err != nil {
			return nil, err
		}

		// Create a map for addon lookup
		addonsByID = make(map[string]*dto.AddonResponse, len(addonsResponse.Items))
		for _, a := range addonsResponse.Items {
			addonsByID[a.Addon.ID] = a
		}
	}

	// If groups are requested to be expanded, fetch groups in bulk
	var groupsByID map[string]*dto.GroupResponse
	if filter.GetExpand().Has(types.ExpandGroups) && len(groupIDs) > 0 {
		// Remove duplicates
		groupIDs = lo.Uniq(groupIDs)

		groupService := NewGroupService(s.ServiceParams)
		groupFilter := &types.GroupFilter{
			QueryFilter: types.NewNoLimitQueryFilter(),
			GroupIDs:    groupIDs,
		}

		groupsResponse, err := groupService.ListGroups(ctx, groupFilter)
		if err != nil {
			s.Logger.Info(ctx, "failed to fetch groups in bulk", "error", err)
			// Don't fail the request, just continue without groups
			groupsByID = make(map[string]*dto.GroupResponse)
		} else {
			// Create a map for group lookup
			groupsByID = make(map[string]*dto.GroupResponse, len(groupsResponse.Items))
			for _, g := range groupsResponse.Items {
				groupsByID[g.ID] = g
			}
		}
	}

	// If price units are requested to be expanded, fetch price units in bulk
	var priceUnitsByID map[string]*dto.PriceUnitResponse
	if filter.GetExpand().Has(types.ExpandPriceUnit) && len(priceUnitIDs) > 0 {
		// Remove duplicates
		priceUnitIDs = lo.Uniq(priceUnitIDs)

		priceUnitService := NewPriceUnitService(s.ServiceParams)
		priceUnitFilter := types.NewNoLimitPriceUnitFilter()
		priceUnitFilter.PriceUnitIDs = priceUnitIDs

		priceUnitsResponse, err := priceUnitService.ListPriceUnits(ctx, priceUnitFilter)
		if err != nil {
			s.Logger.Info(ctx, "failed to fetch price units in bulk", "error", err)
			// Don't fail the request, just continue without price units
			priceUnitsByID = make(map[string]*dto.PriceUnitResponse)
		} else {
			// Create a map for price unit lookup
			priceUnitsByID = make(map[string]*dto.PriceUnitResponse, len(priceUnitsResponse.Items))
			for _, pu := range priceUnitsResponse.Items {
				priceUnitsByID[pu.PriceUnit.ID] = pu
			}
		}
	}

	var overridesByRoot map[string]int
	if filter.GetExpand().Has(types.ExpandOverrideCount) {
		overridesByRoot, err = s.overrideCounts(ctx, prices)
		if err != nil {
			return nil, err
		}
	}

	// Build response with expanded fields
	for i, p := range prices {
		response.Items[i] = &dto.PriceResponse{Price: p}

		count := overridesByRoot[p.GetRootPriceID()]
		if count > 0 && p.EntityType != types.PRICE_ENTITY_TYPE_SUBSCRIPTION {
			response.Items[i].OverrideCount = lo.ToPtr(count)
		}

		// Add meter if requested and available
		if filter.GetExpand().Has(types.ExpandMeters) && p.MeterID != "" {
			if m, ok := metersByID[p.MeterID]; ok {
				response.Items[i].Meter = m
			}
		}

		// Add feature (reporting unit) if requested and available
		if filter.GetExpand().Has(types.ExpandFeatures) && p.MeterID != "" {
			if f, ok := featuresByMeterID[p.MeterID]; ok && f != nil && f.ReportingUnit != nil {
				response.Items[i].Feature = &dto.PriceFeatureResponse{ReportingUnit: f.ReportingUnit}
			}
		}

		// Add plan if requested and available
		if filter.GetExpand().Has(types.ExpandPlan) && p.EntityType == types.PRICE_ENTITY_TYPE_PLAN && p.EntityID != "" {
			if plan, ok := plansByID[p.EntityID]; ok {
				response.Items[i].Plan = plan
			}
		}

		// Add addon if requested and available
		if filter.GetExpand().Has(types.ExpandAddons) && p.EntityType == types.PRICE_ENTITY_TYPE_ADDON && p.EntityID != "" {
			if addon, ok := addonsByID[p.EntityID]; ok {
				response.Items[i].Addon = addon
			}
		}

		// Add group if requested and available
		if filter.GetExpand().Has(types.ExpandGroups) && p.GroupID != "" {
			if group, ok := groupsByID[p.GroupID]; ok {
				response.Items[i].Group = group
			}
		}

		// Add price unit if requested and available
		if filter.GetExpand().Has(types.ExpandPriceUnit) && p.PriceUnitType == types.PRICE_UNIT_TYPE_CUSTOM && lo.FromPtr(p.PriceUnitID) != "" {
			if priceUnit, ok := priceUnitsByID[lo.FromPtr(p.PriceUnitID)]; ok {
				response.Items[i].PricingUnit = priceUnit
			}
		}
	}

	return response, nil
}

// overrideCounts returns the number of subscription overrides of the plan and add-on prices, by root price ID. A
// subscription-only price that was edited also has a child on a subscription; that child is not an override.
func (s *priceService) overrideCounts(ctx context.Context, prices []*price.Price) (map[string]int, error) {
	var rootIDs []string
	for _, p := range prices {
		if p.EntityType == types.PRICE_ENTITY_TYPE_PLAN || p.EntityType == types.PRICE_ENTITY_TYPE_ADDON {
			// An override's parent is the first version of the price, whichever version it was made from.
			rootIDs = append(rootIDs, p.GetRootPriceID())
		}
	}
	if len(rootIDs) == 0 {
		return nil, nil
	}

	overrides := types.NewNoLimitPriceFilter()
	overrides.EntityType = lo.ToPtr(types.PRICE_ENTITY_TYPE_SUBSCRIPTION)
	overrides.ParentPriceIDs = lo.Uniq(rootIDs)
	return s.PriceRepo.CountBy(ctx, overrides, "parent_price_id")
}

func (s *priceService) UpdatePrice(ctx context.Context, id string, req dto.UpdatePriceRequest) (*dto.PriceResponse, error) {
	// Validate the request
	if err := req.Validate(); err != nil {
		return nil, err
	}

	// Get the existing price
	existingPrice, err := s.PriceRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	// A rejected publication must leave the fetched price and its lineage intact.
	existingPrice = existingPrice.CopyWith(ctx, nil)

	productChanged := req.ProductID != "" && existingPrice.ProductID == ""
	if req.ProductID != "" && req.ProductID != existingPrice.ProductID {
		if existingPrice.ProductID != "" {
			return nil, ierr.NewError("product_id cannot be changed").
				WithHint("This price already has a product. Use change product instead.").
				WithReportableDetails(map[string]interface{}{
					"price_id":   id,
					"product_id": existingPrice.ProductID,
				}).
				Mark(ierr.ErrValidation)
		}
		if err := NewProductService(s.ServiceParams).ValidateProduct(ctx, req.ProductID); err != nil {
			return nil, err
		}
		existingPrice.ProductID = req.ProductID
	}

	// Validate price unit type cannot be changed
	hasFIATFields := req.Amount != nil || len(req.Tiers) > 0
	hasCUSTOMFields := req.PriceUnitAmount != nil || len(req.PriceUnitTiers) > 0

	switch existingPrice.PriceUnitType {
	case types.PRICE_UNIT_TYPE_FIAT:
		if hasCUSTOMFields {
			return nil, ierr.NewError("cannot use custom price unit fields on a FIAT price").
				WithHint("Price unit type cannot be changed during update. Cannot use price_unit_amount or price_unit_tiers on a FIAT price.").
				WithReportableDetails(map[string]interface{}{
					"existing_price_unit_type": existingPrice.PriceUnitType,
					"has_price_unit_amount":    req.PriceUnitAmount != nil,
					"has_price_unit_tiers":     len(req.PriceUnitTiers) > 0,
				}).
				Mark(ierr.ErrValidation)
		}
	case types.PRICE_UNIT_TYPE_CUSTOM:
		if hasFIATFields {
			return nil, ierr.NewError("cannot use FIAT fields on a CUSTOM price").
				WithHint("Price unit type cannot be changed during update. Cannot use amount or tiers on a CUSTOM price. Use price_unit_amount or price_unit_tiers instead.").
				WithReportableDetails(map[string]interface{}{
					"existing_price_unit_type": existingPrice.PriceUnitType,
					"has_amount":               req.Amount != nil,
					"has_tiers":                len(req.Tiers) > 0,
				}).
				Mark(ierr.ErrValidation)
		}
	}

	// Check if the request has critical fields
	if req.ShouldCreateNewPrice() {
		if err := req.ValidateAgainst(existingPrice); err != nil {
			return nil, err
		}
		if existingPrice.EndDate != nil {
			return nil, ierr.NewError("price is already terminated").
				WithHint("Cannot update a terminated price").
				WithReportableDetails(map[string]interface{}{
					"price_id": id,
				}).
				Mark(ierr.ErrValidation)
		}

		var newPriceResp *dto.PriceResponse

		// Set termination end date - use EndDate from request if provided, otherwise use current time
		terminationEndDate := clock.Now()
		if req.EffectiveFrom != nil {
			terminationEndDate = *req.EffectiveFrom
		}

		// Effective date must not be before the price's start date (avoids end_date < start_date)
		if existingPrice.StartDate != nil && terminationEndDate.Before(lo.FromPtr(existingPrice.StartDate)) {
			return nil, ierr.NewError("effective date must be on or after price start date").
				WithHint("The effective date for terminating this price cannot be before the price's start date").
				WithReportableDetails(map[string]interface{}{
					"price_id":         id,
					"price_start_date": existingPrice.StartDate,
					"effective_from":   terminationEndDate,
				}).
				Mark(ierr.ErrValidation)
		}

		if err := s.DB.WithTx(ctx, func(ctx context.Context) error {
			if existingPrice.EntityType == types.PRICE_ENTITY_TYPE_PLAN {
				latest, err := s.checkPlanTermination(ctx, existingPrice, req.EffectiveFrom)
				if err != nil {
					return err
				}
				if latest && req.EffectiveFrom == nil {
					terminationEndDate = clock.Now()
				}
			}
			ctx = activity.WithAction(ctx, existingPrice.ID, activity.PriceTerminated)
			// Terminate the existing price
			existingPrice.EndDate = &terminationEndDate

			// Handle group update: nil = don't change, "" = clear, "group-id" = set and validate
			if req.GroupID != nil {
				existingPrice.GroupID = *req.GroupID
				// Only validate if setting to a non-empty group
				if *req.GroupID != "" {
					if err := s.validateGroup(ctx, []*price.Price{existingPrice}); err != nil {
						return err
					}
				}
			}

			if err := s.PriceRepo.Update(ctx, existingPrice, true); err != nil {
				return err
			}

			// Convert update request to create request - this handles all the field mapping
			createReq := req.ToCreatePriceRequest(existingPrice)

			// Set start date for new price to be exactly when the old price ends
			createReq.StartDate = &terminationEndDate

			// Create the new price - this will use all existing validation logic
			newPriceResp, err = s.CreatePrice(ctx, createReq)
			if err != nil {
				return err
			}
			if productChanged {
				s.publishPriceProductChanged(ctx, existingPrice)
			}
			return nil

		}); err != nil {
			return nil, err
		}

		s.Logger.Info(ctx, "price updated with termination and recreation",
			"old_price_id", existingPrice.ID,
			"new_price_id", newPriceResp.ID,
			"termination_end_date", terminationEndDate,
			"new_price_start_date", terminationEndDate,
			"entity_type", existingPrice.EntityType,
			"entity_id", existingPrice.EntityID)

		// Sync new price to Chargebee if it belongs to a plan
		if newPriceResp.Price.EntityType == types.PRICE_ENTITY_TYPE_PLAN {
			s.syncPriceToChargebeeIfEnabled(ctx, newPriceResp.Price.ID, newPriceResp.Price.EntityID)
		}

		// Sync new price to QuickBooks if it belongs to a plan
		if newPriceResp.Price.EntityType == types.PRICE_ENTITY_TYPE_PLAN {
			s.syncPriceToQuickBooksIfEnabled(ctx, newPriceResp.Price.ID, newPriceResp.Price.EntityID)
		}
		s.markPriceSourceChanged(ctx, existingPrice)

		return newPriceResp, nil
	} else {
		// Update non-critical fields
		if req.LookupKey != "" {
			existingPrice.LookupKey = req.LookupKey
		}
		if req.Description != "" {
			existingPrice.Description = req.Description
		}
		if req.DisplayName != "" {
			existingPrice.DisplayName = req.DisplayName
		}
		if req.Metadata != nil {
			existingPrice.Metadata = req.Metadata
		}

		// Handle group update: nil = don't change, "" = clear, "group-id" = set and validate
		if req.GroupID != nil {
			existingPrice.GroupID = *req.GroupID
			// Only validate if setting to a non-empty group
			if *req.GroupID != "" {
				if err := s.validateGroup(ctx, []*price.Price{existingPrice}); err != nil {
					return nil, err
				}
			}
		}

		if productChanged {
			if err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
				if err := s.PriceRepo.Update(txCtx, existingPrice, false); err != nil {
					return err
				}
				s.publishPriceProductChanged(txCtx, existingPrice)
				return nil
			}); err != nil {
				return nil, err
			}
		} else if err := s.PriceRepo.Update(ctx, existingPrice, false); err != nil {
			return nil, err
		}

		response := &dto.PriceResponse{Price: existingPrice}
		s.markPriceSourceChanged(ctx, existingPrice)

		return response, nil
	}
}

func (s *priceService) DeletePrice(ctx context.Context, id string, req dto.DeletePriceRequest) error {
	if err := req.Validate(); err != nil {
		return err
	}

	price, err := s.PriceRepo.Get(ctx, id)
	if err != nil {
		return err
	}

	return s.DB.WithTx(ctx, func(ctx context.Context) error {
		if price.EntityType == types.PRICE_ENTITY_TYPE_PLAN {
			if _, err := s.checkPlanTermination(ctx, price, req.EndDate); err != nil {
				return err
			}
		}

		// Check if price is already terminated
		if price.EndDate != nil {
			return ierr.NewError("price is already terminated").
				WithHint("Cannot terminate a price that has already been terminated").
				WithReportableDetails(map[string]interface{}{
					"price_id": id,
					"end_date": price.EndDate,
				}).
				Mark(ierr.ErrValidation)
		}

		// Set end date and validate
		var endDate time.Time
		if req.EndDate != nil {
			endDate = req.EndDate.UTC()
		} else {
			endDate = clock.Now()
		}

		// Validate end date is on or after start date
		if price.StartDate != nil && price.StartDate.After(endDate) {
			return ierr.NewError("end date must be on or after start date").
				WithHint("The termination date must be on or after the price's start date").
				WithReportableDetails(map[string]interface{}{
					"price_id":   id,
					"start_date": price.StartDate,
					"end_date":   endDate,
				}).
				Mark(ierr.ErrValidation)
		}

		terminated := price.CopyWith(ctx, nil)
		terminated.EndDate = &endDate

		ctx = activity.WithAction(ctx, id, activity.PriceTerminated)
		if err := s.PriceRepo.Update(ctx, terminated, true); err != nil {
			return err
		}
		s.markPriceSourceChanged(ctx, terminated)

		return nil
	})
}

// markPriceSourceChanged clears the usage rollup eligibility of the customers billed on a plan or addon
// once one of its prices is added, edited or ended.
func (s *priceService) markPriceSourceChanged(ctx context.Context, p *price.Price) {
	switch p.EntityType {
	case types.PRICE_ENTITY_TYPE_PLAN:
		NewUsageRollupService(s.ServiceParams).ClearEligibility(ctx, UsageRollupPlan, p.EntityID)
	case types.PRICE_ENTITY_TYPE_ADDON:
		NewUsageRollupService(s.ServiceParams).ClearEligibility(ctx, UsageRollupAddon, p.EntityID)
	}
}

func publishPriceSyncCompleted(ctx context.Context, params ServiceParams, entityType types.SystemEntityType, entityID string) {
	event, err := types.NewWebhookEvent(types.WebhookEventPriceSyncCompleted).
		WithIdentityFromContext(ctx).
		WithEntity(entityType, entityID).
		WithPayload(webhookDto.InternalPriceSyncEvent{
			EntityType: entityType,
			EntityID:   entityID,
		}).
		Build()
	if err != nil {
		params.Logger.Error(ctx, "failed to build price sync event", "error", err, "entity_type", entityType, "entity_id", entityID)
		return
	}
	publishAfterCommit(ctx, params, event)
}

func (s *priceService) publishPriceProductChanged(ctx context.Context, p *price.Price) {
	if s.WebhookPublisher == nil {
		return
	}
	event, err := types.NewWebhookEvent(types.WebhookEventPriceProductChanged).
		WithIdentityFromContext(ctx).
		WithEntity(types.SystemEntityTypePrice, p.ID).
		WithPayload(webhookDto.InternalPriceProductChangedEvent{
			PriceID:    p.ID,
			EntityType: p.EntityType,
			EntityID:   p.EntityID,
			ProductID:  p.ProductID,
		}).
		Build()
	if err != nil {
		s.Logger.Error(ctx, "failed to build price product changed event", "error", err, "price_id", p.ID)
		return
	}
	// PublishWebhook writes system_events inside the caller's tx and defers only the Kafka send until commit.
	if err := s.WebhookPublisher.PublishWebhook(ctx, event); err != nil {
		s.Logger.Error(ctx, "failed to publish price product changed event", "error", err, "price_id", p.ID)
	}
}

// calculateBucketedMaxCost calculates cost for bucketed max values
// Each value in the array represents max usage in its time bucket
func (s *priceService) calculateBucketedMaxCost(ctx context.Context, price *price.Price, bucketedValues []decimal.Decimal) decimal.Decimal {
	totalCost := decimal.Zero
	for _, maxValue := range bucketedValues {
		totalCost = totalCost.Add(s.calculateSingletonCost(ctx, price, maxValue))
	}

	return totalCost.Round(types.GetCurrencyPrecision(price.Currency))
}

// calculateSingletonCost calculates cost for a single value
// This is used both for regular values and individual bucket values
func (s *priceService) calculateSingletonCost(ctx context.Context, price *price.Price, quantity decimal.Decimal) decimal.Decimal {
	cost := decimal.Zero
	if quantity.IsZero() {
		return cost
	}

	switch price.BillingModel {
	case types.BILLING_MODEL_FLAT_FEE:
		cost = price.CalculateAmount(quantity)

	case types.BILLING_MODEL_PACKAGE:
		if price.TransformQuantity.DivideBy <= 0 {
			return decimal.Zero
		}

		// Calculate how many complete packages are needed to cover the quantity
		packagesNeeded := quantity.Div(decimal.NewFromInt(int64(price.TransformQuantity.DivideBy)))

		// Round based on mode
		if price.TransformQuantity.Round == types.ROUND_DOWN {
			packagesNeeded = packagesNeeded.Floor()
		} else {
			// Default to rounding up for packages
			packagesNeeded = packagesNeeded.Ceil()
		}

		// Calculate total cost by multiplying package price by number of packages
		cost = price.CalculateAmount(packagesNeeded)

	case types.BILLING_MODEL_TIERED:
		cost = s.calculateTieredCost(ctx, price, quantity)
	}

	return cost
}

// CalculateCost calculates the cost for a given price and quantity
// returns the cost in main currency units (e.g., 1.00 = $1.00)
func (s *priceService) CalculateCost(ctx context.Context, price *price.Price, quantity decimal.Decimal) decimal.Decimal {
	if price == nil {
		return decimal.Zero
	}
	return s.calculateSingletonCost(ctx, price, quantity)
}

func (s *priceService) CalculateUnitCost(ctx context.Context, price *price.Price, quantity decimal.Decimal) decimal.Decimal {
	if price == nil {
		return decimal.Zero
	}
	if quantity.IsZero() {
		return price.Amount
	}
	return s.CalculateCost(ctx, price, quantity).Div(quantity)
}

// CalculateBucketedCost calculates cost for bucketed values (from []decimal.Decimal).
// For tiered pricing, each bucket value is priced through tiers independently.
func (s *priceService) CalculateBucketedCost(ctx context.Context, price *price.Price, bucketedValues []decimal.Decimal) decimal.Decimal {
	return s.calculateBucketedMaxCost(ctx, price, bucketedValues)
}

// CalculateCostFromUsageResults sums cost by pricing each usage result independently.
// For tiered pricing this applies tiers per result (e.g. per group per bucket), not on aggregated usage.
func (s *priceService) CalculateCostFromUsageResults(ctx context.Context, price *price.Price, results []events.UsageResult) decimal.Decimal {
	totalCost := decimal.Zero
	for _, r := range results {
		totalCost = totalCost.Add(s.calculateSingletonCost(ctx, price, r.Value))
	}
	return totalCost.Round(types.GetCurrencyPrecision(price.Currency))
}

// calculateTieredCost calculates cost for tiered pricing
func (s *priceService) calculateTieredCost(ctx context.Context, price *price.Price, quantity decimal.Decimal) decimal.Decimal {
	cost := decimal.Zero
	if len(price.Tiers) == 0 {
		s.Logger.Info(ctx, "no tiers found for price", "price_id", price.ID)
		return cost
	}

	// Sort price tiers by up_to value
	sort.Slice(price.Tiers, func(i, j int) bool {
		return price.Tiers[i].GetTierUpTo() < price.Tiers[j].GetTierUpTo()
	})

	switch price.TierMode {
	case types.BILLING_TIER_VOLUME:
		selectedTierIndex := len(price.Tiers) - 1
		// Find the tier that the quantity falls into
		// up_to is INCLUSIVE - if up_to is 1000, quantity 1000 belongs to this tier
		// Note: Quantity is already decimal, up_to is converted to decimal for comparison
		// Edge cases: Handles decimal quantities like 1000.5, 1024.75, etc.
		// If quantity > up_to (even by small decimals like 1000.001 > 1000), it goes to next tier
		for i, tier := range price.Tiers {
			if tier.UpTo == nil {
				selectedTierIndex = i
				break
			}
			// Use LessThanOrEqual to make up_to INCLUSIVE
			// Handles decimal quantities: 1000.5 <= 1000.5 (inclusive)
			// Edge case: 1000.001 > 1000, so 1000.001 goes to next tier
			if quantity.LessThanOrEqual(decimal.NewFromUint64(*tier.UpTo)) {
				selectedTierIndex = i
				break
			}
		}

		selectedTier := price.Tiers[selectedTierIndex]

		// Calculate tier cost with full precision and handling of flat amount
		tierCost := selectedTier.CalculateTierAmount(quantity, price.Currency)

		s.Logger.Debug(ctx, "volume tier total cost",
			"quantity", quantity.String(),
			"cost", tierCost.String(),
			"price_id", price.ID,
			"tier", selectedTier,
		)

		cost = cost.Add(tierCost)

	case types.BILLING_TIER_SLAB:
		remainingQuantity := quantity
		tierStartQuantity := decimal.Zero
		for _, tier := range price.Tiers {
			var tierQuantity = remainingQuantity
			if tier.UpTo != nil {
				upTo := decimal.NewFromUint64(*tier.UpTo)
				tierCapacity := upTo.Sub(tierStartQuantity)

				// Use the minimum of remaining quantity and tier capacity
				if remainingQuantity.GreaterThan(tierCapacity) {
					tierQuantity = tierCapacity
				}

				// Update tier start for next iteration
				tierStartQuantity = upTo
			}

			// Calculate tier cost with full precision and handling of flat amount
			tierCost := tier.CalculateTierAmount(tierQuantity, price.Currency)
			cost = cost.Add(tierCost)
			remainingQuantity = remainingQuantity.Sub(tierQuantity)

			s.Logger.Debug(ctx, "slab tier total cost",
				"quantity", quantity.String(),
				"cost", tierCost.String(),
				"price_id", price.ID,
				"tier", tier,
			)

			if remainingQuantity.LessThanOrEqual(decimal.Zero) {
				break
			}
		}
	default:
		s.Logger.Info(ctx, "invalid tier mode", "tier_mode", price.TierMode)
		return decimal.Zero
	}

	return cost
}

// CalculateCostWithBreakup calculates the cost with detailed breakdown information
func (s *priceService) CalculateCostWithBreakup(ctx context.Context, price *price.Price, quantity decimal.Decimal, round bool) dto.CostBreakup {
	result := dto.CostBreakup{
		EffectiveUnitCost: decimal.Zero,
		SelectedTierIndex: -1,
		TierUnitAmount:    decimal.Zero,
		FinalCost:         decimal.Zero,
	}

	// Return early for zero quantity, but keep the tier unit amount
	if quantity.IsZero() && price.BillingModel != types.BILLING_MODEL_PACKAGE {
		return result
	}

	switch price.BillingModel {
	case types.BILLING_MODEL_FLAT_FEE:
		result.FinalCost = price.CalculateAmount(quantity)
		result.EffectiveUnitCost = price.Amount
		result.TierUnitAmount = price.Amount

	case types.BILLING_MODEL_PACKAGE:
		if price.TransformQuantity.DivideBy <= 0 {
			return result
		}

		// Calculate the tier unit amount (price per unit in a full package)
		result.TierUnitAmount = price.Amount.Div(decimal.NewFromInt(int64(price.TransformQuantity.DivideBy)))

		// Return early for zero quantity, but keep the tier unit amount we just calculated
		if quantity.IsZero() {
			return result
		}

		// Calculate how many complete packages are needed to cover the quantity
		packagesNeeded := quantity.Div(decimal.NewFromInt(int64(price.TransformQuantity.DivideBy)))

		// Round based on the specified mode
		if price.TransformQuantity.Round == types.ROUND_DOWN {
			packagesNeeded = packagesNeeded.Floor()
		} else {
			// Default to rounding up for packages
			packagesNeeded = packagesNeeded.Ceil()
		}

		// Calculate total cost by multiplying package price by number of packages
		result.FinalCost = price.CalculateAmount(packagesNeeded)

		// Calculate effective unit cost (cost per actual unit used)
		result.EffectiveUnitCost = result.FinalCost.Div(quantity)

		return result

	case types.BILLING_MODEL_TIERED:
		result = s.calculateTieredCostWithBreakup(ctx, price, quantity)
	}

	if round {
		result.FinalCost = result.FinalCost.Round(types.GetCurrencyPrecision(price.Currency))
	}

	return result
}

// calculateTieredCostWithBreakup calculates tiered cost with detailed breakdown
func (s *priceService) calculateTieredCostWithBreakup(ctx context.Context, price *price.Price, quantity decimal.Decimal) dto.CostBreakup {
	result := dto.CostBreakup{
		EffectiveUnitCost: decimal.Zero,
		SelectedTierIndex: -1,
		TierUnitAmount:    decimal.Zero,
		FinalCost:         decimal.Zero,
	}

	if len(price.Tiers) == 0 {
		s.Logger.Info(ctx, "no tiers found for price", "price_id", price.ID)
		return result
	}

	// Sort price tiers by up_to value
	sort.Slice(price.Tiers, func(i, j int) bool {
		return price.Tiers[i].GetTierUpTo() < price.Tiers[j].GetTierUpTo()
	})

	switch price.TierMode {
	case types.BILLING_TIER_VOLUME:
		selectedTierIndex := len(price.Tiers) - 1
		// Find the tier that the quantity falls into
		// up_to is INCLUSIVE - if up_to is 1000, quantity 1000 belongs to this tier
		for i, tier := range price.Tiers {
			if tier.UpTo == nil {
				selectedTierIndex = i
				break
			}
			// Use LessThanOrEqual to make up_to INCLUSIVE
			// Handles decimal quantities: 1000.5 <= 1000.5 (inclusive)
			// Edge case: 1000.001 > 1000, so 1000.001 goes to next tier
			if quantity.LessThanOrEqual(decimal.NewFromUint64(*tier.UpTo)) {
				selectedTierIndex = i
				break
			}
		}

		selectedTier := price.Tiers[selectedTierIndex]
		result.SelectedTierIndex = selectedTierIndex
		result.TierUnitAmount = selectedTier.GetPerUnitCost()

		// Calculate tier cost with full precision and handling of flat amount
		result.FinalCost = selectedTier.CalculateTierAmount(quantity, price.Currency)

		// Calculate effective unit cost (handle zero quantity case)
		if !quantity.IsZero() {
			result.EffectiveUnitCost = result.FinalCost.Div(quantity)
		} else {
			result.EffectiveUnitCost = decimal.Zero
		}

		s.Logger.Debug(ctx, "volume tier total cost",
			"quantity", quantity.String(),
			"cost", result.FinalCost.String(),
			"price_id", price.ID,
			"tier", selectedTier,
		)

	case types.BILLING_TIER_SLAB:
		remainingQuantity := quantity
		tierStartQuantity := decimal.Zero
		for i, tier := range price.Tiers {
			var tierQuantity = remainingQuantity
			if tier.UpTo != nil {
				upTo := decimal.NewFromUint64(*tier.UpTo)
				tierCapacity := upTo.Sub(tierStartQuantity)

				// Use the minimum of remaining quantity and tier capacity
				if remainingQuantity.GreaterThan(tierCapacity) {
					tierQuantity = tierCapacity
				}

				// Update tier start for next iteration
				tierStartQuantity = upTo
			}

			// Calculate tier cost with full precision and handling of flat amount
			tierCost := tier.CalculateTierAmount(tierQuantity, price.Currency)
			result.FinalCost = result.FinalCost.Add(tierCost)

			// Record the last tier used (will be the highest tier the quantity applies to)
			if tierQuantity.GreaterThan(decimal.Zero) {
				result.SelectedTierIndex = i
				result.TierUnitAmount = tier.GetPerUnitCost()
			}

			remainingQuantity = remainingQuantity.Sub(tierQuantity)

			s.Logger.Debug(ctx, "slab tier total cost",
				"quantity", quantity.String(),
				"cost", tierCost.String(),
				"price_id", price.ID,
				"tier", tier,
			)

			if remainingQuantity.LessThanOrEqual(decimal.Zero) {
				break
			}
		}

		// Calculate effective unit cost (handle zero quantity case)
		if !quantity.IsZero() {
			result.EffectiveUnitCost = result.FinalCost.Div(quantity)
		} else {
			result.EffectiveUnitCost = decimal.Zero
		}
	default:
		s.Logger.Info(ctx, "invalid tier mode", "tier_mode", price.TierMode)
	}

	return result
}

// validateBucketSizeAgainstMeter enforces the two bucketing rules that need the
// meter: the aggregation must be windowable, and the meter must not already
// carry a bucket size. The second is what keeps precedence from becoming a
// silent behaviour change — legacy meters are migrated by clearing the meter's
// value, never by shadowing it from a price.
func (s *priceService) validateBucketSizeAgainstMeter(ctx context.Context, req *dto.CreatePriceRequest) error {
	if req.BucketSize == "" || req.MeterID == "" {
		return nil
	}

	m, err := s.MeterRepo.GetMeter(ctx, req.MeterID)
	if err != nil {
		return err
	}

	if m.Aggregation.BucketSize != "" {
		return ierr.NewError("meter already defines a bucket size").
			WithHint("This meter is bucketed at the meter level. Clear the meter's bucket size before setting one on the price.").
			WithReportableDetails(map[string]interface{}{
				"meter_id":          m.ID,
				"meter_bucket_size": m.Aggregation.BucketSize,
				"price_bucket_size": req.BucketSize,
			}).
			Mark(ierr.ErrValidation)
	}

	if m.Aggregation.Type != types.AggregationMax && m.Aggregation.Type != types.AggregationSum {
		return ierr.NewError("bucket_size can only be used with MAX or SUM aggregation").
			WithHint("Bucketing windows a meter's aggregation, which is only meaningful for MAX or SUM meters").
			WithReportableDetails(map[string]interface{}{
				"meter_id":         m.ID,
				"aggregation_type": m.Aggregation.Type,
				"bucket_size":      req.BucketSize,
			}).
			Mark(ierr.ErrValidation)
	}

	return s.validateBucketedPriceAgainstEntitlements(ctx, m, req.BucketSize, req.BillingModel)
}

// validateGroup validates that a group exists and is of type "price"
func (s *priceService) validateGroup(ctx context.Context, prices []*price.Price) error {
	// 1. Get all group IDs from prices
	groupIDs := make([]string, 0)
	for _, price := range prices {
		if price.GroupID == "" {
			continue
		}
		groupIDs = append(groupIDs, price.GroupID)
	}

	groupIDs = lo.Uniq(groupIDs)

	// 2. Validate groups if any
	if len(groupIDs) == 0 {
		return nil
	}

	// 3. Validate group
	groupService := NewGroupService(s.ServiceParams)
	if err := groupService.ValidateGroupBulk(ctx, groupIDs, types.GroupEntityTypePrice); err != nil {
		return err
	}
	return nil
}

// syncPriceToChargebeeIfEnabled syncs a price to every Chargebee connection in the environment.
// This is a non-blocking operation - errors are logged but don't fail the price operation
func (s *priceService) syncPriceToChargebeeIfEnabled(ctx context.Context, priceID, planID string) {
	if s.IntegrationFactory == nil || s.ConnectionRepo == nil {
		return
	}

	hasConnection, err := hasPublishedConnection(ctx, s.ConnectionRepo, types.SecretProviderChargebee)
	if err != nil {
		s.Logger.Error(ctx, "failed to check Chargebee connections",
			"price_id", priceID,
			"plan_id", planID,
			"error", err)
		return
	}
	if !hasConnection {
		s.Logger.Debug(ctx, "Chargebee connection not configured, skipping sync",
			"price_id", priceID,
			"plan_id", planID)
		return
	}

	// Get plan using repository
	plan, err := s.PlanRepo.Get(ctx, planID)
	if err != nil {
		s.Logger.Error(ctx, "failed to get plan for Chargebee sync",
			"price_id", priceID,
			"plan_id", planID,
			"error", err)
		return
	}

	// Get price using repository
	priceModel, err := s.PriceRepo.Get(ctx, priceID)
	if err != nil {
		s.Logger.Error(ctx, "failed to get price for Chargebee sync",
			"price_id", priceID,
			"plan_id", planID,
			"error", err)
		return
	}

	// Sync to Chargebee (non-blocking - log errors but don't fail)
	syncErr := ForEachConnection(ctx, s.ConnectionRepo, types.SecretProviderChargebee, func(ctx context.Context, _ *connection.Connection) error {
		chargebeeIntegration, err := s.IntegrationFactory.GetChargebeeIntegration(ctx)
		if err != nil {
			return err
		}
		return chargebeeIntegration.PlanSyncSvc.SyncPlanToChargebee(ctx, plan, []*price.Price{priceModel})
	})
	if syncErr != nil {
		s.Logger.Error(ctx, "failed to sync price to Chargebee",
			"price_id", priceID,
			"plan_id", planID,
			"error", syncErr)
	} else {
		s.Logger.Info(ctx, "successfully synced price to Chargebee",
			"price_id", priceID,
			"plan_id", planID)
	}
}

// applyPriceUnitConversionToPrice applies price unit conversion to an existing Price object
// This method handles:
// 1. Fetching and validating the price unit entity
// 2. Converting price unit amounts to base currency amounts and updating p.Amount
// 3. Converting price unit tiers to base currency tiers and updating p.Tiers
// 4. Setting price unit metadata (PriceUnitID, ConversionRate) on the Price object
func (s *priceService) applyPriceUnitConversionToPrice(ctx context.Context, p *price.Price) error {
	// 1. Fetch the price unit by code
	priceUnit, err := s.PriceUnitRepo.GetByCode(ctx, lo.FromPtr(p.PriceUnit))
	if err != nil {
		return err
	}

	// 2. Validate price unit is published
	if priceUnit.Status != types.StatusPublished {
		return ierr.NewError("price unit must be published").
			WithHint("The specified price unit is not published").
			WithReportableDetails(map[string]interface{}{
				"price_unit_code": lo.FromPtr(p.PriceUnit),
				"status":          priceUnit.Status,
			}).
			Mark(ierr.ErrValidation)
	}

	// 3. Validate base currency matches the price currency
	if priceUnit.BaseCurrency != p.Currency {
		return ierr.NewError("price unit base currency must match price currency").
			WithHint("The price unit's base currency must match the price's currency").
			WithReportableDetails(map[string]interface{}{
				"price_unit_base_currency": priceUnit.BaseCurrency,
				"price_currency":           p.Currency,
			}).
			Mark(ierr.ErrValidation)
	}

	// 4. Convert amount if provided (for FLAT_FEE and PACKAGE billing models)
	if p.PriceUnitAmount != nil {
		// Convert price unit amount to fiat currency
		fiatAmount, err := priceunit.ConvertToFiatCurrencyAmount(
			ctx,
			lo.FromPtrOr(p.PriceUnitAmount, decimal.Zero),
			priceUnit.ConversionRate,
		)
		if err != nil {
			return err
		}

		// Update the price amount with converted value
		p.Amount = fiatAmount
	}

	// 5. Convert tiers if provided (for TIERED billing model)
	if len(p.PriceUnitTiers) > 0 {
		convertedTiers := make([]price.PriceTier, len(p.PriceUnitTiers))

		for i, tier := range p.PriceUnitTiers {
			// Convert unit amount
			convertedUnitAmount, err := priceunit.ConvertToFiatCurrencyAmount(
				ctx,
				tier.UnitAmount,
				priceUnit.ConversionRate,
			)
			if err != nil {
				return err
			}

			convertedTier := price.PriceTier{
				UpTo:              tier.UpTo,
				UnitAmount:        convertedUnitAmount,
				TransformQuantity: tier.TransformQuantity,
			}

			// Convert flat amount if provided
			if tier.FlatAmount != nil {
				convertedFlatAmount, err := priceunit.ConvertToFiatCurrencyAmount(
					ctx,
					lo.FromPtrOr(tier.FlatAmount, decimal.Zero),
					priceUnit.ConversionRate,
				)
				if err != nil {
					return err
				}
				convertedTier.FlatAmount = lo.ToPtr(convertedFlatAmount)
			}

			convertedTiers[i] = convertedTier
		}

		// Update the price tiers with converted values
		p.Tiers = price.JSONBTiers(convertedTiers)
	}

	// 6. Set price unit metadata
	p.PriceUnitID = lo.ToPtr(priceUnit.ID)
	p.ConversionRate = &priceUnit.ConversionRate

	// 7. Update display amounts after conversion
	p.DisplayAmount = p.GetDisplayAmount()
	if p.PriceUnitAmount != nil {
		p.DisplayPriceUnitAmount = p.GetDisplayPriceUnitAmount(priceUnit.Symbol)
	}

	s.Logger.Info(ctx, "applied price unit conversion to price object",
		"price_unit_id", priceUnit.ID,
		"price_unit_code", priceUnit.Code,
		"conversion_rate", priceUnit.ConversionRate.String(),
		"base_currency", priceUnit.BaseCurrency,
		"converted_amount", p.Amount.String(),
		"has_tiers", len(p.Tiers) > 0,
	)

	return nil
}

// syncPriceToQuickBooksIfEnabled syncs a price to QuickBooks via Temporal workflow if the integration is enabled.
// This is a non-blocking operation that offloads the sync to Temporal, preventing blocking and duplicate entity mappings.
// All QuickBooks syncs go through Temporal for reliability, retries, and proper async handling.
func (s *priceService) syncPriceToQuickBooksIfEnabled(ctx context.Context, priceID, planID string) {
	// Get global Temporal service
	temporalSvc := temporalService.GetGlobalTemporalService()
	if temporalSvc == nil {
		s.Logger.Debug(ctx, "Temporal service not available, skipping QuickBooks sync",
			"price_id", priceID)
		return
	}

	// Check if QuickBooks integration is available
	if s.IntegrationFactory == nil || s.ConnectionRepo == nil {
		return
	}

	// Quick check: does any QuickBooks connection exist?
	hasConnection, err := hasPublishedConnection(ctx, s.ConnectionRepo, types.SecretProviderQuickBooks)
	if err != nil {
		// Actual error - log but don't fail
		s.Logger.Error(ctx, "error checking QuickBooks connection",
			"price_id", priceID,
			"plan_id", planID,
			"error", err)
		return
	}
	if !hasConnection {
		// Connection not configured - skip silently
		s.Logger.Debug(ctx, "QB TEMPORAL SYNC - connection not found, skipping",
			"price_id", priceID)
		return
	}

	// Trigger Temporal workflow for QuickBooks price sync
	workflowInput := map[string]interface{}{
		"price_id": priceID,
		"plan_id":  planID,
	}

	workflowRun, err := temporalSvc.ExecuteWorkflow(
		ctx,
		types.TemporalQuickBooksPriceSyncWorkflow,
		workflowInput,
	)
	if err != nil {
		s.Logger.Error(ctx, "failed to start QuickBooks sync workflow",
			"price_id", priceID,
			"plan_id", planID,
			"error", err)
		return
	}

	s.Logger.Debug(ctx, "QuickBooks sync workflow started",
		"price_id", priceID,
		"plan_id", planID,
		"workflow_id", workflowRun.GetID(),
		"run_id", workflowRun.GetRunID())
}

func (s *priceService) GetByLookupKey(ctx context.Context, lookupKey string) (*dto.PriceResponse, error) {
	if lookupKey == "" {
		return nil, ierr.NewError("lookup key is required").
			WithHint("Lookup key is required").
			Mark(ierr.ErrValidation)
	}

	price, err := s.PriceRepo.GetByLookupKey(ctx, lookupKey)
	if err != nil {
		return nil, err
	}

	return &dto.PriceResponse{Price: price}, nil
}

// entitlementsForMeter returns the entitlements attached to the features backed
// by the given meter. Empty meter ID, no features, or no entitlements all yield
// an empty slice rather than an error.
func (s *priceService) entitlementsForMeter(ctx context.Context, meterID string) ([]*entitlement.Entitlement, error) {
	// Partially-wired ServiceParams (unit tests, narrow constructors) leave these
	// repositories nil. The guard is a cross-entity check, so it can only run
	// when both sides are reachable.
	if meterID == "" || s.FeatureRepo == nil || s.EntitlementRepo == nil {
		return nil, nil
	}

	featureFilter := types.NewNoLimitFeatureFilter()
	featureFilter.MeterIDs = []string{meterID}
	features, err := s.FeatureRepo.List(ctx, featureFilter)
	if err != nil {
		return nil, err
	}
	if len(features) == 0 {
		return nil, nil
	}

	featureIDs := lo.Map(features, func(f *feature.Feature, _ int) string { return f.ID })

	entFilter := types.NewNoLimitEntitlementFilter()
	entFilter.FeatureIDs = featureIDs
	return s.EntitlementRepo.List(ctx, entFilter)
}

// validateBucketedPriceAgainstEntitlements rejects a bucketed price when the
// meter's feature already carries an entitlement that cannot coexist with
// windowed pricing. Called on price create.
func (s *priceService) validateBucketedPriceAgainstEntitlements(ctx context.Context, m *meter.Meter, bucketSize types.WindowSize, billingModel types.BillingModel) error {
	if bucketSize == "" || m == nil {
		return nil
	}

	ents, err := s.entitlementsForMeter(ctx, m.ID)
	if err != nil {
		return err
	}

	isMax := m.Aggregation.Type == types.AggregationMax
	for _, e := range ents {
		if e == nil {
			continue
		}
		if e.HasGrantConfig() {
			return ierr.NewError("grant-based entitlements are not supported for bucketed meters").
				WithHint("Remove the grant-based entitlement on this feature before pricing it per window").
				WithReportableDetails(map[string]interface{}{
					"meter_id":       m.ID,
					"entitlement_id": e.ID,
					"bucket_size":    bucketSize,
				}).
				Mark(ierr.ErrValidation)
		}
		// Only FLAT_FEE is linear: cost(a+b) == cost(a)+cost(b). Under TIERED or
		// PACKAGE the entitlement path re-prices on the period total and grants the
		// allowance once instead of once per window (design doc section 9).
		if billingModel != types.BILLING_MODEL_FLAT_FEE {
			return ierr.NewError("entitlements are not supported for bucketed non-linear pricing").
				WithHint("Applying an entitlement re-prices on the period total, which grants a tiered or packaged allowance once instead of once per window. Remove the entitlement, or use a flat-fee price.").
				WithReportableDetails(map[string]interface{}{
					"meter_id":       m.ID,
					"entitlement_id": e.ID,
					"bucket_size":    bucketSize,
					"billing_model":  billingModel,
				}).
				Mark(ierr.ErrValidation)
		}
		if isMax {
			return ierr.NewError("entitlements are not supported for bucketed max meters").
				WithHint("Bucketed max pricing charges each window independently, so a feature entitlement has no single window to draw down. Remove the entitlement before pricing this meter per window.").
				WithReportableDetails(map[string]interface{}{
					"meter_id":       m.ID,
					"entitlement_id": e.ID,
					"bucket_size":    bucketSize,
				}).
				Mark(ierr.ErrValidation)
		}
	}

	return nil
}

// validateNewPriceSubscriptionEntitlementGrant refuses a plan or addon usage price that would break a subscription
// grant on a subscription using that plan or addon.
func (s *priceService) validateNewPriceSubscriptionEntitlementGrant(ctx context.Context, p *price.Price) error {
	if p.Type != types.PRICE_TYPE_USAGE || (p.EntityType != types.PRICE_ENTITY_TYPE_PLAN && p.EntityType != types.PRICE_ENTITY_TYPE_ADDON) {
		return nil
	}
	owner := lo.Ternary(p.EntityType == types.PRICE_ENTITY_TYPE_PLAN, types.ENTITLEMENT_ENTITY_TYPE_PLAN, types.ENTITLEMENT_ENTITY_TYPE_ADDON)
	grants := &entitlementGrantService{ServiceParams: s.ServiceParams}
	subs, err := grants.subscriptionsWithSubscriptionScopedEntitlementOn(ctx, owner, p.EntityID)
	if err != nil || len(subs) == 0 {
		return err
	}

	// Publication only adds a prospective charge. Existing grant holders already
	// passed the subscription-wide checks when their grant was created.
	m, err := s.MeterRepo.GetMeter(ctx, p.MeterID)
	if err != nil {
		return err
	}

	for _, sub := range subs {
		if !newPriceAppliesToSubscription(sub, p) {
			continue
		}

		reason := subscriptionGrantLineBlocker(sub, pendingLineForNewPrice(sub, p), p, m)
		if reason == nil {
			continue
		}

		return subscriptionGrantValidationError(sub, reason)
	}

	return nil
}

func newPriceAppliesToSubscription(sub *subscription.Subscription, p *price.Price) bool {
	candidates := []*dto.PriceResponse{{Price: p}}
	if p.EntityType == types.PRICE_ENTITY_TYPE_ADDON {
		return len(filterAddonPricesForSubscription(candidates, sub)) > 0
	}

	return len(filterValidPricesForSubscription(candidates, sub, nil)) > 0
}

func pendingLineForNewPrice(sub *subscription.Subscription, p *price.Price) *subscription.SubscriptionLineItem {
	return &subscription.SubscriptionLineItem{
		ID:                 "pending_" + p.ID,
		SubscriptionID:     sub.ID,
		PriceID:            p.ID,
		PriceType:          p.Type,
		MeterID:            p.MeterID,
		BillingPeriod:      p.BillingPeriod,
		BillingPeriodCount: p.BillingPeriodCount,
	}
}
