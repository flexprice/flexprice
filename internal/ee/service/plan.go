package service

import (
	"context"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/commitment"
	domainCreditGrant "github.com/flexprice/flexprice/internal/domain/creditgrant"
	domainEntitlement "github.com/flexprice/flexprice/internal/domain/entitlement"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/planpricesync"
	"github.com/flexprice/flexprice/internal/domain/planversion"
	domainPrice "github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/types"
)

type PlanService = interfaces.PlanService

type planService struct {
	ServiceParams
}

func NewPlanService(
	params ServiceParams,
) PlanService {
	return &planService{
		ServiceParams: params,
	}
}

func (s *planService) CreatePlan(ctx context.Context, req dto.CreatePlanRequest) (*dto.CreatePlanResponse, error) {
	// Validate request
	if err := req.Validate(); err != nil {
		return nil, err
	}

	plan := req.ToPlan(ctx)

	if err := s.PlanRepo.Create(ctx, plan); err != nil {
		return nil, err
	}

	return &dto.CreatePlanResponse{Plan: plan}, nil
}

func (s *planService) GetPlan(ctx context.Context, id string) (*dto.PlanResponse, error) {
	if id == "" {
		return nil, ierr.NewError("plan ID is required").
			WithHint("Please provide a valid plan ID").
			Mark(ierr.ErrValidation)
	}

	plan, err := s.PlanRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	priceService := NewPriceService(s.ServiceParams)
	entitlementService := NewEntitlementService(s.ServiceParams)

	pricesResponse, err := priceService.GetPricesByPlanID(ctx, dto.GetPricesByPlanRequest{
		PlanID:       plan.ID,
		AllowExpired: true,
	})
	if err != nil {
		s.Logger.Error(ctx, "failed to fetch prices for plan", "plan_id", plan.ID, "error", err)
		return nil, err
	}

	entitlements, err := entitlementService.GetPlanEntitlements(ctx, plan.ID)
	if err != nil {
		s.Logger.Error(ctx, "failed to fetch entitlements for plan", "plan_id", plan.ID, "error", err)
		return nil, err
	}

	creditGrants, err := NewCreditGrantService(s.ServiceParams).GetCreditGrantsByPlan(ctx, plan.ID)
	if err != nil {
		s.Logger.Error(ctx, "failed to fetch credit grants for plan", "plan_id", plan.ID, "error", err)
		return nil, err
	}

	response := &dto.PlanResponse{
		Plan:         plan,
		Prices:       pricesResponse.Items,
		Entitlements: entitlements.Items,
		CreditGrants: creditGrants.Items,
	}
	return response, nil
}

func (s *planService) GetPlans(ctx context.Context, filter *types.PlanFilter) (*dto.ListPlansResponse, error) {
	if filter == nil {
		filter = types.NewPlanFilter()
	}

	if err := filter.Validate(); err != nil {
		return nil, ierr.WithError(err).
			WithHint("Invalid filter parameters").
			Mark(ierr.ErrValidation)
	}

	// Fetch plans
	plans, err := s.PlanRepo.List(ctx, filter)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to retrieve plans").
			Mark(ierr.ErrDatabase)
	}

	// Get count
	count, err := s.PlanRepo.Count(ctx, filter)
	if err != nil {
		return nil, err
	}

	// Build response
	response := &dto.ListPlansResponse{
		Items: make([]*dto.PlanResponse, len(plans)),
		Pagination: types.NewPaginationResponse(
			count,
			filter.GetLimit(),
			filter.GetOffset(),
		),
	}

	if len(plans) == 0 {
		return response, nil
	}

	for i, plan := range plans {
		response.Items[i] = &dto.PlanResponse{Plan: plan}
	}

	// Expand entitlements and prices if requested
	planIDs := lo.Map(plans, func(plan *plan.Plan, _ int) string {
		return plan.ID
	})

	// Create maps for storing expanded data
	pricesByPlanID := make(map[string][]*dto.PriceResponse)
	entitlementsByPlanID := make(map[string][]*dto.EntitlementResponse)
	creditGrantsByPlanID := make(map[string][]*dto.CreditGrantResponse)

	priceService := NewPriceService(s.ServiceParams)
	entitlementService := NewEntitlementService(s.ServiceParams)

	// If prices or entitlements expansion is requested, fetch them in bulk
	// Fetch prices if requested
	if filter.GetExpand().Has(types.ExpandPrices) {
		priceFilter := types.NewNoLimitPriceFilter().
			WithEntityIDs(planIDs).
			WithStatus(types.StatusPublished).
			WithEntityType(types.PRICE_ENTITY_TYPE_PLAN)

		// Build expand string for nested expansions in prices
		var expandFields []string

		// If meters should be expanded, propagate the expansion to prices
		if filter.GetExpand().Has(types.ExpandMeters) {
			expandFields = append(expandFields, string(types.ExpandMeters))
		}

		// If price units should be expanded (root level or nested under prices), propagate to prices
		if filter.GetExpand().Has(types.ExpandPriceUnit) || filter.GetExpand().GetNested(types.ExpandPrices).Has(types.ExpandPriceUnit) {
			expandFields = append(expandFields, string(types.ExpandPriceUnit))
		}

		// If features should be expanded (root level or nested under prices), propagate to prices
		// so each price's reporting unit (e.g. usage displayed in "minutes" vs raw "seconds") is attached
		if filter.GetExpand().Has(types.ExpandFeatures) || filter.GetExpand().GetNested(types.ExpandPrices).Has(types.ExpandFeatures) {
			expandFields = append(expandFields, string(types.ExpandFeatures))
		}

		// Set expand string if any expansions are requested
		if len(expandFields) > 0 {
			priceFilter = priceFilter.WithExpand(strings.Join(expandFields, ","))
		}

		prices, err := priceService.GetPrices(ctx, priceFilter)
		if err != nil {
			return nil, err
		}

		for _, p := range prices.Items {
			pricesByPlanID[p.EntityID] = append(pricesByPlanID[p.EntityID], p)
		}
	}

	// Fetch entitlements if requested
	if filter.GetExpand().Has(types.ExpandEntitlements) {
		entFilter := types.NewNoLimitEntitlementFilter().
			WithEntityIDs(planIDs).
			WithStatus(types.StatusPublished)

		// If features should be expanded, propagate the expansion to entitlements
		if filter.GetExpand().Has(types.ExpandFeatures) {
			entFilter = entFilter.WithExpand(string(types.ExpandFeatures))
		}

		// Apply the exact same sort order as plans
		if filter.Sort != nil {
			entFilter.Sort = append(entFilter.Sort, filter.Sort...)
		}

		entitlements, err := entitlementService.ListEntitlements(ctx, entFilter)
		if err != nil {
			return nil, err
		}

		for _, e := range entitlements.Items {
			entitlementsByPlanID[e.Entitlement.EntityID] = append(entitlementsByPlanID[e.Entitlement.EntityID], e)
		}
	}

	// Fetch credit grants if requested
	if filter.GetExpand().Has(types.ExpandCreditGrant) {

		for _, planID := range planIDs {
			creditGrants, err := s.CreditGrantRepo.GetByPlan(ctx, planID)
			if err != nil {
				return nil, err
			}

			for _, cg := range creditGrants {
				creditGrantsByPlanID[lo.FromPtr(cg.PlanID)] = append(creditGrantsByPlanID[lo.FromPtr(cg.PlanID)], &dto.CreditGrantResponse{CreditGrant: cg})
			}
		}
	}

	// Fetch price sync status if requested. Not bulk-fetchable (each plan has
	// its own current sequence and stale-subscription count), so this is one
	// query pair per plan — fine for the opt-in, small-N callers (e.g. a
	// single-plan lookup by ID) this expand is meant for.
	// TODO(perf): serial per-plan fetch degrades on a large unfiltered
	// listing (up to QueryFilter's 1000-row cap, i.e. up to 2000 sequential
	// queries). Consider a bulk repository method or a bounded errgroup if
	// this expand starts getting combined with wide plan listings.
	syncStatusByPlanID := make(map[string]*dto.PlanPriceSyncStatusResponse)
	if filter.GetExpand().Has(types.ExpandPriceSyncStatus) {
		for _, planID := range planIDs {
			status, err := s.planPriceSyncStatus(ctx, planID)
			if err != nil {
				return nil, err
			}
			syncStatusByPlanID[planID] = status
		}
	}

	// One query pair per plan, like price_sync_status above.
	versionStatusByPlanID := make(map[string]*dto.PlanVersionStatusResponse)
	if filter.GetExpand().Has(types.ExpandVersionStatus) {
		for _, planID := range planIDs {
			status, err := s.planVersionStatus(ctx, planID)
			if err != nil {
				return nil, err
			}
			versionStatusByPlanID[planID] = status
		}
	}

	// Build response with expanded fields
	for i, plan := range plans {

		// Add prices if available
		if prices, ok := pricesByPlanID[plan.ID]; ok {
			response.Items[i].Prices = prices
		}

		// Add entitlements if available
		if entitlements, ok := entitlementsByPlanID[plan.ID]; ok {
			response.Items[i].Entitlements = entitlements
		}

		// Add credit grants if available
		if creditGrants, ok := creditGrantsByPlanID[plan.ID]; ok {
			response.Items[i].CreditGrants = creditGrants
		}

		// Add price sync status if available
		if syncStatus, ok := syncStatusByPlanID[plan.ID]; ok {
			response.Items[i].PriceSyncStatus = syncStatus
		}

		if versionStatus, ok := versionStatusByPlanID[plan.ID]; ok {
			response.Items[i].VersionStatus = versionStatus
		}
	}

	return response, nil
}

func (s *planService) UpdatePlan(ctx context.Context, id string, req dto.UpdatePlanRequest) (*dto.PlanResponse, error) {
	if id == "" {
		return nil, ierr.NewError("plan ID is required").
			WithHint("Plan ID is required").
			Mark(ierr.ErrValidation)
	}

	// Get the existing plan
	data, err := s.PlanRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	plan := data

	// Update plan fields if provided
	if req.Name != nil {
		plan.Name = *req.Name
	}
	if req.Description != nil {
		plan.Description = *req.Description
	}
	if req.LookupKey != nil {
		plan.LookupKey = *req.LookupKey
	}
	if req.Metadata != nil {
		plan.Metadata = req.Metadata
	}
	if req.DisplayOrder != nil {
		plan.DisplayOrder = req.DisplayOrder
	}

	// Start a transaction for updating plan
	err = s.DB.WithTx(ctx, func(ctx context.Context) error {
		// Update the plan
		if err := s.PlanRepo.Update(ctx, plan); err != nil {
			return err
		}

		return nil
	})

	if err != nil {
		return nil, err
	}

	data, err = s.PlanRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	return &dto.PlanResponse{Plan: data}, nil
}

func (s *planService) DeletePlan(ctx context.Context, id string) error {

	if id == "" {
		return ierr.NewError("plan ID is required").
			WithHint("Plan ID is required").
			Mark(ierr.ErrValidation)
	}

	// check if plan exists
	plan, err := s.PlanRepo.Get(ctx, id)
	if err != nil {
		return err
	}

	subscriptionFilters := types.NewDefaultQueryFilter()
	subscriptionFilters.Status = lo.ToPtr(types.StatusPublished)
	subscriptionFilters.Limit = lo.ToPtr(1)
	subscriptions, err := s.SubRepo.List(ctx, &types.SubscriptionFilter{
		QueryFilter:             subscriptionFilters,
		PlanID:                  id,
		SubscriptionStatusNotIn: []types.SubscriptionStatus{types.SubscriptionStatusCancelled},
	})
	if err != nil {
		return err
	}

	if len(subscriptions) > 0 {
		return ierr.NewError("plan is still associated with subscriptions").
			WithHint("Please remove the active subscriptions before deleting this plan.").
			WithReportableDetails(map[string]interface{}{
				"plan_id": id,
			}).
			Mark(ierr.ErrInvalidOperation)
	}

	err = s.PlanRepo.Delete(ctx, plan)
	if err != nil {
		return err
	}
	return nil
}

// SyncPlanPrices synchronizes a single subscription with plan prices
//
// SyncPlanPrices - Enhanced Line Item Synchronization Logic (v3.0)
//
// This section synchronizes plan prices to subscription line items with comprehensive tracking.
// The process creates, terminates, and skips line items based on plan price states:
//
// 1. Price Eligibility:
//   - Each price must match the subscription's currency and billing period
//   - Ineligible prices are skipped (tracked as line_items_skipped_incompatible)
//
// 2. Price Lineage Tracking:
//   - ParentPriceID always points to the root plan price (P1)
//   - P1 -> P2: P2.ParentPriceID = P1
//   - P2 -> P3: P3.ParentPriceID = P1 (not P2)
//   - This enables proper override detection across price updates
//
// 3. Line Item Operations:
//   - Existing line items with expired prices -> Terminate (tracked as line_items_terminated)
//   - Existing line items with active prices -> Keep as is (tracked as line_items_skipped_already_terminated)
//   - Missing line items for active prices -> Create new (tracked as line_items_created)
//   - Missing line items for expired prices -> Skip (tracked as line_items_skipped_already_terminated)
//
// 4. Override Detection:
//   - Check if any line item traces back to the plan price using ParentPriceID
//   - If override exists, skip creating new line items (tracked as line_items_skipped_overridden)
//   - This handles complex scenarios: P1->P2->P3 where L2 uses P2 but P1 is updated to P4
//
// 5. Error Handling:
//   - Failed line item creation/termination operations are tracked as line_items_failed
//   - All operations are logged with detailed counters for transparency
//
// 6. Comprehensive Tracking:
//   - prices_processed: Total plan prices processed across all subscriptions
//   - line_items_created: New line items created for active prices
//   - line_items_terminated: Existing line items ended for expired prices
//   - line_items_skipped: Skipped operations (already terminated, overridden, incompatible)
//   - line_items_failed: Failed operations for monitoring and debugging
//
// The sync ensures subscriptions accurately reflect the current state of plan prices
// while maintaining proper billing continuity and respecting all price overrides.
// Time complexity: O(n) where n is the number of plan prices.
func (s *planService) SyncPlanPrices(ctx context.Context, planID string) (*dto.SyncPlanPricesResponse, error) {
	syncStartTime := clock.Mono()

	lineItemsFoundForCreation := 0
	lineItemsCreated := 0
	lineItemsTerminated := 0
	defer func() {
		if lineItemsCreated+lineItemsTerminated > 0 {
			publishPriceSyncCompleted(ctx, s.ServiceParams, types.SystemEntityTypePlan, planID)
		}
	}()

	plan, err := s.PlanRepo.Get(ctx, planID)
	if err != nil {
		s.Logger.Error(ctx, "failed to get plan for price synchronization", "plan_id", planID, "error", err)
		return nil, err
	}

	commitmentCount, err := s.CommitmentRepo.Count(types.WithForceWriter(ctx), commitment.NewNoLimitFilter())
	if err != nil {
		return nil, err
	}

	planPriceSyncParams := planpricesync.TerminateExpiredPlanPricesLineItemsParams{
		PlanID: planID,
		Limit:  1000,
	}

	terminationStartTime := clock.Mono()
	terminationIteration := 0
	for {
		terminationIteration++
		numTerminated, err := s.PlanPriceSyncRepo.TerminateExpiredPlanPricesLineItems(ctx, planPriceSyncParams)
		if err != nil {
			s.Logger.Error(ctx, "failed to terminate expired plan price line items", "plan_id", planID, "error", err)
			return nil, err
		}
		lineItemsTerminated += numTerminated
		if numTerminated == 0 || numTerminated < planPriceSyncParams.Limit {
			break
		}
	}
	terminationTotalDuration := time.Since(terminationStartTime)

	creationStartTime := clock.Mono()
	cursorSubID := ""

	creationIteration := 0
	for {
		creationIteration++

		queryParams := planpricesync.ListPlanLineItemsToCreateParams{
			PlanID:     planID,
			Limit:      1000,
			AfterSubID: cursorSubID,
		}

		missingPairs, err := s.PlanPriceSyncRepo.ListPlanLineItemsToCreate(ctx, queryParams)
		if err != nil {
			s.Logger.Error(ctx, "failed to list plan line items to create", "plan_id", planID, "error", err)
			return nil, err
		}

		nextSubID, err := s.PlanPriceSyncRepo.GetLastSubscriptionIDInBatch(ctx, queryParams)
		if err != nil {
			s.Logger.Error(ctx, "failed to get last subscription ID in batch", "plan_id", planID, "error", err)
			return nil, err
		}

		if len(missingPairs) == 0 && nextSubID == nil {
			break
		}

		if len(missingPairs) == 0 {
			cursorSubID = *nextSubID
			continue
		}

		lineItemsFoundForCreation += len(missingPairs)

		priceIDs := lo.Uniq(lo.Map(missingPairs, func(pair planpricesync.PlanLineItemCreationDelta, _ int) string {
			return pair.PriceID
		}))

		subscriptionIDs := lo.Uniq(lo.Map(missingPairs, func(pair planpricesync.PlanLineItemCreationDelta, _ int) string {
			return pair.SubscriptionID
		}))

		priceFilter := types.NewNoLimitPriceFilter().
			WithPriceIDs(priceIDs).
			WithEntityType(types.PRICE_ENTITY_TYPE_PLAN).
			WithAllowExpiredPrices(true)

		prices, err := s.PriceRepo.List(ctx, priceFilter)
		if err != nil {
			s.Logger.Error(ctx, "failed to fetch prices for line item creation", "plan_id", planID, "error", err)
			return nil, err
		}
		priceMap := lo.KeyBy(prices, func(p *domainPrice.Price) string { return p.ID })

		subFilter := types.NewNoLimitSubscriptionFilter()
		subFilter.SubscriptionIDs = subscriptionIDs
		subs, err := s.SubRepo.List(ctx, subFilter)
		if err != nil {
			s.Logger.Error(ctx, "failed to fetch subscriptions for line item creation", "plan_id", planID, "error", err)
			return nil, err
		}
		subMap := lo.KeyBy(subs, func(s *subscription.Subscription) string { return s.ID })

		var lineItemsToCreate []*subscription.SubscriptionLineItem
		for _, pair := range missingPairs {
			price, priceFound := priceMap[pair.PriceID]
			sub, subFound := subMap[pair.SubscriptionID]

			if !priceFound || !subFound {
				return nil, ierr.NewError("price or subscription not found to create plan line item").
					WithHint("Price or subscription not found to create plan line item").
					WithReportableDetails(map[string]interface{}{
						"price_id":        pair.PriceID,
						"subscription_id": pair.SubscriptionID,
					}).
					Mark(ierr.ErrDatabase)
			}

			lineItem := createPlanLineItem(ctx, sub, price, plan)
			// A usage price joining a subscription can break an active commitment's scope rules (meter, bucket size, overage);
			// it is checked and inserted under the commitments lock, and a violating price is logged and skipped.
			// A subscription with a markup also goes through it, so the line bills a marked-up copy.
			if (commitmentCount > 0 || sub.MarkupPercent != nil) && price.Type == types.PRICE_TYPE_USAGE {
				created, err := createPriceSyncLine(ctx, s.ServiceParams, sub, price, lineItem)
				if err != nil {
					return nil, err
				}

				if created {
					lineItemsCreated++
				}
				continue
			}
			lineItemsToCreate = append(lineItemsToCreate, lineItem)
		}

		if len(lineItemsToCreate) > 0 {
			const bulkInsertBatchSize = 2000
			totalCreated := 0
			for i := 0; i < len(lineItemsToCreate); i += bulkInsertBatchSize {
				end := i + bulkInsertBatchSize
				if end > len(lineItemsToCreate) {
					end = len(lineItemsToCreate)
				}
				batch := lineItemsToCreate[i:end]

				err = s.SubscriptionLineItemRepo.CreateBulk(ctx, batch)
				if err != nil {
					s.Logger.Error(ctx, "failed to create plan line items in bulk batch",
						"plan_id", planID,
						"error", err,
						"batch_start", i,
						"batch_end", end,
						"batch_count", len(batch),
						"total_count", len(lineItemsToCreate))
					return nil, err
				}
				totalCreated += len(batch)
			}

			lineItemsCreated += totalCreated
		}

		if nextSubID != nil {
			cursorSubID = *nextSubID
		}
	}
	creationTotalDuration := time.Since(creationStartTime)

	// New line items can carry a meter the usage rollup cannot hold.
	if lineItemsCreated+lineItemsTerminated > 0 {
		NewUsageRollupService(s.ServiceParams).ClearEligibility(ctx, UsageRollupPlan, planID)
	}

	response := &dto.SyncPlanPricesResponse{
		PlanID:  planID,
		Message: "Plan prices synchronized to subscription line items successfully",
		Summary: dto.SyncPlanPricesSummary{
			LineItemsFoundForCreation: lineItemsFoundForCreation,
			LineItemsCreated:          lineItemsCreated,
			LineItemsTerminated:       lineItemsTerminated,
		},
	}
	totalSyncDuration := time.Since(syncStartTime)
	s.Logger.Info(ctx, "completed plan price synchronization",
		"plan_id", planID,
		"line_items_found_for_creation", lineItemsFoundForCreation,
		"line_items_created", lineItemsCreated,
		"line_items_terminated", lineItemsTerminated,
		"total_duration_ms", totalSyncDuration.Milliseconds(),
		"termination_duration_ms", terminationTotalDuration.Milliseconds(),
		"creation_duration_ms", creationTotalDuration.Milliseconds())
	return response, nil
}

// SyncPlanPricesV2 is the sequence-driven plan-price sync.
//
// Compared to V1 (SyncPlanPrices):
//   - Discovery is narrowed to prices whose `sequence` is greater than each
//     candidate sub's `synced_price_sequence`. Plans with many historical
//     prices but few recent changes scan a tiny fraction of what V1 would.
//   - Each iteration does discover → create → terminate → stamp. Stamping
//     last preserves the invariant that "stamped = fully caught up"; running
//     terminate after create (within the same page) closes the race where a
//     price ends mid-loop and a just-created line item would otherwise leak
//     as live. Stamping is the implicit cursor: stamped subs fall out of
//     the next discovery via `synced_price_sequence < TargetSeq`.
//
// No transactions: every step (create, terminate, stamp) is idempotent, so a
// mid-run failure resumes correctly on the next invocation. Subs that aren't
// stamped get re-discovered; already-created line items are skipped via the
// NOT EXISTS guard in the discovery query; already-terminated line items are
// skipped by the `end_date IS NULL` guard; stamping is forward-only via
// GREATEST.
//
// The line-item construction logic (display name, quantity, metadata, etc.)
// is reused from `createPlanLineItem` to avoid behavior drift.
func (s *planService) SyncPlanPricesV2(ctx context.Context, planID string) (*dto.SyncPlanPricesResponse, error) {
	syncStartTime := clock.Mono()

	plan, err := s.PlanRepo.Get(ctx, planID)
	if err != nil {
		s.Logger.Error(ctx, "failed to get plan for v2 price synchronization", "plan_id", planID, "error", err)
		return nil, err
	}

	// Capture the target sequence once. Subs are stamped to this value as
	// each page completes. Writes that happen mid-sync get picked up by the
	// next run (their sequence will exceed this captured target).
	targetSeq, err := s.PlanPriceSyncRepo.CurrentPlanSequence(ctx, planID)
	if err != nil {
		return nil, err
	}

	if targetSeq == 0 {
		s.Logger.Info(ctx, "no plan prices to sync (v2)", "plan_id", planID)
		return &dto.SyncPlanPricesResponse{
			PlanID:  planID,
			Message: "No plan prices to sync",
		}, nil
	}

	commitmentCount, err := s.CommitmentRepo.Count(types.WithForceWriter(ctx), commitment.NewNoLimitFilter())
	if err != nil {
		return nil, err
	}

	// Page through stale subs, doing discover → create → terminate → stamp.
	lineItemsFoundForCreation := 0
	lineItemsCreated := 0
	lineItemsTerminated := 0
	defer func() {
		if lineItemsCreated+lineItemsTerminated > 0 {
			publishPriceSyncCompleted(ctx, s.ServiceParams, types.SystemEntityTypePlan, planID)
		}
	}()
	subsStamped := 0
	pageIteration := 0

	var creationTotalDuration time.Duration
	var terminationTotalDuration time.Duration
	var stampTotalDuration time.Duration

	for {
		pageIteration++
		pageStart := clock.Mono()
		missingPairs, subIDsInPage, listErr := s.PlanPriceSyncRepo.ListPlanLineItemsToCreateV2(ctx, planpricesync.ListPlanLineItemsToCreateV2Params{
			PlanID:    planID,
			TargetSeq: targetSeq,
			Limit:     4000,
		})
		if listErr != nil {
			return nil, listErr
		}
		if len(subIDsInPage) == 0 {
			break
		}
		findDuration := time.Since(pageStart)
		var pageCreationDuration time.Duration

		lineItemsFoundForCreation += len(missingPairs)

		// 1. Build & insert any missing line items for this page.
		if len(missingPairs) > 0 {
			creationStart := clock.Mono()
			priceIDs := lo.Uniq(lo.Map(missingPairs, func(pair planpricesync.PlanLineItemCreationDelta, _ int) string { return pair.PriceID }))
			subscriptionIDs := lo.Uniq(lo.Map(missingPairs, func(pair planpricesync.PlanLineItemCreationDelta, _ int) string { return pair.SubscriptionID }))

			priceFilter := types.NewNoLimitPriceFilter().
				WithPriceIDs(priceIDs).
				WithEntityType(types.PRICE_ENTITY_TYPE_PLAN).
				WithAllowExpiredPrices(true)
			prices, perr := s.PriceRepo.List(ctx, priceFilter)
			if perr != nil {
				return nil, perr
			}
			priceMap := lo.KeyBy(prices, func(p *domainPrice.Price) string { return p.ID })

			subFilter := types.NewNoLimitSubscriptionFilter()
			subFilter.SubscriptionIDs = subscriptionIDs
			// Must mirror the discovery query in ListPlanLineItemsToCreateV2 —
			// SubRepo.List defaults to subscription_status=active when unset,
			// which would silently drop trialing/draft/incomplete subs and
			// surface as "price or subscription not found for v2 sync".
			subFilter.SubscriptionStatus = []types.SubscriptionStatus{
				types.SubscriptionStatusActive,
				types.SubscriptionStatusTrialing,
				types.SubscriptionStatusDraft,
				types.SubscriptionStatusIncomplete,
			}
			subs, serr := s.SubRepo.List(ctx, subFilter)
			if serr != nil {
				return nil, serr
			}
			subMap := lo.KeyBy(subs, func(sub *subscription.Subscription) string { return sub.ID })

			lineItems := make([]*subscription.SubscriptionLineItem, 0, len(missingPairs))
			for _, pair := range missingPairs {
				price, okPrice := priceMap[pair.PriceID]
				sub, okSub := subMap[pair.SubscriptionID]
				if !okPrice || !okSub {
					return nil, ierr.NewError("price or subscription not found for v2 sync").
						WithHint("Price or subscription not found").
						WithReportableDetails(map[string]interface{}{
							"price_id":        pair.PriceID,
							"subscription_id": pair.SubscriptionID,
						}).
						Mark(ierr.ErrDatabase)
				}
				lineItem := createPlanLineItem(ctx, sub, price, plan)
				// A usage price joining a subscription can break an active commitment's scope rules (meter, bucket size, overage);
				// it is checked and inserted under the commitments lock, and a violating price is logged and skipped.
				// A subscription with a markup also goes through it, so the line bills a marked-up copy.
				if (commitmentCount > 0 || sub.MarkupPercent != nil) && price.Type == types.PRICE_TYPE_USAGE {
					created, err := createPriceSyncLine(ctx, s.ServiceParams, sub, price, lineItem)
					if err != nil {
						return nil, err
					}

					if created {
						lineItemsCreated++
					}
					continue
				}
				lineItems = append(lineItems, lineItem)
			}

			// Page size is 4000 subs but each sub can match multiple prices,
			// so total line items per page can exceed a sensible single-
			// statement insert size. Chunk the bulk insert.
			const bulkInsertBatchSize = 1500
			for i := 0; i < len(lineItems); i += bulkInsertBatchSize {
				end := min(i+bulkInsertBatchSize, len(lineItems))
				batch := lineItems[i:end]
				if cerr := s.SubscriptionLineItemRepo.CreateBulk(ctx, batch); cerr != nil {
					s.Logger.Error(ctx, "failed to create plan line items in bulk batch (v2)",
						"plan_id", planID,
						"page", pageIteration,
						"batch_start", i,
						"batch_end", end,
						"batch_count", len(batch),
						"total_count", len(lineItems),
						"error", cerr)
					return nil, cerr
				}
			}
			lineItemsCreated += len(lineItems)
			pageCreationDuration = time.Since(creationStart)
			creationTotalDuration += pageCreationDuration
		}

		// 2. End line items whose price ended after each sub's synced_price_sequence;
		//    reads that value, so it must run before stamping.
		terminationStart := clock.Mono()
		terminated, terr := s.PlanPriceSyncRepo.TerminatePlanPricesLineItemsV2(ctx, planpricesync.TerminatePlanPricesLineItemsV2Params{
			PlanID: planID,
			SubIDs: subIDsInPage,
		})
		if terr != nil {
			s.Logger.Error(ctx, "failed to terminate plan line items (v2)", "plan_id", planID, "page", pageIteration, "error", terr)
			return nil, terr
		}
		lineItemsTerminated += terminated
		pageTerminationDuration := time.Since(terminationStart)
		terminationTotalDuration += pageTerminationDuration

		// 3. Stamp this page's subs as caught up. This is the progress
		//    marker — if we crash before reaching here, the same subs
		//    re-appear in the next run's discovery.
		stampStart := clock.Mono()
		stamped, serr := s.PlanPriceSyncRepo.StampSubsAsSynced(ctx, planpricesync.StampSubsAsSyncedParams{
			TargetSeq: targetSeq,
			SubIDs:    subIDsInPage,
		})
		if serr != nil {
			return nil, serr
		}
		subsStamped += stamped
		pageStampDuration := time.Since(stampStart)
		stampTotalDuration += pageStampDuration

		s.Logger.Info(ctx, "plan_price_sync.page_completed",
			"plan_id", planID,
			"page", pageIteration,
			"subs", len(subIDsInPage),
			"line_items_found", len(missingPairs),
			"line_items_terminated", terminated,
			"find_ms", findDuration.Milliseconds(),
			"create_ms", pageCreationDuration.Milliseconds(),
			"terminate_ms", pageTerminationDuration.Milliseconds(),
			"stamp_ms", pageStampDuration.Milliseconds(),
			"page_ms", time.Since(pageStart).Milliseconds())
	}

	// New line items can carry a meter the usage rollup cannot hold.
	if lineItemsCreated+lineItemsTerminated > 0 {
		NewUsageRollupService(s.ServiceParams).ClearEligibility(ctx, UsageRollupPlan, planID)
	}

	totalSyncDuration := time.Since(syncStartTime)
	s.Logger.Info(ctx, "completed plan price synchronization (v2)",
		"plan_id", planID,
		"target_sequence", targetSeq,
		"page_iterations", pageIteration,
		"line_items_found_for_creation", lineItemsFoundForCreation,
		"line_items_created", lineItemsCreated,
		"line_items_terminated", lineItemsTerminated,
		"subs_stamped", subsStamped,
		"total_duration_ms", totalSyncDuration.Milliseconds(),
		"creation_duration_ms", creationTotalDuration.Milliseconds(),
		"termination_duration_ms", terminationTotalDuration.Milliseconds(),
		"stamp_duration_ms", stampTotalDuration.Milliseconds())

	return &dto.SyncPlanPricesResponse{
		PlanID:  planID,
		Message: "Plan prices synchronized to subscription line items successfully (v2)",
		Summary: dto.SyncPlanPricesSummary{
			LineItemsFoundForCreation: lineItemsFoundForCreation,
			LineItemsCreated:          lineItemsCreated,
			LineItemsTerminated:       lineItemsTerminated,
		},
	}, nil
}

// planPriceSyncStatus reports how many of the plan's eligible subscriptions
// are still behind the plan's current price sequence. Attached to
// PlanResponse.PriceSyncStatus so the frontend can disable the sync trigger
// once every subscription is caught up (count 0), instead of inferring
// "nothing to do" from workflow run state alone.
func (s *planService) planPriceSyncStatus(ctx context.Context, planID string) (*dto.PlanPriceSyncStatusResponse, error) {
	targetSeq, err := s.PlanPriceSyncRepo.CurrentPlanSequence(ctx, planID)
	if err != nil {
		return nil, err
	}

	if targetSeq == 0 {
		return &dto.PlanPriceSyncStatusResponse{
			Synced: true,
		}, nil
	}

	unsyncedCount, err := s.PlanPriceSyncRepo.CountUnsyncedSubscriptions(ctx, planID, targetSeq)
	if err != nil {
		return nil, err
	}

	return &dto.PlanPriceSyncStatusResponse{
		CurrentSequence:           targetSeq,
		UnsyncedSubscriptionCount: unsyncedCount,
		Synced:                    unsyncedCount == 0,
	}, nil
}

func createPlanLineItem(
	ctx context.Context,
	sub *subscription.Subscription,
	price *domainPrice.Price,
	plan *plan.Plan,
) *subscription.SubscriptionLineItem {
	metadata := make(map[string]string)
	for k, v := range price.Metadata {
		metadata[k] = v
	}
	metadata["added_by"] = "plan_sync_api"
	metadata["sync_version"] = "4.0"

	req := dto.CreateSubscriptionLineItemRequest{
		PriceID:     price.ID,
		Quantity:    decimal.Zero,
		Metadata:    metadata,
		DisplayName: price.DisplayName,
		StartDate:   price.StartDate,
		EndDate:     price.EndDate,
	}

	lineItemParams := dto.LineItemParams{
		Subscription: &dto.SubscriptionResponse{Subscription: sub},
		Price:        &dto.PriceResponse{Price: price},
		Plan:         &dto.PlanResponse{Plan: plan},
		EntityType:   types.SubscriptionLineItemEntityTypePlan,
	}

	return req.ToSubscriptionLineItem(ctx, lineItemParams)
}

func (s *planService) ClonePlan(ctx context.Context, id string, req dto.ClonePlanRequest) (*dto.PlanResponse, error) {
	if id == "" {
		return nil, ierr.NewError("plan ID is required").
			WithHint("Please provide a valid plan ID").
			Mark(ierr.ErrValidation)
	}

	if err := req.Validate(); err != nil {
		return nil, err
	}

	sourcePlan, err := s.PlanRepo.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	// GetByLookupKey only matches published plans, so a successful lookup means the
	// key is already taken — covers both "same as source" and "taken by another plan".
	existing, err := s.PlanRepo.GetByLookupKey(ctx, req.LookupKey)
	if err != nil && !ierr.IsNotFound(err) {
		return nil, err
	}
	if existing != nil {
		return nil, ierr.NewError("a published plan with this lookup_key already exists").
			WithHint("Please choose a different lookup_key for the cloned plan").
			WithReportableDetails(map[string]interface{}{
				"lookup_key": req.LookupKey,
			}).
			Mark(ierr.ErrAlreadyExists)
	}

	// Active prices: published + not expired
	sourcePrices, err := s.PriceRepo.List(ctx, types.NewNoLimitPriceFilter().
		WithEntityIDs([]string{id}).
		WithEntityType(types.PRICE_ENTITY_TYPE_PLAN).
		WithStatus(types.StatusPublished))
	if err != nil {
		s.Logger.Error(ctx, "failed to fetch prices for plan clone", "plan_id", id, "error", err)
		return nil, err
	}

	// Published entitlements — WithPlanIDs sets EntityType=PLAN + EntityIDs in one call
	sourceEntitlements, err := s.EntitlementRepo.List(ctx, types.NewNoLimitEntitlementFilter().
		WithPlanIDs([]string{id}).
		WithStatus(types.StatusPublished))
	if err != nil {
		s.Logger.Error(ctx, "failed to fetch entitlements for plan clone", "plan_id", id, "error", err)
		return nil, err
	}

	// Published credit grants — filter at query level, no post-loop status check needed
	sourceGrants, err := s.CreditGrantRepo.List(ctx, types.NewNoLimitCreditGrantFilter().
		WithPlanIDs([]string{id}).
		WithStatus(types.StatusPublished).
		WithScope(types.CreditGrantScopePlan))
	if err != nil {
		s.Logger.Error(ctx, "failed to fetch credit grants for plan clone", "plan_id", id, "error", err)
		return nil, err
	}

	// Resolve fields: request overrides take precedence over source values
	description := sourcePlan.Description
	if req.Description != nil {
		description = *req.Description
	}
	// Merge metadata: source plan first, then req overlay (req overwrites/adds), then source_plan_id
	merged := make(types.Metadata, len(sourcePlan.Metadata)+len(req.Metadata)+1)
	for k, v := range sourcePlan.Metadata {
		merged[k] = v
	}
	for k, v := range req.Metadata {
		merged[k] = v
	}
	merged["source_plan_id"] = id
	metadata := merged

	displayOrder := sourcePlan.DisplayOrder
	if req.DisplayOrder != nil {
		displayOrder = req.DisplayOrder
	}

	newPlan := &plan.Plan{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PLAN),
		Name:          req.Name,
		LookupKey:     req.LookupKey,
		Description:   description,
		EnvironmentID: sourcePlan.EnvironmentID,
		Metadata:      metadata,
		DisplayOrder:  displayOrder,
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}

	emptyLookupKey := ""
	entityTypePlan := types.PRICE_ENTITY_TYPE_PLAN
	entEntityTypePlan := types.ENTITLEMENT_ENTITY_TYPE_PLAN
	scopePlan := types.CreditGrantScopePlan

	newPrices := make([]*domainPrice.Price, 0, len(sourcePrices))
	for _, p := range sourcePrices {
		newPrices = append(newPrices, p.CopyWith(ctx, &domainPrice.PriceCloneOverrides{
			ID:         lo.ToPtr(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE)),
			EntityType: &entityTypePlan,
			EntityID:   &newPlan.ID,
			LookupKey:  lo.ToPtr(emptyLookupKey),
		}))
	}

	newEntitlements := make([]*domainEntitlement.Entitlement, 0, len(sourceEntitlements))
	for _, e := range sourceEntitlements {
		newEntitlements = append(newEntitlements, e.CopyWith(ctx, &domainEntitlement.EntitlementCloneOverrides{
			ID:         lo.ToPtr(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ENTITLEMENT)),
			EntityType: &entEntityTypePlan,
			EntityID:   &newPlan.ID,
		}))
	}

	newGrants := make([]*domainCreditGrant.CreditGrant, 0, len(sourceGrants))
	newPlanID := newPlan.ID
	for _, cg := range sourceGrants {
		newGrants = append(newGrants, cg.CopyWith(ctx, &domainCreditGrant.CreditGrantCloneOverrides{
			ID:     lo.ToPtr(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CREDIT_GRANT)),
			Scope:  &scopePlan,
			PlanID: &newPlanID,
		}))
	}

	// Batch size for bulk creates (prices, entitlements, credit grants)
	const createBatchSize = 100

	// Inside tx: plan create then batched bulk creates
	var entitlementsCreated []*domainEntitlement.Entitlement
	var grantsCreated []*domainCreditGrant.CreditGrant
	err = s.DB.WithTx(ctx, func(txCtx context.Context) error {
		if err := s.PlanRepo.Create(txCtx, newPlan); err != nil {
			return err
		}
		for _, batch := range lo.Chunk(newPrices, createBatchSize) {
			if err := s.PriceRepo.CreateBulk(txCtx, batch); err != nil {
				return err
			}
		}
		for _, batch := range lo.Chunk(newEntitlements, createBatchSize) {
			created, err := s.EntitlementRepo.CreateBulk(txCtx, batch)
			if err != nil {
				return err
			}
			entitlementsCreated = append(entitlementsCreated, created...)
		}
		for _, batch := range lo.Chunk(newGrants, createBatchSize) {
			created, err := s.CreditGrantRepo.CreateBulk(txCtx, batch)
			if err != nil {
				return err
			}
			grantsCreated = append(grantsCreated, created...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	s.Logger.Info(ctx, "plan cloned successfully",
		"source_plan_id", id,
		"new_plan_id", newPlan.ID,
		"prices_cloned", len(newPrices),
		"entitlements_cloned", len(entitlementsCreated),
		"grants_cloned", len(grantsCreated),
	)

	priceResponses := make([]*dto.PriceResponse, len(newPrices))
	for i, p := range newPrices {
		priceResponses[i] = &dto.PriceResponse{Price: p}
	}
	entitlementResponses := make([]*dto.EntitlementResponse, len(entitlementsCreated))
	for i, e := range entitlementsCreated {
		entitlementResponses[i] = &dto.EntitlementResponse{Entitlement: e}
	}
	grantResponses := make([]*dto.CreditGrantResponse, len(grantsCreated))
	for i, cg := range grantsCreated {
		grantResponses[i] = &dto.CreditGrantResponse{CreditGrant: cg}
	}

	return &dto.PlanResponse{
		Plan:         newPlan,
		Prices:       priceResponses,
		Entitlements: entitlementResponses,
		CreditGrants: grantResponses,
	}, nil
}

// ApplyPlanVersion is the publish run of the plan's latest version. It is SyncPlanPricesV2 with these
// changes, so the sync stays as it is:
//   - the subscriptions are the ones the version targets: on an earlier version, or on this version
//     below its price_sequence;
//   - the version's price_sequence is the target, so a price written while the run is going waits
//     for the next version;
//   - a New contracts version only stamps its targets, it adds and ends no line items;
//   - stamping also sets plan_version.
//
// Each page is handled as discover → create → terminate → stamp. No transactions: every step is
// idempotent, so a failed run resumes on the next one.
func (s *planService) ApplyPlanVersion(ctx context.Context, planID string) (*dto.SyncPlanPricesResponse, error) {
	plan, err := s.PlanRepo.Get(ctx, planID)
	if err != nil {
		s.Logger.Error(ctx, "failed to get plan for plan version publish", "plan_id", planID, "error", err)
		return nil, err
	}

	latestFilter := types.NewPlanVersionFilter()
	latestFilter.PlanIDs = []string{planID}
	latestFilter.Sort = lo.ToPtr("version")
	latestFilter.Order = lo.ToPtr("desc")
	latestFilter.Limit = lo.ToPtr(1)
	latestVersions, err := s.PlanVersionRepo.List(ctx, latestFilter)
	if err != nil {
		return nil, err
	}
	if len(latestVersions) == 0 {
		s.Logger.Info(ctx, "no plan version to publish", "plan_id", planID)
		return &dto.SyncPlanPricesResponse{
			PlanID:  planID,
			Message: "No plan version to publish",
		}, nil
	}
	version := latestVersions[0]

	// A failed run still reports the line items its earlier pages changed.
	var summary dto.SyncPlanPricesSummary
	defer func() {
		if summary.LineItemsCreated+summary.LineItemsTerminated > 0 {
			publishPriceSyncCompleted(ctx, s.ServiceParams, types.SystemEntityTypePlan, planID)
		}
	}()
	summary, err = s.publishPlanVersionPages(ctx, plan, version)
	if err != nil {
		return nil, err
	}

	// New line items can carry a meter the usage rollup cannot hold.
	if summary.LineItemsCreated+summary.LineItemsTerminated > 0 {
		NewUsageRollupService(s.ServiceParams).ClearEligibility(ctx, UsageRollupPlan, planID)
	}

	return &dto.SyncPlanPricesResponse{
		PlanID:  planID,
		Message: "Plan version published to subscriptions successfully",
		Summary: summary,
	}, nil
}

// createPublishedLineItems creates a plan line item for each missing pair of a plan version publish
// page and returns how many it created. The same steps as the creation in SyncPlanPricesV2.
func (s *planService) createPublishedLineItems(
	ctx context.Context,
	plan *plan.Plan,
	missingPairs []planpricesync.PlanLineItemCreationDelta,
	commitmentCount int,
) (int, error) {
	if len(missingPairs) == 0 {
		return 0, nil
	}

	priceIDs := lo.Uniq(lo.Map(missingPairs, func(pair planpricesync.PlanLineItemCreationDelta, _ int) string { return pair.PriceID }))
	subscriptionIDs := lo.Uniq(lo.Map(missingPairs, func(pair planpricesync.PlanLineItemCreationDelta, _ int) string { return pair.SubscriptionID }))

	priceFilter := types.NewNoLimitPriceFilter().
		WithPriceIDs(priceIDs).
		WithEntityType(types.PRICE_ENTITY_TYPE_PLAN).
		WithAllowExpiredPrices(true)
	prices, err := s.PriceRepo.List(ctx, priceFilter)
	if err != nil {
		return 0, err
	}
	priceMap := lo.KeyBy(prices, func(p *domainPrice.Price) string { return p.ID })

	subFilter := types.NewNoLimitSubscriptionFilter()
	subFilter.SubscriptionIDs = subscriptionIDs
	// Must mirror the discovery query in ListPlanVersionLineItemsToCreate —
	// SubRepo.List defaults to subscription_status=active when unset,
	// which would silently drop trialing/draft/incomplete subs and
	// surface as "price or subscription not found for plan version".
	subFilter.SubscriptionStatus = []types.SubscriptionStatus{
		types.SubscriptionStatusActive,
		types.SubscriptionStatusTrialing,
		types.SubscriptionStatusDraft,
		types.SubscriptionStatusIncomplete,
	}
	subs, err := s.SubRepo.List(ctx, subFilter)
	if err != nil {
		return 0, err
	}
	subMap := lo.KeyBy(subs, func(sub *subscription.Subscription) string { return sub.ID })

	created := 0
	lineItems := make([]*subscription.SubscriptionLineItem, 0, len(missingPairs))
	for _, pair := range missingPairs {
		price, okPrice := priceMap[pair.PriceID]
		sub, okSub := subMap[pair.SubscriptionID]
		if !okPrice || !okSub {
			return 0, ierr.NewError("price or subscription not found for plan version").
				WithHint("Price or subscription not found").
				WithReportableDetails(map[string]interface{}{
					"price_id":        pair.PriceID,
					"subscription_id": pair.SubscriptionID,
				}).
				Mark(ierr.ErrDatabase)
		}
		lineItem := createPlanLineItem(ctx, sub, price, plan)
		// A usage price joining a subscription can break an active commitment's scope rules (meter, bucket size, overage);
		// it is checked and inserted under the commitments lock, and a violating price is logged and skipped.
		// A subscription with a markup also goes through it, so the line bills a marked-up copy.
		if (commitmentCount > 0 || sub.MarkupPercent != nil) && price.Type == types.PRICE_TYPE_USAGE {
			lineCreated, err := createPriceSyncLine(ctx, s.ServiceParams, sub, price, lineItem)
			if err != nil {
				return 0, err
			}

			if lineCreated {
				created++
			}
			continue
		}
		lineItems = append(lineItems, lineItem)
	}

	// Page size is 4000 subs but each sub can match multiple prices,
	// so total line items per page can exceed a sensible single-
	// statement insert size. Chunk the bulk insert.
	const bulkInsertBatchSize = 1500
	for i := 0; i < len(lineItems); i += bulkInsertBatchSize {
		end := min(i+bulkInsertBatchSize, len(lineItems))
		if err := s.SubscriptionLineItemRepo.CreateBulk(ctx, lineItems[i:end]); err != nil {
			return 0, err
		}
	}

	return created + len(lineItems), nil
}

// publishPlanVersionPages pages through the subscriptions version targets until none is left. For
// an Everyone version it adds and ends each page's line items before stamping. On an error it
// returns what the earlier pages changed.
func (s *planService) publishPlanVersionPages(
	ctx context.Context,
	plan *plan.Plan,
	version *planversion.PlanVersion,
) (dto.SyncPlanPricesSummary, error) {
	runStart := clock.Mono()
	var summary dto.SyncPlanPricesSummary

	commitmentCount, err := s.CommitmentRepo.Count(types.WithForceWriter(ctx), commitment.NewNoLimitFilter())
	if err != nil {
		return summary, err
	}

	subsStamped := 0
	pageIteration := 0
	for {
		pageIteration++
		pageStart := clock.Mono()
		missingPairs, subIDsInPage, err := s.PlanPriceSyncRepo.ListPlanVersionLineItemsToCreate(ctx, planpricesync.ListPlanVersionLineItemsToCreateParams{
			Version: version,
			Limit:   4000,
		})
		if err != nil {
			return summary, err
		}
		if len(subIDsInPage) == 0 {
			break
		}
		created := 0
		terminated := 0
		if version.Audience == types.PlanVersionAudienceEveryone {
			summary.LineItemsFoundForCreation += len(missingPairs)

			// 1. Build & insert any missing line items for this page.
			created, err = s.createPublishedLineItems(ctx, plan, missingPairs, commitmentCount)
			if err != nil {
				s.Logger.Error(ctx, "failed to create plan line items for plan version",
					"plan_id", plan.ID, "version", version.Version, "page", pageIteration, "error", err)
				return summary, err
			}
			summary.LineItemsCreated += created

			// 2. End line items whose price ended after each sub's synced_price_sequence;
			//    reads that value, so it must run before stamping.
			terminated, err = s.PlanPriceSyncRepo.TerminatePlanVersionLineItems(ctx, planpricesync.TerminatePlanVersionLineItemsParams{
				Version: version,
				SubIDs:  subIDsInPage,
			})
			if err != nil {
				s.Logger.Error(ctx, "failed to terminate plan line items for plan version",
					"plan_id", plan.ID, "version", version.Version, "page", pageIteration, "error", err)
				return summary, err
			}
			summary.LineItemsTerminated += terminated
		}

		// 3. Stamp this page's subs with the version. This is the progress
		//    marker — if we crash before reaching here, the same subs
		//    re-appear in the next run's discovery.
		stamped, err := s.PlanPriceSyncRepo.StampSubsAsPublished(ctx, planpricesync.StampSubsAsPublishedParams{
			Version: version,
			SubIDs:  subIDsInPage,
		})
		if err != nil {
			return summary, err
		}
		subsStamped += stamped

		s.Logger.Info(ctx, "plan_version_publish.page_completed",
			"plan_id", plan.ID,
			"version", version.Version,
			"page", pageIteration,
			"subs", len(subIDsInPage),
			"line_items_found", len(missingPairs),
			"line_items_created", created,
			"line_items_terminated", terminated,
			"page_ms", time.Since(pageStart).Milliseconds())
	}

	s.Logger.Info(ctx, "completed plan version publish",
		"plan_id", plan.ID,
		"version", version.Version,
		"audience", version.Audience,
		"page_iterations", pageIteration,
		"line_items_found_for_creation", summary.LineItemsFoundForCreation,
		"line_items_created", summary.LineItemsCreated,
		"line_items_terminated", summary.LineItemsTerminated,
		"subs_stamped", subsStamped,
		"total_duration_ms", time.Since(runStart).Milliseconds())

	return summary, nil
}
