package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/utils"

	"github.com/flexprice/flexprice/internal/activity"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/addonassociation"
	"github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/entitlement"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	domainMeter "github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/interfaces"

	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/proration"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/integration"
	paddleint "github.com/flexprice/flexprice/internal/integration/paddle"
	"github.com/flexprice/flexprice/internal/integration/payments"
	"github.com/flexprice/flexprice/internal/temporal/models"
	invoiceTemporalModels "github.com/flexprice/flexprice/internal/temporal/models/invoice"
	subscriptionModels "github.com/flexprice/flexprice/internal/temporal/models/subscription"
	temporalservice "github.com/flexprice/flexprice/internal/temporal/service"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/types"
	webhookDto "github.com/flexprice/flexprice/internal/webhook/dto"
)

type SubscriptionService = interfaces.SubscriptionService
type subscriptionService struct {
	ServiceParams
}

func NewSubscriptionService(params ServiceParams) SubscriptionService {
	return &subscriptionService{
		ServiceParams: params,
	}
}

// listSubscriptionLineItemsForUsageWindow returns line items for usage metering aligned with the
// requested window: all published items for lifetime usage; otherwise items active as of usageStartTime
// (not subscription.CurrentPeriodStart, which may have advanced past historical queries).
func (s *subscriptionService) listSubscriptionLineItemsForUsageWindow(ctx context.Context, subscriptionID string, usageStartTime time.Time, lifetime bool) ([]*subscription.SubscriptionLineItem, error) {
	filter := types.NewNoLimitSubscriptionLineItemFilter()
	filter.SubscriptionIDs = []string{subscriptionID}
	if lifetime {
		filter.ActiveFilter = false
		// applyActiveLineItemFilter normally restricts to published; keep the same when skipping date scope.
		filter.QueryFilter.Status = lo.ToPtr(types.StatusPublished)
	} else {
		filter.ActiveFilter = true
		filter.CurrentPeriodStart = &usageStartTime
	}
	return s.SubscriptionLineItemRepo.List(ctx, filter)
}

// subscriptionCoreResult is the output of createSubscription for CreateSubscription post-commit work.
type subscriptionCoreResult struct {
	Sub         *subscription.Subscription
	Invoice     *dto.InvoiceResponse
	Phases      []*subscription.SubscriptionPhase
	Plan        *plan.Plan
	ValidPrices []*dto.PriceResponse
	Customer    *customer.Customer
	Commitments []*dto.CommitmentResponse
	// ActivatedOnCreate is set when a gated subscription was activated because nothing was owed.
	ActivatedOnCreate bool
}

// validateBillingAnchor rejects an anchor before the start's local date or after start + 1 period.
// e.g. monthly from Jan 10 09:00: Jan 20 and Feb 10 09:00 are allowed; Feb 10 17:00 and Dec 20 are rejected.
func validateBillingAnchor(sub *subscription.Subscription) error {
	// The first full period on a schedule anchored at the start is [start, start + 1 period).
	grid, err := types.NewBillingPeriodGrid(sub.StartDate, sub.BillingPeriod, sub.BillingPeriodCount, sub.Timezone)
	if err != nil {
		return err
	}
	firstPeriod := types.FullBillingPeriod(sub.StartDate, grid)

	anchorDay := types.FloorToStartOfDay(sub.BillingAnchor, sub.Timezone)
	if anchorDay.Before(types.FloorToStartOfDay(firstPeriod.Start, sub.Timezone)) || sub.BillingAnchor.After(firstPeriod.End) {
		return ierr.NewError("billing_anchor must be within one billing period of the start date").
			WithHint("Set billing_anchor between the start date and one billing period after it, or backdate the start date instead").
			WithReportableDetails(map[string]any{
				"billing_anchor":        sub.BillingAnchor,
				"start_date":            sub.StartDate,
				"latest_billing_anchor": firstPeriod.End,
			}).
			Mark(ierr.ErrValidation)
	}

	return nil
}

// createSubscription creates the subscription through invoice generation. Caller must be in a transaction.
func (s *subscriptionService) createSubscription(ctx context.Context, req dto.CreateSubscriptionRequest) (*subscriptionCoreResult, error) {
	if req.BillingCycle == "" {
		req.BillingCycle = types.BillingCycleAnniversary
	}

	if req.Checkout != nil && req.CollectionMethod == nil {
		method := types.CollectionMethodSendInvoice
		if cfg := req.Checkout.PaymentProviderConfig; cfg != nil && cfg.CollectionMethod != "" {
			method = cfg.CollectionMethod
		}
		req.CollectionMethod = lo.ToPtr(method)
	}
	req.ApplyDefaults()
	if err := req.Validate(); err != nil {
		return nil, err
	}

	commitmentSvc := newCommitmentService(s.ServiceParams)

	// Get and validate customer
	var customer *customer.Customer
	var err error
	if req.CustomerID != "" {
		customer, err = s.CustomerRepo.Get(ctx, req.CustomerID)
	} else {
		customer, err = s.CustomerRepo.GetByLookupKey(ctx, req.ExternalCustomerID)
		if err == nil {
			req.CustomerID = customer.ID
		}
	}
	if err != nil {
		return nil, err
	}
	if customer.Status != types.StatusPublished {
		return nil, ierr.NewError("customer is not active").
			WithHint("The customer must be active to create a subscription").
			WithReportableDetails(map[string]interface{}{"customer_id": req.CustomerID, "status": customer.Status}).
			Mark(ierr.ErrValidation)
	}

	// Get and validate plan
	plan, err := s.PlanRepo.Get(ctx, req.PlanID)
	if err != nil {
		return nil, err
	}
	if plan.Status != types.StatusPublished {
		return nil, ierr.NewError("plan is not active").
			WithHint("The plan must be active to create a subscription").
			WithReportableDetails(map[string]interface{}{"plan_id": req.PlanID, "status": plan.Status}).
			Mark(ierr.ErrValidation)
	}
	sub := req.ToSubscription(ctx)
	settingsSvc := NewSettingsService(s.ServiceParams).(*settingsService)
	ccCfg, err := GetSetting[types.CustomCurrencyConfig](settingsSvc, ctx, types.SettingKeyCustomCurrencyConfig)
	if err != nil {
		return nil, err
	}
	if err := ccCfg.EnforceCurrency(sub.Currency); err != nil {
		return nil, err
	}

	// Always inherit timezone from the customer record.
	// The timezone field in the API request is intentionally ignored.
	sub.Timezone = customer.Timezone
	if sub.Timezone == "" {
		sub.Timezone = types.DefaultTimezone
	}
	if err := s.overRideSubscriptionBasedOnIntegration(ctx, sub, &req); err != nil {
		return nil, err
	}

	// Read the plan sequence before the prices: a change landing in between gets a higher
	// sequence, so synced_price_sequence never claims a change its line items missed.
	currentPlanSeq, err := s.PlanPriceSyncRepo.CurrentPlanSequence(ctx, plan.ID)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to read current plan price sequence").
			WithReportableDetails(map[string]any{"plan_id": plan.ID}).
			Mark(ierr.ErrDatabase)
	}

	// Validate and filter prices
	validPrices, err := s.ValidateAndFilterPricesForSubscription(ctx, plan.ID, types.PRICE_ENTITY_TYPE_PLAN, sub, req.Workflow, req.IncludePriceIDs)
	if err != nil {
		return nil, err
	}

	// Create price map for line item creation
	priceMap := make(map[string]*dto.PriceResponse, len(validPrices))
	for _, p := range validPrices {
		priceMap[p.Price.ID] = p
	}

	// Create phases array if phases are provided
	var phases []*subscription.SubscriptionPhase
	var firstPhaseID string
	if len(req.Phases) > 0 {
		phases = make([]*subscription.SubscriptionPhase, len(req.Phases))
		for i, phaseReq := range req.Phases {
			phase := phaseReq.ToSubscriptionPhase(ctx, sub.ID)
			phases[i] = phase
			if i == 0 {
				firstPhaseID = phase.ID
			}
		}
	}

	// A subscription starts on a whole second, like every later billing period edge.
	if sub.StartDate.IsZero() {
		sub.StartDate = clock.Now().Truncate(time.Second)
	} else {
		sub.StartDate = sub.StartDate.UTC()
	}
	if sub.BillingPeriodCount == 0 {
		sub.BillingPeriodCount = 1
	}

	if req.BillingAnchor != nil {
		sub.BillingAnchor = lo.FromPtr(req.BillingAnchor).UTC()
		// Stripe imports keep Stripe's anchor so the schedule matches Stripe's; an anchor before the start
		// only sets the schedule (start Nov 16, anchor Nov 1 → first bill Dec 1).
		if lo.FromPtr(req.Workflow) != types.TemporalStripeIntegrationWorkflow && sub.BillingAnchor.After(sub.StartDate) {
			if err := validateBillingAnchor(sub); err != nil {
				return nil, err
			}
		}
	} else if sub.BillingCycle == types.BillingCycleCalendar {
		sub.BillingAnchor = types.CalculateCalendarBillingAnchor(sub.StartDate, sub.BillingPeriod, sub.Timezone)
	} else {
		sub.BillingAnchor = sub.StartDate
	}
	nextBillingDate, err := types.NextBillingDate(&types.NextBillingDateParams{
		CurrentPeriodStart:  sub.StartDate,
		BillingAnchor:       sub.BillingAnchor,
		Unit:                sub.BillingPeriodCount,
		Period:              sub.BillingPeriod,
		SubscriptionEndDate: sub.EndDate,
		Timezone:            sub.Timezone,
	})
	if err != nil {
		return nil, err
	}
	sub.CurrentPeriodStart = sub.StartDate
	sub.CurrentPeriodEnd = nextBillingDate

	err = setCreateSubscriptionTrialWindow(&req, sub, validPrices)
	if err != nil {
		return nil, err
	}

	// Create line items using DTO method
	subscriptionResponse := &dto.SubscriptionResponse{Subscription: sub}
	planResponse := &dto.PlanResponse{Plan: plan}
	lineItems := make([]*subscription.SubscriptionLineItem, 0, len(validPrices))
	// Bucket configs keyed by line item ID — captured here (while PriceID is the
	// plan price the commitment map is keyed by) because price overrides mutate
	// PriceID before bucket prices are created inside the transaction.
	lineItemBucketCfgs := make(map[string]*dto.LineItemCommitmentConfig)

	for _, priceResponse := range validPrices {
		lineItemReq := &dto.CreateSubscriptionLineItemRequest{PriceID: priceResponse.Price.ID}
		// Validate with price for MinQuantity checks and sub for date bounds
		if err := lineItemReq.Validate(priceResponse.Price, sub); err != nil {
			return nil, err
		}
		item := lineItemReq.ToSubscriptionLineItem(ctx, dto.LineItemParams{
			Subscription: subscriptionResponse,
			Price:        priceResponse,
			Plan:         planResponse,
			EntityType:   types.SubscriptionLineItemEntityTypePlan,
		})

		if priceResponse.Price.Type == types.PRICE_TYPE_USAGE && priceResponse.Meter != nil {
			item.MeterID = priceResponse.Meter.ID
			item.MeterDisplayName = priceResponse.Meter.Name
			item.Quantity = decimal.Zero
		}

		item.SubscriptionID = sub.ID
		item.PriceType = priceResponse.Type
		item.EntityID = plan.ID
		item.EntityType = types.SubscriptionLineItemEntityTypePlan
		item.PlanDisplayName = plan.Name
		item.CustomerID = sub.CustomerID
		item.Currency = sub.Currency
		item.BillingPeriod = priceResponse.BillingPeriod
		item.BillingPeriodCount = priceResponse.BillingPeriodCount
		item.InvoiceCadence = priceResponse.InvoiceCadence
		if firstPhaseID != "" {
			item.SubscriptionPhaseID = &firstPhaseID
		}
		if len(req.Phases) > 0 && req.Phases[0].EndDate != nil {
			item.EndDate = *req.Phases[0].EndDate
		} else if sub.EndDate != nil {
			item.EndDate = *sub.EndDate
		}
		// Determine start date: max of first phase start, subscription start, and price start
		startDate := sub.StartDate
		if len(req.Phases) > 0 && req.Phases[0].StartDate.After(startDate) {
			startDate = req.Phases[0].StartDate
		}

		// Apply commitment configuration if provided for this price
		cfg, err := s.applyLineItemCommitmentFromMap(ctx, sub, item, req.LineItemCommitments)
		if err != nil {
			return nil, err
		}
		if cfg != nil && len(cfg.CommitmentTimeBuckets) > 0 {
			lineItemBucketCfgs[item.ID] = cfg
		}

		item.StartDate = priceResponse.Price.LineItemStart(startDate)

		// A price that has ended by the time the line item starts gets no line item. A price
		// ending later ends the line item at the earlier of its own end and the line item's end.
		if priceEnd := priceResponse.Price.EndDate; priceEnd != nil {
			if !priceEnd.After(item.StartDate) {
				continue
			}
			if item.EndDate.IsZero() || priceEnd.Before(item.EndDate) {
				item.EndDate = *priceEnd
			}
		}
		lineItems = append(lineItems, item)
	}

	// Build price to line item mapping for overrides
	originalPriceToLineItemMap := make(map[string]string)
	for _, item := range lineItems {
		if item.PriceID != "" && item.ID != "" {
			originalPriceToLineItemMap[item.PriceID] = item.ID
		}
	}

	// Process price overrides
	if len(req.OverrideLineItems) > 0 {
		if err = s.ProcessSubscriptionPriceOverrides(ctx, sub, req.OverrideLineItems, lineItems, priceMap); err != nil {
			return nil, err
		}
	}

	if sub.MarkupPercent != nil {
		if err = s.applyMarkup(ctx, sub, lineItems, priceMap); err != nil {
			return nil, err
		}
	}

	if err := s.validateLineItemCommitments(ctx, lineItems); err != nil {
		return nil, err
	}

	sub.LineItems = lineItems

	// Ensure subscription-level and line-item-level commitments don't conflict
	if err := s.validateSubscriptionLevelCommitment(sub); err != nil {
		return nil, err
	}

	sub.EnableTrueUp = req.EnableTrueUp
	if req.SubscriptionStatus != "" {
		sub.SubscriptionStatus = req.SubscriptionStatus
	}
	syncTrialingStateFromCreateRequest(&req, sub)

	if req.Checkout != nil && sub.SubscriptionStatus != types.SubscriptionStatusTrialing {
		sub.SubscriptionStatus = types.SubscriptionStatusDraft
	}

	// New subscriptions start already synced up to the sequence read before their prices.
	sub.SyncedPriceSequence = currentPlanSeq

	s.Logger.Info(ctx, "creating subscription",
		"customer_id", sub.CustomerID, "plan_id", sub.PlanID, "start_date", sub.StartDate,
		"billing_anchor", sub.BillingAnchor, "current_period_start", sub.CurrentPeriodStart,
		"current_period_end", sub.CurrentPeriodEnd, "valid_prices", len(validPrices),
		"num_line_items", len(sub.LineItems))

	// Process subscription creation in transaction
	var invoice *dto.InvoiceResponse
	var activatedOnCreate bool
	var updatedSub *subscription.Subscription
	invoiceService := NewInvoiceService(s.ServiceParams)

	groupedInvoicingSubIDs, childCustomerIDs, err := s.prepareSubscriptionInheritanceForCreate(ctx, &req, sub)
	if err != nil {
		return nil, err
	}

	// Runs after inheritance so the invoicing customer, whose billing currency applies, is known.
	inlineFXTarget, err := s.validateSubscriptionBillingCurrency(ctx, sub, customer, ccCfg, req.FxRates)
	if err != nil {
		return nil, err
	}

	if err := s.validateAutoInvoiceThresholdForCreate(sub); err != nil {
		return nil, err
	}

	// Create bucket price rows for line items carrying commitment time
	// buckets, inside this transaction so they roll back with the line items.
	if err := s.createBucketPricesForLineItems(ctx, sub, sub.LineItems, lineItemBucketCfgs); err != nil {
		return nil, err
	}

	if err := s.SubRepo.CreateWithLineItems(ctx, sub, sub.LineItems); err != nil {
		return nil, err
	}
	NotifySubscriptionChanged(ctx, s.ServiceParams, sub.ID)

	// Inline fx_rates: create the subscription-scope rates now that the subscription id exists.
	if err := s.handleFxOverride(ctx, sub, inlineFXTarget, req.FxRates); err != nil {
		return nil, err
	}

	if req.Inheritance != nil && len(req.Inheritance.GroupedInvoicingChildrenToCreate) > 0 {
		if err := s.createGroupedInvoicingChildren(ctx, sub, req.Inheritance.GroupedInvoicingChildrenToCreate, req.Checkout); err != nil {
			return nil, err
		}
	}

	if len(req.Addons) > 0 {
		if err = s.handleSubscriptionAddons(ctx, sub, req.Addons); err != nil {
			return nil, err
		}
	}
	// Add extra line items (price_id or price) in the same transaction
	for i := range req.LineItems {
		itemReq := req.LineItems[i]
		itemReq.SkipEntitlementCheck = true
		if _, err = s.addSubscriptionLineItem(ctx, sub.ID, itemReq); err != nil {
			return nil, err
		}
	}
	if len(req.OverrideEntitlements) > 0 {
		if err = s.ProcessSubscriptionEntitlementOverrides(ctx, sub, req.OverrideEntitlements); err != nil {
			return nil, err
		}
	}
	grantSvc := NewEntitlementService(s.ServiceParams)
	for _, grantReq := range req.SubscriptionEntitlementGrants {
		if grantReq.StartDate == nil {
			grantReq.StartDate = lo.ToPtr(sub.StartDate)
		}
		if _, err = grantSvc.CreateSubscriptionEntitlementGrant(ctx, grantReq.ToCreateEntitlementRequest(sub.ID), sub); err != nil {
			return nil, err
		}
	}
	// Prepare credit grants
	creditGrantService := NewCreditGrantService(s.ServiceParams)
	var creditGrantRequests []dto.CreateCreditGrantRequest
	if req.CreditGrants != nil {
		creditGrantRequests = req.CreditGrants
	} else {
		planCreditGrants, err := creditGrantService.GetCreditGrantsByPlan(ctx, plan.ID)
		if err != nil {
			return nil, err
		}
		if len(planCreditGrants.Items) > 0 {
			s.Logger.Info(ctx, "plan has credit grants", "plan_id", plan.ID, "credit_grants_count", len(planCreditGrants.Items))
			creditGrantRequests = make([]dto.CreateCreditGrantRequest, 0, len(planCreditGrants.Items))
			for _, cg := range planCreditGrants.Items {
				creditGrantRequests = append(creditGrantRequests, dto.NewSubscriptionScopedCreditGrantRequest(cg, sub.ID, plan.ID))
			}
		}
	}
	// Plan/subscription grants anchor at the subscription start (or trial end).
	creditGrantStart := sub.StartDate
	if sub.TrialEnd != nil {
		creditGrantStart = lo.FromPtr(sub.TrialEnd)
	}

	// Anniversary billing re-anchors at trial end, so its first paid period is whole and the
	// grant's own anchor (trial end) already matches billing.
	// e.g. calendar sub from Jan 15 with a 14-day trial: the plan CG is prorated over [Jan 29, Feb 1) = 3/31.
	var firstPeriod *dto.FirstPeriodProration
	if sub.TrialEnd == nil || sub.BillingCycle == types.BillingCycleCalendar {
		firstPeriod = newSubscriptionGrantService(s.ServiceParams).creditGrantProration(
			ctx, sub, creditGrantStart, sub.ProrationBehavior, grantProrationSourceSubscriptionCreate)
	}
	if err = creditGrantService.CreateSubscriptionCreditGrants(ctx, dto.CreateSubscriptionCreditGrantsRequest{
		Subscription:         sub,
		Grants:               creditGrantRequests,
		StartDate:            creditGrantStart,
		FirstPeriodProration: firstPeriod,
	}); err != nil {
		return nil, err
	}
	if err = s.handleTaxRateLinking(ctx, sub, req); err != nil {
		return nil, err
	}
	if err = s.handleSubCoupons(ctx, sub, req, originalPriceToLineItemMap); err != nil {
		return nil, err
	}

	// Handle entitlement proration for calendar billing
	if req.ProrationBehavior == types.ProrationBehaviorCreateProrations &&
		sub.BillingCycle == types.BillingCycleCalendar {
		if err = s.handleEntitlementProration(ctx, sub); err != nil {
			// Log error but don't fail subscription creation
			s.Logger.Error(ctx, "failed to create prorated entitlements",
				"error", err,
				"subscription_id", sub.ID)
		}
	}

	// Create phase 0 DB record and its extra line items (e.g. ADVANCE one-time charges) BEFORE
	// invoice generation so they are included in the opening invoice.
	// Subsequent phases are handled post-transaction in handleSubscriptionPhases.
	if len(phases) > 0 {
		if err = s.SubscriptionPhaseRepo.Create(ctx, phases[0]); err != nil {
			return nil, err
		}
		if len(req.Phases) > 0 && len(req.Phases[0].LineItems) > 0 {
			extraItems, extraErr := s.createPhaseExtraLineItems(ctx, sub, phases[0], req.Phases[0])
			if extraErr != nil {
				return nil, extraErr
			}
			// Apply phase 0 coupons to the extra line items created above.
			// handleSubCoupons runs before this block and only covers req.Coupons /
			// req.LineItemCoupons; phase-level coupons (req.Phases[0].Coupons /
			// req.Phases[0].LineItemCoupons) need to be resolved here using the
			// just-created items.
			phase0Req := req.Phases[0]
			if len(phase0Req.Coupons) > 0 || len(phase0Req.LineItemCoupons) > 0 || len(phase0Req.SubscriptionCoupons) > 0 {
				phase0PriceToLIMap := make(map[string]string)
				for _, li := range extraItems {
					if li.PriceID != "" && li.ID != "" {
						phase0PriceToLIMap[li.PriceID] = li.ID
					}
				}
				phase0Coupons, err := s.normalizePhaseCoupons(ctx, phase0Req, phases[0].ID, phase0PriceToLIMap)
				if err != nil {
					return nil, err
				}
				if len(phase0Coupons) > 0 {
					couponSvc := NewCouponAssociationService(s.ServiceParams)
					if err = couponSvc.ApplyCouponsToSubscription(ctx, sub, phase0Coupons); err != nil {
						return nil, err
					}
				}
			}
		}
	}

	// Inline commitments run once every line item exists, so they can scope overridden and phase-one prices.
	commitments := make([]*dto.CommitmentResponse, 0, len(req.Commitments))
	for _, commitmentReq := range req.Commitments {
		commitmentReq.SubscriptionID = sub.ID
		switch commitmentReq.Scope.EntityType {
		case types.CommitmentScopeSubscription:
			commitmentReq.Scope.EntityID = lo.CoalesceOrEmpty(commitmentReq.Scope.EntityID, sub.ID)
		case types.CommitmentScopePrice:
			// An overridden plan price is billed through its subscription-scoped replacement.
			if lineItemID, ok := originalPriceToLineItemMap[commitmentReq.Scope.EntityID]; ok {
				lineItem, found := lo.Find(sub.LineItems, func(li *subscription.SubscriptionLineItem) bool {
					return li.ID == lineItemID
				})
				if found {
					commitmentReq.Scope.EntityID = lineItem.PriceID
				}
			}
		}

		created, _, err := commitmentSvc.create(ctx, commitmentReq, commitmentCreateOptions{allowPendingSubscription: true})
		if err != nil {
			return nil, err
		}

		commitments = append(commitments, created)
	}

	// Skip: draft/trialing (trial conversion invoice is created at trial end), and
	// grouped-invoicing children (their charges land on the parent's invoice instead).
	// Skip-list, not allow-list, so future types/statuses keep getting invoiced by default.
	skipOpeningInvoiceStatuses := []types.SubscriptionStatus{
		types.SubscriptionStatusDraft,
		types.SubscriptionStatusTrialing,
	}
	skipOpeningInvoiceTypes := []types.SubscriptionType{
		types.SubscriptionTypeGroupedInvoicing,
	}
	if !lo.Contains(skipOpeningInvoiceStatuses, sub.SubscriptionStatus) &&
		!lo.Contains(skipOpeningInvoiceTypes, sub.SubscriptionType) {
		paymentParams := dto.NewPaymentParametersFromSubscription(sub.CollectionMethod, sub.PaymentBehavior, sub.GatewayPaymentMethodID).NormalizePaymentParameters()

		createReq := &dto.CreateSubscriptionInvoiceRequest{
			SubscriptionID: sub.ID,
			PeriodStart:    sub.CurrentPeriodStart,
			PeriodEnd:      sub.CurrentPeriodEnd,
			ReferencePoint: types.ReferencePointPeriodStart,
		}

		if req.OpeningInvoiceAdjustmentAmount != nil {
			createReq.OpeningInvoiceAdjustmentAmount = req.OpeningInvoiceAdjustmentAmount
			createReq.BillingReason = types.InvoiceBillingReasonSubscriptionUpdate
		}

		invoice, updatedSub, err = invoiceService.CreateSubscriptionInvoice(ctx, createReq, paymentParams, types.InvoiceFlowSubscriptionCreation, false)
		if err != nil {
			return nil, err
		}
		if updatedSub != nil {
			sub = updatedSub
		}
		// Activate subscription if no invoice needed or already paid
		if (req.Workflow == nil || *req.Workflow != types.TemporalStripeIntegrationWorkflow) &&
			sub.SubscriptionStatus == types.SubscriptionStatusIncomplete &&
			(invoice == nil || invoice.PaymentStatus == types.PaymentStatusSucceeded) {
			sub.SubscriptionStatus = types.SubscriptionStatusActive
			if err = s.SubRepo.Update(ctx, sub); err != nil {
				return nil, err
			}
			activatedOnCreate = true
		}
	} else if sub.SubscriptionStatus == types.SubscriptionStatusTrialing {
		// Create a $0 preview invoice at trial start so downstream integrations (Stripe,
		// Paddle) can drive card capture via their $0 checkout flow.
		// syncTrialingStateFromCreateRequest has already aligned:
		//   CurrentPeriodStart = TrialStart
		//   CurrentPeriodEnd   = TrialEnd
		paymentParams := dto.NewPaymentParametersFromSubscription(sub.CollectionMethod, sub.PaymentBehavior, sub.GatewayPaymentMethodID).NormalizePaymentParameters()

		invoice, _, err = invoiceService.CreateSubscriptionInvoice(ctx, &dto.CreateSubscriptionInvoiceRequest{
			SubscriptionID: sub.ID,
			PeriodStart:    sub.CurrentPeriodStart, // == TrialStart
			PeriodEnd:      sub.CurrentPeriodEnd,   // == TrialEnd
			ReferencePoint: types.ReferencePointPeriodStart,
			BillingReason:  types.InvoiceBillingReasonSubscriptionTrialStart,
		}, paymentParams, types.InvoiceFlowSubscriptionCreation, false)
		if err != nil {
			return nil, err
		}
		// Subscription stays TRIALING — trial start invoice does not gate activation.
	}

	// Inherited children must see the parent's final status/period fields after invoice + activation.
	for _, childID := range childCustomerIDs {
		if err := s.createInheritedSubscriptions(ctx, sub, childID); err != nil {
			return nil, err
		}
	}

	// Convert existing standalone subscriptions to grouped_invoicing under the newly created parent
	for _, gSubID := range groupedInvoicingSubIDs {
		if err := s.addToGroupedInvoicing(ctx, sub, gSubID); err != nil {
			return nil, err
		}
	}

	return &subscriptionCoreResult{
		Sub:               sub,
		Invoice:           invoice,
		Phases:            phases,
		Plan:              plan,
		ValidPrices:       validPrices,
		Customer:          customer,
		Commitments:       commitments,
		ActivatedOnCreate: activatedOnCreate,
	}, nil
}

// CreateSubscription creates a subscription and its opening invoice, then runs post-commit side effects.
func (s *subscriptionService) CreateSubscription(ctx context.Context, req dto.CreateSubscriptionRequest) (*dto.SubscriptionResponse, error) {
	var result *subscriptionCoreResult
	err := s.DB.WithTx(ctx, func(ctx context.Context) error {
		var txErr error
		result, txErr = s.createSubscription(ctx, req)
		return txErr
	})
	if err != nil {
		return nil, err
	}

	// The opening invoice may have billed the commitments' first instalments. It may also have charged a card, so a
	// failed read keeps the created instalments instead of failing the request.
	commitmentSvc := newCommitmentService(s.ServiceParams)
	for _, c := range result.Commitments {
		if len(c.Instalments) == 0 {
			continue
		}

		current, err := commitmentSvc.GetBillingTerms(ctx, c.ID)
		if err != nil {
			s.Logger.Error(ctx, "failed to refresh commitment instalments after subscription creation",
				"error", err,
				"subscription_id", result.Sub.ID,
				"commitment_id", c.ID)
			continue
		}
		c.Instalments = current.Instalments
	}

	// Grants were deferred while the subscription was incomplete; apply them after commit.
	if result.ActivatedOnCreate {
		if cgErr := s.processPendingCreditGrantsForSubscription(ctx, result.Sub); cgErr != nil {
			s.Logger.Error(ctx, "failed to process pending credit grants after activation",
				"error", cgErr,
				"subscription_id", result.Sub.ID)
		}
	}

	if req.SubscriptionStatus != types.SubscriptionStatusDraft && len(result.Phases) > 0 {
		if err = s.handleSubscriptionPhases(ctx, result.Sub, result.Phases, req.Phases, result.Plan, result.ValidPrices); err != nil {
			return nil, err
		}
	}

	response := &dto.SubscriptionResponse{Subscription: result.Sub, Commitments: result.Commitments}
	if result.Invoice != nil {
		response.LatestInvoice = result.Invoice
	}

	isDraft := req.SubscriptionStatus == types.SubscriptionStatusDraft || result.Sub.SubscriptionStatus == types.SubscriptionStatusDraft
	if isDraft {
		s.publishSystemEvent(ctx, types.WebhookEventSubscriptionDraftCreated, result.Sub.ID)
	} else {
		s.publishSystemEvent(ctx, types.WebhookEventSubscriptionCreated, result.Sub.ID)
	}

	if req.Checkout != nil && result.Sub.SubscriptionStatus == types.SubscriptionStatusDraft {
		invResp, skipped, err := buildCheckoutDraftInvoice(ctx, s.ServiceParams, dto.CreateSubscriptionDraftInvoiceRequest{
			SubscriptionID: response.ID,
			PeriodStart:    response.CurrentPeriodStart,
			PeriodEnd:      response.CurrentPeriodEnd,
		})
		if err != nil {
			if archErr := s.archiveDraftCheckoutSubscription(ctx, response.ID); archErr != nil {
				s.Logger.Error(ctx, "failed to archive draft checkout subscription", "error", archErr, "subscription_id", response.ID)
			}
			return nil, err
		}

		if skipped || !invResp.AmountDue.GreaterThan(decimal.Zero) {
			if !skipped {
				settingsSvc := NewSettingsService(s.ServiceParams).(*settingsService)
				invoiceConfig, err := GetSetting[types.InvoiceConfig](settingsSvc, ctx, types.SettingKeyInvoiceConfig)
				if err != nil {
					if archErr := s.archiveDraftCheckoutSubscription(ctx, response.ID); archErr != nil {
						s.Logger.Error(ctx, "failed to archive draft checkout subscription", "error", archErr, "subscription_id", response.ID)
					}
					return nil, err
				}

				// Without auto finalization the opening invoice stays a draft for the user to finalize.
				if invoiceConfig.AutoFinalize {
					invSvc := NewInvoiceService(s.ServiceParams)

					if err := invSvc.FinalizeInvoice(ctx, invResp.ID, dto.FinalizeInvoiceRequest{}); err != nil {
						if archErr := s.archiveDraftCheckoutSubscription(ctx, response.ID); archErr != nil {
							s.Logger.Error(ctx, "failed to archive draft checkout subscription", "error", archErr, "subscription_id", response.ID)
						}
						return nil, err
					}
					if refreshed, err := invSvc.GetInvoice(ctx, invResp.ID); err == nil {
						invResp = refreshed
					}
				}
				response.LatestInvoice = invResp
			}

			if err := s.activateDraftSubscription(ctx, response.Subscription); err != nil {
				if archErr := s.archiveDraftCheckoutSubscription(ctx, response.ID); archErr != nil {
					s.Logger.Error(ctx, "failed to archive draft checkout subscription", "error", archErr, "subscription_id", response.ID)
				}
				return nil, err
			}
		} else {
			err = s.startCreateSubscriptionCheckout(ctx, response, invResp, req.Checkout)
		}

		if err != nil {
			return nil, err
		}
	}

	if isDraft {
		s.triggerHubSpotQuoteSyncWorkflow(ctx, result.Sub.ID, result.Customer.ID)
		s.runPaddleSubscriptionSync(ctx, result.Sub)
	} else {
		triggerHubSpotDealSync(ctx, s.ServiceParams, result.Sub.ID)
		s.runPaddleSubscriptionSync(ctx, result.Sub)
	}
	return response, nil
}

func (s *subscriptionService) overRideSubscriptionBasedOnIntegration(ctx context.Context, sub *subscription.Subscription, req *dto.CreateSubscriptionRequest) error {
	ctx, err := NewBillingEntityService(s.ServiceParams).ScopeToCustomer(ctx, sub.CustomerID)
	if err != nil {
		return err
	}
	paddleInt, _ := s.IntegrationFactory.GetPaddleIntegration(ctx)
	if paddleInt != nil {
		overRideSubscriptionBasedOnPaddleIntegration(sub, req)
	}
	return nil
}

func overRideSubscriptionBasedOnPaddleIntegration(sub *subscription.Subscription, req *dto.CreateSubscriptionRequest) {
	if sub.PaymentBehavior == types.PaymentBehaviorAllowIncomplete.String() && lo.FromPtr(req.TrialPeriodDays) > 0 {
		sub.SubscriptionStatus = types.SubscriptionStatusDraft
	}
}

func (s *subscriptionService) ActivateDraftSubscription(ctx context.Context, subID string, req dto.ActivateDraftSubscriptionRequest) (*dto.SubscriptionResponse, error) {
	// Validate request
	if err := req.Validate(); err != nil {
		return nil, err
	}

	// Get subscription with line items
	sub, lineItems, err := s.SubRepo.GetWithLineItems(ctx, subID)
	if err != nil {
		return nil, err
	}
	sub.LineItems = lineItems

	// Validate subscription is in draft status
	if sub.SubscriptionStatus != types.SubscriptionStatusDraft {
		return nil, ierr.NewError("subscription is not in draft status").
			WithHint("Only draft subscriptions can be activated").
			WithReportableDetails(map[string]interface{}{
				"subscription_id": subID,
				"current_status":  sub.SubscriptionStatus,
			}).
			Mark(ierr.ErrValidation)
	}

	// Recalculate all dates with new start date, on a whole second like every billing period edge
	newStartDate := req.StartDate.UTC().Truncate(time.Second)
	hasCustomAnchor := sub.BillingCycle == types.BillingCycleAnniversary && !sub.BillingAnchor.Equal(sub.StartDate)
	startShift := newStartDate.Sub(sub.StartDate)
	sub.StartDate = newStartDate

	// A custom anniversary anchor is kept if still valid, else moved with the start, else reset to the start.
	// e.g. draft from Jan 10 with anchor Jan 20, activated Jan 25: Jan 20 is out of range, so it moves 15 days to Feb 4.
	if sub.BillingCycle == types.BillingCycleCalendar {
		sub.BillingAnchor = types.CalculateCalendarBillingAnchor(sub.StartDate, sub.BillingPeriod, sub.Timezone)
	} else if hasCustomAnchor {
		if validateBillingAnchor(sub) != nil {
			sub.BillingAnchor = sub.BillingAnchor.Add(startShift)
		}
		if validateBillingAnchor(sub) != nil {
			sub.BillingAnchor = sub.StartDate
		}
	} else {
		// default to start date for anniversary billing
		sub.BillingAnchor = sub.StartDate
	}

	// Calculate the first billing period end date
	nextBillingDate, err := types.NextBillingDate(&types.NextBillingDateParams{
		CurrentPeriodStart:  sub.StartDate,
		BillingAnchor:       sub.BillingAnchor,
		Unit:                sub.BillingPeriodCount,
		Period:              sub.BillingPeriod,
		SubscriptionEndDate: sub.EndDate,
		Timezone:            sub.Timezone,
	})
	if err != nil {
		return nil, err
	}

	isTrialActivation := sub.TrialStart != nil && sub.TrialEnd != nil && newStartDate.After(*sub.TrialStart) && newStartDate.Before(*sub.TrialEnd)
	var billingReason types.InvoiceBillingReason
	if isTrialActivation {
		trialDuration := sub.TrialEnd.Sub(lo.FromPtr(sub.TrialStart))
		sub.TrialStart = lo.ToPtr(newStartDate)
		sub.TrialEnd = lo.ToPtr(newStartDate.Add(trialDuration))
		nextBillingDate = lo.FromPtr(sub.TrialEnd)
		billingReason = types.InvoiceBillingReasonSubscriptionTrialStart
	}

	sub.CurrentPeriodStart = sub.StartDate
	sub.CurrentPeriodEnd = nextBillingDate

	// Line items copied the draft's start, so they move with the subscription; explicit later dates are kept.
	// e.g. a draft created Dec 5 is activated from Nov 1: its Dec 5 items now start Nov 1, an item set to Feb 1 stays Feb 1.
	draftStart := newStartDate.Add(-startShift)
	for _, item := range sub.LineItems {
		price, err := s.PriceRepo.Get(ctx, item.PriceID)
		if err != nil {
			return nil, err
		}

		start := newStartDate

		itemHasOwnStart := !item.StartDate.Equal(draftStart)
		if itemHasOwnStart {
			start = lo.Latest(item.StartDate, newStartDate)
		}

		ownPrice := price.EntityType == types.PRICE_ENTITY_TYPE_SUBSCRIPTION && price.EntityID == sub.ID
		priceCopiedDraftStart := ownPrice && price.StartDate != nil && price.StartDate.Equal(draftStart)
		if !priceCopiedDraftStart {
			start = price.LineItemStart(start)
		}

		// A one-time item is active for one second after its start, so its end moves with it.
		if item.BillingPeriod == types.BILLING_PERIOD_ONETIME && !item.EndDate.IsZero() {
			item.EndDate = item.EndDate.Add(start.Sub(item.StartDate))
		}
		item.StartDate = start
	}

	invoiceService := NewInvoiceService(s.ServiceParams)
	var invoice *dto.InvoiceResponse
	var updatedSub *subscription.Subscription

	err = s.DB.WithTx(ctx, func(ctx context.Context) error {
		// Update subscription with new dates
		err = s.SubRepo.Update(ctx, sub)
		if err != nil {
			return err
		}

		// Update line items with new start dates
		for _, item := range sub.LineItems {
			err = s.SubscriptionLineItemRepo.Update(ctx, item)
			if err != nil {
				return err
			}
		}

		// Shift addon line item dates to the new activation start date
		if err := s.shiftAddonLineItemDates(ctx, sub, newStartDate); err != nil {
			return err
		}

		// Create invoice for the subscription
		paymentParams := dto.NewPaymentParametersFromSubscription(sub.CollectionMethod, sub.PaymentBehavior, sub.GatewayPaymentMethodID)
		// Apply backward compatibility normalization
		paymentParams = paymentParams.NormalizePaymentParameters()
		invoice, updatedSub, err = invoiceService.CreateSubscriptionInvoice(ctx, &dto.CreateSubscriptionInvoiceRequest{
			SubscriptionID: sub.ID,
			PeriodStart:    sub.CurrentPeriodStart,
			PeriodEnd:      sub.CurrentPeriodEnd,
			ReferencePoint: types.ReferencePointPeriodStart,
			BillingReason:  billingReason,
		}, paymentParams, types.InvoiceFlowSubscriptionCreation, true) // Pass true for draft activation
		if err != nil {
			return err
		}

		// Use the updated subscription from CreateSubscriptionInvoice to avoid extra DB call
		if updatedSub != nil {
			sub = updatedSub
		}

		// If subscription is still in draft/incomplete status after invoice creation, set appropriate status
		// This applies when:
		// 1. No invoice was created (zero amount) - subscription should be active
		// 2. Invoice payment succeeded - subscription should be active
		// 3. Invoice exists and collection method is charge_automatically - set status based on payment_behavior
		//    - allow_incomplete: set to incomplete when payment is pending
		//    - default_active: set to active when payment is pending
		//    - error_if_incomplete: should not happen in activation, but handle gracefully
		//    - default_incomplete: set to incomplete when payment is pending
		targetStatus := sub.SubscriptionStatus

		if sub.SubscriptionStatus == types.SubscriptionStatusIncomplete || sub.SubscriptionStatus == types.SubscriptionStatusDraft {
			if invoice == nil || invoice.PaymentStatus == types.PaymentStatusSucceeded {
				// No invoice created or payment succeeded - activate subscription
				if isTrialActivation {
					targetStatus = types.SubscriptionStatusTrialing
				} else {
					targetStatus = types.SubscriptionStatusActive
				}
			} else {
				// Set status based on payment_behavior
				paymentBehavior := types.PaymentBehavior(sub.PaymentBehavior)

				switch paymentBehavior {
				case types.PaymentBehaviorAllowIncomplete:
					// Payment pending with allow_incomplete -> set to incomplete
					targetStatus = types.SubscriptionStatusIncomplete
				case types.PaymentBehaviorDefaultIncomplete:
					// Payment pending with default_incomplete -> set to incomplete
					targetStatus = types.SubscriptionStatusIncomplete
				case types.PaymentBehaviorDefaultActive:
					// Payment pending with default_active -> set to active
					targetStatus = types.SubscriptionStatusActive
				case types.PaymentBehaviorErrorIfIncomplete:
					// This shouldn't happen in activation flow, but set to incomplete as fallback
					// The payment processor would have thrown an error during creation
					targetStatus = types.SubscriptionStatusIncomplete
				default:
					// Default to active for backward compatibility
					targetStatus = types.SubscriptionStatusActive
				}
			}
		}

		if sub.SubscriptionStatus != targetStatus {
			sub.SubscriptionStatus = targetStatus
			if targetStatus == types.SubscriptionStatusActive || targetStatus == types.SubscriptionStatusTrialing {
				ctx = activity.WithAction(ctx, sub.ID, activity.SubscriptionActivated)
			}
			err = s.SubRepo.Update(ctx, sub)
			if err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}
	NotifySubscriptionChanged(ctx, s.ServiceParams, sub.ID)

	// Create response
	response := &dto.SubscriptionResponse{Subscription: sub}

	// Include latest invoice if created
	if invoice != nil {
		response.LatestInvoice = invoice
	}

	// Publish activation webhook
	s.publishSystemEvent(ctx, types.WebhookEventSubscriptionActivated, sub.ID)

	return response, nil
}

// triggerHubSpotDealSync starts the Temporal workflow that reconciles a subscription's line
// items into its HubSpot deal. Never returns an error and never blocks the caller: a missing
// connection, a customer with no deal, or an unavailable Temporal is a no-op, not a failure.
func triggerHubSpotDealSync(ctx context.Context, sp ServiceParams, subscriptionID string) {
	if sp.ConnectionRepo == nil {
		return
	}

	ctx, err := NewBillingEntityService(sp).ScopeToSubscription(ctx, subscriptionID)
	if err != nil {
		sp.Logger.Error(ctx, "failed to resolve billing entity for HubSpot deal sync", "error", err, "subscription_id", subscriptionID)
		return
	}

	conn, err := sp.ConnectionRepo.GetByProvider(ctx, types.SecretProviderHubSpot)
	if err != nil || conn == nil {
		sp.Logger.Debug(ctx, "HubSpot connection not found, skipping deal sync",
			"subscription_id", subscriptionID)
		return
	}

	if !conn.IsDealOutboundEnabled() {
		sp.Logger.Debug(ctx, "HubSpot deal outbound sync disabled, skipping deal sync",
			"subscription_id", subscriptionID,
			"connection_id", conn.ID)
		return
	}

	sub, err := sp.SubRepo.Get(ctx, subscriptionID)
	if err != nil {
		sp.Logger.Error(ctx, "failed to fetch subscription for HubSpot deal sync",
			"error", err,
			"subscription_id", subscriptionID)
		return
	}

	cust, err := sp.CustomerRepo.Get(ctx, sub.CustomerID)
	if err != nil {
		sp.Logger.Error(ctx, "failed to fetch customer for HubSpot deal sync",
			"error", err,
			"customer_id", sub.CustomerID,
			"subscription_id", subscriptionID)
		return
	}

	dealID, ok := cust.Metadata["hubspot_deal_id"]
	if !ok || dealID == "" {
		sp.Logger.Debug(ctx, "customer has no HubSpot deal ID, skipping deal sync",
			"customer_id", cust.ID,
			"subscription_id", subscriptionID)
		return
	}

	input := &models.HubSpotDealSyncWorkflowInput{
		SubscriptionID: subscriptionID,
		CustomerID:     cust.ID,
		DealID:         dealID,
		TenantID:       types.GetTenantID(ctx),
		EnvironmentID:  types.GetEnvironmentID(ctx),
	}

	if err := input.Validate(); err != nil {
		sp.Logger.Error(ctx, "invalid workflow input for HubSpot deal sync",
			"error", err,
			"subscription_id", subscriptionID,
			"deal_id", dealID)
		return
	}

	temporalSvc := temporalservice.GetGlobalTemporalService()
	if temporalSvc == nil {
		sp.Logger.Info(ctx, "temporal service not available for HubSpot deal sync",
			"subscription_id", subscriptionID)
		return
	}

	workflowRun, err := temporalSvc.ExecuteWorkflow(ctx, types.TemporalHubSpotDealSyncWorkflow, input)
	if err != nil {
		sp.Logger.Error(ctx, "failed to start HubSpot deal sync workflow",
			"error", err,
			"subscription_id", subscriptionID,
			"deal_id", dealID)
		return
	}

	sp.Logger.Info(ctx, "HubSpot deal sync workflow started",
		"subscription_id", subscriptionID,
		"workflow_id", workflowRun.GetID())
}

// triggerHubSpotQuoteSyncWorkflow triggers the Temporal workflow to sync subscription to HubSpot quote
func (s *subscriptionService) triggerHubSpotQuoteSyncWorkflow(ctx context.Context, subscriptionID, customerID string) {
	// Copy necessary context values
	tenantID := types.GetTenantID(ctx)
	envID := types.GetEnvironmentID(ctx)

	s.Logger.Info(ctx, "triggering HubSpot quote sync workflow",
		"subscription_id", subscriptionID,
		"customer_id", customerID,
		"tenant_id", tenantID,
		"environment_id", envID)

	// Check if HubSpot connection exists and quote outbound sync is enabled
	if s.ConnectionRepo == nil {
		s.Logger.Debug(ctx, "ConnectionRepo not available, skipping HubSpot quote sync",
			"subscription_id", subscriptionID,
			"customer_id", customerID)
		return
	}

	ctx, err := NewBillingEntityService(s.ServiceParams).ScopeToCustomer(ctx, customerID)
	if err != nil {
		s.Logger.Error(ctx, "failed to resolve billing entity for HubSpot quote sync", "error", err, "subscription_id", subscriptionID)
		return
	}

	conn, err := s.ConnectionRepo.GetByProvider(ctx, types.SecretProviderHubSpot)
	if err != nil || conn == nil {
		s.Logger.Debug(ctx, "HubSpot connection not found, skipping quote sync",
			"error", err,
			"subscription_id", subscriptionID,
			"customer_id", customerID)
		return
	}

	if !conn.IsQuoteOutboundEnabled() {
		s.Logger.Debug(ctx, "HubSpot quote outbound sync disabled, skipping quote sync",
			"subscription_id", subscriptionID,
			"customer_id", customerID,
			"connection_id", conn.ID)
		return
	}

	// Fetch customer to check for HubSpot deal ID
	cust, err := s.CustomerRepo.Get(ctx, customerID)
	if err != nil {
		s.Logger.Error(ctx, "failed to fetch customer for HubSpot quote sync",
			"error", err,
			"customer_id", customerID,
			"subscription_id", subscriptionID)
		return
	}

	// Check if customer has HubSpot deal ID in metadata
	dealID, ok := cust.Metadata["hubspot_deal_id"]
	if !ok || dealID == "" {
		s.Logger.Debug(ctx, "customer does not have HubSpot deal ID, skipping quote sync",
			"customer_id", customerID,
			"subscription_id", subscriptionID)
		return // Not an error - customer might not be from HubSpot
	}

	// Prepare workflow input with all necessary IDs
	input := &models.HubSpotQuoteSyncWorkflowInput{
		SubscriptionID: subscriptionID,
		CustomerID:     customerID,
		DealID:         dealID,
		TenantID:       tenantID,
		EnvironmentID:  envID,
	}

	// Validate input
	if err := input.Validate(); err != nil {
		s.Logger.Error(ctx, "invalid workflow input for HubSpot quote sync",
			"error", err,
			"subscription_id", subscriptionID,
			"customer_id", customerID,
			"deal_id", dealID)
		return
	}

	// Get global temporal service
	temporalSvc := temporalservice.GetGlobalTemporalService()
	if temporalSvc == nil {
		s.Logger.Info(ctx, "temporal service not available for HubSpot quote sync",
			"subscription_id", subscriptionID)
		return
	}

	// Start workflow - Temporal handles async execution, no need for goroutines
	workflowRun, err := temporalSvc.ExecuteWorkflow(
		ctx,
		types.TemporalHubSpotQuoteSyncWorkflow,
		input,
	)
	if err != nil {
		s.Logger.Error(ctx, "failed to start HubSpot quote sync workflow",
			"error", err,
			"subscription_id", subscriptionID,
			"customer_id", customerID,
			"deal_id", dealID)
		return
	}

	s.Logger.Info(ctx, "HubSpot quote sync workflow started successfully",
		"subscription_id", subscriptionID,
		"customer_id", customerID,
		"deal_id", dealID,
		"workflow_id", workflowRun.GetID(),
		"run_id", workflowRun.GetRunID())
}

func (s *subscriptionService) handleTaxRateLinking(ctx context.Context, sub *subscription.Subscription, req dto.CreateSubscriptionRequest) error {
	taxService := NewTaxService(s.ServiceParams)

	// if tax overrides are provided, link them to the subscription
	if len(req.TaxRateOverrides) > 0 {
		err := taxService.LinkTaxRatesToEntity(ctx, dto.LinkTaxRateToEntityRequest{
			EntityType:       types.TaxRateEntityTypeSubscription,
			EntityID:         sub.ID,
			TaxRateOverrides: req.TaxRateOverrides,
		})
		if err != nil {
			return err
		}
	}

	// If no tax rate overrides are provided, link the customer's tax association to the subscription
	if req.TaxRateOverrides == nil {
		filter := types.NewNoLimitTaxAssociationFilter()
		filter.EntityType = types.TaxRateEntityTypeCustomer
		filter.EntityID = sub.CustomerID
		filter.AutoApply = lo.ToPtr(true)
		filter.Status = lo.ToPtr(types.StatusPublished)
		tenantTaxAssociations, err := taxService.ListTaxAssociations(ctx, filter)
		if err != nil {
			return err
		}

		err = taxService.LinkTaxRatesToEntity(ctx, dto.LinkTaxRateToEntityRequest{
			EntityType:              types.TaxRateEntityTypeSubscription,
			EntityID:                sub.ID,
			ExistingTaxAssociations: tenantTaxAssociations.Items,
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// handleSubscriptionPhases processes subscription phases and creates phase-specific line items
func (s *subscriptionService) handleSubscriptionPhases(
	ctx context.Context,
	sub *subscription.Subscription,
	phases []*subscription.SubscriptionPhase,
	phaseRequests []dto.SubscriptionPhaseCreateRequest,
	plan *plan.Plan,
	validPrices []*dto.PriceResponse,
) error {
	if len(phases) == 0 {
		return nil
	}

	// Create a map from price ID to price for quick lookup
	priceMap := lo.SliceToMap(validPrices, func(p *dto.PriceResponse) (string, *dto.PriceResponse) {
		return p.Price.ID, p
	})

	// Create plan response wrapper (reusing DTO conversion pattern from AddSubscriptionLineItem)
	planResponse := &dto.PlanResponse{Plan: plan}

	// Process each phase
	for i, phase := range phases {
		// Phase 0: record + extra line items were already created inside the subscription transaction
		// (before invoice generation) so that ADVANCE one-time charges appear in the opening invoice.
		// Nothing to do here for phase 0.
		if i == 0 {
			continue
		}

		// Create the phase in database
		if err := s.SubscriptionPhaseRepo.Create(ctx, phase); err != nil {
			return err
		}

		// Get corresponding phase request for additional data
		phaseReq := phaseRequests[i]

		// Validate all line item requests before creating them
		for _, priceResp := range validPrices {
			startDate := priceResp.Price.LineItemStart(phaseReq.StartDate)
			req := dto.CreateSubscriptionLineItemRequest{
				PriceID:             priceResp.Price.ID,
				SubscriptionPhaseID: lo.ToPtr(phase.ID),
				StartDate:           lo.ToPtr(startDate),
				EndDate:             phaseReq.EndDate,
			}
			if err := req.Validate(priceResp.Price, sub); err != nil {
				return err
			}
		}

		// Create line items from plan prices - reusing DTO's ToSubscriptionLineItem logic (same as AddSubscriptionLineItem)
		phaseLineItems := lo.Map(validPrices, func(priceResp *dto.PriceResponse, _ int) *subscription.SubscriptionLineItem {
			// Build line item params
			params := dto.LineItemParams{
				Subscription: &dto.SubscriptionResponse{Subscription: sub},
				Price:        priceResp,
				Plan:         planResponse,
				EntityType:   types.SubscriptionLineItemEntityTypePlan,
			}

			// Create request with phase dates
			startDate := priceResp.Price.LineItemStart(phaseReq.StartDate)

			req := dto.CreateSubscriptionLineItemRequest{
				PriceID:             priceResp.Price.ID,
				SubscriptionPhaseID: lo.ToPtr(phase.ID),
				StartDate:           lo.ToPtr(startDate),
				EndDate:             phaseReq.EndDate,
			}

			lineItem := req.ToSubscriptionLineItem(ctx, params)
			return lineItem
		})

		// Same price end date rule as the first phase
		phaseItemsToCreate := make([]*subscription.SubscriptionLineItem, 0, len(phaseLineItems))
		for _, item := range phaseLineItems {
			if priceEnd := priceMap[item.PriceID].Price.EndDate; priceEnd != nil {
				if !priceEnd.After(item.StartDate) {
					continue
				}
				if item.EndDate.IsZero() || priceEnd.Before(item.EndDate) {
					item.EndDate = *priceEnd
				}
			}
			phaseItemsToCreate = append(phaseItemsToCreate, item)
		}
		phaseLineItems = phaseItemsToCreate

		// Create original price to line item mapping before processing overrides
		// This captures the mapping before any price overrides change the PriceID
		phasePriceToLineItemMap := make(map[string]string)
		for _, item := range phaseLineItems {
			if item.PriceID != "" && item.ID != "" {
				phasePriceToLineItemMap[item.PriceID] = item.ID
			}
		}

		// Process phase-specific price overrides if present
		if len(phaseReq.OverrideLineItems) > 0 {
			if err := s.ProcessSubscriptionPriceOverrides(ctx, sub, phaseReq.OverrideLineItems, phaseLineItems, priceMap); err != nil {
				return err
			}
		}

		// Create phase line items in database
		for _, lineItem := range phaseLineItems {
			if err := s.SubscriptionLineItemRepo.Create(ctx, lineItem); err != nil {
				return err
			}
		}

		// Handle extra line items (e.g. one-time charges) and merge them into the
		// phasePriceToLineItemMap so LineItemCoupons can resolve them.
		if len(phaseReq.LineItems) > 0 {
			extraItems, err := s.createPhaseExtraLineItems(ctx, sub, phase, phaseReq)
			if err != nil {
				return err
			}
			for _, item := range extraItems {
				if item.PriceID != "" && item.ID != "" {
					phasePriceToLineItemMap[item.PriceID] = item.ID
				}
			}
		}

		// Handle phase coupons - transform simple coupons to SubscriptionCouponRequest format
		couponAssociationService := NewCouponAssociationService(s.ServiceParams)
		phaseCoupons, err := s.normalizePhaseCoupons(ctx, phaseReq, phase.ID, phasePriceToLineItemMap)
		if err != nil {
			return err
		}
		if len(phaseCoupons) > 0 {
			err := couponAssociationService.ApplyCouponsToSubscription(ctx, sub, phaseCoupons)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// normalizePhaseCoupons converts simple Coupons and LineItemCoupons from phase request to SubscriptionCouponRequest format
// Sets start/end dates from the phase dates
func (s *subscriptionService) normalizePhaseCoupons(
	ctx context.Context,
	phaseReq dto.SubscriptionPhaseCreateRequest,
	phaseID string,
	phasePriceToLineItemMap map[string]string,
) ([]dto.SubscriptionCouponRequest, error) {
	var subscriptionCoupons []dto.SubscriptionCouponRequest

	// Convert subscription-level coupons
	for _, couponID := range phaseReq.Coupons {
		if couponID != "" {
			subscriptionCoupons = append(subscriptionCoupons, dto.SubscriptionCouponRequest{
				CouponID:            couponID,
				SubscriptionPhaseID: lo.ToPtr(phaseID),
				StartDate:           phaseReq.StartDate,
				EndDate:             phaseReq.EndDate,
			})
		}
	}

	// Convert line item coupons - use phasePriceToLineItemMap to convert priceID to lineItemID
	for priceID, couponIDs := range phaseReq.LineItemCoupons {
		for _, couponID := range couponIDs {
			if couponID != "" {
				// Get lineItemID from the phase price mapping
				if lineItemID, exists := phasePriceToLineItemMap[priceID]; exists {
					subscriptionCoupons = append(subscriptionCoupons, dto.SubscriptionCouponRequest{
						CouponID:            couponID,
						LineItemID:          lo.ToPtr(lineItemID),
						SubscriptionPhaseID: lo.ToPtr(phaseID),
						StartDate:           phaseReq.StartDate,
						EndDate:             phaseReq.EndDate,
					})
				} else {
					// Log warning but continue processing other coupons
					s.Logger.Info(context.Background(), "phase coupon priceID not found in phase line items, skipping",
						"price_id", priceID,
						"coupon_id", couponID,
						"phase_id", phaseID)
				}
			}
		}
	}

	// Process new SubscriptionCoupons (preferred path)
	for _, input := range phaseReq.SubscriptionCoupons {
		if input.CouponCode == "" {
			continue
		}
		if err := input.Validate(); err != nil {
			return nil, err
		}
		c, err := s.CouponRepo.GetByCode(ctx, input.CouponCode)
		if err != nil {
			return nil, err
		}
		startDate := phaseReq.StartDate
		if input.StartDate != nil {
			startDate = *input.StartDate
		}
		var endDate *time.Time
		endDate = phaseReq.EndDate
		if input.EndDate != nil {
			endDate = input.EndDate
		}
		couponReq := dto.SubscriptionCouponRequest{
			CouponID:            c.ID,
			SubscriptionPhaseID: lo.ToPtr(phaseID),
			StartDate:           startDate,
			EndDate:             endDate,
		}
		if input.PriceID != nil {
			if lineItemID, exists := phasePriceToLineItemMap[*input.PriceID]; exists {
				couponReq.LineItemID = lo.ToPtr(lineItemID)
			} else {
				s.Logger.Info(ctx, "phase subscription_coupons price_id not found, skipping line-item targeting",
					"price_id", *input.PriceID,
					"coupon_code", input.CouponCode,
					"phase_id", phaseID)
			}
		}
		subscriptionCoupons = append(subscriptionCoupons, couponReq)
	}

	return subscriptionCoupons, nil
}

// createPhaseExtraLineItems creates extra line items defined in a phase request (e.g. one-time charges).
// start_date defaults to phase.StartDate when not provided.
// Returns the created line items so callers can merge them into coupon resolution maps.
func (s *subscriptionService) createPhaseExtraLineItems(
	ctx context.Context,
	sub *subscription.Subscription,
	phase *subscription.SubscriptionPhase,
	phaseReq dto.SubscriptionPhaseCreateRequest,
) ([]*subscription.SubscriptionLineItem, error) {
	var created []*subscription.SubscriptionLineItem
	for _, liReq := range phaseReq.LineItems {
		if liReq.StartDate == nil {
			liReq.StartDate = &phaseReq.StartDate
		}
		effectiveDate := *liReq.StartDate
		if effectiveDate.Before(phaseReq.StartDate) {
			return nil, ierr.NewError("line item start_date cannot be before phase start date").
				WithHint("start_date must be on or after the phase's start date.").
				WithReportableDetails(map[string]interface{}{
					"start_date":  effectiveDate,
					"phase_start": phaseReq.StartDate,
				}).
				Mark(ierr.ErrValidation)
		}
		if phaseReq.EndDate != nil && effectiveDate.After(lo.FromPtr(phaseReq.EndDate)) {
			return nil, ierr.NewError("line item start_date cannot be after phase end date").
				WithHint("start_date must be on or before the phase's end date when the phase has an end date.").
				WithReportableDetails(map[string]interface{}{
					"start_date": effectiveDate,
					"phase_end":  phaseReq.EndDate,
				}).
				Mark(ierr.ErrValidation)
		}

		liReq.SubscriptionPhaseID = lo.ToPtr(phase.ID)
		liReq.SkipEntitlementCheck = true

		li, err := s.addSubscriptionLineItem(ctx, sub.ID, liReq)
		if err != nil {
			return nil, err
		}
		if li != nil && li.SubscriptionLineItem != nil {
			created = append(created, li.SubscriptionLineItem)
		}
	}
	return created, nil
}

// processSubscriptionPriceOverrides handles creating subscription-scoped prices for overrides
func (s *subscriptionService) ProcessSubscriptionPriceOverrides(
	ctx context.Context,
	sub *subscription.Subscription,
	overrideRequests []dto.OverrideLineItemRequest,
	lineItems []*subscription.SubscriptionLineItem,
	priceMap map[string]*dto.PriceResponse,
) error {
	if len(overrideRequests) == 0 {
		return nil
	}

	s.Logger.Info(ctx, "processing price overrides for subscription",
		"subscription_id", sub.ID,
		"override_count", len(overrideRequests))

	// Create a map from price ID to line item for quick lookup
	lineItemsByPriceID := make(map[string]*subscription.SubscriptionLineItem)
	for _, item := range lineItems {
		lineItemsByPriceID[item.PriceID] = item
	}

	// Create price service instance
	priceService := NewPriceService(s.ServiceParams)

	// Process each override request
	for _, override := range overrideRequests {
		// Validate the override request with context
		if err := override.Validate(priceMap, lineItemsByPriceID, sub.PlanID); err != nil {
			return err
		}

		// Get the original price and line item
		originalPrice := priceMap[override.PriceID]
		lineItem := lineItemsByPriceID[override.PriceID]

		createPriceReq, err := buildOverridePriceRequest(originalPrice, override, sub.ID)
		if err != nil {
			return err
		}

		// Create the subscription-scoped price using price service
		overriddenPriceResp, err := priceService.CreatePrice(ctx, *createPriceReq)
		if err != nil {
			return err
		}

		// Update line item quantity if specified — zero resolves to min_quantity default.
		if override.Quantity != nil {
			lineItem.Quantity = price.ApplyQuantityDefault(*override.Quantity, originalPrice.Price)
		}

		// Update the line item to reference the new subscription-scoped price
		// Also update display name to match the new price (which preserves the original display name)
		lineItem.PriceID = overriddenPriceResp.ID
		lineItem.DisplayName = overriddenPriceResp.DisplayName

	}

	return nil
}

func buildOverridePriceRequest(originalPrice *dto.PriceResponse, override dto.OverrideLineItemRequest, subID string) (*dto.CreatePriceRequest, error) {
	// Determine target billing model (use override if provided, otherwise original)
	targetBillingModel := originalPrice.BillingModel
	if override.BillingModel != "" {
		targetBillingModel = override.BillingModel
	}

	// Create subscription-scoped price using price service
	// Always preserve the original price's display name and price unit type
	createPriceReq := dto.CreatePriceRequest{
		Currency:             originalPrice.Currency,
		EntityType:           types.PRICE_ENTITY_TYPE_SUBSCRIPTION,
		EntityID:             subID,
		Type:                 originalPrice.Type,
		BillingPeriod:        originalPrice.BillingPeriod,
		BillingPeriodCount:   originalPrice.BillingPeriodCount,
		BillingModel:         targetBillingModel,
		InvoiceCadence:       originalPrice.InvoiceCadence,
		TrialPeriodDays:      originalPrice.TrialPeriodDays,
		BucketSize:           lo.Ternary(override.BucketSize != "", override.BucketSize, originalPrice.BucketSize),
		MeterID:              originalPrice.MeterID,
		Description:          originalPrice.Description,
		Metadata:             originalPrice.Metadata,
		ParentPriceID:        originalPrice.GetRootPriceID(), // Always point to the root price ID
		DisplayName:          originalPrice.DisplayName,      // Preserve original price display name
		PriceUnitType:        originalPrice.PriceUnitType,    // Always copy from original (cannot be changed)
		ProductID:            originalPrice.ProductID,
		OverrideSource:       types.PriceOverrideSourceManual,
		SkipEntityValidation: true,
	}
	if override.BucketSize == dto.BucketSizeNone {
		createPriceReq.BucketSize = ""
	}

	// Handle PriceUnitConfig construction for CUSTOM price unit type
	var priceUnitConfig *dto.PriceUnitConfig
	if originalPrice.PriceUnitType == types.PRICE_UNIT_TYPE_CUSTOM {
		priceUnitConfig = &dto.PriceUnitConfig{
			PriceUnit: lo.FromPtr(originalPrice.PriceUnit), // Always use original price unit (cannot be changed)
		}
	}

	// Handle billing model-specific fields based on target billing model and price unit type
	switch targetBillingModel {
	case types.BILLING_MODEL_FLAT_FEE, types.BILLING_MODEL_PACKAGE:
		// Handle amount based on price unit type
		if originalPrice.PriceUnitType == types.PRICE_UNIT_TYPE_CUSTOM {
			// For CUSTOM price unit, amount is handled via PriceUnitConfig
			if override.PriceUnitAmount != nil {
				priceUnitConfig.Amount = override.PriceUnitAmount
			} else if originalPrice.PriceUnitAmount != nil {
				priceUnitConfig.Amount = originalPrice.PriceUnitAmount
			}
			createPriceReq.PriceUnitConfig = priceUnitConfig
		} else {
			// For FIAT price unit, use Amount
			if override.Amount != nil {
				createPriceReq.Amount = override.Amount
			} else {
				createPriceReq.Amount = lo.ToPtr(originalPrice.Amount)
			}
		}

		// Handle TransformQuantity for PACKAGE (applies to both FIAT and CUSTOM)
		if targetBillingModel == types.BILLING_MODEL_PACKAGE {
			if override.TransformQuantity != nil {
				createPriceReq.TransformQuantity = override.TransformQuantity
			} else if originalPrice.TransformQuantity != (price.JSONBTransformQuantity{}) {
				transformQuantity := price.TransformQuantity(originalPrice.TransformQuantity)
				createPriceReq.TransformQuantity = &transformQuantity
			}
		}

	case types.BILLING_MODEL_TIERED:
		// Handle tiers based on price unit type
		if originalPrice.PriceUnitType == types.PRICE_UNIT_TYPE_CUSTOM {
			// For CUSTOM price unit, tiers are handled via PriceUnitConfig
			if len(override.PriceUnitTiers) > 0 {
				priceUnitConfig.PriceUnitTiers = override.PriceUnitTiers
			} else if len(originalPrice.PriceUnitTiers) > 0 {
				priceUnitConfig.PriceUnitTiers = make([]dto.CreatePriceTier, len(originalPrice.PriceUnitTiers))
				for i, tier := range originalPrice.PriceUnitTiers {
					priceUnitConfig.PriceUnitTiers[i] = dto.CreatePriceTier{
						UpTo:              tier.UpTo,
						UnitAmount:        tier.UnitAmount,
						TransformQuantity: tier.TransformQuantity,
					}
					priceUnitConfig.PriceUnitTiers[i].FlatAmount = tier.FlatAmount
				}
			}
			createPriceReq.PriceUnitConfig = priceUnitConfig
		} else {
			// For FIAT price unit, use Tiers
			if len(override.Tiers) > 0 {
				createPriceReq.Tiers = override.Tiers
			} else if len(originalPrice.Tiers) > 0 {
				createPriceReq.Tiers = make([]dto.CreatePriceTier, len(originalPrice.Tiers))
				for i, tier := range originalPrice.Tiers {
					createPriceReq.Tiers[i] = dto.CreatePriceTier{
						UpTo:              tier.UpTo,
						UnitAmount:        tier.UnitAmount,
						TransformQuantity: tier.TransformQuantity,
					}
					createPriceReq.Tiers[i].FlatAmount = tier.FlatAmount
				}
			}
		}

		// Handle TierMode for both types
		if override.TierMode != "" {
			createPriceReq.TierMode = override.TierMode
		} else {
			createPriceReq.TierMode = originalPrice.TierMode
		}
	}

	return &createPriceReq, nil
}

// handleEntitlementProration calculates and creates prorated entitlements for calendar billing
func (s *subscriptionService) handleEntitlementProration(
	ctx context.Context,
	sub *subscription.Subscription,
) error {
	s.Logger.Info(ctx, "handling entitlement proration",
		"subscription_id", sub.ID,
		"plan_id", sub.PlanID,
		"billing_cycle", sub.BillingCycle,
		"start_date", sub.StartDate,
		"period_end", sub.CurrentPeriodEnd)

	// Get proration service
	prorationService := NewProrationService(s.ServiceParams)

	// Calculate entitlement proration
	prorationResult, err := prorationService.CalculateEntitlementProration(
		ctx,
		sub.PlanID,
		sub.CurrentPeriodStart,
		sub.CurrentPeriodEnd,
		sub.StartDate, // Proration date is the start date
		sub.Timezone,
		sub.BillingCycle,
		sub.BillingAnchor,
		sub.BillingPeriod,
		sub.BillingPeriodCount,
	)
	if err != nil {
		return ierr.WithError(err).
			WithHint("Failed to calculate entitlement proration").
			Mark(ierr.ErrSystem)
	}

	// Create prorated entitlements
	// For prorated subscriptions: start_date = current_period_start, end_date = current_period_end
	if err = prorationService.CreateProratedEntitlements(ctx, sub.ID, prorationResult, sub.CurrentPeriodStart, sub.CurrentPeriodEnd); err != nil {
		return ierr.WithError(err).
			WithHint("Failed to create prorated entitlements").
			Mark(ierr.ErrSystem)
	}

	s.Logger.Info(ctx, "entitlement proration completed",
		"subscription_id", sub.ID,
		"prorated_count", len(prorationResult.ProratedLimits),
		"coefficient", prorationResult.ProrationCoefficient.String())

	return nil
}

// loadActiveSubscription loads a subscription with its line items and rejects it
// unless it is active.
func loadActiveSubscription(ctx context.Context, sp ServiceParams, subscriptionID string) (*subscription.Subscription, error) {
	sub, lineItems, err := sp.SubRepo.GetWithLineItems(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}
	if sub.SubscriptionStatus != types.SubscriptionStatusActive {
		return nil, ierr.NewError("subscription is not active").
			WithHint("Only active subscriptions can be modified").
			WithReportableDetails(map[string]interface{}{
				"subscription_id": subscriptionID,
				"status":          sub.SubscriptionStatus,
			}).
			Mark(ierr.ErrValidation)
	}
	sub.LineItems = lineItems
	return sub, nil
}

func (s *subscriptionService) GetSubscription(ctx context.Context, id string) (*dto.SubscriptionResponse, error) {
	// Get sub with line items
	sub, lineItems, err := s.SubRepo.GetWithLineItems(ctx, id)
	if err != nil {
		return nil, err
	}

	response := &dto.SubscriptionResponse{
		Subscription: sub,
	}

	// if subscription pause status is not none, get all pauses
	if sub.PauseStatus != types.PauseStatusNone {
		pauses, err := s.SubRepo.ListPauses(ctx, id)
		if err != nil {
			return nil, err
		}
		response.Pauses = pauses
	}

	// expand plan
	planService := NewPlanService(s.ServiceParams)

	plan, err := planService.GetPlan(ctx, sub.PlanID)
	if err != nil {
		return nil, err
	}
	response.Plan = plan

	// expand customer
	customerService := NewCustomerService(s.ServiceParams)
	customer, err := customerService.GetCustomer(ctx, sub.CustomerID)
	if err != nil {
		return nil, err
	}
	response.Customer = customer

	// expand coupon associations
	couponAssociationService := NewCouponAssociationService(s.ServiceParams)
	couponFilter := types.NewCouponAssociationFilter()
	couponFilter.SubscriptionIDs = []string{id}
	couponAssociationsResponse, err := couponAssociationService.ListCouponAssociations(ctx, couponFilter)
	if err != nil {
		s.Logger.Error(ctx, "failed to get coupon associations for subscription",
			"subscription_id", id,
			"error", err)
	} else {
		response.CouponAssociations = couponAssociationsResponse.Items
	}

	// expand subscription phases
	subscriptionPhaseService := NewSubscriptionPhaseService(s.ServiceParams)
	phaseFilter := types.NewNoLimitSubscriptionPhaseFilter()
	phaseFilter.SubscriptionIDs = []string{id}
	phasesResponse, err := subscriptionPhaseService.GetSubscriptionPhases(ctx, phaseFilter)
	if err != nil {
		s.Logger.Error(ctx, "failed to get subscription phases for subscription",
			"subscription_id", id,
			"error", err)
	} else {
		response.Phases = phasesResponse.Items
	}

	// expand price for subscription line items
	priceIds := lo.Map(lineItems, func(item *subscription.SubscriptionLineItem, _ int) string {
		return item.PriceID
	})
	priceService := NewPriceService(s.ServiceParams)
	priceFilter := types.NewNoLimitPriceFilter().
		WithPriceIDs(priceIds).
		WithAllowExpiredPrices(true)
	prices, err := priceService.GetPrices(ctx, priceFilter)
	if err != nil {
		return nil, err
	}

	priceMap := make(map[string]*price.Price)
	for _, price := range prices.Items {
		priceMap[price.ID] = price.Price
	}

	for _, lineItem := range sub.LineItems {
		lineItem.Price = priceMap[lineItem.PriceID]
	}

	// expand credit grants
	creditGrantService := NewCreditGrantService(s.ServiceParams)
	creditGrantsResponse, err := creditGrantService.GetCreditGrantsBySubscription(ctx, id)
	if err != nil {
		s.Logger.Error(ctx, "failed to get credit grants for subscription",
			"subscription_id", id,
			"error", err)
		return nil, err
	}
	response.CreditGrants = creditGrantsResponse.Items

	return response, nil
}

// GetSubscriptionV2 retrieves a subscription with optional expanded fields based on expand parameter
func (s *subscriptionService) GetSubscriptionV2(ctx context.Context, id string, expand types.Expand) (*dto.SubscriptionResponseV2, error) {
	// Validate expand parameters
	if !expand.IsEmpty() {
		if err := expand.Validate(types.SubscriptionExpandConfig); err != nil {
			return nil, err
		}
	}

	// Determine if we need to fetch line items
	needsLineItems := expand.Has(types.ExpandSubscriptionLineItems) || expand.Has(types.ExpandPrices)

	var sub *subscription.Subscription
	var lineItems []*subscription.SubscriptionLineItem
	var err error

	if needsLineItems {
		sub, lineItems, err = s.SubRepo.GetWithLineItems(ctx, id)
	} else {
		sub, err = s.SubRepo.Get(ctx, id)
	}
	if err != nil {
		return nil, err
	}

	response := &dto.SubscriptionResponseV2{
		Subscription: sub,
	}

	// Compare sub.SyncedPriceSequence against the plan's current max
	// prices.sequence — when the sub is behind, plan-price changes have not
	// yet been reconciled into this sub's line items.
	if sub.PlanID != "" {
		currentPlanSeq, seqErr := s.PlanPriceSyncRepo.CurrentPlanSequence(ctx, sub.PlanID)
		if seqErr != nil {
			s.Logger.Error(ctx, "failed to fetch current plan sequence for out-of-sync flag",
				"subscription_id", id,
				"plan_id", sub.PlanID,
				"error", seqErr)
		} else {
			response.PlanPricesOutOfSync = sub.SyncedPriceSequence < currentPlanSeq
		}
	}

	// Expand pauses if subscription has pause status
	if sub.PauseStatus != types.PauseStatusNone {
		pauses, err := s.SubRepo.ListPauses(ctx, id)
		if err != nil {
			return nil, err
		}
		response.Pauses = pauses
	}

	// Conditionally expand plan
	if expand.Has(types.ExpandPlan) {
		planService := NewPlanService(s.ServiceParams)
		planFilter := types.NewNoLimitPlanFilter()
		planFilter.PlanIDs = []string{sub.PlanID}

		// Build expand string for plan based on nested expand parameters
		// Only include prices if explicitly requested via expand=plan.prices
		// Note: expand=prices alone should NOT expand prices in the plan, only in line items
		if expand.GetNested(types.ExpandPlan).Has(types.ExpandPrices) {
			planFilter.Expand = lo.ToPtr(string(types.ExpandPrices))
		}

		plansResponse, err := planService.GetPlans(ctx, planFilter)
		if err != nil {
			return nil, err
		}
		if len(plansResponse.Items) > 0 {
			response.Plan = plansResponse.Items[0]
		}
	}

	// Conditionally expand customer
	if expand.Has(types.ExpandCustomer) {
		customerService := NewCustomerService(s.ServiceParams)
		customer, err := customerService.GetCustomer(ctx, sub.CustomerID)
		if err != nil {
			return nil, err
		}
		response.Customer = customer
	}

	if expand.Has(types.ExpandCommitments) {
		commitments, err := NewCommitmentService(s.ServiceParams).List(ctx, commitment.NewSubscriptionFilter(id))
		if err != nil {
			return nil, err
		}
		response.Commitments = commitments.Items
	}

	// Conditionally expand line items with prices
	if expand.Has(types.ExpandSubscriptionLineItems) && len(lineItems) > 0 {
		lineItemResponses := make([]*dto.SubscriptionLineItemResponse, len(lineItems))

		// Check if we need to expand prices within line items
		shouldExpandPrices := expand.Has(types.ExpandPrices) ||
			expand.GetNested(types.ExpandSubscriptionLineItems).Has(types.ExpandPrices)

		if shouldExpandPrices {
			// Get all prices in bulk
			priceIds := lo.Map(lineItems, func(item *subscription.SubscriptionLineItem, _ int) string {
				return item.PriceID
			})
			priceService := NewPriceService(s.ServiceParams)
			priceFilter := types.NewNoLimitPriceFilter().
				WithPriceIDs(priceIds).
				WithAllowExpiredPrices(true)
			prices, err := priceService.GetPrices(ctx, priceFilter)
			if err != nil {
				return nil, err
			}

			priceMap := make(map[string]*dto.PriceResponse)
			for _, p := range prices.Items {
				priceMap[p.ID] = p
			}

			for i, lineItem := range lineItems {
				lineItemResponses[i] = &dto.SubscriptionLineItemResponse{
					SubscriptionLineItem: lineItem,
					Price:                priceMap[lineItem.PriceID],
				}
			}
		} else {
			// Just include line items without price expansion
			for i, lineItem := range lineItems {
				lineItemResponses[i] = &dto.SubscriptionLineItemResponse{
					SubscriptionLineItem: lineItem,
				}
			}
		}

		response.LineItems = lineItemResponses
	}

	return response, nil
}

// naturalPeriodEnd returns the current period's end at the regular billing boundary, ignoring cancellation.
func (s *subscriptionService) naturalPeriodEnd(sub *subscription.Subscription) (time.Time, error) {
	return types.NextBillingDate(&types.NextBillingDateParams{
		CurrentPeriodStart:  sub.CurrentPeriodStart,
		BillingAnchor:       sub.BillingAnchor,
		Unit:                sub.BillingPeriodCount,
		Period:              sub.BillingPeriod,
		SubscriptionEndDate: nil,
		Timezone:            sub.Timezone,
	})
}

// UpdateSubscription updates a subscription with the provided request
func (s *subscriptionService) UpdateSubscription(ctx context.Context, subscriptionID string, req dto.UpdateSubscriptionRequest) (*dto.SubscriptionResponse, error) {
	logger := s.Logger.With(
		"subscription_id", subscriptionID,
	)

	logger.Info(ctx, "updating subscription")

	// Validate the request before any DB reads
	if err := req.Validate(); err != nil {
		return nil, err
	}

	// Get the current subscription
	subscription, err := s.SubRepo.Get(ctx, subscriptionID)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to retrieve subscription").
			Mark(ierr.ErrDatabase)
	}
	// parent_subscription_id can only be changed on standalone subscriptions.
	if req.ParentSubscriptionID != nil && lo.FromPtr(req.ParentSubscriptionID) != "" &&
		subscription.SubscriptionType != types.SubscriptionTypeStandalone {
		return nil, ierr.NewError("parent_subscription_id can only be set on standalone subscriptions").
			WithHint("Convert the subscription to standalone before assigning a parent").
			WithReportableDetails(map[string]interface{}{
				"subscription_id":   subscriptionID,
				"subscription_type": subscription.SubscriptionType,
			}).
			Mark(ierr.ErrInvalidOperation)
	}

	// Handle parent_subscription_id: omit = unchanged, "" = clear, non-empty = set (validate exists and active)
	if req.ParentSubscriptionID != nil {
		if lo.FromPtr(req.ParentSubscriptionID) == "" {
			subscription.ParentSubscriptionID = nil
		} else {
			if lo.FromPtr(req.ParentSubscriptionID) == subscriptionID {
				return nil, ierr.NewError("subscription cannot be its own parent").
					WithHint("parent_subscription_id must be a different subscription ID").
					WithReportableDetails(map[string]interface{}{"subscription_id": subscriptionID}).
					Mark(ierr.ErrValidation)
			}
			parentSub, err := s.SubRepo.Get(ctx, lo.FromPtr(req.ParentSubscriptionID))
			if err != nil {
				return nil, err
			}
			if parentSub.SubscriptionStatus != types.SubscriptionStatusActive {
				return nil, ierr.NewError("parent subscription must be active").
					WithHint("The parent subscription must be active").
					WithReportableDetails(map[string]interface{}{"parent_subscription_id": *req.ParentSubscriptionID, "subscription_status": parentSub.SubscriptionStatus}).
					Mark(ierr.ErrValidation)
			}
			subscription.ParentSubscriptionID = req.ParentSubscriptionID
		}
	}

	// A Flexprice pause ends only through resume or cancel, which settle its invoices.
	if req.Status != "" && req.Status != subscription.SubscriptionStatus && subscription.ActivePauseID != nil {
		return nil, ierr.NewError("cannot change the status of a paused subscription").
			WithHint("Resume or cancel the subscription instead").
			WithReportableDetails(map[string]interface{}{
				"subscription_id":     subscriptionID,
				"subscription_status": subscription.SubscriptionStatus,
				"requested_status":    req.Status,
			}).
			Mark(ierr.ErrValidation)
	}

	// Update fields from request
	if req.Status != "" {
		subscription.SubscriptionStatus = req.Status
	}

	if req.CancelAt != nil {
		// Reject cancel_at at/before period start: it would invert the stored period.
		if !req.CancelAt.After(subscription.CurrentPeriodStart) {
			return nil, ierr.NewError("cancel_at must be after current period start").
				WithHint("cancel_at cannot be at or before the current period start; it would leave the subscription with an inverted billing period").
				WithReportableDetails(map[string]interface{}{
					"cancel_at":            req.CancelAt.UTC().Format(time.RFC3339),
					"current_period_start": subscription.CurrentPeriodStart.UTC().Format(time.RFC3339),
				}).
				Mark(ierr.ErrValidation)
		}
		subscription.CancelAt = req.CancelAt
		subscription.EndDate = req.CancelAt
		// End the period at the earlier of the natural boundary and cancel_at (recomputed, not
		// just shortened, so a later cancel_at isn't left at a stale earlier value).
		naturalEnd, err := s.naturalPeriodEnd(subscription)
		if err != nil {
			return nil, err
		}
		if req.CancelAt.Before(naturalEnd) {
			subscription.CurrentPeriodEnd = *req.CancelAt
		} else {
			subscription.CurrentPeriodEnd = naturalEnd
		}
	}

	if req.ProrationBehavior != nil {
		subscription.ProrationBehavior = *req.ProrationBehavior
	}

	if req.Settings != nil {
		subscription.Settings = dto.MergeSettingsOverride(subscription.Settings, req.Settings)
	}

	// req.Validate has checked the payment terms.
	if paymentTerms, _ := types.ResolvePaymentTerms(nil, req.PaymentTermsType, req.PaymentTermsDays); paymentTerms != nil {
		subscription.PaymentTermsType, subscription.PaymentTermsDays = paymentTerms.Parts()
	}

	if req.CancelAtPeriodEnd != nil {
		subscription.CancelAtPeriodEnd = *req.CancelAtPeriodEnd
		// Explicit false with no cancel_at clears a pending cancellation; gated on an existing
		// CancelAt so an unrelated fixed-term end_date is left untouched.
		if !*req.CancelAtPeriodEnd && req.CancelAt == nil && subscription.CancelAt != nil {
			subscription.CancelAt = nil
			subscription.EndDate = nil
			naturalEnd, err := s.naturalPeriodEnd(subscription)
			if err != nil {
				return nil, err
			}
			subscription.CurrentPeriodEnd = naturalEnd
		}
	}

	// Update the subscription in the database
	err = s.SubRepo.Update(ctx, subscription)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to update subscription").
			Mark(ierr.ErrDatabase)
	}

	logger.Info(ctx, "successfully updated subscription")

	s.publishSystemEvent(ctx, types.WebhookEventSubscriptionUpdated, subscription.ID)

	// Return the updated subscription
	return s.GetSubscription(ctx, subscriptionID)
}

// CancelSubscription provides enhanced cancellation with proration support
func (s *subscriptionService) CancelSubscription(
	ctx context.Context,
	subscriptionID string,
	req *dto.CancelSubscriptionRequest,
) (*dto.CancelSubscriptionResponse, error) {
	logger := s.Logger.With(
		"subscription_id", subscriptionID,
		"cancellation_type", string(req.CancellationType),
		"reason", req.Reason,
	)

	logger.Info(ctx, "processing enhanced subscription cancellation")

	// Step 1: Validate request
	if err := req.Validate(); err != nil {
		return nil, err
	}

	// Step 2: Get subscription with line items
	subscription, lineItems, err := s.SubRepo.GetWithLineItems(ctx, subscriptionID)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to retrieve subscription").
			Mark(ierr.ErrDatabase)
	}

	// Step 3: Validate subscription state
	// Reject cancellation of draft subscriptions
	if err := s.validateNotDraftSubscription(subscription, "cancellation"); err != nil {
		return nil, err
	}

	if subscription.SubscriptionStatus == types.SubscriptionStatusCancelled {
		return nil, ierr.NewError("subscription is already cancelled").
			WithHint("The subscription is already cancelled").
			WithReportableDetails(map[string]interface{}{
				"subscription_id": subscriptionID,
			}).
			Mark(ierr.ErrValidation)
	}

	if subscription.SubscriptionType == types.SubscriptionTypeInherited {
		return nil, ierr.NewError("inherited subscription cannot be cancelled directly").
			WithHint("Cancel the parent subscription instead; inherited subscriptions follow the parent lifecycle").
			WithReportableDetails(map[string]interface{}{
				"subscription_id": subscriptionID,
			}).
			Mark(ierr.ErrValidation)
	}

	// A paused subscription already holds its auto-cancel, so it can only be cancelled immediately.
	// Its open draft is billed up to now over the active stretches, and the pause settles the
	// paused time of advance fixed charges when that invoice is finalized.
	isPaused := subscription.SubscriptionStatus == types.SubscriptionStatusPaused
	if isPaused {
		if req.CancellationType != types.CancellationTypeImmediate {
			return nil, ierr.NewError("a paused subscription can only be cancelled immediately").
				WithHint("Cancel the subscription immediately, or resume it before scheduling the cancellation").
				WithReportableDetails(map[string]interface{}{
					"subscription_id":   subscriptionID,
					"cancellation_type": req.CancellationType,
				}).
				Mark(ierr.ErrValidation)
		}
		req.ProrationBehavior = types.ProrationBehaviorNone
		req.CancelImmediatelyInvoicePolicy = types.CancelImmediatelyInvoicePolicyGenerateInvoice
	}

	// cancel_at must be after period start (covers scheduled_date too, which shortens the period to it).
	if (req.CancellationType == types.CancellationTypeImmediate ||
		req.CancellationType == types.CancellationTypeScheduledDate) && req.CancelAt != nil {
		if !req.CancelAt.After(subscription.CurrentPeriodStart) {
			return nil, ierr.NewError("cancel_at must be after current period start").
				WithHint("Backdated cancellation is not allowed at or before the current period start").
				WithReportableDetails(map[string]interface{}{
					"cancel_at":            req.CancelAt.UTC().Format(time.RFC3339),
					"current_period_start": subscription.CurrentPeriodStart.UTC().Format(time.RFC3339),
				}).
				Mark(ierr.ErrValidation)
		}
	}

	// Step 3b: Guard against double-scheduling
	// Both end_of_period and scheduled_date use cancel_at to set the cancellation date.
	// Reject if one is already in place to prevent silent overwrites.
	if req.CancellationType == types.CancellationTypeScheduledDate ||
		req.CancellationType == types.CancellationTypeEndOfPeriod {
		if subscription.CancelAt != nil {
			return nil, ierr.NewError("subscription is already scheduled to cancel").
				WithHint("The subscription already has a scheduled cancellation. Cancel the existing schedule before setting a new one.").
				WithReportableDetails(map[string]interface{}{
					"subscription_id":    subscriptionID,
					"existing_cancel_at": subscription.CancelAt.Format(time.RFC3339),
				}).
				Mark(ierr.ErrValidation)
		}
	}

	// Step 4: Determine effective cancellation date
	effectiveDate, err := s.determineEffectiveDate(subscription, req.CancellationType, req.CancelAt)
	if err != nil {
		return nil, err
	}
	// Past its grace period a paused subscription is already being cancelled at its auto-cancel date.
	if isPaused && subscription.CancelAt != nil && effectiveDate.After(*subscription.CancelAt) {
		return nil, ierr.NewError("the paused subscription's grace period has ended").
			WithHint("The subscription is cancelled at the end of its pause grace period, so it cannot be cancelled after that").
			WithReportableDetails(map[string]interface{}{
				"subscription_id": subscriptionID,
				"auto_cancel_at":  subscription.CancelAt.UTC().Format(time.RFC3339),
				"cancel_at":       effectiveDate.UTC().Format(time.RFC3339),
			}).
			Mark(ierr.ErrValidation)
	}

	// Built before the cancellation mutates the subscription. The immediate-cancellation key is
	// derived from the current period precisely because effectiveDate is clock.Now(), and
	// updateSubscriptionForCancellation now closes CurrentPeriodEnd at that same effectiveDate —
	// deriving the key afterwards would make it differ on every retry and could double-credit.
	prorationCreditKey := s.buildCancellationProrationKey(subscription, req, effectiveDate)

	var prorationDetails []dto.ProrationDetail
	var cancelledGroupedChildIDs []string
	totalCreditAmount := decimal.Zero

	// Trialing subscriptions have not been charged yet, so generating a
	// non-zero invoice on cancellation is incorrect — skip invoice creation.
	isTrialing := subscription.SubscriptionStatus == types.SubscriptionStatusTrialing

	// Scheduled cancellations stay active until the period ends; the rollover declares cancelled then.
	if req.CancellationType == types.CancellationTypeImmediate {
		ctx = activity.WithAction(ctx, subscriptionID, activity.SubscriptionCancelled)
	}
	// Step 5: Execute in transaction
	err = s.DB.WithTx(ctx, func(ctx context.Context) error {

		// Step 6: Calculate proration using unified function
		// Trialing subscriptions have not been charged yet, so proration is not applicable.
		if req.ProrationBehavior == types.ProrationBehaviorCreateProrations && !isTrialing {
			prorationService := NewProrationService(s.ServiceParams)
			prorationResult, err := prorationService.CalculateSubscriptionCancellationProration(
				ctx, subscription, lineItems, req.CancellationType, effectiveDate, req.Reason, req.ProrationBehavior)
			if err != nil {
				return err
			}

			// Convert proration result to response format
			prorationDetails, totalCreditAmount = s.convertProrationResultToDetails(prorationResult)
		}

		// Default to skip (no final invoice) when policy is empty; only generate when explicitly requested
		invoicePolicy := req.CancelImmediatelyInvoicePolicy
		if invoicePolicy == "" {
			invoicePolicy = types.CancelImmediatelyInvoicePolicySkip
		}
		// Scheduled cancellations (end_of_period and scheduled_date) do not generate an
		// immediate invoice — billing continues until the effective date.
		isScheduled := req.CancellationType == types.CancellationTypeEndOfPeriod ||
			req.CancellationType == types.CancellationTypeScheduledDate
		shouldCreateInvoice := !isScheduled &&
			invoicePolicy == types.CancelImmediatelyInvoicePolicyGenerateInvoice
		// Commitments end before the final invoice is built, so it carries their prorated true-up. A billing-terms
		// settlement goes on its own invoice instead.
		if req.CancellationType == types.CancellationTypeImmediate {
			if err := NewCommitmentService(s.ServiceParams).TerminateForSubscription(ctx, subscription.ID, effectiveDate); err != nil {
				return err
			}
		}
		invoiceService := NewInvoiceService(s.ServiceParams)
		// A cancel that ends the period early would leave its open draft behind, so the draft becomes
		// the cancel invoice, is voided (refunding its applied credits), or moves to the cancel date.
		switch {
		case req.CancellationType == types.CancellationTypeImmediate && shouldCreateInvoice:
			_, err = invoiceService.MoveCycleDraft(ctx, subscription, effectiveDate, types.InvoiceBillingReasonProration)
		case req.CancellationType == types.CancellationTypeImmediate:
			err = invoiceService.VoidCycleDraft(ctx, subscription)
		case req.CancellationType == types.CancellationTypeScheduledDate && effectiveDate.Before(subscription.CurrentPeriodEnd):
			_, err = invoiceService.MoveCycleDraft(ctx, subscription, effectiveDate, types.InvoiceBillingReasonSubscriptionCycle)
		}
		if err != nil {
			return err
		}
		if shouldCreateInvoice {
			paymentParams := dto.NewPaymentParametersFromSubscription(subscription.CollectionMethod, subscription.PaymentBehavior, subscription.GatewayPaymentMethodID)
			paymentParams = paymentParams.NormalizePaymentParameters()
			inv, _, err := invoiceService.CreateSubscriptionInvoice(ctx, &dto.CreateSubscriptionInvoiceRequest{
				SubscriptionID: subscription.ID,
				PeriodStart:    subscription.CurrentPeriodStart,
				PeriodEnd:      effectiveDate,
				ReferencePoint: types.ReferencePointCancel,
			}, paymentParams, types.InvoiceFlowCancel, false)
			if err != nil {
				return err
			}

			if inv != nil {
				s.Logger.Info(ctx, "created invoice for subscription",
					"subscription_id", subscription.ID,
					"invoice_id", inv.ID)
			}

		}

		// Step 6.5: Capture original state BEFORE modification (for scheduled cancellations)
		var originalState *subscriptionOriginalState
		if req.CancellationType == types.CancellationTypeEndOfPeriod ||
			req.CancellationType == types.CancellationTypeScheduledDate {
			originalState = &subscriptionOriginalState{
				CancelAtPeriodEnd:        subscription.CancelAtPeriodEnd,
				CancelAt:                 subscription.CancelAt,
				EndDate:                  subscription.EndDate,
				OriginalCurrentPeriodEnd: subscription.CurrentPeriodEnd,
			}
		}

		// The pause ends with the subscription.
		if isPaused {
			if subscription.ActivePauseID != nil {
				pause, err := s.SubRepo.GetPause(ctx, *subscription.ActivePauseID)
				if err != nil {
					return err
				}
				pause.PauseStatus = types.PauseStatusCompleted
				pause.UpdatedBy = types.GetUserID(ctx)
				if err := s.SubRepo.UpdatePause(ctx, pause); err != nil {
					return err
				}
			}
			subscription.PauseStatus = types.PauseStatusNone
			subscription.ActivePauseID = nil
			// The pause's auto-cancel is replaced by this cancellation.
			if err := s.cancelAllPendingSchedules(ctx, subscription.ID); err != nil {
				return err
			}
		}

		// Step 7: Update subscription status
		err = s.updateSubscriptionForCancellation(ctx, subscription, req.CancellationType, effectiveDate, req.Reason)
		if err != nil {
			return err
		}

		if err := s.CascadeCancelToInheritedSubscriptions(ctx, subscription); err != nil {
			return err
		}

		groupedChildren, err := s.CascadeCancelToGroupedInvoicingSubscriptions(ctx, subscription)
		if err != nil {
			return err
		}
		for _, child := range groupedChildren {
			cancelledGroupedChildIDs = append(cancelledGroupedChildIDs, child.ID)
		}

		// Step 7a/7b/8: Terminate addon associations, addon/plan line items, and credit grants.
		// Only done here for immediate cancellations. For end_of_period/scheduled_date, this is
		// deferred to the point where the cancellation actually fires (processSubscriptionPeriod's
		// period-rollover loop) so that reverting a pending schedule never leaves these resources
		// terminated while the subscription itself is active again.
		if req.CancellationType == types.CancellationTypeImmediate {
			if err := s.TerminateSubscriptionResources(ctx, dto.TerminateSubscriptionResourcesRequest{
				SubscriptionID:     subscription.ID,
				EffectiveDate:      effectiveDate,
				CancellationReason: req.Reason,
			}); err != nil {
				return err
			}
		}

		// Step 7c: Handle scheduling for future cancellations (end_of_period and scheduled_date)
		if req.CancellationType == types.CancellationTypeEndOfPeriod ||
			req.CancellationType == types.CancellationTypeScheduledDate {
			// Cancel all pending schedules (especially plan changes) before creating cancellation schedule
			if err := s.cancelAllPendingSchedules(ctx, subscription.ID); err != nil {
				logger.Error(ctx, "failed to cancel pending schedules", "error", err)
			}

			// Create the cancellation schedule with original state
			if err := s.createCancellationSchedule(ctx, subscription, req, effectiveDate, originalState); err != nil {
				logger.Error(ctx, "failed to create cancellation schedule", "error", err)
			}
		}

		// Step 9: Top up wallet for proration credit (only if there's a credit amount)
		if totalCreditAmount.GreaterThan(decimal.Zero) && !req.SkipProrationWalletCredit {
			walletService := NewWalletService(s.ServiceParams)
			_, err = walletService.TopUpWalletForProratedCharge(ctx, subscription.GetInvoicingCustomerID(), totalCreditAmount.Abs(), subscription.Currency, prorationCreditKey)
			if err != nil {
				return err
			}
		}

		return nil
	})

	if err != nil {
		logger.Error(ctx, "failed to process cancellation", "error", err)
		// Returned unwrapped: re-marking as ErrDatabase stacks a 500 mark on top of the
		// inner mark (e.g. ErrAlreadyExists → 409) and the resolved status becomes random.
		return nil, err
	}
	NotifySubscriptionChanged(ctx, s.ServiceParams, subscription.ID)
	for _, childID := range cancelledGroupedChildIDs {
		NotifySubscriptionChanged(ctx, s.ServiceParams, childID)
	}

	if !req.SuppressWebhook {
		// Step 10: Publish events
		s.publishCancellationEvents(ctx, subscription, req.CancellationType)
		for _, childID := range cancelledGroupedChildIDs {
			s.publishSystemEvent(ctx, types.WebhookEventSubscriptionUpdated, childID)
			s.publishSystemEvent(ctx, types.WebhookEventSubscriptionCancelled, childID)
		}
	}

	// Gated on the resulting status, not the request's cancellation type: only an immediate
	// cancellation sets Cancelled here. end_of_period and scheduled_date leave the subscription
	// active, and their flush starts when the cancellation actually fires.
	s.StartMarketplaceFlushOnCancellation(ctx, subscription)

	// Step 11: Build response
	response := &dto.CancelSubscriptionResponse{
		SubscriptionID:    subscription.ID,
		CancellationType:  req.CancellationType,
		EffectiveDate:     effectiveDate,
		Status:            subscription.SubscriptionStatus,
		Reason:            req.Reason,
		ProrationDetails:  prorationDetails,
		TotalCreditAmount: totalCreditAmount,
		ProcessedAt:       clock.Now(),
	}

	// Note: Proration invoice is no longer created during cancellation

	// Generate user-friendly message
	response.Message = s.generateCancellationMessage(req.CancellationType, effectiveDate, totalCreditAmount)

	logger.Info(ctx, "subscription cancellation completed successfully",
		"effective_date", effectiveDate,
		"total_credit_amount", totalCreditAmount.String(),
		"proration_items", len(prorationDetails))

	return response, nil
}

func (s *subscriptionService) ListSubscriptions(ctx context.Context, filter *types.SubscriptionFilter) (*dto.ListSubscriptionsResponse, error) {
	s.Logger.Debug(ctx, "starting ListSubscriptions",
		"filter", filter,
		"tenant_id", types.GetTenantID(ctx),
		"environment_id", types.GetEnvironmentID(ctx))

	planService := NewPlanService(s.ServiceParams)

	if filter == nil {
		s.Logger.Debug(ctx, "filter is nil, creating new subscription filter")
		filter = types.NewSubscriptionFilter()
	}

	if filter.GetLimit() == 0 {
		s.Logger.Debug(ctx, "filter limit is 0, setting default limit", "default_limit", types.GetDefaultFilter().Limit)
		filter.Limit = lo.ToPtr(types.GetDefaultFilter().Limit)
	}

	if filter.QueryFilter == nil {
		s.Logger.Debug(ctx, "filter.QueryFilter is nil, creating default query filter")
		filter.QueryFilter = types.NewDefaultQueryFilter()
	}

	// Validate expand fields
	expand := filter.GetExpand()
	if err := expand.Validate(types.SubscriptionExpandConfig); err != nil {
		return nil, err
	}

	// Back-fill deprecated WithLineItems from expand so both request styles
	// eager-load line items in the repository query.
	if expand.Has(types.ExpandSubscriptionLineItems) {
		filter.WithLineItems = true
	}

	// Coupon associations used to be eager-loaded together with line items, so keep
	// them coupled here to preserve behaviour for every existing caller. Only
	// GetSubscriptionsForCustomer, which never surfaces them, opts out.
	if filter.WithLineItems || expand.Has(types.ExpandCouponAssociations) {
		filter.WithCouponAssociations = true
	}

	// Resolve external customer ID to internal customer ID if provided
	if filter.ExternalCustomerID != "" {
		s.Logger.Debug(ctx, "resolving external customer ID",
			"external_customer_id", filter.ExternalCustomerID)

		customer, err := s.CustomerRepo.GetByLookupKey(ctx, filter.ExternalCustomerID)
		if err != nil {
			s.Logger.Error(ctx, "failed to resolve external customer ID",
				"error", err,
				"external_customer_id", filter.ExternalCustomerID)
			return nil, ierr.WithError(err).
				WithHintf("Customer with external ID '%s' not found", filter.ExternalCustomerID).
				WithReportableDetails(map[string]interface{}{
					"external_customer_id": filter.ExternalCustomerID,
				}).
				Mark(ierr.ErrNotFound)
		}

		// Set the resolved customer ID and clear the external customer ID
		filter.CustomerID = customer.ID
		filter.ExternalCustomerID = "" // Clear to avoid confusion

		s.Logger.Debug(ctx, "resolved external customer ID to internal customer ID",
			"external_customer_id", filter.ExternalCustomerID,
			"customer_id", customer.ID)
	}

	s.Logger.Debug(ctx, "calling SubRepo.List",
		"final_filter", filter,
		"limit", filter.GetLimit(),
		"offset", filter.GetOffset())

	subscriptions, err := s.SubRepo.List(ctx, filter)
	if err != nil {
		s.Logger.Error(ctx, "failed to list subscriptions from repository", "error", err, "filter", filter)
		return nil, err
	}

	count, err := s.SubRepo.Count(ctx, filter)
	if err != nil {
		s.Logger.Error(ctx, "failed to count subscriptions from repository", "error", err, "filter", filter)
		return nil, err
	}

	response := &dto.ListSubscriptionsResponse{
		Items: make([]*dto.SubscriptionResponse, len(subscriptions)),
		Pagination: types.NewPaginationResponse(
			count,
			filter.GetLimit(),
			filter.GetOffset(),
		),
	}

	// Nothing else to do when the page is empty — every expansion below (plans,
	// customers, line-item meters, entitlements) iterates over subscriptions.
	// Skip the whole block so the endpoint returns immediately for the "no subs
	// yet" tenant case.
	if len(subscriptions) == 0 {
		return response, nil
	}

	// Collect unique plan IDs
	planIDMap := make(map[string]*dto.PlanResponse, 0)
	for _, sub := range subscriptions {
		if sub.PlanID == "" {
			s.Logger.Info(ctx, "subscription has empty plan_id", "subscription_id", sub.ID)
		}
		planIDMap[sub.PlanID] = nil
	}

	uniquePlanIDs := lo.Keys(planIDMap)
	s.Logger.Debug(ctx, "collected unique plan IDs",
		"unique_plan_count", len(uniquePlanIDs),
		"plan_ids", uniquePlanIDs)

	// Get plans in bulk. Drop empty plan IDs (subs with plan_id="" still land as an ""
	// key in planIDMap above) and skip the fetch entirely when none remain — otherwise
	// the repo's `if len(PlanIDs) > 0` guard would treat an empty slice as "no filter"
	// and load every plan in the tenant/env unpaginated. A `[""]` slice would instead
	// fire a wasted `WHERE id IN ('')` query.
	validPlanIDs := lo.Compact(uniquePlanIDs)
	if len(validPlanIDs) > 0 {
		planFilter := types.NewNoLimitPlanFilter()
		planFilter.PlanIDs = validPlanIDs
		if filter != nil && filter.Expand != nil {
			s.Logger.Debug(ctx, "passing expand filters to plan service", "expand", filter.Expand)
			planFilter.Expand = filter.Expand // pass on the filters to next layer
		}

		planResponse, err := planService.GetPlans(ctx, planFilter)
		if err != nil {
			s.Logger.Error(ctx, "failed to get plans from plan service",
				"error", err,
				"plan_filter", planFilter,
				"plan_ids", validPlanIDs)
			return nil, err
		}

		// Build plan map for quick lookup
		for _, plan := range planResponse.Items {
			if plan.Plan == nil {
				s.Logger.Info(ctx, "plan response has nil Plan field", "plan_response", plan)
				continue
			}
			planIDMap[plan.Plan.ID] = plan
		}
	}

	// Get customers in bulk if customer expansion is requested
	var customerIDMap map[string]*dto.CustomerResponse
	if filter.Expand != nil && filter.GetExpand().Has(types.ExpandCustomer) {
		customerIDMap = make(map[string]*dto.CustomerResponse, 0)
		for _, sub := range subscriptions {
			if sub.CustomerID == "" {
				s.Logger.Info(ctx, "subscription has empty customer_id", "subscription_id", sub.ID)
			}
			customerIDMap[sub.CustomerID] = nil
		}

		uniqueCustomerIDs := lo.Keys(customerIDMap)
		s.Logger.Debug(ctx, "collected unique customer IDs",
			"unique_customer_count", len(uniqueCustomerIDs),
			"customer_ids", uniqueCustomerIDs)

		// Get customers in bulk. Drop empty customer IDs (subs with customer_id="" still
		// land as an "" key in customerIDMap above) and skip the fetch entirely when none
		// remain — the customer repo's `if len(CustomerIDs) > 0` guard would otherwise
		// treat an empty slice as "no filter" and, combined with NewNoLimitCustomerFilter,
		// load every customer in the tenant/env.
		validCustomerIDs := lo.Compact(uniqueCustomerIDs)
		if len(validCustomerIDs) > 0 {
			customerService := NewCustomerService(s.ServiceParams)
			customerFilter := types.NewNoLimitCustomerFilter()
			customerFilter.CustomerIDs = validCustomerIDs

			customerResponse, err := customerService.GetCustomers(ctx, customerFilter)
			if err != nil {
				s.Logger.Error(ctx, "failed to get customers from customer service",
					"error", err,
					"customer_filter", customerFilter,
					"customer_ids", validCustomerIDs)
				return nil, err
			}

			// Build customer map for quick lookup
			for _, customer := range customerResponse.Items {
				if customer.Customer == nil {
					s.Logger.Info(ctx, "customer response has nil Customer field", "customer_response", customer)
					continue
				}
				customerIDMap[customer.Customer.ID] = customer
			}

			s.Logger.Debug(ctx, "built customer map", "customer_map_size", len(customerIDMap))
		}
	}

	// Build response with plans and customers
	for i, sub := range subscriptions {
		planResp := planIDMap[sub.PlanID]
		if planResp == nil {
			s.Logger.Info(ctx, "no plan found for subscription",
				"subscription_id", sub.ID,
				"plan_id", sub.PlanID,
				"available_plan_ids", lo.Keys(planIDMap))
		}

		var customerResp *dto.CustomerResponse
		if customerIDMap != nil {
			customerResp = customerIDMap[sub.CustomerID]
			if customerResp == nil {
				s.Logger.Info(ctx, "no customer found for subscription",
					"subscription_id", sub.ID,
					"customer_id", sub.CustomerID,
					"available_customer_ids", lo.Keys(customerIDMap))
			}
		}

		response.Items[i] = &dto.SubscriptionResponse{
			Subscription: sub,
			Plan:         planResp,
			Customer:     customerResp,
		}
	}

	s.Logger.Debug(ctx, "built subscription responses", "response_count", len(response.Items))

	// Attach meters to subscription line items when the caller asks for both
	// "subscription_line_items" and "meters" (either top-level or nested as
	// "subscription_line_items.meters"). Bulk-fetch across all usage line items.
	shouldExpandLineItemMeters := expand.Has(types.ExpandSubscriptionLineItems) &&
		(expand.Has(types.ExpandMeters) || expand.GetNested(types.ExpandSubscriptionLineItems).Has(types.ExpandMeters))
	if shouldExpandLineItemMeters && len(response.Items) > 0 {
		meterIDSet := make(map[string]struct{})
		for _, item := range response.Items {
			if item.Subscription == nil {
				continue
			}
			for _, li := range item.Subscription.LineItems {
				if li.MeterID != "" {
					meterIDSet[li.MeterID] = struct{}{}
				}
			}
		}

		if len(meterIDSet) > 0 {
			meters, err := s.MeterRepo.ListByIDs(ctx, lo.Keys(meterIDSet))
			if err != nil {
				return nil, err
			}
			meterMap := make(map[string]*domainMeter.Meter, len(meters))
			for _, m := range meters {
				meterMap[m.ID] = m
			}

			for _, item := range response.Items {
				if item.Subscription == nil {
					continue
				}
				for i, li := range item.Subscription.LineItems {
					if m, ok := meterMap[li.MeterID]; ok {
						item.Subscription.LineItems[i].Meter = m
					}
				}
			}
		}
	}

	if expand.Has(types.ExpandEntitlements) && len(response.Items) > 0 {
		// TODO(perf): serial per-customer fetch is fine for the typical
		// external_customer_id search (1 unique customer). For wide pages with
		// many unique customers, consider either a bulk BillingService method
		// or a bounded errgroup here.
		billingService := NewBillingService(s.ServiceParams)
		entitlementsByCustomer := make(map[string][]*dto.AggregatedFeature)
		for _, item := range response.Items {
			cid := item.CustomerID
			if cid == "" {
				continue
			}
			if _, ok := entitlementsByCustomer[cid]; ok {
				continue
			}

			ents, err := billingService.GetCustomerEntitlements(ctx, cid, &dto.GetCustomerEntitlementsRequest{})
			if err != nil {
				// ponytail: don't fail the search if entitlement lookup fails for one customer; log and skip.
				s.Logger.Error(ctx, "failed to load entitlements for customer", "error", err, "customer_id", cid)
				entitlementsByCustomer[cid] = nil
				continue
			}
			entitlementsByCustomer[cid] = ents.Features
		}

		for _, item := range response.Items {
			if features, ok := entitlementsByCustomer[item.CustomerID]; ok {
				item.Entitlements = features
			}
		}
	}

	s.Logger.Debug(ctx, "completed ListSubscriptions successfully",
		"total_items", len(response.Items),
		"total_count", count,
		"pagination", response.Pagination)

	return response, nil
}

func (s *subscriptionService) GetSubscriptionsForCustomer(ctx context.Context, externalCustomerID string, expand types.Expand) (*dto.ListSubscriptionsResponse, error) {
	if externalCustomerID == "" {
		return nil, ierr.NewError("external_customer_id is required").
			WithHint("Please provide a valid external customer ID").
			Mark(ierr.ErrValidation)
	}

	if err := expand.Validate(types.SubscriptionsForCustomerExpandConfig); err != nil {
		return nil, err
	}

	response := &dto.ListSubscriptionsResponse{}

	customer, err := s.CustomerRepo.GetByLookupKey(ctx, externalCustomerID)
	if err != nil {
		s.Logger.Error(ctx, "failed to resolve external customer ID",
			"error", err,
			"external_customer_id", externalCustomerID)
		return nil, ierr.WithError(err).
			WithHintf("Customer with external ID '%s' not found", externalCustomerID).
			WithReportableDetails(map[string]interface{}{
				"external_customer_id": externalCustomerID,
			}).
			Mark(ierr.ErrNotFound)
	}

	filter := &types.SubscriptionFilter{
		QueryFilter:        types.NewNoLimitQueryFilter(),
		CustomerID:         customer.ID,
		WithLineItems:      expand.Has(types.ExpandSubscriptionLineItems),
		SubscriptionStatus: []types.SubscriptionStatus{types.SubscriptionStatusActive, types.SubscriptionStatusTrialing},
	}

	subscriptions, err := s.SubRepo.List(ctx, filter)
	if err != nil {
		s.Logger.Error(ctx, "failed to list subscriptions for customer",
			"error", err,
			"customer_id", customer.ID,
			"external_customer_id", externalCustomerID)
		return nil, err
	}

	if len(subscriptions) == 0 {
		return response, nil
	}

	if filter.WithLineItems && expand.GetNested(types.ExpandSubscriptionLineItems).Has(types.ExpandMeters) {
		if err := s.hydrateLineItemMeters(ctx, subscriptions); err != nil {
			return nil, err
		}
	}

	var features []*dto.AggregatedFeature
	if expand.Has(types.ExpandEntitlements) {
		billingService := NewBillingService(s.ServiceParams)
		ents, err := billingService.GetCustomerEntitlementsForSubscriptions(ctx, customer.ID, subscriptions, &dto.GetCustomerEntitlementsRequest{})
		if err != nil {
			s.Logger.Error(ctx, "failed to load entitlements for customer",
				"error", err,
				"customer_id", customer.ID)
			return nil, err
		}

		// Feature meters duplicate the line-item meters already in the response.
		for _, af := range ents.Features {
			if af != nil && af.Feature != nil {
				af.Feature.Meter = nil
			}
		}
		features = ents.Features
	}

	response.Items = make([]*dto.SubscriptionResponse, len(subscriptions))
	for i, sub := range subscriptions {
		if sub == nil {
			continue
		}

		response.Items[i] = &dto.SubscriptionResponse{
			Subscription: sub,
			Entitlements: features,
		}
	}

	return response, nil
}

func (s *subscriptionService) hydrateLineItemMeters(ctx context.Context, subscriptions []*subscription.Subscription) error {
	meterIDSet := make(map[string]struct{})
	for _, sub := range subscriptions {
		for _, li := range sub.GetLineItems() {
			if li.GetMeterID() == "" {
				continue
			}
			meterIDSet[li.GetMeterID()] = struct{}{}
		}
	}

	if len(meterIDSet) == 0 {
		return nil
	}

	meters, err := s.MeterRepo.ListByIDs(ctx, lo.Keys(meterIDSet))
	if err != nil {
		return err
	}

	meterMap := make(map[string]*domainMeter.Meter, len(meters))
	for _, m := range meters {
		meterMap[m.ID] = m
	}

	for _, sub := range subscriptions {
		for i, li := range sub.GetLineItems() {
			if m, ok := meterMap[li.GetMeterID()]; ok {
				sub.GetLineItems()[i].Meter = m
			}
		}
	}

	return nil
}

func (s *subscriptionService) GetUsageBySubscription(ctx context.Context, req *dto.GetUsageBySubscriptionRequest) (*dto.GetUsageBySubscriptionResponse, error) {
	response := &dto.GetUsageBySubscriptionResponse{}

	eventService := NewEventService(s.EventRepo, s.MeterRepo, s.EventPublisher, s.Logger, s.Config, s.TracingSvc, nil)
	priceService := NewPriceService(s.ServiceParams)

	// Get subscription with line items
	subscription, err := s.SubRepo.Get(ctx, req.SubscriptionID)
	if err != nil {
		return nil, err
	}

	externalCustomerIDs, err := s.ExternalCustomerIDsForSubscription(ctx, subscription)
	if err != nil {
		return nil, err
	}

	usageStartTime := req.StartTime
	if usageStartTime.IsZero() {
		usageStartTime = subscription.CurrentPeriodStart
	}

	// TODO: handle this to honour line item level end time
	usageEndTime := req.EndTime
	if usageEndTime.IsZero() {
		usageEndTime = subscription.CurrentPeriodEnd
	}

	if req.LifetimeUsage {
		usageStartTime = time.Time{}
		usageEndTime = clock.Now()
	}

	lineItems, err := s.listSubscriptionLineItemsForUsageWindow(ctx, subscription.ID, usageStartTime, req.LifetimeUsage)
	if err != nil {
		return nil, err
	}

	subscription.LineItems = lineItems

	// Collect all price IDs
	priceIDs := make([]string, 0, len(lineItems))
	for _, item := range lineItems {
		if item.PriceType != types.PRICE_TYPE_USAGE {
			continue
		}
		if item.MeterID == "" {
			continue
		}
		priceIDs = append(priceIDs, item.PriceID)
	}

	// Fetch all prices in one call
	priceFilter := types.NewNoLimitPriceFilter()
	priceFilter.PriceIDs = priceIDs
	priceFilter.Expand = lo.ToPtr(string(types.ExpandMeters))
	priceFilter.AllowExpiredPrices = true
	pricesList, err := priceService.GetPrices(ctx, priceFilter)
	if err != nil {
		return nil, err
	}

	// Build price map for quick lookup
	priceMap := make(map[string]*price.Price, len(pricesList.Items))
	meterMap := make(map[string]*dto.MeterResponse, len(pricesList.Items))
	// Pre-fetch all meter display names
	meterDisplayNames := make(map[string]string)

	for _, p := range pricesList.Items {
		priceMap[p.ID] = p.Price
		meterMap[p.Price.MeterID] = p.Meter
		if p.Meter != nil {
			meterDisplayNames[p.Price.MeterID] = p.Meter.Name
		}
	}

	totalCost := decimal.Zero

	s.Logger.Debug(ctx, "calculating usage for subscription",
		"subscription_id", req.SubscriptionID,
		"start_time", usageStartTime,
		"end_time", usageEndTime,
		"metered_line_items", len(priceIDs))

	// Performance optimization: Get distinct event names for this customer
	// to filter out meters that have no events, reducing processing from potentially
	// 400-500 meters down to only 5-7 that have actual usage
	distinctEventNames, err := s.EventRepo.GetDistinctEventNames(ctx, externalCustomerIDs, usageStartTime, usageEndTime)
	if err != nil {
		s.Logger.Error(ctx, "failed to get distinct event names",
			"error", err,
			"subscription_id", req.SubscriptionID)
		return nil, fmt.Errorf("failed to get distinct event names for subscription %s: %w", req.SubscriptionID, err)
	}

	// Create a map for fast event name lookup
	eventNameExists := make(map[string]bool, len(distinctEventNames))
	for _, eventName := range distinctEventNames {
		eventNameExists[eventName] = true
	}

	s.Logger.Debug(ctx, "distinct event names optimization",
		"subscription_id", req.SubscriptionID,
		"external_customer_ids", externalCustomerIDs,
		"total_distinct_events", len(distinctEventNames),
		"total_line_items", len(lineItems),
		"distinct_event_names", distinctEventNames)

	meterUsageRequests := make([]*dto.GetUsageByMeterRequest, 0, len(lineItems))
	for _, lineItem := range lineItems {
		if lineItem.PriceType != types.PRICE_TYPE_USAGE {
			continue
		}

		if lineItem.MeterID == "" {
			continue
		}

		meter := meterMap[lineItem.MeterID]
		if meter == nil {
			continue
		}

		if len(distinctEventNames) == 0 {
			// skip all usage items if distinct event names is nil
			// which means there is no event data in the database
			// this is a fallback to ensure that we don't process all meters
			// if the event data is not available
			s.Logger.Debug(ctx, "skipping meter as there are no events",
				"meter_id", lineItem.MeterID,
				"event_name", meter.EventName,
				"subscription_customer_id", subscription.CustomerID,
				"external_customer_ids", externalCustomerIDs,
				"subscription_id", req.SubscriptionID)
			continue
		}

		// Performance optimization: Skip meters that don't have any events for this customer.
		// distinctEventNames == nil means the optimization query failed (e.g. context deadline),
		// so we fall back to processing all meters. A non-nil empty slice means the query
		// succeeded but found no events, so we can safely skip.
		if distinctEventNames != nil && !eventNameExists[meter.EventName] {
			s.Logger.Debug(ctx, "skipping meter with no events",
				"meter_id", lineItem.MeterID,
				"event_name", meter.EventName,
				"subscription_customer_id", subscription.CustomerID,
				"external_customer_ids", externalCustomerIDs,
				"subscription_id", req.SubscriptionID)
			continue
		}

		meterID := lineItem.MeterID
		usageRequest := &dto.GetUsageByMeterRequest{
			MeterID:             meterID,
			PriceID:             lineItem.PriceID,
			Price:               priceMap[lineItem.PriceID],
			Meter:               meter.ToMeter(),
			ExternalCustomerIDs: externalCustomerIDs,
			StartTime:           lineItem.GetPeriodStart(usageStartTime),
			EndTime:             lineItem.GetPeriodEnd(usageEndTime),
		}
		usageRequest.Filters = usageRequest.Meter.InclusionFilters()
		meterUsageRequests = append(meterUsageRequests, usageRequest)
	}

	s.Logger.Debug(ctx, "performance optimization results",
		"subscription_id", req.SubscriptionID,
		"external_customer_ids", externalCustomerIDs,
		"total_line_items", len(lineItems),
		"total_usage_line_items", len(priceIDs),
		"meters_with_events", len(meterUsageRequests),
		"optimization_enabled", distinctEventNames != nil,
		"meters_skipped", len(priceIDs)-len(meterUsageRequests))

	usageMap, err := eventService.BulkGetUsageByMeterSync(ctx, meterUsageRequests)
	if err != nil {
		return nil, err
	}

	s.Logger.Debug(ctx, "fetched usage for meters",
		"meter_ids", lo.Keys(usageMap),
		"total_usage_count", len(usageMap),
		"subscription_id", req.SubscriptionID)

	// Store usage charges for later sorting and processing
	var usageCharges []*dto.SubscriptionUsageByMetersResponse

	// First pass: calculate normal costs and build initial charge objects
	// Note: we are iterating over the meterUsageRequests and not the usageMap
	// This is because the usageMap is a map of meterID to usage and we want to iterate over the meterUsageRequests
	// as there can be multiple requests for the same meterID with different priceIDs
	// Ideally this will not be the case and we will have a single request per meterID
	// TODO: should add validation to ensure that same subscription does not have multiple line items with the same meterID
	for _, request := range meterUsageRequests {
		meterID := request.MeterID
		priceID := request.PriceID
		usage, ok := usageMap[priceID]

		if !ok {
			continue
		}

		// Get price by price ID and check if it exists
		priceObj, priceExists := priceMap[usage.PriceID]
		if !priceExists || priceObj == nil {
			return nil, ierr.NewError("price not found").
				WithHint("The price for the meter was not found").
				WithReportableDetails(map[string]interface{}{
					"meter_id":        meterID,
					"price_id":        usage.PriceID,
					"subscription_id": req.SubscriptionID,
				}).
				Mark(ierr.ErrNotFound)
		}

		meterDisplayName := ""
		if meter, ok := meterDisplayNames[meterID]; ok {
			meterDisplayName = meter
		}

		// For bucketed max, we need to handle array of values
		var cost decimal.Decimal
		var quantity decimal.Decimal

		// Get meter info
		meterInfo := meterMap[meterID]
		if priceObj.MeterID != "" && meterInfo != nil && (price.IsBucketedMax(priceObj, meterInfo.ToMeter()) || price.IsBucketedSum(priceObj, meterInfo.ToMeter())) {
			// For bucketed max, use the array of values
			bucketedValues := make([]decimal.Decimal, len(usage.Results))
			for i, result := range usage.Results {
				bucketedValues[i] = result.Value
			}
			cost = priceService.CalculateBucketedCost(ctx, priceObj, bucketedValues)

			// Calculate quantity as sum of all bucket maxes
			quantity = decimal.Zero
			for _, bucketValue := range bucketedValues {
				quantity = quantity.Add(bucketValue)
			}
		} else {
			// For all other cases, use the single value
			quantity = usage.Value
			cost = priceService.CalculateCost(ctx, priceObj, quantity)
		}

		s.Logger.Debug(ctx, "calculated usage for meter",
			"meter_id", meterID,
			"quantity", quantity,
			"cost", cost,
			"meter_display_name", meterDisplayName,
			"subscription_id", req.SubscriptionID,
			"usage", usage,
			"price", priceObj,
		)

		charge := createChargeResponse(
			priceObj,
			quantity,
			cost,
			meterDisplayName,
		)

		if charge == nil {
			continue
		}

		usageCharges = append(usageCharges, charge)
		totalCost = totalCost.Add(cost)
	}

	// Apply commitment logic if set on the subscription
	hasCommitment := false

	commitmentAmount := lo.FromPtr(subscription.CommitmentAmount)
	overageFactor := lo.FromPtr(subscription.OverageFactor)

	// Check if commitment amount is greater than zero
	if commitmentAmount.GreaterThan(decimal.Zero) {
		// Check if overage factor is greater than 1.0
		oneDecimal := decimal.NewFromInt(1)
		hasCommitment = overageFactor.GreaterThan(oneDecimal)
	}

	// Default values assuming no commitment/overage
	commitmentFloat, _ := commitmentAmount.Float64()
	overageFactorFloat, _ := overageFactor.Float64()
	response.CommitmentAmount = commitmentFloat
	response.OverageFactor = overageFactorFloat
	response.HasOverage = false

	// Initialize charges list with enough capacity
	response.Charges = make([]*dto.SubscriptionUsageByMetersResponse, 0, len(usageCharges)*2)

	// If using commitment-based pricing, process charges with overage logic
	if hasCommitment {
		// First, filter charges to only include usage-based charges for commitment calculations
		// Fixed charges are not subject to commitment/overage
		var usageOnlyCharges []*dto.SubscriptionUsageByMetersResponse
		var fixedCharges []*dto.SubscriptionUsageByMetersResponse

		for _, charge := range usageCharges {
			if charge.Price != nil && charge.Price.Type == types.PRICE_TYPE_USAGE {
				usageOnlyCharges = append(usageOnlyCharges, charge)
			} else {
				// Add fixed charges directly to the response without overage calculation
				fixedCharges = append(fixedCharges, charge)
			}
		}

		// Add all fixed charges directly to the response
		response.Charges = append(response.Charges, fixedCharges...)

		// Track remaining commitment and process each usage charge
		remainingCommitment := commitmentAmount
		totalOverageAmount := decimal.Zero

		for _, charge := range usageOnlyCharges {
			// Get charge amount as decimal for precise calculations
			chargeAmount := charge.AmountDecimal()
			pricePerUnit := decimal.Zero
			if charge.Price != nil && charge.Price.BillingModel == types.BILLING_MODEL_FLAT_FEE {
				pricePerUnit = charge.Price.Amount
			} else if charge.Quantity > 0 {
				pricePerUnit = chargeAmount.Div(charge.QuantityDecimal())
			}

			// Normal price covers all of this charge
			if remainingCommitment.GreaterThanOrEqual(chargeAmount) {
				charge.IsOverage = false
				remainingCommitment = remainingCommitment.Sub(chargeAmount)
				response.Charges = append(response.Charges, charge)
				continue
			}

			// Charge needs to be split between normal and overage
			if remainingCommitment.GreaterThan(decimal.Zero) {
				// Calculate exact quantity that can be covered by remaining commitment
				var normalQuantityDecimal decimal.Decimal

				if !pricePerUnit.IsZero() {
					normalQuantityDecimal = remainingCommitment.Div(pricePerUnit)

					// Round down to ensure we don't exceed commitment
					normalQuantityDecimal = normalQuantityDecimal.Floor()
				}

				// Calculate the normal amount based on the normal quantity
				normalAmountDecimal := normalQuantityDecimal.Mul(pricePerUnit)

				// Create the normal charge
				if normalQuantityDecimal.GreaterThan(decimal.Zero) {
					normalCharge := *charge // Create a copy
					normalCharge.SetQuantityDecimal(normalQuantityDecimal)
					normalCharge.SetAmountWithCurrencyPrecision(normalAmountDecimal, subscription.Currency)
					normalCharge.DisplayAmount = price.FormatAmountToStringWithPrecision(normalAmountDecimal, subscription.Currency)
					normalCharge.IsOverage = false
					response.Charges = append(response.Charges, &normalCharge)
				}

				// Calculate overage quantity and amount
				overageQuantityDecimal := charge.QuantityDecimal().Sub(normalQuantityDecimal)

				// Create the overage charge only if there's actual overage
				if overageQuantityDecimal.GreaterThan(decimal.Zero) {
					overageAmountDecimal := overageQuantityDecimal.Mul(pricePerUnit).Mul(overageFactor)
					totalOverageAmount = totalOverageAmount.Add(overageAmountDecimal)

					overageCharge := *charge // Create a copy
					overageCharge.SetQuantityDecimal(overageQuantityDecimal)
					overageCharge.SetAmountWithCurrencyPrecision(overageAmountDecimal, subscription.Currency)
					overageCharge.DisplayAmount = price.FormatAmountToStringWithPrecision(overageAmountDecimal, subscription.Currency)
					overageCharge.IsOverage = true
					overageCharge.OverageFactor = overageFactorFloat
					response.Charges = append(response.Charges, &overageCharge)
					response.HasOverage = true
				}

				// Update remaining commitment (should be zero or very close to it due to rounding)
				remainingCommitment = remainingCommitment.Sub(normalAmountDecimal)
				continue
			}

			// Charge is entirely in overage
			overageAmountDecimal := chargeAmount.Mul(overageFactor)
			totalOverageAmount = totalOverageAmount.Add(overageAmountDecimal)

			charge.SetAmountWithCurrencyPrecision(overageAmountDecimal, subscription.Currency)
			charge.DisplayAmount = price.FormatAmountToStringWithPrecision(charge.AmountDecimal(), subscription.Currency)
			charge.IsOverage = true
			charge.OverageFactor = overageFactorFloat
			response.Charges = append(response.Charges, charge)
			response.HasOverage = true
		}

		// Calculate final amounts for response
		commitmentUtilized := commitmentAmount.Sub(remainingCommitment)
		commitmentUtilizedFloat, _ := commitmentUtilized.Float64()
		overageAmountFloat, _ := totalOverageAmount.Float64()
		response.CommitmentUtilized = commitmentUtilizedFloat
		response.OverageAmount = overageAmountFloat

		// Update total cost with commitment + overage calculation
		totalCost = commitmentUtilized.Add(totalOverageAmount)
	} else {
		// Without commitment, just use the original charges
		response.Charges = usageCharges
	}

	response.StartTime = usageStartTime
	response.EndTime = usageEndTime
	response.Amount = price.FormatAmountToFloat64WithPrecision(totalCost, subscription.Currency)
	response.Currency = subscription.Currency
	response.DisplayAmount = price.GetDisplayAmountWithPrecision(totalCost, subscription.Currency)

	if err := s.attachCommitmentBreakdown(ctx, subscription, response, req, usageStartTime, usageEndTime); err != nil {
		return nil, err
	}
	return response, nil
}

// UpdateBillingPeriods updates the current billing periods for all active subscriptions
// This should be run every 15 minutes to ensure billing periods are up to date
// TODO: move to billing service
func (s *subscriptionService) UpdateBillingPeriods(ctx context.Context) (*dto.SubscriptionUpdatePeriodResponse, error) {
	const batchSize = 100
	now := clock.Now()

	s.Logger.Info(ctx, "starting billing period updates",
		"current_time", now)

	response := &dto.SubscriptionUpdatePeriodResponse{
		Items:        make([]*dto.SubscriptionUpdatePeriodResponseItem, 0),
		TotalFailed:  0,
		TotalSuccess: 0,
		StartAt:      now,
	}

	offset := 0
	for {
		filter := &types.SubscriptionFilter{
			QueryFilter: &types.QueryFilter{
				Limit:  lo.ToPtr(batchSize),
				Offset: lo.ToPtr(offset),
				Status: lo.ToPtr(types.StatusPublished),
			},
			SubscriptionStatus:     []types.SubscriptionStatus{types.SubscriptionStatusActive},
			EffectiveDateForUpdate: &now,
		}

		subs, err := s.SubRepo.GetSubscriptionsForBillingPeriodUpdate(ctx, filter)
		if err != nil {
			return response, err
		}

		s.Logger.Info(ctx, "processing subscription batch",
			"batch_size", len(subs),
			"offset", offset)

		if len(subs) == 0 {
			break // No more subscriptions to process
		}

		// Process each subscription in the batch
		for _, sub := range subs {
			// update context to include the tenant id
			ctx = context.WithValue(ctx, types.CtxTenantID, sub.TenantID)
			ctx = context.WithValue(ctx, types.CtxEnvironmentID, sub.EnvironmentID)
			ctx = context.WithValue(ctx, types.CtxUserID, sub.CreatedBy)

			item := &dto.SubscriptionUpdatePeriodResponseItem{
				SubscriptionID: sub.ID,
				PeriodStart:    sub.CurrentPeriodStart,
				PeriodEnd:      sub.CurrentPeriodEnd,
			}
			err = s.processSubscriptionPeriod(ctx, sub, now)
			if err != nil {
				s.Logger.Error(ctx, "failed to process subscription period",
					"subscription_id", sub.ID,
					"error", err)

				response.TotalFailed++
				item.Error = err.Error()
			} else {
				item.Success = true
				response.TotalSuccess++
			}

			response.Items = append(response.Items, item)
		}

		offset += len(subs)
		if len(subs) < batchSize {
			break // No more subscriptions to fetch
		}
	}

	return response, nil
}

/// Helpers

// isDraftSubscription checks if a subscription is in draft status
func (s *subscriptionService) isDraftSubscription(sub *subscription.Subscription) bool {
	return sub.SubscriptionStatus == types.SubscriptionStatusDraft
}

// validateNotDraftSubscription validates that a subscription is not in draft status
// Returns an error if the subscription is draft, nil otherwise
func (s *subscriptionService) validateNotDraftSubscription(sub *subscription.Subscription, operation string) error {
	if s.isDraftSubscription(sub) {
		return ierr.NewError("cannot perform operation on draft subscription").
			WithHint(fmt.Sprintf("Draft subscriptions must be activated before %s.", operation)).
			WithReportableDetails(map[string]interface{}{
				"subscription_id":     sub.ID,
				"subscription_status": sub.SubscriptionStatus,
				"operation":           operation,
			}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

// we get each subscription picked by the cron where the current period end is before now
// and we process the subscription period to create invoices for the passed period
// and decide next period start and end or cancel the subscription if it has ended
func (s *subscriptionService) processSubscriptionPeriod(ctx context.Context, sub *subscription.Subscription, now time.Time) error {
	// Skip processing for draft subscriptions
	if s.isDraftSubscription(sub) {
		s.Logger.Info(ctx, "skipping period processing for draft subscription",
			"subscription_id", sub.ID)
		return nil
	}

	// Skip processing for paused subscriptions
	if sub.SubscriptionStatus == types.SubscriptionStatusPaused {
		s.Logger.Info(ctx, "skipping period processing for paused subscription",
			"subscription_id", sub.ID)
		return nil
	}

	// Skip processing for grouped_invoicing children — the parent handles invoice generation
	// and period advancement for these subscriptions.
	if sub.SubscriptionType == types.SubscriptionTypeGroupedInvoicing {
		s.Logger.Info(ctx, "skipping period processing for grouped_invoicing child subscription",
			"subscription_id", sub.ID,
			"parent_subscription_id", sub.ParentSubscriptionID)
		return nil
	}

	// Check for scheduled pauses that should be activated
	if sub.PauseStatus == types.PauseStatusScheduled && sub.ActivePauseID != nil {
		pause, err := s.SubRepo.GetPause(ctx, *sub.ActivePauseID)
		if err != nil {
			return err
		}

		// If this is a period-end pause and we're at period end, activate it
		if pause.PauseMode == types.PauseModePeriodEnd && !now.Before(sub.CurrentPeriodEnd) {
			sub.SubscriptionStatus = types.SubscriptionStatusPaused
			pause.PauseStatus = types.PauseStatusActive

			// Update the subscription and pause
			if err := s.SubRepo.Update(ctx, sub); err != nil {
				return err
			}

			if err := s.SubRepo.UpdatePause(ctx, pause); err != nil {
				return err
			}

			if sub.SubscriptionType == types.SubscriptionTypeParent {
				if err := s.cascadePauseToInherited(ctx, sub); err != nil {
					return err
				}
			}

			s.Logger.Info(ctx, "activated period-end pause",
				"subscription_id", sub.ID,
				"pause_id", pause.ID)

			// Skip further processing
			return nil
		}

		// If this is a scheduled pause and we've reached the start date, activate it
		if pause.PauseMode == types.PauseModeScheduled && !now.Before(pause.PauseStart) {
			sub.SubscriptionStatus = types.SubscriptionStatusPaused
			pause.PauseStatus = types.PauseStatusActive

			// Update the subscription and pause
			if err := s.SubRepo.Update(ctx, sub); err != nil {
				return err
			}

			if err := s.SubRepo.UpdatePause(ctx, pause); err != nil {
				return err
			}

			if sub.SubscriptionType == types.SubscriptionTypeParent {
				if err := s.cascadePauseToInherited(ctx, sub); err != nil {
					return err
				}
			}

			s.Logger.Info(ctx, "activated scheduled pause",
				"subscription_id", sub.ID,
				"pause_id", pause.ID)

			// Skip further processing
			return nil
		}
	}

	// Check for auto-resume based on pause end date
	if sub.SubscriptionStatus == types.SubscriptionStatusPaused && sub.ActivePauseID != nil {
		pause, err := s.SubRepo.GetPause(ctx, *sub.ActivePauseID)
		if err != nil {
			return err
		}

		// If this pause has an end date and we've reached it, auto-resume
		if pause.PauseEnd != nil && !now.Before(*pause.PauseEnd) {
			// Calculate the pause duration
			pauseDuration := now.Sub(pause.PauseStart)

			// Update the pause record
			pause.PauseStatus = types.PauseStatusCompleted
			pause.ResumedAt = &now

			// Update the subscription
			sub.SubscriptionStatus = types.SubscriptionStatusActive
			sub.PauseStatus = types.PauseStatusNone
			sub.ActivePauseID = nil

			// Adjust the billing period by the pause duration; the open draft's end moves with it.
			newPeriodEnd := sub.CurrentPeriodEnd.Add(pauseDuration)
			if _, err := NewInvoiceService(s.ServiceParams).MoveCycleDraft(ctx, sub, newPeriodEnd,
				types.InvoiceBillingReasonSubscriptionCycle); err != nil {
				return err
			}
			sub.CurrentPeriodEnd = newPeriodEnd

			// Update the subscription and pause
			if err := s.SubRepo.Update(ctx, sub); err != nil {
				return err
			}

			if err := s.SubRepo.UpdatePause(ctx, pause); err != nil {
				return err
			}

			if sub.SubscriptionType == types.SubscriptionTypeParent {
				if err := s.cascadeResumeToInherited(ctx, sub); err != nil {
					return err
				}
			}

			s.Logger.Info(ctx, "auto-resumed subscription",
				"subscription_id", sub.ID,
				"pause_id", pause.ID,
				"pause_duration", pauseDuration)

			// Continue with normal processing
		} else {
			// Still paused, skip processing
			s.Logger.Info(ctx, "skipping period processing for paused subscription",
				"subscription_id", sub.ID)
			return nil
		}
	}

	// TODO: Check if subscription has ended and should be cancelled

	// Fetch grouped_invoicing children once (before the transaction) so both the
	// per-period invoice loop and the post-loop period-advancement step can reuse them.
	groupedChildren, gErr := getGroupedInvoicingChildren(ctx, s.ServiceParams, sub, false)
	if gErr != nil {
		return gErr
	}

	// Initialize services
	invoiceService := NewInvoiceService(s.ServiceParams)

	currentStart := sub.CurrentPeriodStart
	currentEnd := sub.CurrentPeriodEnd

	// Start with current period
	var periods []struct {
		start time.Time
		end   time.Time
	}
	periods = append(periods, struct {
		start time.Time
		end   time.Time
	}{
		start: currentStart,
		end:   currentEnd,
	})

	// isLastPeriod := false
	// if sub.EndDate != nil && currentEnd.Equal(*sub.EndDate) {
	// 	isLastPeriod = true
	// }

	// Generate periods but respect subscription end date
	for currentEnd.Before(now) {
		nextStart := currentEnd
		nextEnd, err := types.NextBillingDate(&types.NextBillingDateParams{
			CurrentPeriodStart:  nextStart,
			BillingAnchor:       sub.BillingAnchor,
			Unit:                sub.BillingPeriodCount,
			Period:              sub.BillingPeriod,
			SubscriptionEndDate: sub.EndDate,
			Timezone:            sub.Timezone,
		})
		if err != nil {
			s.Logger.Error(ctx, "failed to calculate next billing date",
				"subscription_id", sub.ID,
				"current_end", currentEnd,
				"process_up_to", now,
				"error", err)
			return err
		}

		periods = append(periods, struct {
			start time.Time
			end   time.Time
		}{
			start: nextStart,
			end:   nextEnd,
		})

		// in case of end date reached or next end is equal to current end, we break the loop
		// nextEnd will be equal to currentEnd in case of end date reached
		if nextEnd.Equal(currentEnd) {
			s.Logger.Info(ctx, "stopped period generation - reached subscription end date",
				"subscription_id", sub.ID,
				"end_date", sub.EndDate,
				"final_period_end", currentEnd)
			break
		}

		currentEnd = nextEnd
	}

	if len(periods) == 1 {
		s.Logger.Debug(ctx, "no transitions needed for subscription",
			"subscription_id", sub.ID,
			"current_period_start", sub.CurrentPeriodStart,
			"current_period_end", sub.CurrentPeriodEnd,
			"process_up_to", now)
		return nil
	}

	// For inherited subscriptions, skip invoice creation.
	// Invoices are created on the parent subscription; the child just needs its period kept current.
	if sub.SubscriptionType == types.SubscriptionTypeInherited {
		// If scheduled for period-end removal, cancel without advancing period.
		if sub.CancelAtPeriodEnd && sub.CancelAt != nil {
			return s.cancelInheritedSubscriptionAtPeriodEnd(ctx, sub)
		}
		// Otherwise, just advance the period; no invoice created.
		newPeriod := periods[len(periods)-1]
		sub.CurrentPeriodStart = newPeriod.start
		sub.CurrentPeriodEnd = newPeriod.end
		s.Logger.Info(ctx, "advancing period for inherited subscription (no invoice created)",
			"subscription_id", sub.ID,
			"new_period_start", sub.CurrentPeriodStart,
			"new_period_end", sub.CurrentPeriodEnd,
			"periods_skipped", len(periods)-1)
		return s.SubRepo.Update(ctx, sub)
	}

	// Apply at the first closed boundary, even when catching up several periods.
	if err := s.ProcessPendingMarkupChanges(ctx, sub, groupedChildren, periods[0].end); err != nil {
		return err
	}

	isSubscriptionCancelled := false
	var cancelledGroupedChildren []*subscription.Subscription
	// Use db's WithTx for atomic operations
	err := s.DB.WithTx(ctx, func(ctx context.Context) error {
		if sub.SubscriptionStatus == types.SubscriptionStatusActive {
			if err := s.processPendingPlanChangeV2(ctx, sub); err != nil {
				s.Logger.Error(ctx, "failed to process pending v2 plan change",
					"error", err,
					"subscription_id", sub.ID)
			}
		}

		// Process all periods except the last one (which becomes the new current period)
		for i := 0; i < len(periods)-1; i++ {
			period := periods[i]

			// Create a single invoice for both arrear and advance charges at period end
			paymentParams := dto.NewPaymentParametersFromSubscription(sub.CollectionMethod, sub.PaymentBehavior, sub.GatewayPaymentMethodID)
			// Apply backward compatibility normalization
			paymentParams = paymentParams.NormalizePaymentParameters()
			inv, updatedSub, err := invoiceService.CreateSubscriptionInvoice(ctx, &dto.CreateSubscriptionInvoiceRequest{
				SubscriptionID: sub.ID,
				PeriodStart:    period.start,
				PeriodEnd:      period.end,
				ReferencePoint: types.ReferencePointPeriodEnd,
			}, paymentParams, types.InvoiceFlowRenewal, false)
			if err != nil {
				return err
			}

			// Use the updated subscription from CreateSubscriptionInvoice to avoid extra DB call
			if updatedSub != nil {
				sub = updatedSub
			}

			// Check for cancellation at this period end
			if sub.CancelAtPeriodEnd && sub.CancelAt != nil && !sub.CancelAt.After(period.end) {
				sub.SubscriptionStatus = types.SubscriptionStatusCancelled
				sub.EndDate = sub.CancelAt
				sub.CancelledAt = sub.CancelAt // Set when actually cancelling

				// Update the cancellation schedule status to executed
				if err := s.MarkCancellationScheduleAsExecuted(ctx, sub.ID); err != nil {
					s.Logger.Error(ctx, "failed to mark cancellation schedule as executed",
						"subscription_id", sub.ID,
						"error", err)
					// Don't fail the entire operation, just log the error
				}

				break
			}

			// Check if this period end matches the subscription end date
			if sub.EndDate != nil && period.end.Equal(*sub.EndDate) {
				sub.SubscriptionStatus = types.SubscriptionStatusCancelled
				sub.CancelledAt = sub.EndDate
				s.Logger.Info(ctx, "will cancel subscription at end of this period",
					"subscription_id", sub.ID,
					"period_end", period.end,
					"end_date", *sub.EndDate)
				break
			}

			if inv == nil {
				s.Logger.Info(ctx, "no invoice was created for period",
					"subscription_id", sub.ID,
					"period_start", period.start,
					"period_end", period.end,
					"period_index", i)
				continue
			}

			s.Logger.Info(ctx, "created invoice for period",
				"subscription_id", sub.ID,
				"invoice_id", inv.ID,
				"period_start", period.start,
				"period_end", period.end,
				"period_index", i)
		}

		// Update to the new current period (last period)
		newPeriod := periods[len(periods)-1]
		sub.CurrentPeriodStart = newPeriod.start
		sub.CurrentPeriodEnd = newPeriod.end

		// Final catch-up cancellation guard:
		// cancel only when the termination timestamp has already been reached.
		// If catch-up advances a backdated subscription into its last billing period
		// (newPeriod.end == CancelAt/EndDate) while that boundary is still in the
		// future, keep it ACTIVE. The inner-loop period-end check above performs the
		// correct cancellation on the first run after that boundary actually passes.
		if sub.CancelAtPeriodEnd && sub.CancelAt != nil &&
			!sub.CancelAt.After(newPeriod.end) && !sub.CancelAt.After(now) {
			sub.SubscriptionStatus = types.SubscriptionStatusCancelled
		}

		// Apply the same guard for explicit EndDate cancellation:
		// only cancel when newPeriod.end matches EndDate and EndDate <= now.
		// This prevents premature cancellation/corruption for backdated catch-up
		// flows where newPeriod.end == EndDate but EndDate is still in the future.
		if sub.EndDate != nil && newPeriod.end.Equal(*sub.EndDate) && !sub.EndDate.After(now) {
			sub.SubscriptionStatus = types.SubscriptionStatusCancelled
			sub.CancelledAt = sub.EndDate
			s.Logger.Info(ctx, "subscription cancelled at end date (end date reached)",
				"subscription_id", sub.ID,
				"new_period_end", newPeriod.end,
				"end_date", *sub.EndDate)
		}

		// Terminate line items, addon associations, and credit grants now that the previously
		// scheduled cancellation has actually fired. Gated on CancelAtPeriodEnd+CancelAt, which is
		// set only by CancelSubscription's end_of_period/scheduled_date path (see
		// updateSubscriptionForCancellation) — this never fires for a bare EndDate set through some
		// other path (e.g. the generic subscription-update endpoint), which never had termination
		// deferred in the first place and must be left alone.
		if sub.SubscriptionStatus == types.SubscriptionStatusCancelled &&
			sub.CancelAtPeriodEnd && sub.CancelAt != nil {
			if err := s.TerminateSubscriptionResources(ctx, dto.TerminateSubscriptionResourcesRequest{
				SubscriptionID:     sub.ID,
				EffectiveDate:      *sub.CancelAt,
				CancellationReason: sub.Metadata["cancellation_reason"],
			}); err != nil {
				return err
			}
		}

		// Update the subscription
		if sub.SubscriptionStatus == types.SubscriptionStatusCancelled {
			ctx = activity.WithAction(ctx, sub.ID, activity.SubscriptionCancelled)
		}
		if err := s.SubRepo.Update(ctx, sub); err != nil {
			return err
		}

		// Advance grouped_invoicing children to match the parent's new period
		if sub.SubscriptionType == types.SubscriptionTypeParent && len(groupedChildren) > 0 {
			newPeriod := periods[len(periods)-1]
			for _, child := range groupedChildren {
				child.CurrentPeriodStart = newPeriod.start
				child.CurrentPeriodEnd = newPeriod.end
				if err := s.SubRepo.Update(ctx, child); err != nil {
					return err
				}
			}
		}

		if sub.SubscriptionStatus == types.SubscriptionStatusCancelled {
			isSubscriptionCancelled = true
			NotifySubscriptionChanged(ctx, s.ServiceParams, sub.ID)
			if err := s.CascadeCancelToInheritedSubscriptions(ctx, sub); err != nil {
				return err
			}
			children, err := s.CascadeCancelToGroupedInvoicingSubscriptions(ctx, sub)
			if err != nil {
				return err
			}
			cancelledGroupedChildren = children
		}

		// Process pending plan changes at period end (only if subscription is still active)
		if sub.SubscriptionStatus == types.SubscriptionStatusActive {
			if err := s.processPendingPlanChanges(ctx, sub); err != nil {
				s.Logger.Error(ctx, "failed to process pending plan changes",
					"subscription_id", sub.ID,
					"error", err)
			}
		}

		s.Logger.Info(ctx, "completed subscription period processing",
			"subscription_id", sub.ID,
			"original_period_start", periods[0].start,
			"original_period_end", periods[0].end,
			"new_period_start", sub.CurrentPeriodStart,
			"new_period_end", sub.CurrentPeriodEnd,
			"process_up_to", now,
			"periods_processed", len(periods)-1,
			"has_end_date", sub.EndDate != nil)

		return nil
	})

	if err != nil {
		s.Logger.Error(ctx, "failed to process subscription period",
			"subscription_id", sub.ID,
			"error", err)
		return err
	}

	if isSubscriptionCancelled {
		s.PublishCancellationEvents(ctx, sub)
		s.StartMarketplaceFlushOnCancellation(ctx, sub)
		for _, child := range cancelledGroupedChildren {
			NotifySubscriptionChanged(ctx, s.ServiceParams, child.ID)
			s.PublishCancellationEvents(ctx, child)
		}
	}

	return nil
}

// ProcessPendingMarkupChanges applies each subscription's own schedule before renewal.
func (s *subscriptionService) ProcessPendingMarkupChanges(
	ctx context.Context,
	sub *subscription.Subscription,
	groupedChildren []*subscription.Subscription,
	boundary time.Time,
) error {
	// A parent's cancellation cascades to its children, including their schedules.
	if end := subscriptionEndDate(sub); end != nil && !end.After(boundary) {
		groupedChildren = nil
	}
	subs := lo.KeyBy(groupedChildren, func(child *subscription.Subscription) string { return child.ID })
	subs[sub.ID] = sub
	schedules, err := s.SubScheduleRepo.List(types.WithForceWriter(ctx), &types.SubscriptionScheduleFilter{
		SubscriptionIDs: lo.Keys(subs),
		ScheduleType:    []types.SubscriptionScheduleChangeType{types.SubscriptionScheduleChangeTypeMarkupChange},
		PendingOnly:     true,
		ScheduledAtEnd:  &boundary,
	})
	if err != nil {
		return err
	}
	for _, schedule := range schedules {
		if err := s.processPendingMarkupChange(ctx, subs[schedule.SubscriptionID], boundary); err != nil {
			return err
		}
	}
	return nil
}

// processPendingPlanChanges checks for and executes any pending plan change schedules
func (s *subscriptionService) processPendingPlanChanges(
	ctx context.Context,
	sub *subscription.Subscription,
) error {
	// Check if there's a pending plan change schedule
	schedule, err := s.SubScheduleRepo.GetPendingBySubscriptionAndType(
		ctx,
		sub.ID,
		types.SubscriptionScheduleChangeTypePlanChange,
	)
	if err != nil {
		return fmt.Errorf("failed to check for pending plan change: %w", err)
	}

	// No pending schedule, nothing to do
	if schedule == nil {
		return nil
	}

	// Guard: Check if schedule is due (scheduled_at <= now)
	now := clock.Now()
	if schedule.ScheduledAt.After(now) {
		s.Logger.Info(ctx, "schedule not yet due, skipping execution",
			"schedule_id", schedule.ID,
			"subscription_id", sub.ID,
			"scheduled_at", schedule.ScheduledAt,
			"current_time", now)
		return nil
	}

	s.Logger.Info(ctx, "found pending plan change schedule, executing",
		"schedule_id", schedule.ID,
		"subscription_id", sub.ID,
		"scheduled_at", schedule.ScheduledAt)

	// Execute the plan change
	changeService := NewSubscriptionChangeService(s.ServiceParams)
	if err := s.executeScheduledPlanChange(ctx, schedule, changeService, sub); err != nil {
		return fmt.Errorf("failed to execute scheduled plan change: %w", err)
	}

	s.Logger.Info(ctx, "successfully executed plan change at period end",
		"schedule_id", schedule.ID,
		"subscription_id", sub.ID)

	return nil
}

// executeScheduledPlanChange executes a scheduled plan change
func (s *subscriptionService) executeScheduledPlanChange(
	ctx context.Context,
	schedule *subscription.SubscriptionSchedule,
	changeService SubscriptionChangeService,
	sub *subscription.Subscription,
) error {
	v2Config, err := schedule.GetPlanChangeV2Config()
	if err != nil {
		return fmt.Errorf("failed to parse plan change configuration: %w", err)
	}
	if v2Config.IsV2() {
		return s.ExecuteScheduledPlanChangeV2(ctx, schedule, v2Config, sub)
	}

	// Get the plan change configuration
	config, err := schedule.GetPlanChangeConfig()
	if err != nil {
		return fmt.Errorf("failed to parse plan change configuration: %w", err)
	}

	// Build change request from configuration
	changeRequest := dto.SubscriptionChangeRequest{
		TargetPlanID:       config.TargetPlanID,
		ProrationBehavior:  config.ProrationBehavior,
		BillingCadence:     config.BillingCadence,
		BillingPeriod:      config.BillingPeriod,
		BillingPeriodCount: config.BillingPeriodCount,
		BillingCycle:       config.BillingCycle,
		Metadata:           config.ChangeMetadata,
	}

	// Execute the change
	response, err := changeService.ExecuteSubscriptionChangeInternal(ctx, schedule.SubscriptionID, changeRequest)
	if err != nil {
		// Mark schedule as failed
		schedule.Status = types.ScheduleStatusFailed
		schedule.ExecutedAt = lo.ToPtr(clock.Now())
		schedule.ErrorMessage = lo.ToPtr(err.Error())
		if updateErr := s.SubScheduleRepo.Update(ctx, schedule); updateErr != nil {
			s.Logger.Error(ctx, "failed to update schedule status to failed",
				"schedule_id", schedule.ID,
				"subscription_id", schedule.SubscriptionID,
				"original_error", err,
				"error", updateErr)
		}
		return err
	}

	// Mark schedule as completed
	schedule.Status = types.ScheduleStatusExecuted
	schedule.ExecutedAt = lo.ToPtr(clock.Now())

	// Set execution result
	result := &subscription.PlanChangeResult{
		OldSubscriptionID: response.OldSubscription.ID,
		NewSubscriptionID: response.NewSubscription.ID,
		ChangeType:        string(response.ChangeType),
		EffectiveDate:     response.EffectiveDate,
	}
	if err := schedule.SetPlanChangeResult(result); err != nil {
		s.Logger.Error(ctx, "failed to set plan change result", "error", err)
	}

	if err := s.SubScheduleRepo.Update(ctx, schedule); err != nil {
		s.Logger.Error(ctx, "failed to update schedule status", "error", err)
		return err
	}

	return nil
}

// cancelAllPendingSchedules cancels all pending schedules for a subscription
func (s *subscriptionService) cancelAllPendingSchedules(ctx context.Context, subscriptionID string) error {
	// Get all pending schedules for this subscription
	schedules, err := s.SubScheduleRepo.GetBySubscriptionID(ctx, subscriptionID)
	if err != nil {
		return fmt.Errorf("failed to get schedules: %w", err)
	}

	// Cancel each pending schedule
	for _, schedule := range schedules {
		if schedule.Status == types.ScheduleStatusPending {
			schedule.Status = types.ScheduleStatusCancelled
			schedule.CancelledAt = lo.ToPtr(clock.Now())
			schedule.UpdatedBy = types.GetUserID(ctx)

			if err := s.SubScheduleRepo.Update(ctx, schedule); err != nil {
				s.Logger.Error(ctx, "failed to cancel schedule",
					"schedule_id", schedule.ID,
					"schedule_type", schedule.ScheduleType,
					"error", err)
				// Continue to cancel other schedules
				continue
			}

			s.Logger.Info(ctx, "cancelled pending schedule due to subscription cancellation",
				"schedule_id", schedule.ID,
				"schedule_type", schedule.ScheduleType,
				"subscription_id", subscriptionID)
		}
	}

	return nil
}

// MarkCancellationScheduleAsExecuted finds and marks the cancellation schedule as executed (public for use by Temporal activities)
func (s *subscriptionService) MarkCancellationScheduleAsExecuted(ctx context.Context, subscriptionID string) error {
	// Get the pending cancellation schedule for this subscription
	schedule, err := s.SubScheduleRepo.GetPendingBySubscriptionAndType(
		ctx,
		subscriptionID,
		types.SubscriptionScheduleChangeTypeCancellation,
	)
	if err != nil {
		return fmt.Errorf("failed to get cancellation schedule: %w", err)
	}

	if schedule == nil {
		s.Logger.Info(ctx, "no pending cancellation schedule found",
			"subscription_id", subscriptionID)
		return nil
	}

	// Mark the schedule as executed
	now := clock.Now()
	schedule.Status = types.ScheduleStatusExecuted
	schedule.ExecutedAt = &now
	schedule.UpdatedAt = now
	schedule.UpdatedBy = types.GetUserID(ctx)

	if err := s.SubScheduleRepo.Update(ctx, schedule); err != nil {
		return fmt.Errorf("failed to update schedule status: %w", err)
	}

	s.Logger.Info(ctx, "marked cancellation schedule as executed",
		"schedule_id", schedule.ID,
		"subscription_id", subscriptionID,
		"executed_at", now)

	return nil
}

// CascadeCancelToInheritedSubscriptions copies cancellation-related fields from a parent subscription to all INHERITED children. It is a no-op when the subscription is not SubscriptionTypeParent.
func (s *subscriptionService) CascadeCancelToInheritedSubscriptions(ctx context.Context, parentSub *subscription.Subscription) error {
	if parentSub.SubscriptionType != types.SubscriptionTypeParent {
		return nil
	}
	children, err := s.getInheritedSubscriptionsIncludingPaused(ctx, parentSub.ID)
	if err != nil {
		return err
	}
	for _, child := range children {
		child.SubscriptionStatus = parentSub.SubscriptionStatus
		child.CancelledAt = parentSub.CancelledAt
		child.CancelAt = parentSub.CancelAt
		child.CancelAtPeriodEnd = parentSub.CancelAtPeriodEnd
		child.EndDate = parentSub.EndDate
		child.PauseStatus = parentSub.PauseStatus
		child.ActivePauseID = nil
		childCtx := ctx
		if child.SubscriptionStatus == types.SubscriptionStatusCancelled {
			childCtx = activity.WithAction(ctx, child.ID, activity.SubscriptionCancelled)
		}
		if err := s.SubRepo.Update(childCtx, child); err != nil {
			return ierr.WithError(err).
				WithHintf("Failed to cascade cancel to inherited subscription %s", child.ID).
				Mark(ierr.ErrInternal)
		}
	}
	return nil
}

// CascadeCancelToGroupedInvoicingSubscriptions cancels the live grouped_invoicing children of a cancelled
// parent and ends their resources at the parent's end date. Returns the cancelled children.
// Call it in the transaction that cancels the parent, so both commit together.
func (s *subscriptionService) CascadeCancelToGroupedInvoicingSubscriptions(ctx context.Context, parentSub *subscription.Subscription) ([]*subscription.Subscription, error) {
	if parentSub.SubscriptionStatus != types.SubscriptionStatusCancelled {
		return nil, nil
	}
	children, err := getGroupedInvoicingChildren(ctx, s.ServiceParams, parentSub, false)
	if err != nil {
		return nil, err
	}
	children = lo.Reject(children, func(child *subscription.Subscription, _ int) bool {
		return child.SubscriptionStatus == types.SubscriptionStatusCancelled
	})
	if len(children) == 0 {
		return nil, nil
	}

	endDate := subscriptionEndDate(parentSub)
	if endDate == nil {
		return nil, ierr.NewError("cancelled parent subscription has no end date").
			WithHint("The parent subscription must have an end date before its grouped children can be cancelled").
			WithReportableDetails(map[string]interface{}{"subscription_id": parentSub.ID}).
			Mark(ierr.ErrInternal)
	}
	reason := parentSub.Metadata["cancellation_reason"]

	err = s.DB.WithTx(ctx, func(ctx context.Context) error {
		for _, child := range children {
			child.SubscriptionStatus = types.SubscriptionStatusCancelled
			child.CancelledAt = parentSub.CancelledAt
			child.CancelAt = parentSub.CancelAt
			child.CancelAtPeriodEnd = parentSub.CancelAtPeriodEnd
			child.EndDate = endDate
			child.CurrentPeriodStart = parentSub.CurrentPeriodStart
			child.CurrentPeriodEnd = parentSub.CurrentPeriodEnd
			if child.Metadata == nil {
				child.Metadata = make(map[string]string)
			}
			child.Metadata["cancellation_type"] = parentSub.Metadata["cancellation_type"]
			child.Metadata["cancellation_reason"] = reason

			if err := s.SubRepo.Update(activity.WithAction(ctx, child.ID, activity.SubscriptionCancelled), child); err != nil {
				return ierr.WithError(err).
					WithHintf("Failed to cascade cancel to grouped invoicing subscription %s", child.ID).
					Mark(ierr.ErrInternal)
			}
			if err := s.cancelAllPendingSchedules(ctx, child.ID); err != nil {
				return err
			}
			if err := s.TerminateSubscriptionResources(ctx, dto.TerminateSubscriptionResourcesRequest{
				SubscriptionID:     child.ID,
				EffectiveDate:      *endDate,
				CancellationReason: reason,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return children, nil
}

// cancelInheritedSubscriptionAtPeriodEnd cancels an inherited subscription that was
// scheduled for removal at period end. It does not generate an invoice — the parent
// subscription's invoice already covers this child's full-period usage.
func (s *subscriptionService) cancelInheritedSubscriptionAtPeriodEnd(ctx context.Context, sub *subscription.Subscription) error {
	cancelledAt := *sub.CancelAt
	sub.SubscriptionStatus = types.SubscriptionStatusCancelled
	sub.CancelledAt = &cancelledAt
	sub.EndDate = &cancelledAt
	s.Logger.Info(ctx, "cancelling inherited subscription at period end",
		"subscription_id", sub.ID,
		"cancelled_at", cancelledAt)
	if err := s.MarkCancellationScheduleAsExecuted(ctx, sub.ID); err != nil {
		s.Logger.Error(ctx, "failed to mark cancellation schedule as executed",
			"subscription_id", sub.ID,
			"error", err)
	}
	return s.SubRepo.Update(activity.WithAction(ctx, sub.ID, activity.SubscriptionCancelled), sub)
}

func createChargeResponse(priceObj *price.Price, quantity decimal.Decimal, cost decimal.Decimal, meterDisplayName string) *dto.SubscriptionUsageByMetersResponse {
	if priceObj == nil {
		return nil
	}

	charge := &dto.SubscriptionUsageByMetersResponse{
		Currency:         priceObj.Currency,
		DisplayAmount:    price.GetDisplayAmountWithPrecision(cost, priceObj.Currency),
		MeterID:          priceObj.MeterID,
		MeterDisplayName: meterDisplayName,
		Price:            priceObj,
	}
	charge.SetAmountWithCurrencyPrecision(cost, priceObj.Currency)
	charge.SetQuantityDecimal(quantity)
	return charge
}

// filterAddonPricesForSubscription keeps addon prices whose cadence is allowed on the subscription
// (equal, dividing, or a whole multiple). AddAddonRequest carries no include list.
func filterAddonPricesForSubscription(prices []*dto.PriceResponse, subscription *subscription.Subscription) []*dto.PriceResponse {
	var validPrices []*dto.PriceResponse
	for _, p := range prices {
		if !types.IsMatchingCurrency(p.Price.Currency, subscription.Currency) {
			continue
		}
		if p.Price.BillingPeriod == types.BILLING_PERIOD_ONETIME {
			validPrices = append(validPrices, p)
			continue
		}
		if types.IsCadenceAllowed(subscription.BillingPeriod, subscription.BillingPeriodCount, p.Price.BillingPeriod, p.Price.BillingPeriodCount) {
			validPrices = append(validPrices, p)
		}
	}
	return validPrices
}

// filterValidPricesForSubscription filters prices attachable to a subscription.
//
// Cadence gating depends on whether the caller passed an explicit include list:
//   - includeIDs == nil (default): PERIOD-EQUAL cadence — only prices whose
//     billing_period matches the sub's are attached (mirrors the historical
//     pre-multi-cadence behavior on main, so callers who omit include_price_ids
//     see no behavior change). billing_period_count is not compared, matching
//     the historical check exactly. ONETIME prices always attach. Multi-cadence
//     attachment (monthly-on-quarterly etc.) requires opt-in via include_price_ids.
//   - includeIDs == []: attach nothing.
//   - includeIDs == [X, Y, …]: attach the intersection of {X, Y, …} with the
//     allowed cadences (IsCadenceAllowed: equal, divides, or a whole multiple).
//     Callers upstream (ValidateAndFilterPricesForSubscription) must have
//     already validated that each id resolves to a plan price and is
//     cadence-compatible, so this loop trusts the include set.
func filterValidPricesForSubscription(
	prices []*dto.PriceResponse,
	subscription *subscription.Subscription,
	includeIDs *[]string,
) []*dto.PriceResponse {
	var include map[string]struct{}
	if includeIDs != nil {
		include = make(map[string]struct{}, len(*includeIDs))
		for _, id := range *includeIDs {
			include[id] = struct{}{}
		}
	}

	var validPrices []*dto.PriceResponse
	for _, p := range prices {
		if !types.IsMatchingCurrency(p.Price.Currency, subscription.Currency) {
			continue
		}
		// ONETIME prices are cadence-agnostic. Still subject to the inclusion
		// gate when the caller sent an explicit list.
		if p.Price.BillingPeriod == types.BILLING_PERIOD_ONETIME {
			if include == nil {
				validPrices = append(validPrices, p)
				continue
			}
			if _, ok := include[p.Price.ID]; ok {
				validPrices = append(validPrices, p)
			}
			continue
		}
		if include == nil {
			// Default: match main's period-only equality. Count is intentionally
			// NOT compared — historical behavior didn't check it, and preserving
			// that keeps this PR non-breaking for callers who don't opt in.
			if p.Price.BillingPeriod == subscription.BillingPeriod {
				validPrices = append(validPrices, p)
			}
			continue
		}
		// Explicit include list: compat gate then intersect. Upstream already
		// validated per-id, but re-check defensively so a stray incompatible
		// entry can't slip through if a caller bypasses the validator.
		if !types.IsCadenceAllowed(subscription.BillingPeriod, subscription.BillingPeriodCount, p.Price.BillingPeriod, p.Price.BillingPeriodCount) {
			continue
		}
		if _, ok := include[p.Price.ID]; !ok {
			continue
		}
		validPrices = append(validPrices, p)
	}
	return validPrices
}

// ValidateAndFilterPricesForSubscription validates and filters prices for a subscription
// This method follows the same validation pattern as plans and can be reused for addons.
//
// includePriceIDs is an authoritative opt-in list, applicable only on the PLAN path.
// See CreateSubscriptionRequest.IncludePriceIDs for wire semantics. On the ADDON path
// the argument is ignored (addons always attach every compatible price they carry).
func (s *subscriptionService) ValidateAndFilterPricesForSubscription(
	ctx context.Context,
	entityID string,
	entityType types.PriceEntityType,
	subscription *subscription.Subscription,
	workflowType *types.TemporalWorkflowType,
	includePriceIDs *[]string,
) ([]*dto.PriceResponse, error) {
	// Get prices for the entity (plan or addon)
	priceService := NewPriceService(s.ServiceParams)

	var pricesResponse *dto.ListPricesResponse
	var err error

	// The include-list path needs to see EVERY plan price (regardless of cadence)
	// so it can distinguish "unknown id" from "known-but-incompatible id" in
	// error messages. When no include list is set, the strict-equal default only
	// needs prices whose period matches or is ONETIME - narrow the query.
	var planBillingPeriods []types.BillingPeriod
	if entityType == types.PRICE_ENTITY_TYPE_PLAN && includePriceIDs == nil {
		planBillingPeriods = []types.BillingPeriod{subscription.BillingPeriod, types.BILLING_PERIOD_ONETIME}
	}

	switch entityType {
	case types.PRICE_ENTITY_TYPE_PLAN:
		pricesResponse, err = priceService.GetPricesByPlanID(ctx, dto.GetPricesByPlanRequest{
			PlanID:         entityID,
			AllowExpired:   false,
			BillingPeriods: planBillingPeriods, // nil → no BillingPeriods filter (fetch all)
		})
	case types.PRICE_ENTITY_TYPE_ADDON:
		// Addon path: includePriceIDs is intentionally ignored (documented on the
		// DTO field). Pass nil to filterValidPricesForSubscription so addons keep
		// the strict-equal default (matches plan default).
		includePriceIDs = nil
		pricesResponse, err = priceService.GetPricesByAddonID(ctx, entityID)
	default:
		return nil, ierr.NewError("unsupported price entity type").
			WithHint("Only PLAN and ADDON entity types are supported for subscription prices").
			WithReportableDetails(map[string]interface{}{
				"entity_type": entityType,
			}).
			Mark(ierr.ErrValidation)
	}

	if err != nil {
		return nil, err
	}

	// Authoritative validation of the include list against the fetched plan prices.
	// Rejects the whole request on any unknown or incompatible id (fail-closed,
	// all-or-nothing per spec).
	if entityType == types.PRICE_ENTITY_TYPE_PLAN && includePriceIDs != nil && len(*includePriceIDs) > 0 {
		if err := s.validateIncludePriceIDs(entityID, subscription, *includePriceIDs, pricesResponse.Items); err != nil {
			return nil, err
		}
	}

	// Filter based on entity type: addons preserve historical divisor-compat
	// semantics; plans use the strict-equal-or-include-list semantics.
	filter := func(items []*dto.PriceResponse) []*dto.PriceResponse {
		if entityType == types.PRICE_ENTITY_TYPE_ADDON {
			return filterAddonPricesForSubscription(items, subscription)
		}
		return filterValidPricesForSubscription(items, subscription, includePriceIDs)
	}

	// An empty include list attaches no plan prices, so the plan may have none.
	if entityType == types.PRICE_ENTITY_TYPE_PLAN && includePriceIDs != nil && len(*includePriceIDs) == 0 {
		return []*dto.PriceResponse{}, nil
	}

	// Check if empty prices are allowed for this workflow type
	if !s.allowsEmptyPrices(workflowType) {
		if len(pricesResponse.Items) == 0 {
			return nil, ierr.NewError("no prices found for entity").
				WithHint("The entity must have at least one price to create a subscription").
				WithReportableDetails(map[string]interface{}{
					"entity_id":   entityID,
					"entity_type": entityType,
				}).
				Mark(ierr.ErrValidation)
		}

		validPrices := filter(pricesResponse.Items)
		if len(validPrices) == 0 {
			return nil, ierr.NewError("no valid prices found for subscription").
				WithHint("No prices match the subscription criteria").
				WithReportableDetails(map[string]interface{}{
					"entity_id":   entityID,
					"entity_type": entityType,
				}).
				Mark(ierr.ErrValidation)
		}
		return validPrices, nil
	}

	// For workflows that allow empty prices, filter and return (even if empty)
	return filter(pricesResponse.Items), nil
}

// validateIncludePriceIDs verifies every id in the caller-supplied include list
//
//	(a) resolves to a price on the plan,
//	(b) matches the subscription currency, and
//	(c) is cadence-compatible with the subscription (equal or strict divisor —
//	    multiples are not supported by the fan-out path).
//
// Returns a single all-or-nothing error naming every offending id.
func (s *subscriptionService) validateIncludePriceIDs(
	planID string,
	sub *subscription.Subscription,
	includeIDs []string,
	planPrices []*dto.PriceResponse,
) error {
	planPriceByID := make(map[string]*dto.PriceResponse, len(planPrices))
	for _, p := range planPrices {
		planPriceByID[p.Price.ID] = p
	}

	var unknown, wrongCurrency, incompatible []string
	for _, id := range includeIDs {
		p, ok := planPriceByID[id]
		if !ok {
			unknown = append(unknown, id)
			continue
		}
		// Currency is authoritative: catch it explicitly here rather than
		// letting the downstream filter silently drop the price (which would
		// surface as a confusing "attached fewer prices than requested").
		if !types.IsMatchingCurrency(p.Price.Currency, sub.Currency) {
			wrongCurrency = append(wrongCurrency, id)
			continue
		}
		if p.Price.BillingPeriod == types.BILLING_PERIOD_ONETIME {
			continue // always compatible
		}
		if !types.IsCadenceAllowed(sub.BillingPeriod, sub.BillingPeriodCount, p.Price.BillingPeriod, p.Price.BillingPeriodCount) {
			incompatible = append(incompatible, id)
		}
	}
	if len(unknown) == 0 && len(wrongCurrency) == 0 && len(incompatible) == 0 {
		return nil
	}

	subCadence := fmt.Sprintf("%s × %d", sub.BillingPeriod, lo.Ternary(sub.BillingPeriodCount > 0, sub.BillingPeriodCount, 1))
	details := map[string]interface{}{
		"plan_id":                           planID,
		"subscription_billing_period":       sub.BillingPeriod,
		"subscription_billing_period_count": lo.Ternary(sub.BillingPeriodCount > 0, sub.BillingPeriodCount, 1),
		"subscription_currency":             sub.Currency,
	}
	if len(unknown) > 0 {
		details["unknown_price_ids"] = unknown
	}
	if len(wrongCurrency) > 0 {
		details["wrong_currency_price_ids"] = wrongCurrency
	}
	if len(incompatible) > 0 {
		details["incompatible_price_ids"] = incompatible
	}
	return ierr.NewErrorf("include_price_ids is invalid for plan %s (billing period %s, currency %s): unknown=%v wrong_currency=%v incompatible=%v",
		planID, subCadence, sub.Currency, unknown, wrongCurrency, incompatible).
		WithHint("Every id in include_price_ids must belong to the plan, match the subscription currency, AND have a cadence that equals, divides, or is a whole multiple of the subscription cadence.").
		WithReportableDetails(details).
		Mark(ierr.ErrValidation)
}

// allowsEmptyPrices checks if the given workflow type allows empty prices
func (s *subscriptionService) allowsEmptyPrices(workflowType *types.TemporalWorkflowType) bool {
	if workflowType == nil {
		return false
	}

	// Define workflow types that allow empty prices
	emptyPricesAllowedWorkflows := []types.TemporalWorkflowType{
		types.TemporalStripeIntegrationWorkflow,
		// Add more workflow types here as needed
	}

	return lo.Contains(emptyPricesAllowedWorkflows, *workflowType)
}

// PauseSubscription pauses an active subscription now. No invoice is raised: the period keeps its one
// cycle draft, and the subscription is scheduled to cancel if it is not resumed by the auto-cancel time.
func (s *subscriptionService) PauseSubscription(
	ctx context.Context,
	subscriptionID string,
	req *dto.PauseSubscriptionRequest,
) (*dto.PauseSubscriptionResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	prorationBehavior := lo.Ternary(req.ProrationBehavior == "", types.ProrationBehaviorNone, req.ProrationBehavior)

	ctx = activity.WithAction(ctx, subscriptionID, activity.SubscriptionPaused)

	var sub *subscription.Subscription
	var pause *subscription.SubscriptionPause
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		lockedSub, err := s.SubRepo.GetForUpdate(txCtx, subscriptionID)
		if err != nil {
			return err
		}

		pauseAt := clock.Now()
		if err := s.validatePause(txCtx, lockedSub, pauseAt); err != nil {
			return err
		}

		// The grace period comes from the request, else the subscription_config setting, else it runs to the period end.
		cancelAt := lockedSub.CurrentPeriodEnd
		if req.PauseGracePeriodDays != nil {
			cancelAt = pauseAt.AddDate(0, 0, *req.PauseGracePeriodDays)
			if cancelAt.After(lockedSub.CurrentPeriodEnd) {
				return ierr.NewError("pause_grace_period_days goes past the current period end").
					WithHint("The period's one invoice is billed at its end, so a paused subscription must be resumed or cancelled by then. Send fewer days or omit the field to cancel at the period end").
					WithReportableDetails(map[string]interface{}{
						"subscription_id":         lockedSub.ID,
						"pause_grace_period_days": *req.PauseGracePeriodDays,
						"auto_cancel_at":          cancelAt,
						"current_period_end":      lockedSub.CurrentPeriodEnd,
					}).
					Mark(ierr.ErrValidation)
			}
		} else {
			settingsSvc := NewSettingsService(s.ServiceParams).(*settingsService)
			subscriptionConfig, err := GetSetting[types.SubscriptionConfig](settingsSvc, txCtx, types.SettingKeySubscriptionConfig)
			if err != nil {
				return err
			}
			if subscriptionConfig.PauseGracePeriodDays != nil {
				if graceEnd := pauseAt.AddDate(0, 0, *subscriptionConfig.PauseGracePeriodDays); graceEnd.Before(cancelAt) {
					cancelAt = graceEnd
				}
			}
		}

		pause = &subscription.SubscriptionPause{
			ID:                  types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_PAUSE),
			SubscriptionID:      lockedSub.ID,
			PauseStatus:         types.PauseStatusActive,
			PauseMode:           types.PauseModeImmediate,
			ProrationBehavior:   prorationBehavior,
			PauseStart:          pauseAt,
			OriginalPeriodStart: lockedSub.CurrentPeriodStart,
			OriginalPeriodEnd:   lockedSub.CurrentPeriodEnd,
			Reason:              req.Reason,
			Metadata:            req.Metadata,
			EnvironmentID:       lockedSub.EnvironmentID,
			BaseModel:           types.GetDefaultBaseModel(txCtx),
		}
		if err := s.SubRepo.CreatePause(txCtx, pause); err != nil {
			return err
		}

		// The auto-cancel is an ordinary scheduled_date cancellation, so the billing run cancels the
		// subscription and finalizes the period's draft at cancelAt, and a resume reverts it.
		cancelReq := &dto.CancelSubscriptionRequest{
			CancellationType:  types.CancellationTypeScheduledDate,
			CancelAt:          &cancelAt,
			ProrationBehavior: types.ProrationBehaviorNone,
			Reason:            types.CancellationReasonPauseExpired,
		}
		originalState := &subscriptionOriginalState{
			CancelAtPeriodEnd:        lockedSub.CancelAtPeriodEnd,
			CancelAt:                 lockedSub.CancelAt,
			EndDate:                  lockedSub.EndDate,
			OriginalCurrentPeriodEnd: lockedSub.CurrentPeriodEnd,
		}
		// Marked paused before the draft moves, so a period invoice SKIPPED at $0 moves with it.
		lockedSub.SubscriptionStatus = types.SubscriptionStatusPaused
		lockedSub.PauseStatus = types.PauseStatusActive
		lockedSub.ActivePauseID = lo.ToPtr(pause.ID)
		invoiceService := NewInvoiceService(s.ServiceParams)
		if cancelAt.Before(lockedSub.CurrentPeriodEnd) {
			if _, err := invoiceService.MoveCycleDraft(txCtx, lockedSub, cancelAt, types.InvoiceBillingReasonSubscriptionCycle); err != nil {
				return err
			}
		}

		if err := s.updateSubscriptionForCancellation(txCtx, lockedSub, cancelReq.CancellationType, cancelAt, cancelReq.Reason); err != nil {
			return err
		}
		if err := s.createCancellationSchedule(txCtx, lockedSub, cancelReq, cancelAt, originalState); err != nil {
			return err
		}

		// TODO: grouped-invoicing children do not follow the parent's pause. e.g. a parent paused Feb 10 to Feb 20 still
		// bills its grouped child's usage and fixed fees for those days on the parent's invoice.
		if lockedSub.SubscriptionType == types.SubscriptionTypeParent {
			if err := s.CascadeCancelToInheritedSubscriptions(txCtx, lockedSub); err != nil {
				return err
			}
		}

		// The draft holds the active stretch so far; the period-end run reuses it.
		if _, _, err := invoiceService.GetOrComputeCurrentPeriodDraft(txCtx, lockedSub); err != nil {
			return err
		}

		sub = lockedSub
		return nil
	})
	if err != nil {
		return nil, err
	}

	s.Logger.Info(ctx, "paused subscription",
		"subscription_id", sub.ID,
		"pause_id", pause.ID,
		"pause_start", pause.PauseStart,
		"auto_cancel_at", sub.CancelAt,
		"proration_behavior", prorationBehavior)

	s.publishSystemEvent(ctx, types.WebhookEventSubscriptionUpdated, subscriptionID)
	s.publishSystemEvent(ctx, types.WebhookEventSubscriptionPaused, subscriptionID)

	return &dto.PauseSubscriptionResponse{
		Subscription: &dto.SubscriptionResponse{Subscription: sub},
		Pause:        &dto.SubscriptionPauseResponse{SubscriptionPause: pause},
	}, nil
}

// validatePause refuses a pause the subscription's current state does not allow.
func (s *subscriptionService) validatePause(ctx context.Context, sub *subscription.Subscription, pauseAt time.Time) error {
	details := map[string]interface{}{
		"subscription_id":     sub.ID,
		"subscription_status": sub.SubscriptionStatus,
		"subscription_type":   sub.SubscriptionType,
	}

	if sub.SubscriptionStatus != types.SubscriptionStatusActive {
		return ierr.NewError("only an active subscription can be paused").
			WithHint("Only active subscriptions can be paused").
			WithReportableDetails(details).
			Mark(ierr.ErrValidation)
	}

	if sub.SubscriptionType == types.SubscriptionTypeInherited || sub.SubscriptionType == types.SubscriptionTypeGroupedInvoicing {
		return ierr.NewError("a child subscription cannot be paused on its own").
			WithHint("Pause the parent subscription instead").
			WithReportableDetails(details).
			Mark(ierr.ErrValidation)
	}

	if sub.CancelAt != nil || sub.CancelAtPeriodEnd {
		return ierr.NewError("subscription is scheduled to cancel").
			WithHint("Remove the scheduled cancellation before pausing the subscription").
			WithReportableDetails(details).
			Mark(ierr.ErrValidation)
	}

	// Outside the current period the closing invoice has no valid window: the period has not
	// started yet, or it has ended and the billing run has not rolled it yet.
	if !pauseAt.After(sub.CurrentPeriodStart) || !pauseAt.Before(sub.CurrentPeriodEnd) {
		return ierr.NewError("subscription is outside its current billing period").
			WithHint("The current billing period has not started or is being renewed. Retry after the renewal").
			WithReportableDetails(map[string]interface{}{
				"subscription_id":      sub.ID,
				"current_period_start": sub.CurrentPeriodStart,
				"current_period_end":   sub.CurrentPeriodEnd,
			}).
			Mark(ierr.ErrValidation)
	}

	stripeMappings, err := s.EntityIntegrationMappingRepo.List(ctx, &types.EntityIntegrationMappingFilter{
		QueryFilter:   types.NewNoLimitPublishedQueryFilter(),
		EntityID:      sub.ID,
		EntityType:    types.IntegrationEntityTypeSubscription,
		ProviderTypes: []string{string(types.SecretProviderStripe)},
	})
	if err != nil {
		return err
	}
	if len(stripeMappings) > 0 {
		return ierr.NewError("a Stripe-managed subscription cannot be paused in Flexprice").
			WithHint("Pause the subscription in Stripe instead").
			WithReportableDetails(details).
			Mark(ierr.ErrValidation)
	}

	return nil
}

// ResumeSubscription resumes a paused subscription now. No invoice is raised: the pause's scheduled
// cancellation is reverted, the period end comes back and the period's cycle draft carries on.
func (s *subscriptionService) ResumeSubscription(
	ctx context.Context,
	subscriptionID string,
	req *dto.ResumeSubscriptionRequest,
) (*dto.ResumeSubscriptionResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	ctx = activity.WithAction(ctx, subscriptionID, activity.SubscriptionResumed)

	var sub *subscription.Subscription
	var pause *subscription.SubscriptionPause
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		// GetForUpdate reads the locked row; Get may serve a stale copy from the cache.
		lockedSub, err := s.SubRepo.GetForUpdate(txCtx, subscriptionID)
		if err != nil {
			return err
		}

		if lockedSub.SubscriptionStatus != types.SubscriptionStatusPaused || lockedSub.ActivePauseID == nil {
			return ierr.NewError("subscription is not paused").
				WithHint("Only a paused subscription can be resumed").
				WithReportableDetails(map[string]interface{}{
					"subscription_id":     lockedSub.ID,
					"subscription_status": lockedSub.SubscriptionStatus,
				}).
				Mark(ierr.ErrValidation)
		}

		resumeAt := clock.Now()
		if lockedSub.EndDate != nil && !lockedSub.EndDate.After(resumeAt) {
			return ierr.NewError("subscription has reached its end date").
				WithHint("A subscription past its end date cannot be resumed").
				WithReportableDetails(map[string]interface{}{
					"subscription_id": lockedSub.ID,
					"end_date":        lockedSub.EndDate,
				}).
				Mark(ierr.ErrValidation)
		}

		pause, err = s.SubRepo.GetPause(txCtx, *lockedSub.ActivePauseID)
		if err != nil {
			return err
		}

		// Reverting the auto-cancel restores cancel_at, end_date and the period end, and moves the draft back.
		schedule, err := s.SubScheduleRepo.GetPendingBySubscriptionAndType(txCtx, lockedSub.ID, types.SubscriptionScheduleChangeTypeCancellation)
		if err != nil {
			return err
		}
		if schedule != nil {
			scheduleService := NewSubscriptionScheduleService(s.ServiceParams, nil).(*subscriptionScheduleService)
			if err := scheduleService.cancelSchedule(txCtx, schedule); err != nil {
				return err
			}
		}

		lockedSub, err = s.SubRepo.GetForUpdate(txCtx, subscriptionID)
		if err != nil {
			return err
		}
		lockedSub.SubscriptionStatus = types.SubscriptionStatusActive
		lockedSub.PauseStatus = types.PauseStatusNone
		lockedSub.ActivePauseID = nil
		if err := s.SubRepo.Update(txCtx, lockedSub); err != nil {
			return err
		}

		pause.PauseStatus = types.PauseStatusCompleted
		pause.ResumeMode = types.ResumeModeImmediate
		pause.ResumedAt = lo.ToPtr(resumeAt)
		pause.UpdatedBy = types.GetUserID(txCtx)
		if len(req.Metadata) > 0 {
			if pause.Metadata == nil {
				pause.Metadata = types.Metadata{}
			}
			for key, value := range req.Metadata {
				pause.Metadata[key] = value
			}
		}
		if err := s.SubRepo.UpdatePause(txCtx, pause); err != nil {
			return err
		}

		if lockedSub.SubscriptionType == types.SubscriptionTypeParent {
			if err := s.cascadeResumeToInherited(txCtx, lockedSub); err != nil {
				return err
			}
		}

		sub = lockedSub
		return nil
	})
	if err != nil {
		return nil, err
	}

	s.Logger.Info(ctx, "resumed subscription",
		"subscription_id", sub.ID,
		"pause_id", pause.ID,
		"resumed_at", pause.ResumedAt,
		"current_period_end", sub.CurrentPeriodEnd)

	s.publishSystemEvent(ctx, types.WebhookEventSubscriptionUpdated, subscriptionID)
	s.publishSystemEvent(ctx, types.WebhookEventSubscriptionResumed, subscriptionID)

	return &dto.ResumeSubscriptionResponse{
		Subscription: &dto.SubscriptionResponse{Subscription: sub},
		Pause:        &dto.SubscriptionPauseResponse{SubscriptionPause: pause},
	}, nil
}

// GetPause gets a subscription pause by ID
func (s *subscriptionService) GetPause(ctx context.Context, pauseID string) (*subscription.SubscriptionPause, error) {
	pause, err := s.SubRepo.GetPause(ctx, pauseID)
	if err != nil {
		return nil, err
	}
	return pause, nil
}

// ListPauses lists all pauses for a subscription
func (s *subscriptionService) ListPauses(ctx context.Context, subscriptionID string) (*dto.ListSubscriptionPausesResponse, error) {
	pauses, err := s.SubRepo.ListPauses(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}
	return dto.NewListSubscriptionPausesResponse(pauses), nil
}

// publishSubscriptionCreatedEvent publishes the subscription.created event with enriched fields
// (CustomerID, PaymentBehavior, CollectionMethod) needed for integration dispatch filtering.
func (s *subscriptionService) publishSubscriptionCreatedEvent(ctx context.Context, sub *subscription.Subscription) {
	eventPayload := webhookDto.InternalSubscriptionEvent{
		EventType:        types.WebhookEventSubscriptionCreated,
		SubscriptionID:   sub.ID,
		CustomerID:       sub.CustomerID,
		PaymentBehavior:  sub.PaymentBehavior,
		CollectionMethod: sub.CollectionMethod,
		TenantID:         types.GetTenantID(ctx),
		EnvironmentID:    types.GetEnvironmentID(ctx),
	}

	webhookPayload, err := json.Marshal(eventPayload)
	if err != nil {
		s.Logger.Error(ctx, "failed to marshal webhook payload", "error", err)
		return
	}

	webhookEvent := &types.WebhookEvent{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SYSTEM_EVENT),
		EventName:     types.WebhookEventSubscriptionCreated,
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		UserID:        types.GetUserID(ctx),
		Timestamp:     clock.Now(),
		Payload:       json.RawMessage(webhookPayload),
		EntityType:    types.SystemEntityTypeSubscription,
		EntityID:      sub.ID,
	}
	if err := s.WebhookPublisher.PublishWebhook(ctx, webhookEvent); err != nil {
		s.Logger.Error(ctx, "failed to publish webhook event", "event_name", webhookEvent.EventName, "error", err)
	}
}

func (s *subscriptionService) publishSystemEvent(ctx context.Context, eventName types.WebhookEventName, subscriptionID string) {

	eventPayload := webhookDto.InternalSubscriptionEvent{
		SubscriptionID: subscriptionID,
		TenantID:       types.GetTenantID(ctx),
	}

	webhookPayload, err := json.Marshal(eventPayload)

	if err != nil {
		s.Logger.Error(ctx, "failed to marshal webhook payload", "error", err)
		return
	}

	webhookEvent := &types.WebhookEvent{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SYSTEM_EVENT),
		EventName:     eventName,
		TenantID:      types.GetTenantID(ctx),
		EnvironmentID: types.GetEnvironmentID(ctx),
		UserID:        types.GetUserID(ctx),
		Timestamp:     clock.Now(),
		Payload:       json.RawMessage(webhookPayload),
		EntityType:    types.SystemEntityTypeSubscription,
		EntityID:      subscriptionID,
	}
	if err := s.WebhookPublisher.PublishWebhook(ctx, webhookEvent); err != nil {
		s.Logger.Error(ctx, "failed to publish webhook event", "event_name", webhookEvent.EventName, "error", err)
	}
	NewUsageRollupService(s.ServiceParams).ClearEligibility(ctx, UsageRollupSubscription, subscriptionID)
}

func (s *subscriptionService) PublishCancellationEvents(ctx context.Context, sub *subscription.Subscription) {
	s.publishSystemEvent(ctx, types.WebhookEventSubscriptionUpdated, sub.ID)
	s.publishSystemEvent(ctx, types.WebhookEventSubscriptionCancelled, sub.ID)
}

// ProcessSubscriptionRenewalDueAlert processes subscriptions that are due for renewal in 24 hours
func (s *subscriptionService) ProcessSubscriptionRenewalDueAlert(ctx context.Context, referenceTime time.Time) error {
	subscriptions, err := s.SubRepo.ListSubscriptionsDueForRenewal(ctx, referenceTime)
	if err != nil {
		s.Logger.Error(ctx, "failed to list subscriptions due for renewal", "error", err)
		return err
	}

	if len(subscriptions) == 0 {
		s.Logger.Info(ctx, "no subscriptions due for renewal found")
		return nil
	}

	s.Logger.Info(ctx, "found subscriptions due for renewal", "count", len(subscriptions))

	for _, sub := range subscriptions {
		ctx = context.WithValue(ctx, types.CtxTenantID, sub.TenantID)
		ctx = context.WithValue(ctx, types.CtxEnvironmentID, sub.EnvironmentID)
		s.publishSystemEvent(ctx, types.WebhookEventSubscriptionRenewalDue, sub.ID)
	}

	return nil
}

func (s *subscriptionService) buildPriceToLineItemsMap(
	ctx context.Context,
	sub *subscription.Subscription,
	originalPriceToLineItemMap map[string]string,
) (map[string][]string, error) {
	filter := types.NewNoLimitSubscriptionLineItemFilter()
	filter.SubscriptionIDs = []string{sub.ID}
	filter.ActiveFilter = true
	lineItems, err := s.SubscriptionLineItemRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	priceToLineItems := make(map[string][]string, len(lineItems))
	seen := make(map[string]bool, len(lineItems))
	for _, item := range lineItems {
		if item.PriceID == "" || item.ID == "" {
			continue
		}
		seen[item.PriceID+"|"+item.ID] = true
		priceToLineItems[item.PriceID] = append(priceToLineItems[item.PriceID], item.ID)
	}

	for priceID, lineItemID := range originalPriceToLineItemMap {
		if priceID == "" || lineItemID == "" || seen[priceID+"|"+lineItemID] {
			continue
		}
		priceToLineItems[priceID] = append(priceToLineItems[priceID], lineItemID)
	}

	return priceToLineItems, nil
}

// handleSubCoupons processes coupons for a subscription
// Converts deprecated Coupons and LineItemCoupons fields to SubscriptionCouponRequest format and applies them
func (s *subscriptionService) handleSubCoupons(
	ctx context.Context,
	sub *subscription.Subscription,
	req dto.CreateSubscriptionRequest,
	originalPriceToLineItemMap map[string]string,
) error {
	priceToLineItems, err := s.buildPriceToLineItemsMap(ctx, sub, originalPriceToLineItemMap)
	if err != nil {
		return err
	}

	// Convert deprecated fields to SubscriptionCouponRequest format
	var subscriptionCoupons []dto.SubscriptionCouponRequest
	for _, couponID := range req.Coupons {
		if couponID != "" {
			subscriptionCoupons = append(subscriptionCoupons, dto.SubscriptionCouponRequest{
				CouponID:  couponID,
				StartDate: sub.StartDate,
			})
		}
	}

	// Process LineItemCoupons - resolve priceID to lineItemID
	for priceID, couponIDs := range req.LineItemCoupons {
		for _, couponID := range couponIDs {
			if couponID == "" {
				continue
			}
			lineItemIDs := priceToLineItems[priceID]
			if len(lineItemIDs) == 0 {
				return ierr.NewError("price_id does not match any line item on this subscription").
					WithHintf("Cannot apply coupon '%s': no line item on this subscription uses price '%s'", couponID, priceID).
					WithReportableDetails(map[string]interface{}{"coupon_id": couponID, "price_id": priceID}).
					Mark(ierr.ErrValidation)
			}

			for _, lineItemID := range lineItemIDs {
				subscriptionCoupons = append(subscriptionCoupons, dto.SubscriptionCouponRequest{
					CouponID:   couponID,
					LineItemID: lo.ToPtr(lineItemID),
					StartDate:  sub.StartDate,
				})
			}
		}
	}

	// Process new SubscriptionCoupons (preferred path): resolve code → ID, price → line item
	for _, input := range req.SubscriptionCoupons {
		if err := input.Validate(); err != nil {
			return ierr.WithError(err).
				WithHint("Invalid subscription_coupons entry").
				Mark(ierr.ErrValidation)
		}
		c, err := s.CouponRepo.GetByCode(ctx, input.CouponCode)
		if err != nil {
			return ierr.WithError(err).
				WithHintf("Coupon with code '%s' not found", input.CouponCode).
				Mark(ierr.ErrNotFound)
		}
		startDate := sub.StartDate
		if input.StartDate != nil {
			startDate = *input.StartDate
		}
		couponReq := dto.SubscriptionCouponRequest{
			CouponID:  c.ID,
			StartDate: startDate,
			EndDate:   input.EndDate,
		}
		if input.PriceID == nil {
			subscriptionCoupons = append(subscriptionCoupons, couponReq)
			continue
		}

		lineItemIDs := priceToLineItems[*input.PriceID]
		if len(lineItemIDs) == 0 {
			return ierr.NewError("price_id does not match any line item on this subscription").
				WithHintf("Cannot apply coupon '%s': no line item on this subscription uses price '%s'", input.CouponCode, *input.PriceID).
				WithReportableDetails(map[string]interface{}{"coupon_code": input.CouponCode, "price_id": *input.PriceID}).
				Mark(ierr.ErrValidation)
		}

		for _, lineItemID := range lineItemIDs {
			scoped := couponReq
			scoped.LineItemID = lo.ToPtr(lineItemID)
			subscriptionCoupons = append(subscriptionCoupons, scoped)
		}
	}

	if len(subscriptionCoupons) == 0 {
		return nil
	}

	s.Logger.Info(ctx, "handling subscription and line item coupon associations",
		"subscription_id", sub.ID,
		"coupon_count", len(subscriptionCoupons))

	couponAssociationService := NewCouponAssociationService(s.ServiceParams)
	if err := couponAssociationService.ApplyCouponsToSubscription(ctx, sub, subscriptionCoupons); err != nil {
		return ierr.WithError(err).
			WithHint("Failed to apply coupons to subscription").
			WithReportableDetails(map[string]interface{}{
				"subscription_id": sub.ID,
				"coupon_count":    len(subscriptionCoupons),
			}).
			Mark(ierr.ErrInternal)
	}

	s.Logger.Info(ctx, "successfully applied all coupons to subscription",
		"subscription_id", sub.ID,
		"coupon_count", len(subscriptionCoupons))

	return nil
}

// handleSubscriptionAddons attaches the creation request's addons as one change.
func (s *subscriptionService) handleSubscriptionAddons(
	ctx context.Context,
	subscription *subscription.Subscription,
	addonRequests []dto.AddAddonToSubscriptionRequest,
) error {
	if len(addonRequests) == 0 {
		return nil
	}

	s.Logger.Info(ctx, "processing addons for subscription",
		"subscription_id", subscription.ID,
		"addons_count", len(addonRequests))

	adds := make([]AddonAdd, 0, len(addonRequests))
	for i := range addonRequests {
		addonReq := addonRequests[i]

		// Attach at the subscription's own start unless the caller named a date.
		if addonReq.StartDate == nil && addonReq.ChangeAt == nil {
			addonReq.StartDate = &subscription.StartDate
		}

		// The opening invoice already prices these line items, so settling a second
		// proration would charge the addon twice. Grants still follow the subscription.
		addonReq.ProrationBehavior = types.ProrationBehaviorNone
		addonReq.ProrationSettings = dto.NewProrationSettings(subscription.ProrationBehavior)

		adds = append(adds, AddonAdd{Request: &addonReq})
	}

	changeSvc := NewAddonChangeService(s.ServiceParams)
	config, err := changeSvc.Resolve(ctx, AddonChangeRequest{Subscription: subscription, Adds: adds})
	if err != nil {
		return err
	}

	// Persists the changes but not raise the invoice
	return changeSvc.Persist(ctx, config)
}

// AddAddonToSubscription is the deprecated single-addon route, served by the batch path so
// there is one implementation. The response is rebuilt from what the batch reports.
func (s *subscriptionService) AddAddonToSubscription(
	ctx context.Context,
	req *dto.AddAddonRequest,
) (*dto.AddAddonToSubscriptionResponse, error) {
	req.ApplyDefaults()
	if err := req.Validate(); err != nil {
		return nil, err
	}

	resp, err := NewSubscriptionModificationService(s.ServiceParams).Execute(ctx, req.SubscriptionID,
		dto.ExecuteSubscriptionModifyRequest{
			Type:     dto.SubscriptionModifyTypeAddon,
			Checkout: req.Checkout,
			BulkAddonParams: &dto.SubModifyBulkAddonParams{
				Adds: []*dto.AddAddonToSubscriptionRequest{&req.AddAddonToSubscriptionRequest},
			},
		})
	if err != nil {
		return nil, err
	}

	// An add-only change reports exactly one association, the one it created.
	changed := resp.ChangedResources.AddonAssociations
	if len(changed) == 0 {
		return nil, ierr.NewError("addon change reported no created association").
			Mark(ierr.ErrInternal)
	}

	association, err := s.AddonAssociationRepo.GetByID(ctx, changed[0].ID)
	if err != nil {
		return nil, err
	}

	return &dto.AddAddonToSubscriptionResponse{
		AddonAssociation: association,
		CheckoutSession:  resp.CheckoutSession,
		Invoice:          lo.Ternary(resp.CheckoutSession != nil, gatedDraftInvoice(resp), nil),
	}, nil
}

func gatedDraftInvoice(resp *dto.SubscriptionModifyResponse) *dto.InvoiceResponse {
	if len(resp.ChangedResources.Invoices) == 0 {
		return nil
	}

	return resp.ChangedResources.Invoices[0].Invoice
}

// createAddonAttachParams resolves everything an attach needs — validations, prices, association and
// line items — and writes NOTHING.
func (s *subscriptionService) createAddonAttachParams(
	ctx context.Context,
	sub *subscription.Subscription,
	req *dto.AddAddonToSubscriptionRequest,
	existing *addonassociation.AddonAssociation,
) (*addonAttachParams, error) {
	req.ApplyDefaults()
	if err := req.Validate(); err != nil {
		return nil, err
	}

	// Get addon via addon service to reuse validations
	addonService := NewAddonService(s.ServiceParams)
	a, err := addonService.GetAddon(ctx, req.AddonID)
	if err != nil {
		return nil, err
	}

	if a.Addon.Status != types.StatusPublished {
		return nil, ierr.NewError("addon is not published").
			WithHint("Cannot add inactive addon to subscription").
			Mark(ierr.ErrValidation)
	}

	// Check if subscription is in a state that allows addon attachment
	// Draft is allowed to support shopping-cart preview flows where addons are
	// attached before the subscription goes live. Trialing is intentionally
	// excluded — add it here if trialing subscriptions should also accept addons.
	allowedStatuses := []types.SubscriptionStatus{
		types.SubscriptionStatusActive,
		types.SubscriptionStatusDraft,
	}
	if !lo.Contains(allowedStatuses, sub.SubscriptionStatus) {
		return nil, ierr.NewError("subscription status does not allow addon attachment").
			WithHint("Addon can only be added to active or draft subscriptions").
			Mark(ierr.ErrValidation)
	}

	// Validate and filter prices for the addon
	validPrices, err := s.ValidateAndFilterPricesForSubscription(ctx, req.AddonID, types.PRICE_ENTITY_TYPE_ADDON, sub, nil, nil)
	if err != nil {
		return nil, err
	}

	// Price map for override processing, keyed by price ID (same pattern createSubscription uses)
	priceMap := make(map[string]*dto.PriceResponse, len(validPrices))
	for _, p := range validPrices {
		priceMap[p.Price.ID] = p
	}

	addonAssociation := existing
	if addonAssociation == nil {
		addonAssociation = req.ToAddonAssociation(
			ctx,
			sub.ID,
			types.AddonAssociationEntityTypeSubscription,
		)
		// Stamp the association at the addon's current usage-price sequence so a
		// freshly attached addon is considered already-synced and the sync status
		// does not report it as behind (mirrors subscription creation for plans).
		currentAddonSeq, seqErr := s.AddonPriceSyncRepo.CurrentAddonSequence(ctx, req.AddonID)
		if seqErr != nil {
			return nil, ierr.WithError(seqErr).
				WithHint("Failed to read current addon price sequence").
				WithReportableDetails(map[string]any{"addon_id": req.AddonID}).
				Mark(ierr.ErrDatabase)
		}
		addonAssociation.SyncedPriceSequence = currentAddonSeq
	}

	addonRequestedStart := lo.Ternary(req.StartDate != nil, lo.FromPtr(req.StartDate), clock.Now())
	if req.StartDate == nil && sub.CurrentPeriodStart.After(addonRequestedStart) {
		addonRequestedStart = sub.CurrentPeriodStart
	}

	// A onetime addon ends on the boundary of the period containing its start date; any
	// other cadence renews each period and keeps the zero time.
	var onetimePeriodEnd time.Time
	if req.Cadence == types.AddonCadenceOnetime {
		periodEnd, err := addonPeriodEndForStartDate(sub, addonRequestedStart)
		if err != nil {
			return nil, err
		}

		onetimePeriodEnd = periodEnd
		addonAssociation.EndDate = &onetimePeriodEnd
	}

	// Create line items for addon prices
	lineItems, lineItemBucketCfgs, err := s.buildAddonLineItems(
		ctx, sub, req, validPrices, a.Addon.Name, addonAssociation.ID, addonRequestedStart, onetimePeriodEnd,
	)
	if err != nil {
		return nil, err
	}

	// createLineItemFromPrice clamps every line item's start to max(requestedStart, price.StartDate),
	// so anchoring the proration at requestedStart alone would price a window the addon is not live for.
	// e.g. attach Jan 10 with a price starting Jan 15 → prorate from Jan 15.
	// A backdated start is charged from the current period start: closed periods are never billed.
	prorationEffectiveDate := types.LatestOf(addonRequestedStart, sub.CurrentPeriodStart)
	for _, li := range lineItems {
		prorationEffectiveDate = types.LatestOf(li.StartDate, prorationEffectiveDate)
	}

	// Ensure subscription-level and line-item-level commitments don't conflict
	originalLineItems := sub.LineItems
	sub.LineItems = lo.Flatten([][]*subscription.SubscriptionLineItem{originalLineItems, lineItems})
	err = s.validateSubscriptionLevelCommitment(sub)
	sub.LineItems = originalLineItems
	if err != nil {
		return nil, err
	}

	if err := s.validateAddonAttachSubscriptionEntitlementGrant(ctx, sub, req.AddonID, lineItems); err != nil {
		return nil, err
	}

	return &addonAttachParams{
		subscription:   sub,
		request:        req,
		association:    addonAssociation,
		lineItems:      lineItems,
		bucketCfgs:     lineItemBucketCfgs,
		priceMap:       priceMap,
		requestedStart: addonRequestedStart,
		effectiveDate:  prorationEffectiveDate,
		isReplay:       existing != nil,
	}, nil
}

// TerminateSubscriptionResources terminates all line items, addon associations, and credit
// grants tied to a subscription as of req.EffectiveDate. Called either synchronously (immediate
// cancellation, from CancelSubscription) or from processSubscriptionPeriod's period-rollover
// loop when a previously-scheduled cancellation actually fires. Never called at scheduling
// time for end_of_period/scheduled_date cancellations — that's the whole point: a pending
// schedule can then be reverted via the Cancel Subscription Schedule API without leaving
// these resources terminated while the subscription itself goes back to active.
func (s *subscriptionService) TerminateSubscriptionResources(
	ctx context.Context,
	req dto.TerminateSubscriptionResourcesRequest,
) error {
	if err := req.Validate(); err != nil {
		return err
	}

	if err := s.cancelAddonsForSubscription(ctx, req.SubscriptionID, req.EffectiveDate, req.CancellationReason); err != nil {
		return err
	}

	if err := s.cancelAllLineItemsForSubscription(ctx, req.SubscriptionID, req.EffectiveDate); err != nil {
		return err
	}

	creditGrantService := NewCreditGrantService(s.ServiceParams)
	if err := creditGrantService.CancelFutureSubscriptionGrants(ctx, dto.CancelFutureSubscriptionGrantsRequest{
		SubscriptionID: req.SubscriptionID,
		EffectiveDate:  &req.EffectiveDate,
	}); err != nil {
		return err
	}

	if err := NewCommitmentService(s.ServiceParams).TerminateForSubscription(ctx, req.SubscriptionID, req.EffectiveDate); err != nil {
		return err
	}

	return nil
}

// listPendingAddonAssociations returns the subscription's addon associations that are still
// awaiting payment.
func (s *subscriptionService) listPendingAddonAssociations(
	ctx context.Context,
	subscriptionID string,
) ([]*addonassociation.AddonAssociation, error) {
	filter := types.NewNoLimitAddonAssociationFilter()
	filter.EntityType = lo.ToPtr(types.AddonAssociationEntityTypeSubscription)
	filter.EntityIDs = []string{subscriptionID}
	filter.AddonStatus = lo.ToPtr(string(types.AddonStatusPending))

	return s.AddonAssociationRepo.List(ctx, filter)
}

// Called during subscription cancellation (immediate or end_of_period) with the effective cancellation date.
// Uses the same GetActiveAddonAssociation path as the API so we reliably find all active addons on the subscription.
func (s *subscriptionService) cancelAddonsForSubscription(ctx context.Context, subscriptionID string, effectiveDate time.Time, reason string) error {
	logger := s.Logger.With(
		"subscription_id", subscriptionID,
		"effective_date", effectiveDate,
	)

	addonService := NewAddonService(s.ServiceParams)
	activeAddons, err := addonService.GetActiveAddonAssociation(ctx, dto.GetActiveAddonAssociationRequest{
		EntityID:   subscriptionID,
		EntityType: types.AddonAssociationEntityTypeSubscription,
	})
	if err != nil {
		return ierr.WithError(err).
			WithHint("Failed to get active addon associations for subscription").
			Mark(ierr.ErrDatabase)
	}

	// Pending associations are gated behind an unpaid checkout and are invisible to the
	// active read above, but they must be cancelled here too or they outlive the subscription.
	pendingAddons, err := s.listPendingAddonAssociations(ctx, subscriptionID)
	if err != nil {
		return ierr.WithError(err).
			WithHint("Failed to get pending addon associations for subscription").
			Mark(ierr.ErrDatabase)
	}

	associations := make([]*addonassociation.AddonAssociation, 0, len(pendingAddons))
	if activeAddons != nil {
		for _, addonResp := range activeAddons.Items {
			if addonResp == nil || addonResp.AddonAssociation == nil {
				continue
			}
			associations = append(associations, addonResp.AddonAssociation)
		}
	}
	associations = append(associations, pendingAddons...)

	if len(associations) == 0 {
		logger.Debug(ctx, "no addon associations to cancel")
		return nil
	}

	logger.Info(ctx, "cancelling addon associations for subscription",
		"subscription_id", subscriptionID,
		"addon_count", len(associations),
		"pending_addon_count", len(pendingAddons))

	cancellationReason := "Subscription cancelled"
	if reason != "" {
		cancellationReason = fmt.Sprintf("Subscription cancelled: %s", reason)
	}

	addonIDsToCancel := make(map[string]struct{}, len(associations))

	for _, association := range associations {
		// A pending association's EndDate is the onetime cadence boundary stamped at attach
		// time, not a removal schedule, so it must still be cancelled here.
		isPending := association.AddonStatus == types.AddonStatusPending

		// Skip if already has end date (already scheduled for removal)
		if !isPending && association.EndDate != nil && !association.EndDate.IsZero() {
			logger.Debug(ctx, "addon association already has end date, skipping",
				"addon_association_id", association.ID,
				"end_date", association.EndDate)
			continue
		}

		addonIDsToCancel[association.AddonID] = struct{}{}

		association.AddonStatus = types.AddonStatusCancelled
		association.CancellationReason = cancellationReason
		association.CancelledAt = &effectiveDate
		association.EndDate = &effectiveDate

		if err := s.AddonAssociationRepo.Update(ctx, association); err != nil {
			logger.Error(ctx, "failed to update addon association",
				"addon_association_id", association.ID,
				"error", err)
			return ierr.WithError(err).
				WithHintf("Failed to cancel addon association %s", association.ID).
				Mark(ierr.ErrDatabase)
		}

		logger.Info(ctx, "cancelled addon association",
			"addon_association_id", association.ID,
			"addon_id", association.AddonID)
	}

	if len(addonIDsToCancel) == 0 {
		return nil
	}

	addonIDList := lo.Keys(addonIDsToCancel)
	lineItemFilter := types.NewNoLimitSubscriptionLineItemFilter()
	lineItemFilter.SubscriptionIDs = []string{subscriptionID}
	lineItemFilter.EntityIDs = addonIDList
	lineItemFilter.EntityType = lo.ToPtr(types.SubscriptionLineItemEntityTypeAddon)

	allLineItems, err := s.SubscriptionLineItemRepo.List(ctx, lineItemFilter)
	if err != nil {
		logger.Error(ctx, "failed to list subscription line items for addon termination",
			"subscription_id", subscriptionID,
			"error", err)
		return ierr.WithError(err).
			WithHint("Failed to list subscription line items for addon termination").
			Mark(ierr.ErrDatabase)
	}

	logger.Info(ctx, "listed addon line items for termination",
		"subscription_id", subscriptionID,
		"entity_ids_filter", addonIDList,
		"line_items_found", len(allLineItems))

	terminated := 0
	for _, lineItem := range allLineItems {
		if !lineItem.EndDate.IsZero() {
			continue
		}

		termFrom := effectiveDate
		if lineItem.StartDate.After(effectiveDate) {
			termFrom = lineItem.StartDate
		}
		deleteReq := dto.DeleteSubscriptionLineItemRequest{EffectiveFrom: &termFrom}
		if _, err := s.deleteSubscriptionLineItem(ctx, lineItem.ID, deleteReq); err != nil {
			logger.Error(ctx, "failed to terminate addon line item",
				"line_item_id", lineItem.ID,
				"entity_id", lineItem.EntityID,
				"error", err)
			return ierr.WithError(err).
				WithHintf("Failed to terminate line item %s (entity_type=addon, entity_id=%s)", lineItem.ID, lineItem.EntityID).
				Mark(ierr.ErrDatabase)
		}
		terminated++
	}

	logger.Info(ctx, "terminated addon line items for subscription",
		"subscription_id", subscriptionID,
		"addon_ids_count", len(addonIDsToCancel),
		"line_items_terminated", terminated)

	return nil
}

// RemoveAddonFromSubscription removes an addon from a subscription by addon association ID
// RemoveAddonFromSubscription is the deprecated single-addon route. The body names only the
// association, so the subscription is read back off it before delegating to the batch path.
func (s *subscriptionService) RemoveAddonFromSubscription(ctx context.Context, req *dto.RemoveAddonRequest) error {
	association, err := s.AddonAssociationRepo.GetByID(ctx, req.AddonAssociationID)
	if err != nil {
		return err
	}

	_, err = NewSubscriptionModificationService(s.ServiceParams).Execute(ctx, association.EntityID,
		dto.ExecuteSubscriptionModifyRequest{
			Type: dto.SubscriptionModifyTypeAddon,
			BulkAddonParams: &dto.SubModifyBulkAddonParams{
				Removes: []*dto.RemoveAddonRequest{req},
			},
		})
	return err
}

func (s *subscriptionService) buildAddonLineItems(
	ctx context.Context,
	sub *subscription.Subscription,
	req *dto.AddAddonToSubscriptionRequest,
	validPrices []*dto.PriceResponse,
	addonName string,
	associationID string,
	requestedStart time.Time,
	onetimePeriodEnd time.Time,
) ([]*subscription.SubscriptionLineItem, map[string]*dto.LineItemCommitmentConfig, error) {
	lineItems := make([]*subscription.SubscriptionLineItem, 0, len(validPrices))
	lineItemBucketCfgs := make(map[string]*dto.LineItemCommitmentConfig)

	for _, priceResponse := range validPrices {
		lineItem := s.createLineItemFromPrice(ctx, priceResponse, sub, req.AddonID, associationID, requestedStart)

		// Onetime: end at the period boundary containing the start date.
		// Recurring: no end date (renews each period).
		if req.Cadence == types.AddonCadenceOnetime {
			lineItem.EndDate = onetimePeriodEnd
		}

		cfg, err := s.applyLineItemCommitmentFromMap(ctx, sub, lineItem, req.LineItemCommitments)
		if err != nil {
			return nil, nil, err
		}
		if cfg != nil && len(cfg.CommitmentTimeBuckets) > 0 {
			lineItemBucketCfgs[lineItem.ID] = cfg
		}
		// Addons carry no price overrides, so PriceID is already final here.
		if err := s.validateLineItemCommitment(ctx, lineItem); err != nil {
			return nil, nil, err
		}
		lineItems = append(lineItems, lineItem)
	}

	return lineItems, lineItemBucketCfgs, nil
}

// createLineItemFromPrice creates a subscription line item from a price for addon additions.
func (s *subscriptionService) createLineItemFromPrice(ctx context.Context, priceResponse *dto.PriceResponse, sub *subscription.Subscription, addonID, addonAssociationID string, addonRequestedStart time.Time) *subscription.SubscriptionLineItem {
	price := priceResponse.Price

	lineItemStart := addonRequestedStart
	if price.StartDate != nil && price.StartDate.After(lineItemStart) {
		lineItemStart = *price.StartDate
	}

	lineItem := &subscription.SubscriptionLineItem{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
		SubscriptionID:     sub.ID,
		CustomerID:         sub.CustomerID,
		EntityID:           addonID,
		EntityType:         types.SubscriptionLineItemEntityTypeAddon,
		PriceID:            price.ID,
		PriceType:          price.Type,
		Currency:           sub.Currency,
		BillingPeriod:      price.BillingPeriod,
		BillingPeriodCount: price.BillingPeriodCount,
		InvoiceCadence:     price.InvoiceCadence,
		StartDate:          lineItemStart,
		EndDate:            time.Time{},
		Metadata: map[string]string{
			"addon_id":        addonID,
			"subscription_id": sub.ID,
			"addon_quantity":  "1",
			"addon_status":    string(types.AddonStatusActive),
		},
		AddonAssociationID: lo.ToPtr(addonAssociationID),
		EnvironmentID:      sub.EnvironmentID,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}

	lineItem.DisplayName = price.DisplayName

	// Set price-related fields
	if price.Type == types.PRICE_TYPE_USAGE && price.MeterID != "" && priceResponse.Meter != nil {
		lineItem.MeterID = price.MeterID
		lineItem.MeterDisplayName = priceResponse.Meter.Name
		lineItem.Quantity = decimal.Zero
	} else {
		if price.MinQuantity != nil && !price.MinQuantity.IsZero() {
			lineItem.Quantity = lo.FromPtr(price.MinQuantity)
		} else {
			lineItem.Quantity = decimal.NewFromInt(1)
		}
	}

	// Copy price unit fields from price to line item
	lineItem.PriceUnitID = price.PriceUnitID
	lineItem.PriceUnit = price.PriceUnit

	return lineItem
}

// shiftAddonLineItemDates updates StartDate (and EndDate for one-time addons) of all
// addon associations and their line items to newStartDate. Called during draft activation
// so that addon dates stay consistent with the new subscription start date.
func (s *subscriptionService) shiftAddonLineItemDates(
	ctx context.Context,
	sub *subscription.Subscription,
	newStartDate time.Time,
) error {
	assocFilter := types.NewNoLimitAddonAssociationFilter()
	assocFilter.EntityType = lo.ToPtr(types.AddonAssociationEntityTypeSubscription)
	assocFilter.EntityIDs = []string{sub.ID}
	assocFilter.AddonStatus = lo.ToPtr(string(types.AddonStatusActive))

	associations, err := s.AddonAssociationRepo.List(ctx, assocFilter)
	if err != nil {
		return err
	}

	for _, assoc := range associations {
		// EndDate is set only for one-time cadence addons at creation time.
		// Draft subscriptions cannot have cancelled associations (cancellation
		// requires an active/trialing subscription), so EndDate != nil reliably
		// identifies one-time addons here.
		isOnetime := assoc.EndDate != nil

		var newEnd time.Time
		if isOnetime {
			newEnd, err = addonPeriodEndForStartDate(sub, newStartDate)
			if err != nil {
				return err
			}
			assoc.EndDate = &newEnd
			if err := s.AddonAssociationRepo.Update(ctx, assoc); err != nil {
				return err
			}
		}

		liFilter := types.NewNoLimitSubscriptionLineItemFilter()
		liFilter.SubscriptionIDs = []string{sub.ID}
		liFilter.AddonAssociationIDs = []string{assoc.ID}
		liFilter.EntityType = lo.ToPtr(types.SubscriptionLineItemEntityTypeAddon)

		lineItems, err := s.SubscriptionLineItemRepo.List(ctx, liFilter)
		if err != nil {
			return err
		}

		for _, item := range lineItems {
			item.StartDate = newStartDate
			if isOnetime {
				item.EndDate = newEnd
			}
			if err := s.SubscriptionLineItemRepo.Update(ctx, item); err != nil {
				return err
			}
		}
	}

	return nil
}

// addonPeriodEndForStartDate returns the end of the billing period that contains startDate.
func addonPeriodEndForStartDate(sub *subscription.Subscription, startDate time.Time) (time.Time, error) {
	p, err := types.FindPeriodForDate(&types.FindPeriodForDateParams{
		Target:           startDate,
		KnownPeriodStart: sub.CurrentPeriodStart,
		KnownPeriodEnd:   sub.CurrentPeriodEnd,
		Anchor:           sub.BillingAnchor,
		PeriodCount:      sub.BillingPeriodCount,
		BillingPeriod:    sub.BillingPeriod,
		Timezone:         sub.Timezone,
	})
	if err != nil {
		return time.Time{}, err
	}
	return p.End, nil
}

func (s *subscriptionService) buildAddonProrationEntries(
	ctx context.Context,
	lineItems []*subscription.SubscriptionLineItem,
	action types.ProrationAction,
) ([]LineItemProrationEntry, error) {
	priceSvc := NewPriceService(s.ServiceParams)

	entries := make([]LineItemProrationEntry, 0, len(lineItems))
	for _, lineItem := range lineItems {
		// A previewed override price is unsaved, so it is only on the line item.
		linePrice := lineItem.Price
		if linePrice == nil || linePrice.ID != lineItem.PriceID {
			priceResp, err := priceSvc.GetPrice(ctx, lineItem.PriceID)
			if err != nil {
				return nil, err
			}
			linePrice = priceResp.Price
		}

		entry := LineItemProrationEntry{
			LineItem: lineItem,
			Action:   action,
		}
		if action == types.ProrationActionAddItem {
			entry.NewPrice, entry.NewQuantity = linePrice, lineItem.Quantity
		} else {
			entry.CurrentPrice, entry.CurrentQuantity = linePrice, lineItem.Quantity
		}
		entries = append(entries, entry)
	}

	return entries, nil
}

// activateIncompleteSubscription activates an incomplete subscription after its invoice is paid.
func (s *subscriptionService) activateIncompleteSubscription(ctx context.Context, sub *subscription.Subscription) error {
	subscriptionID := sub.ID
	s.Logger.Info(ctx, "activating incomplete subscription", "subscription_id", subscriptionID)

	// Check if subscription is in incomplete status
	if sub.SubscriptionStatus != types.SubscriptionStatusIncomplete {
		// If the subscription is not in incomplete status, do nothing
		return nil
	}

	// Update subscription status to active
	sub.SubscriptionStatus = types.SubscriptionStatusActive

	// Update the subscription in database
	err := s.SubRepo.Update(activity.WithAction(ctx, sub.ID, activity.SubscriptionActivated), sub)
	if err != nil {
		return ierr.WithError(err).
			WithHint("Failed to update subscription status").
			WithReportableDetails(map[string]interface{}{
				"subscription_id": subscriptionID,
			}).
			Mark(ierr.ErrDatabase)
	}
	NotifySubscriptionChanged(ctx, s.ServiceParams, sub.ID)

	s.Logger.Info(ctx, "successfully activated incomplete subscription",
		"subscription_id", subscriptionID,
		"previous_status", types.SubscriptionStatusIncomplete,
		"new_status", types.SubscriptionStatusActive)

	// Process any pending credit grant applications for this subscription
	// This ensures credit grants are applied immediately when subscription becomes active
	// The cron job serves as a backup in case this fails
	err = s.processPendingCreditGrantsForSubscription(ctx, sub)
	if err != nil {
		// Log the error but don't fail the activation
		// The cron job will pick up these CGAs as a backup
		s.Logger.Error(ctx, "failed to process pending credit grants during subscription activation",
			"subscription_id", subscriptionID,
			"error", err,
			"note", "cron job will process these as backup")
	}

	// Publish webhook event for subscription activation
	s.publishSystemEvent(ctx, types.WebhookEventSubscriptionActivated, subscriptionID)

	return nil
}

// HandleSubscriptionActivatingInvoicePaid completes subscription lifecycle when an activating invoice
// (subscription create or trial-end conversion) or a payment-gated renewal invoice is fully paid.
func (s *subscriptionService) HandleSubscriptionActivatingInvoicePaid(ctx context.Context, inv *invoice.Invoice) error {
	if inv == nil || inv.SubscriptionID == nil {
		return nil
	}
	reason := types.InvoiceBillingReason(inv.BillingReason)
	if !reason.IsPaymentGatingAllowedInvoiceReason() {
		return nil
	}

	sub, err := s.SubRepo.Get(types.WithForceWriter(ctx), lo.FromPtr(inv.SubscriptionID))
	if err != nil {
		return err
	}

	// Renewals only gate payment-gated subscriptions; the grants cron applies everyone else's.
	isRecurring := reason == types.InvoiceBillingReasonSubscriptionCycle || reason == types.InvoiceBillingReasonSubscriptionRenewal
	if isRecurring && !types.PaymentBehavior(sub.PaymentBehavior).IsIncompleteType() {
		return nil
	}

	// An advance renewal paid before its period starts leaves current status and grants untouched.
	if reason == types.InvoiceBillingReasonSubscriptionRenewal && (inv.PeriodStart == nil || inv.PeriodStart.After(sub.CurrentPeriodStart)) {
		return nil
	}
	// A cycle or older renewal payment must not bypass the current period's unpaid renewal.
	if reason == types.InvoiceBillingReasonSubscriptionCycle ||
		(reason == types.InvoiceBillingReasonSubscriptionRenewal && inv.PeriodStart.Before(sub.CurrentPeriodStart)) {
		currentRenewal, err := findRenewalInvoice(ctx, s.InvoiceRepo, sub.ID, sub.CurrentPeriodStart)
		if err != nil {
			return err
		}
		if renewalAwaitingPayment(currentRenewal) {
			return nil
		}
	}

	if reason == types.InvoiceBillingReasonSubscriptionTrialEnd {
		return s.completeTrialConversionToActive(ctx, sub)
	}

	if sub.SubscriptionStatus == types.SubscriptionStatusIncomplete {
		return s.activateIncompleteSubscription(ctx, sub)
	}

	// when the first renewal charge on subscription succeeds, so we never moved the subscription to incomplete, only held off it's new period benefits.
	return s.processPendingCreditGrantsForSubscription(ctx, sub)
}

// MarkSubscriptionIncomplete moves a gated subscription to incomplete when its renewal invoice goes unpaid.
func (s *subscriptionService) MarkSubscriptionIncomplete(ctx context.Context, invoiceID string) error {
	inv, err := s.InvoiceRepo.Get(ctx, invoiceID)
	if err != nil {
		return err
	}
	if inv.SubscriptionID == nil || types.InvoiceBillingReason(inv.BillingReason) != types.InvoiceBillingReasonSubscriptionCycle ||
		inv.InvoiceStatus != types.InvoiceStatusFinalized || !inv.AmountRemaining.IsPositive() {
		return nil
	}

	sub, err := s.SubRepo.Get(ctx, lo.FromPtr(inv.SubscriptionID))
	if err != nil {
		return err
	}
	if sub.SubscriptionStatus != types.SubscriptionStatusActive || !types.PaymentBehavior(sub.PaymentBehavior).IsIncompleteType() {
		return nil
	}
	isOverdue := inv.DueDate != nil && !clock.Now().Before(*inv.DueDate)
	if types.CollectionMethod(sub.CollectionMethod) != types.CollectionMethodChargeAutomatically && !isOverdue {
		return nil
	}

	sub.SubscriptionStatus = types.SubscriptionStatusIncomplete
	if err := s.SubRepo.Update(ctx, sub); err != nil {
		return err
	}

	s.Logger.Info(ctx, "marked subscription incomplete for unpaid renewal invoice",
		"subscription_id", sub.ID,
		"invoice_id", inv.ID,
		"is_overdue", isOverdue)
	s.publishSystemEvent(ctx, types.WebhookEventSubscriptionUpdated, sub.ID)
	return nil
}

func (s *subscriptionService) ProcessOverdueSubscriptionInvoices(ctx context.Context) error {
	envs, err := s.SubRepo.ListEnvironmentsWithGatedActiveSubscriptions(ctx)
	if err != nil {
		s.Logger.Error(ctx, "failed to list environments with payment-gated subscriptions", "error", err)
		return err
	}
	if len(envs) == 0 {
		return nil
	}

	settingsSvc := NewSettingsService(s.ServiceParams).(*settingsService)
	now := clock.Now()
	var failures []error
	for _, env := range envs {
		tenantCtx := context.WithValue(ctx, types.CtxTenantID, env.TenantID)
		tenantCtx = context.WithValue(tenantCtx, types.CtxEnvironmentID, env.EnvironmentID)

		config, err := GetSetting[types.SubscriptionConfig](settingsSvc, tenantCtx, types.SettingKeySubscriptionConfig)
		if err != nil {
			s.Logger.Error(ctx, "failed to get subscription config for overdue processing",
				"error", err,
				"tenant_id", env.TenantID,
				"environment_id", env.EnvironmentID)
			failures = append(failures, err)
			continue
		}
		grace := config.GracePeriodDays

		// Past grace is left to auto-cancellation, so older unpaid invoices never flip a subscription here.
		ids, err := s.SubRepo.MarkOverdueGatedSubscriptionsIncomplete(tenantCtx, now, grace)
		if err != nil {
			s.Logger.Error(ctx, "failed to mark overdue subscriptions incomplete",
				"error", err,
				"tenant_id", env.TenantID,
				"environment_id", env.EnvironmentID)
			failures = append(failures, err)
			continue
		}
		if len(ids) == 0 {
			continue
		}

		s.Logger.Info(ctx, "marked subscriptions incomplete for overdue renewal invoices",
			"tenant_id", env.TenantID,
			"environment_id", env.EnvironmentID,
			"grace_period_days", grace,
			"subscription_ids", ids)
		for _, id := range ids {
			s.publishSystemEvent(tenantCtx, types.WebhookEventSubscriptionUpdated, id)
		}
	}

	// The update is idempotent, so failing the run just lets Temporal retry the failed environments.
	return errors.Join(failures...)
}

// voidOverdueInvoices voids overdue invoices in Flexprice; failures are retried on the next auto-cancel run.
func (s *subscriptionService) voidOverdueInvoices(ctx context.Context, invoiceService InvoiceService, invoices []*invoice.Invoice, subscriptionID string) {
	for _, inv := range invoices {
		if _, err := invoiceService.VoidInvoice(ctx, inv.ID, dto.InvoiceVoidRequest{}); err != nil {
			s.Logger.Error(ctx, "failed to void overdue invoice after auto-cancellation",
				"error", err,
				"invoice_id", inv.ID,
				"subscription_id", subscriptionID)
		}
	}
}

// completeTrialConversionToActive activates an incomplete subscription after trial conversion
// and payment, or when its zero-amount invoice is skipped.
func (s *subscriptionService) completeTrialConversionToActive(ctx context.Context, sub *subscription.Subscription) error {
	activated := false
	if err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		// Locked, uncached read: the caller's copy may be a stale cache hit.
		lockedSub, err := s.SubRepo.GetForUpdate(txCtx, sub.ID)
		if err != nil {
			return err
		}
		// Only the post-conversion incomplete state activates; a still-trialing sub waits for its conversion.
		if lockedSub.SubscriptionStatus != types.SubscriptionStatusIncomplete {
			return nil
		}
		lockedSub.SubscriptionStatus = types.SubscriptionStatusActive
		txCtx = activity.WithAction(txCtx, lockedSub.ID, activity.SubscriptionActivated)
		if err := s.SubRepo.Update(txCtx, lockedSub); err != nil {
			return err
		}
		if err := s.cascadeTrialActivationToInherited(txCtx, lockedSub); err != nil {
			return err
		}
		if err := s.processPendingCreditGrantsForSubscription(txCtx, lockedSub); err != nil {
			return err
		}
		activated = true
		return nil
	}); err != nil {
		return err
	}

	if activated {
		s.publishSystemEvent(ctx, types.WebhookEventSubscriptionActivated, sub.ID)
		NotifySubscriptionChanged(ctx, s.ServiceParams, sub.ID)
	}
	return nil
}

// processPendingCreditGrantsForSubscription finds and processes pending CGAs for a subscription
// This is called when a subscription becomes active to immediately apply deferred credit grants
func (s *subscriptionService) processPendingCreditGrantsForSubscription(ctx context.Context, sub *subscription.Subscription) error {
	// Get credit grant service
	creditGrantService := NewCreditGrantService(s.ServiceParams)

	// Find pending credit grant applications for this subscription
	filter := &types.CreditGrantApplicationFilter{
		SubscriptionIDs: []string{sub.ID},
		ApplicationStatuses: []types.ApplicationStatus{
			types.ApplicationStatusPending,
			types.ApplicationStatusFailed,
		},
		QueryFilter: types.NewNoLimitQueryFilter(),
	}

	applications, err := s.CreditGrantApplicationRepo.List(ctx, filter)
	if err != nil {
		return err
	}

	if len(applications) == 0 {
		s.Logger.Info(ctx, "no pending credit grant applications found for subscription",
			"subscription_id", sub.ID)
		return nil
	}

	s.Logger.Info(ctx, "found pending credit grant applications to process",
		"subscription_id", sub.ID,
		"count", len(applications))

	// Process each application
	successCount := 0
	failureCount := 0
	now := clock.Now()
	for _, cga := range applications {
		if cga.PeriodStart.After(now) {
			continue
		}

		// Get the credit grant
		creditGrant, err := creditGrantService.GetCreditGrant(ctx, cga.CreditGrantID)
		if err != nil {
			s.Logger.Error(ctx, "failed to get credit grant for application",
				"application_id", cga.ID,
				"grant_id", cga.CreditGrantID,
				"error", err)
			failureCount++
			continue
		}

		// Check subscription state and determine action
		stateHandler := NewSubscriptionStateHandler(sub, creditGrant.CreditGrant, cga, creditGrantService)
		action, err := stateHandler.DetermineCreditGrantAction(ctx)
		if err != nil {
			s.Logger.Error(ctx, "failed to determine credit grant action",
				"application_id", cga.ID,
				"grant_id", cga.CreditGrantID,
				"error", err)
			failureCount++
			continue
		}

		// Only apply if action is APPLY (subscription is now active)
		if action != StateActionApply {
			s.Logger.Info(ctx, "skipping credit grant application - action not APPLY",
				"application_id", cga.ID,
				"grant_id", cga.CreditGrantID,
				"action", action,
				"subscription_status", sub.SubscriptionStatus)
			continue
		}

		// Apply the credit grant to wallet
		err = creditGrantService.ProcessCreditGrantApplication(ctx, cga.ID)
		if err != nil {
			s.Logger.Error(ctx, "failed to apply credit grant to wallet",
				"application_id", cga.ID,
				"grant_id", cga.CreditGrantID,
				"error", err)
			failureCount++
			continue
		}

		s.Logger.Info(ctx, "successfully applied credit grant during subscription activation",
			"application_id", cga.ID,
			"grant_id", cga.CreditGrantID,
			"subscription_id", sub.ID,
			"credits", cga.Credits)
		successCount++
	}

	s.Logger.Info(ctx, "completed processing pending credit grants",
		"subscription_id", sub.ID,
		"total", len(applications),
		"success", successCount,
		"failed", failureCount)

	if failureCount > 0 {
		return ierr.NewError("some credit grant applications failed to process").
			WithHint("Some credit grants could not be applied. The cron job will retry these.").
			WithReportableDetails(map[string]interface{}{
				"subscription_id": sub.ID,
				"total":           len(applications),
				"success":         successCount,
				"failed":          failureCount,
			}).
			Mark(ierr.ErrInvalidOperation)
	}

	return nil
}

// ProcessAutoCancellationSubscriptions processes subscriptions that are eligible for auto-cancellation
func (s *subscriptionService) ProcessAutoCancellationSubscriptions(ctx context.Context) error {
	s.Logger.Info(ctx, "starting auto-cancellation processing")

	envs, err := s.SubRepo.ListEnvironmentsForAutoCancellation(ctx)
	if err != nil {
		s.Logger.Error(ctx, "failed to list environments for auto-cancellation", "error", err)
		return err
	}

	if len(envs) == 0 {
		s.Logger.Info(ctx, "no tenants have auto-cancellation enabled, skipping processing")
		return nil
	}

	s.Logger.Info(ctx, "found tenants with auto-cancellation enabled",
		"tenant_count", len(envs))

	totalCanceledCount := 0
	totalFailedCount := 0
	settingsSvc := NewSettingsService(s.ServiceParams).(*settingsService)

	// Process each tenant x environment combination
	for _, env := range envs {
		// Create a new context with tenant and environment IDs
		tenantCtx := context.WithValue(ctx, types.CtxTenantID, env.TenantID)
		tenantCtx = context.WithValue(tenantCtx, types.CtxEnvironmentID, env.EnvironmentID)

		envConfig, err := GetSetting[types.SubscriptionConfig](settingsSvc, tenantCtx, types.SettingKeySubscriptionConfig)
		if err != nil {
			s.Logger.Error(ctx, "failed to get subscription config for auto-cancellation",
				"error", err,
				"tenant_id", env.TenantID,
				"environment_id", env.EnvironmentID)
			continue
		}
		tenantConfig := &types.TenantEnvSubscriptionConfig{TenantID: env.TenantID, EnvironmentID: env.EnvironmentID, SubscriptionConfig: &envConfig}

		s.Logger.Debug(ctx, "processing tenant",
			"tenant_id", tenantConfig.TenantID,
			"environment_id", tenantConfig.EnvironmentID,
			"grace_period_days", tenantConfig.GracePeriodDays)

		// Get all past due invoices for this tenant x environment
		invoicesFilter := &types.InvoiceFilter{
			InvoiceType:       types.InvoiceTypeSubscription,
			InvoiceStatus:     []types.InvoiceStatus{types.InvoiceStatusFinalized},
			PaymentStatus:     []types.PaymentStatus{types.PaymentStatusFailed, types.PaymentStatusPending},
			AmountRemainingGt: lo.ToPtr(decimal.NewFromInt(0)),
			SkipLineItems:     true,
			QueryFilter:       types.NewNoLimitQueryFilter(),
		}

		invoices, err := s.InvoiceRepo.List(tenantCtx, invoicesFilter)
		if err != nil {
			s.Logger.Error(ctx, "failed to get invoices for tenant",
				"tenant_id", tenantConfig.TenantID,
				"environment_id", tenantConfig.EnvironmentID,
				"error", err)
			continue // Skip this tenant but continue with others
		}

		s.Logger.Debug(ctx, "found unpaid invoices for tenant",
			"tenant_id", tenantConfig.TenantID,
			"environment_id", tenantConfig.EnvironmentID,
			"invoice_count", len(invoices))

		// Grace is resolved per subscription below.
		now := clock.Now()
		eligibleInvoices := lo.Filter(invoices, func(inv *invoice.Invoice, _ int) bool {
			// Must have a subscription ID
			if inv.SubscriptionID == nil {
				return false
			}

			// Must have a valid due date
			if inv.DueDate == nil {
				s.Logger.Info(ctx, "invoice has invalid due date, skipping",
					"invoice_id", inv.ID,
					"subscription_id", *inv.SubscriptionID)
				return false
			}

			return !inv.DueDate.After(now)
		})

		unpaidInvoicesBySub := lo.GroupBy(eligibleInvoices, func(inv *invoice.Invoice) string {
			return lo.FromPtr(inv.SubscriptionID)
		})
		subscriptionIDs := lo.Keys(unpaidInvoicesBySub)

		s.Logger.Debug(ctx, "found subscriptions with unpaid invoices",
			"tenant_id", tenantConfig.TenantID,
			"environment_id", tenantConfig.EnvironmentID,
			"total_invoices", len(invoices),
			"eligible_invoices", len(eligibleInvoices),
			"subscription_count", len(subscriptionIDs))

		if len(subscriptionIDs) == 0 {
			s.Logger.Debug(ctx, "no subscriptions eligible for auto-cancellation",
				"tenant_id", tenantConfig.TenantID,
				"environment_id", tenantConfig.EnvironmentID)
			continue
		}

		filter := &types.SubscriptionFilter{
			SubscriptionIDs:    subscriptionIDs,
			SubscriptionStatus: []types.SubscriptionStatus{types.SubscriptionStatusActive, types.SubscriptionStatusIncomplete, types.SubscriptionStatusCancelled},
			QueryFilter:        types.NewNoLimitQueryFilter(),
		}

		subscriptions, err := s.SubRepo.List(tenantCtx, filter)
		if err != nil {
			s.Logger.Error(ctx, "failed to get subscriptions for tenant",
				"tenant_id", tenantConfig.TenantID,
				"environment_id", tenantConfig.EnvironmentID,
				"error", err)
			continue // Skip this tenant but continue with others
		}

		s.Logger.Debug(ctx, "found active subscriptions to cancel",
			"tenant_id", tenantConfig.TenantID,
			"environment_id", tenantConfig.EnvironmentID,
			"subscription_count", len(subscriptions))

		customers, err := s.CustomerRepo.List(tenantCtx, &types.CustomerFilter{
			CustomerIDs: lo.Uniq(lo.Map(subscriptions, func(sub *subscription.Subscription, _ int) string { return sub.CustomerID })),
			QueryFilter: types.NewNoLimitQueryFilter(),
		})
		if err != nil {
			s.Logger.Error(ctx, "failed to get customers for auto-cancellation",
				"tenant_id", tenantConfig.TenantID,
				"environment_id", tenantConfig.EnvironmentID,
				"error", err)
			continue
		}
		customerSettings := lo.SliceToMap(customers, func(c *customer.Customer) (string, *types.SettingsOverride) {
			return c.ID, c.Settings
		})

		canceledCount := 0
		failedCount := 0

		// Keyed by billing entity; nil when that entity has no Stripe integration.
		stripeByEntity := make(map[string]*integration.StripeIntegration)
		invoiceService := NewInvoiceService(s.ServiceParams)
		beService := NewBillingEntityService(s.ServiceParams)

		// Void on Stripe, cancel, then void in Flexprice so a failed cancel retries next tick.
		for _, sub := range subscriptions {
			config := resolveSubscriptionConfig(envConfig, customerSettings[sub.CustomerID], sub.Settings)
			if !config.AutoCancellationEnabled {
				continue
			}
			overdueInvoices := lo.Filter(unpaidInvoicesBySub[sub.ID], func(inv *invoice.Invoice, _ int) bool {
				if !now.After(inv.DueDate.AddDate(0, 0, config.GracePeriodDays)) {
					return false
				}
				// A saved-method debit may still land; the next run picks the invoice up once it settles.
				inFlight, err := payments.ChargeInFlight(tenantCtx, s.PaymentRepo, inv.ID, "")
				if err != nil {
					s.Logger.Error(ctx, "failed to check in-flight payments, skipping invoice", "error", err, "invoice_id", inv.ID)
					return false
				}
				if inFlight {
					s.Logger.Info(ctx, "payment in progress, skipping overdue invoice", "invoice_id", inv.ID)
				}
				return !inFlight
			})
			if len(overdueInvoices) == 0 {
				continue
			}

			// Cancelled subs are only revisited to finish our own voids; tenants may still collect on theirs.
			if sub.SubscriptionStatus == types.SubscriptionStatusCancelled && sub.Metadata["cancellation_reason"] != types.CancellationReasonPaymentOverdue {
				continue
			}

			// Each invoice is voided in the gateway of the entity that issued it, which is not the
			// subscription's current entity once its customer has moved to another billing entity.
			voidedInStripe := true
			for _, inv := range overdueInvoices {
				invCtx, err := beService.ScopeToInvoice(tenantCtx, inv.ID)
				if err != nil {
					s.Logger.Error(ctx, "failed to resolve billing entity for auto-cancellation",
						"error", err,
						"invoice_id", inv.ID,
						"subscription_id", sub.ID)
					voidedInStripe = false
					break
				}
				entityID := types.GetBillingEntityID(invCtx)
				stripeIntegration, seen := stripeByEntity[entityID]
				if !seen {
					stripeIntegration, err = s.IntegrationFactory.GetStripeIntegration(invCtx)
					if err != nil {
						s.Logger.Error(ctx, "failed to get Stripe integration for auto-cancellation",
							"error", err,
							"tenant_id", tenantConfig.TenantID,
							"environment_id", tenantConfig.EnvironmentID,
							"billing_entity_id", entityID)
						stripeIntegration = nil
					}
					stripeByEntity[entityID] = stripeIntegration
				}
				if stripeIntegration == nil {
					voidedInStripe = false
					break
				}

				ok, err := stripeIntegration.InvoiceSyncSvc.VoidInvoice(invCtx, inv.ID)
				if err != nil {
					s.Logger.Error(ctx, "failed to void overdue invoice in Stripe, retrying next run",
						"error", err,
						"invoice_id", inv.ID,
						"subscription_id", sub.ID)
				} else if !ok {
					s.Logger.Info(ctx, "Stripe invoice already paid, holding auto-cancellation",
						"invoice_id", inv.ID,
						"subscription_id", sub.ID)
				}
				if !ok {
					voidedInStripe = false
					break
				}
			}
			if !voidedInStripe {
				continue
			}

			switch {
			case sub.SubscriptionStatus != types.SubscriptionStatusCancelled:
				reason := types.CancellationReasonPaymentOverdue

				s.Logger.Info(ctx, "auto-cancelling subscription",
					"subscription_id", sub.ID,
					"tenant_id", tenantConfig.TenantID,
					"environment_id", tenantConfig.EnvironmentID,
					"grace_period_days", config.GracePeriodDays,
					"reason", reason,
				)

				if _, err := s.CancelSubscription(tenantCtx, sub.ID, &dto.CancelSubscriptionRequest{
					CancellationType: types.CancellationTypeImmediate,
					Reason:           reason,
				}); err != nil {
					s.Logger.Error(ctx, "failed to auto-cancel subscription",
						"subscription_id", sub.ID,
						"tenant_id", tenantConfig.TenantID,
						"environment_id", tenantConfig.EnvironmentID,
						"error", err)
					failedCount++
					continue
				}

				canceledCount++

				s.voidOverdueInvoices(tenantCtx, invoiceService, overdueInvoices, sub.ID)

				// Log audit trail
				s.Logger.Info(ctx, "successfully auto-canceled subscription",
					"subscription_id", sub.ID,
					"reason", reason,
					"grace_period_days", config.GracePeriodDays,
					"canceled_by", "auto_cancellation_system",
					"tenant_id", tenantConfig.TenantID,
					"environment_id", tenantConfig.EnvironmentID)
			case sub.Metadata["cancellation_reason"] == types.CancellationReasonPaymentOverdue:
				s.voidOverdueInvoices(tenantCtx, invoiceService, overdueInvoices, sub.ID)
			}
		}

		s.Logger.Info(ctx, "completed processing for tenant",
			"tenant_id", tenantConfig.TenantID,
			"environment_id", tenantConfig.EnvironmentID,
			"total_subscriptions", len(subscriptions),
			"canceled_count", canceledCount,
			"failed_count", failedCount)

		totalCanceledCount += canceledCount
		totalFailedCount += failedCount
	}

	s.Logger.Info(ctx, "completed auto-cancellation processing for all tenants",
		"total_tenants_processed", len(envs),
		"total_canceled", totalCanceledCount,
		"total_failed", totalFailedCount)

	return nil
}

// Helper functions for enhanced cancellation

// determineEffectiveDate calculates the actual effective date based on cancellation type.
// customDate is used when cancellationType is CancellationTypeScheduledDate.
func (s *subscriptionService) determineEffectiveDate(
	subscription *subscription.Subscription,
	cancellationType types.CancellationType,
	customDate *time.Time,
) (time.Time, error) {
	now := clock.Now()

	switch cancellationType {
	case types.CancellationTypeImmediate:
		if customDate != nil && customDate.Before(now) {
			return customDate.UTC(), nil
		}
		// A subscription that has not started yet ends at its start, never before it:
		// an earlier end date would persist a row whose end precedes its own period.
		if now.Before(subscription.CurrentPeriodStart) {
			return subscription.CurrentPeriodStart.UTC(), nil
		}
		return now, nil

	case types.CancellationTypeEndOfPeriod:
		return subscription.CurrentPeriodEnd, nil

	case types.CancellationTypeScheduledDate:
		if customDate == nil {
			return time.Time{}, ierr.NewError("cancel_at is required for scheduled_date").
				WithHint("Provide a cancel_at date (past for backdated cancellation, future for scheduled cancellation)").
				Mark(ierr.ErrValidation)
		}
		return customDate.UTC(), nil

	default:
		return time.Time{}, ierr.NewError("invalid cancellation type").
			WithHintf("Unsupported cancellation type: %s", cancellationType).
			Mark(ierr.ErrValidation)
	}
}

// buildCancellationProrationKey returns a stable idempotency key for wallet proration credits on cancel.
// For immediate cancellation, effectiveDate is clock.Now() and must not be used alone (retries would change it).
// For other cancellation types, effectiveDate is already deterministic from subscription or request.
func (s *subscriptionService) buildCancellationProrationKey(
	sub *subscription.Subscription,
	req *dto.CancelSubscriptionRequest,
	effectiveDate time.Time,
) string {
	ct := string(req.CancellationType)
	if req.CancellationType == types.CancellationTypeImmediate {
		return fmt.Sprintf(
			"proration_credit_cancel|%s|%s|%s|%s",
			sub.ID,
			ct,
			sub.CurrentPeriodStart.UTC().Format(time.RFC3339Nano),
			sub.CurrentPeriodEnd.UTC().Format(time.RFC3339Nano),
		)
	}
	return fmt.Sprintf(
		"proration_credit_cancel|%s|%s|%s",
		sub.ID,
		ct,
		effectiveDate.UTC().Format(time.RFC3339Nano),
	)
}

// convertProrationResultToDetails converts SubscriptionProrationResult to response format
func (s *subscriptionService) convertProrationResultToDetails(
	result *proration.SubscriptionProrationResult,
) ([]dto.ProrationDetail, decimal.Decimal) {
	var prorationDetails []dto.ProrationDetail
	totalCreditAmount := decimal.Zero

	for lineItemID, lineResult := range result.LineItemResults {
		// Calculate amounts for this line item
		creditAmount := s.calculateCreditAmount(lineResult.CreditItems)
		chargeAmount := s.calculateChargeAmount(lineResult.ChargeItems)
		totalCreditAmount = totalCreditAmount.Add(creditAmount)

		// Calculate proration days
		prorationDays := s.calculateProrationDaysFromResult(lineResult)

		// Generate description
		description := s.generateProrationDescriptionFromResult(lineResult, creditAmount)

		// Get original amount from line items (we'll need to fetch this)
		originalAmount := decimal.Zero
		planName := ""
		priceID := ""

		// Extract from credit/charge items if available
		if len(lineResult.CreditItems) > 0 {
			priceID = lineResult.CreditItems[0].PriceID
			originalAmount = lineResult.CreditItems[0].Amount.Abs()
		} else if len(lineResult.ChargeItems) > 0 {
			priceID = lineResult.ChargeItems[0].PriceID
			originalAmount = lineResult.ChargeItems[0].Amount
		}

		prorationDetails = append(prorationDetails, dto.ProrationDetail{
			LineItemID:     lineItemID,
			PriceID:        priceID,
			PlanName:       planName, // TODO: Get from line item
			OriginalAmount: originalAmount,
			CreditAmount:   creditAmount,
			ChargeAmount:   chargeAmount,
			ProrationDays:  prorationDays,
			Description:    description,
		})
	}

	return prorationDetails, totalCreditAmount
}

// updateSubscriptionForCancellation updates the subscription with cancellation details
func (s *subscriptionService) updateSubscriptionForCancellation(
	ctx context.Context,
	subscription *subscription.Subscription,
	cancellationType types.CancellationType,
	effectiveDate time.Time,
	reason string,
) error {
	now := clock.Now()

	// Update cancellation fields
	// For immediate cancellations, cancelled_at is the time of the subscription cancellation
	// For scheduled cancellations, cancelled_at is the time when the cancellation was scheduled (not when it will be executed)
	subscription.CancelledAt = &now

	// Add cancellation metadata
	if subscription.Metadata == nil {
		subscription.Metadata = make(map[string]string)
	}
	subscription.Metadata["cancellation_type"] = string(cancellationType)
	subscription.Metadata["cancellation_reason"] = reason
	subscription.Metadata["effective_date"] = effectiveDate.Format(time.RFC3339)

	// Set status and dates based on cancellation type
	switch cancellationType {
	case types.CancellationTypeImmediate:
		subscription.SubscriptionStatus = types.SubscriptionStatusCancelled
		subscription.CancelAt = &effectiveDate
		subscription.CancelAtPeriodEnd = false
		subscription.EndDate = &effectiveDate
		// Close the open period at the cancellation, as the scheduled_date branch already does.
		// A cancelled subscription must never report a period running past its end date: should
		// anything later flip it back to active, the billing cron is otherwise handed a period
		// it cannot split into valid sub-periods.
		if !effectiveDate.Before(subscription.CurrentPeriodStart) &&
			effectiveDate.Before(subscription.CurrentPeriodEnd) {
			subscription.CurrentPeriodEnd = effectiveDate
		}

	case types.CancellationTypeEndOfPeriod:
		// Don't change status immediately — actual cancellation runs when the schedule fires.
		// EndDate is NOT set here; it will be set by the cancellation schedule processor.
		subscription.CancelAtPeriodEnd = true
		subscription.CancelAt = &effectiveDate

	case types.CancellationTypeScheduledDate:
		// Set EndDate immediately so the subscription reflects the true end date.
		// If the scheduled date falls before the current period end, shorten CurrentPeriodEnd
		// so the cron's period loop (for currentEnd.Before(now)) fires correctly at effectiveDate
		// instead of silently no-oping until the original period end.
		subscription.CancelAtPeriodEnd = true
		subscription.CancelAt = &effectiveDate
		subscription.EndDate = &effectiveDate
		if effectiveDate.Before(subscription.CurrentPeriodEnd) {
			subscription.CurrentPeriodEnd = effectiveDate
		}

	default:
		return ierr.NewError("invalid cancellation type").
			WithHintf("Unsupported cancellation type: %s", cancellationType).
			Mark(ierr.ErrValidation)
	}

	// Update subscription in database
	err := s.SubRepo.Update(ctx, subscription)
	if err != nil {
		return ierr.WithError(err).
			WithHint("Failed to update subscription with cancellation details").
			Mark(ierr.ErrDatabase)
	}

	return nil
}

// publishCancellationEvents publishes webhook events for cancellation
func (s *subscriptionService) publishCancellationEvents(
	ctx context.Context,
	sub *subscription.Subscription,
	cancellationType types.CancellationType,
) {
	// Publish standard subscription events
	s.publishSystemEvent(ctx, types.WebhookEventSubscriptionUpdated, sub.ID)
	if cancellationType == types.CancellationTypeImmediate {
		s.publishSystemEvent(ctx, types.WebhookEventSubscriptionCancelled, sub.ID)
	}
	s.Logger.Debug(ctx, "subscription cancellation events published",
		"subscription_id", sub.ID)
}

// generateCancellationMessage creates a user-friendly message for the response
func (s *subscriptionService) generateCancellationMessage(
	cancellationType types.CancellationType,
	effectiveDate time.Time,
	totalCreditAmount decimal.Decimal,
) string {
	switch cancellationType {
	case types.CancellationTypeImmediate:
		if totalCreditAmount.IsNegative() {
			return fmt.Sprintf("Subscription cancelled immediately with %s credit for unused time",
				totalCreditAmount.Abs().String())
		}
		return "Subscription cancelled immediately"

	case types.CancellationTypeEndOfPeriod:
		return fmt.Sprintf("Subscription will be cancelled at the end of the current period (%s)",
			effectiveDate.Format("2006-01-02"))

	case types.CancellationTypeScheduledDate:
		return fmt.Sprintf("Subscription end date set to %s", effectiveDate.Format("2006-01-02"))

	default:
		return "Subscription cancelled successfully"
	}
}

// Helper functions for proration calculations

func (s *subscriptionService) calculateCreditAmount(creditItems []proration.ProrationLineItem) decimal.Decimal {
	total := decimal.Zero
	for _, item := range creditItems {
		if item.IsCredit {
			total = total.Add(item.Amount.Abs())
		}
	}
	return total
}

func (s *subscriptionService) calculateChargeAmount(chargeItems []proration.ProrationLineItem) decimal.Decimal {
	total := decimal.Zero
	for _, item := range chargeItems {
		if !item.IsCredit {
			total = total.Add(item.Amount)
		}
	}
	return total
}

func (s *subscriptionService) calculateProrationDaysFromResult(result *proration.ProrationResult) int {
	if result.ProrationDate.After(result.CurrentPeriodEnd) {
		return 0
	}

	totalDays := int(result.CurrentPeriodEnd.Sub(result.CurrentPeriodStart).Hours() / 24)
	usedDays := int(result.ProrationDate.Sub(result.CurrentPeriodStart).Hours() / 24)
	remainingDays := totalDays - usedDays

	if remainingDays < 0 {
		return 0
	}
	return remainingDays
}

func (s *subscriptionService) generateProrationDescriptionFromResult(
	result *proration.ProrationResult,
	creditAmount decimal.Decimal,
) string {
	effectiveDate := result.ProrationDate

	switch result.Action {
	case types.ProrationActionCancellation:
		if creditAmount.IsNegative() {
			return fmt.Sprintf("Credit for unused time (cancelled %s)", effectiveDate.Format("2006-01-02"))
		}
		return fmt.Sprintf("Cancellation (%s)", effectiveDate.Format("2006-01-02"))
	default:
		return fmt.Sprintf("Proration (%s)", effectiveDate.Format("2006-01-02"))
	}
}

// GetMeterUsageBySubscription queries the meter_usage table for usage data.
// Delegates to MeterUsageService.GetSubscriptionMeterUsage for the actual querying,
// then converts results to billing charges and applies commitment/overage logic.
func (s *subscriptionService) GetMeterUsageBySubscription(ctx context.Context, req *dto.GetUsageBySubscriptionRequest) (*dto.GetUsageBySubscriptionResponse, error) {
	meterUsageSvc := NewMeterUsageService(s.ServiceParams)
	subMeterUsage, err := meterUsageSvc.GetSubscriptionMeterUsage(ctx, toSubscriptionMeterUsageRequest(req))
	if err != nil {
		return nil, err
	}
	return s.buildMeterUsageResponse(ctx, subMeterUsage, req)
}

// GetMeterUsageForSubscription is the data-fed variant of
// GetMeterUsageBySubscription: the caller supplies the subscription so no extra
// DB fetch happens for it. Both routes share buildMeterUsageResponse.
func (s *subscriptionService) GetMeterUsageForSubscription(ctx context.Context, sub *subscription.Subscription, req *dto.GetUsageBySubscriptionRequest) (*dto.GetUsageBySubscriptionResponse, error) {
	meterUsageSvc := NewMeterUsageService(s.ServiceParams)
	subMeterUsage, err := meterUsageSvc.GetSubscriptionMeterUsageWithSub(ctx, sub, toSubscriptionMeterUsageRequest(req))
	if err != nil {
		return nil, err
	}
	return s.buildMeterUsageResponse(ctx, subMeterUsage, req)
}

func toSubscriptionMeterUsageRequest(req *dto.GetUsageBySubscriptionRequest) *GetSubscriptionMeterUsageRequest {
	return &GetSubscriptionMeterUsageRequest{
		SubscriptionID:  req.SubscriptionID,
		StartTime:       req.StartTime,
		EndTime:         req.EndTime,
		LifetimeUsage:   req.LifetimeUsage,
		UseFinal:        req.Source == string(types.UsageSourceInvoiceCreation),
		IncludeFeatures: false,
		Source:          types.UsageSource(req.Source),
		// Billing for a Parent subscription must roll up every inherited
		// child's usage — that is the consolidated-invoice contract.
		IncludeChildren: true,
		LineItems:       req.LineItems,
		PausedPeriods:   req.PausedPeriods,
	}
}

// buildMeterUsageResponse converts the centralized usage result into the
// billing response, applying commitment/overage splitting.
func (s *subscriptionService) buildMeterUsageResponse(ctx context.Context, subMeterUsage *SubscriptionMeterUsage, req *dto.GetUsageBySubscriptionRequest) (*dto.GetUsageBySubscriptionResponse, error) {
	response := &dto.GetUsageBySubscriptionResponse{}
	sub := subMeterUsage.Subscription

	// Resolve effective time range for response
	usageStartTime := req.StartTime
	if usageStartTime.IsZero() {
		usageStartTime = sub.CurrentPeriodStart
	}
	usageEndTime := req.EndTime
	if usageEndTime.IsZero() {
		usageEndTime = sub.CurrentPeriodEnd
	}
	if req.LifetimeUsage {
		usageStartTime = time.Time{}
		usageEndTime = clock.Now()
	}

	if len(subMeterUsage.LineItemUsages) == 0 {
		response.Currency = sub.Currency
		response.StartTime = usageStartTime
		response.EndTime = usageEndTime
		if err := s.attachCommitmentBreakdown(ctx, sub, response, req, usageStartTime, usageEndTime); err != nil {
			return nil, err
		}
		return response, nil
	}

	// Convert to billing charges
	usageCharges, totalCost, err := NewMeterUsageService(s.ServiceParams).ConvertToBillingCharges(ctx, subMeterUsage)
	if err != nil {
		return nil, err
	}

	// Apply commitment-based overage logic if configured
	commitmentAmount := lo.FromPtr(sub.CommitmentAmount)
	overageFactor := lo.FromPtr(sub.OverageFactor)
	hasCommitment := commitmentAmount.GreaterThan(decimal.Zero) && overageFactor.GreaterThan(decimal.NewFromInt(1))

	commitmentFloat, _ := commitmentAmount.Float64()
	overageFactorFloat, _ := overageFactor.Float64()
	response.CommitmentAmount = commitmentFloat
	response.OverageFactor = overageFactorFloat
	response.HasOverage = false

	finalCharges := make([]*dto.SubscriptionUsageByMetersResponse, 0, len(usageCharges)*2)

	if hasCommitment {
		var usageOnlyCharges []*dto.SubscriptionUsageByMetersResponse
		var fixedCharges []*dto.SubscriptionUsageByMetersResponse

		for _, charge := range usageCharges {
			if charge.Price != nil && charge.Price.Type == types.PRICE_TYPE_USAGE {
				usageOnlyCharges = append(usageOnlyCharges, charge)
			} else {
				fixedCharges = append(fixedCharges, charge)
			}
		}

		finalCharges = append(finalCharges, fixedCharges...)

		remainingCommitment := commitmentAmount
		totalOverageAmount := decimal.Zero

		for _, charge := range usageOnlyCharges {
			chargeAmount := charge.AmountDecimal()
			pricePerUnit := decimal.Zero
			if charge.Price != nil && charge.Price.BillingModel == types.BILLING_MODEL_FLAT_FEE {
				pricePerUnit = charge.Price.Amount
			} else if charge.Quantity > 0 {
				pricePerUnit = chargeAmount.Div(charge.QuantityDecimal())
			}

			if remainingCommitment.GreaterThanOrEqual(chargeAmount) {
				charge.IsOverage = false
				remainingCommitment = remainingCommitment.Sub(chargeAmount)
				finalCharges = append(finalCharges, charge)
				continue
			}

			if remainingCommitment.GreaterThan(decimal.Zero) {
				var normalQuantityDecimal decimal.Decimal
				if !pricePerUnit.IsZero() {
					normalQuantityDecimal = remainingCommitment.Div(pricePerUnit).Floor()
				}
				normalAmountDecimal := normalQuantityDecimal.Mul(pricePerUnit)

				if normalQuantityDecimal.GreaterThan(decimal.Zero) {
					normalCharge := *charge
					normalCharge.SetQuantityDecimal(normalQuantityDecimal)
					normalCharge.SetAmountWithCurrencyPrecision(normalAmountDecimal, sub.Currency)
					normalCharge.DisplayAmount = price.FormatAmountToStringWithPrecision(normalAmountDecimal, sub.Currency)
					normalCharge.IsOverage = false
					finalCharges = append(finalCharges, &normalCharge)
				}

				overageQuantityDecimal := charge.QuantityDecimal().Sub(normalQuantityDecimal)
				if overageQuantityDecimal.GreaterThan(decimal.Zero) {
					overageAmountDecimal := overageQuantityDecimal.Mul(pricePerUnit).Mul(overageFactor)
					totalOverageAmount = totalOverageAmount.Add(overageAmountDecimal)

					overageCharge := *charge
					overageCharge.SetQuantityDecimal(overageQuantityDecimal)
					overageCharge.SetAmountWithCurrencyPrecision(overageAmountDecimal, sub.Currency)
					overageCharge.DisplayAmount = price.GetDisplayAmountWithPrecision(overageAmountDecimal, sub.Currency)
					overageCharge.IsOverage = true
					overageCharge.OverageFactor = overageFactorFloat
					finalCharges = append(finalCharges, &overageCharge)
					response.HasOverage = true
				}

				remainingCommitment = remainingCommitment.Sub(normalAmountDecimal)
				continue
			}

			overageAmountDecimal := chargeAmount.Mul(overageFactor)
			totalOverageAmount = totalOverageAmount.Add(overageAmountDecimal)

			charge.SetAmountWithCurrencyPrecision(overageAmountDecimal, sub.Currency)
			charge.DisplayAmount = price.GetDisplayAmountWithPrecision(charge.AmountDecimal(), sub.Currency)
			charge.IsOverage = true
			charge.OverageFactor = overageFactorFloat
			finalCharges = append(finalCharges, charge)
			response.HasOverage = true
		}

		commitmentUtilized := commitmentAmount.Sub(remainingCommitment)
		commitmentUtilizedFloat, _ := commitmentUtilized.Float64()
		overageAmountFloat, _ := totalOverageAmount.Float64()
		response.CommitmentUtilized = commitmentUtilizedFloat
		response.OverageAmount = overageAmountFloat
		totalCost = commitmentUtilized.Add(totalOverageAmount)
	} else {
		finalCharges = usageCharges
	}

	sort.Slice(finalCharges, func(i, j int) bool {
		return finalCharges[i].MeterDisplayName < finalCharges[j].MeterDisplayName
	})

	response.Amount = price.FormatAmountToFloat64WithPrecision(totalCost, sub.Currency)
	response.Currency = sub.Currency
	response.DisplayAmount = price.GetDisplayAmountWithPrecision(totalCost, sub.Currency)
	response.StartTime = usageStartTime
	response.EndTime = usageEndTime
	response.Charges = finalCharges

	if err := s.attachCommitmentBreakdown(ctx, sub, response, req, usageStartTime, usageEndTime); err != nil {
		return nil, err
	}

	s.Logger.Debug(ctx, "meter usage by subscription calculation completed",
		"subscription_id", req.SubscriptionID,
		"total_cost", totalCost.InexactFloat64(),
		"charge_count", len(finalCharges),
		"currency", response.Currency)

	return response, nil
}

// attachCommitmentBreakdown adds the per-commitment usage breakdown for API callers. Internal callers set
// req.Source and run the commitment engine themselves; a lifetime window has no single billing period to break down.
func (s *subscriptionService) attachCommitmentBreakdown(
	ctx context.Context,
	sub *subscription.Subscription,
	response *dto.GetUsageBySubscriptionResponse,
	req *dto.GetUsageBySubscriptionRequest,
	start, end time.Time,
) error {
	if req.Source != "" || req.LifetimeUsage {
		return nil
	}

	breakdown, err := newBillingService(s.ServiceParams).commitmentUsageBreakdown(ctx, sub, response, start, end, clock.Now())
	if err != nil {
		return err
	}

	response.Commitments = breakdown
	return nil
}

// GetSubscriptionEntitlements retrieves all entitlements associated with a subscription
// This includes entitlements from:
// 1. The subscription's plan
// 2. Active addon associations (one-time addons counted once, multiple addons counted per occurrence)
// 3. Subscription-scoped entitlement overrides
// Note: If a plan/addon entitlement has been overridden at the subscription level,
// only the subscription-scoped override is returned, not the original.
func (s *subscriptionService) GetSubscriptionEntitlements(ctx context.Context, subscriptionID string) ([]*dto.EntitlementResponse, error) {
	// Get the subscription
	sub, err := s.SubRepo.Get(ctx, subscriptionID)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to get subscription").
			WithReportableDetails(map[string]interface{}{
				"subscription_id": subscriptionID,
			}).
			Mark(ierr.ErrNotFound)
	}

	return s.GetSubscriptionEntitlementsForSubscription(ctx, sub)
}

// withAssociationWindow copies an addon's catalog entitlement into a view scoped to
// one association's window. The entitlement itself is a catalog row shared by every
// association of the addon, so it carries no notion of when this subscription
// actually acquired it — without the copy, an addon attached mid-cycle looks like it
// was there from the cycle start and its grant window backdates over usage that
// predates it. The narrower of the two windows wins where both are set.
func withAssociationWindow(ent *dto.EntitlementResponse, assoc *dto.AddonAssociationResponse) *dto.EntitlementResponse {
	if ent == nil || ent.Entitlement == nil || assoc == nil {
		return ent
	}

	updatedEntResp := *ent
	updatedEnt := *ent.Entitlement
	if assoc.StartDate != nil && (updatedEnt.StartDate == nil || assoc.StartDate.After(*updatedEnt.StartDate)) {
		updatedEnt.StartDate = assoc.StartDate
	}
	if assoc.EndDate != nil && (updatedEnt.EndDate == nil || assoc.EndDate.Before(*updatedEnt.EndDate)) {
		updatedEnt.EndDate = assoc.EndDate
	}

	updatedEntResp.Entitlement = &updatedEnt
	return &updatedEntResp
}

// carryParentSourceToOverrides copies each override's parent plan or addon onto the
// override, so a suppressed parent does not take the source's name with it.
func carryParentSourceToOverrides(planEnts, addonEnts, subEnts []*dto.EntitlementResponse) {
	parents := make(map[string]*dto.EntitlementResponse, len(planEnts)+len(addonEnts))
	for _, ent := range append(append([]*dto.EntitlementResponse{}, planEnts...), addonEnts...) {
		if ent != nil && ent.Entitlement != nil {
			parents[ent.ID] = ent
		}
	}

	for _, ent := range subEnts {
		if ent == nil || ent.Entitlement == nil {
			continue
		}
		parent, ok := parents[lo.FromPtr(ent.ParentEntitlementID)]
		if !ok {
			continue
		}
		if ent.Plan == nil {
			ent.Plan = parent.Plan
		}
		if ent.Addon == nil {
			ent.Addon = parent.Addon
		}
	}
}

func (s *subscriptionService) GetSubscriptionEntitlementsForSubscription(ctx context.Context, sub *subscription.Subscription) ([]*dto.EntitlementResponse, error) {
	if sub == nil {
		return nil, ierr.NewError("subscription is required").
			WithHint("A subscription must be provided to resolve entitlements").
			Mark(ierr.ErrValidation)
	}
	return s.resolveSubscriptionEntitlements(ctx, sub, clock.Now(), false)
}

func (s *subscriptionService) GetActiveSubscriptionEntitlementsForSubscription(ctx context.Context, sub *subscription.Subscription, at time.Time) ([]*dto.EntitlementResponse, error) {
	if sub == nil {
		return nil, ierr.NewError("subscription is required").
			WithHint("A subscription must be provided to resolve entitlements").
			Mark(ierr.ErrValidation)
	}
	return s.resolveSubscriptionEntitlements(ctx, sub, at, true)
}

// resolveSubscriptionEntitlements combines plan, addon and override entitlements as of at.
// activeOnly drops inactive entitlements before overrides apply, so a dropped override no longer hides its parent.
func (s *subscriptionService) resolveSubscriptionEntitlements(ctx context.Context, sub *subscription.Subscription, at time.Time, activeOnly bool) ([]*dto.EntitlementResponse, error) {
	// Initialize entitlement service
	entitlementService := NewEntitlementService(s.ServiceParams)

	// Step 1: Get plan entitlements
	planEntitlements, err := entitlementService.GetPlanEntitlements(ctx, sub.PlanID)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to get plan entitlements").
			WithReportableDetails(map[string]interface{}{
				"subscription_id": sub.ID,
				"plan_id":         sub.PlanID,
			}).
			Mark(ierr.ErrDatabase)
	}

	// Step 2: Get active addon associations using current period start
	addonService := NewAddonService(s.ServiceParams)
	activeAddons, err := addonService.GetActiveAddonAssociation(ctx, dto.GetActiveAddonAssociationRequest{
		EntityID:      sub.ID,
		EntityType:    types.AddonAssociationEntityTypeSubscription,
		StartDate:     &sub.CurrentPeriodStart,
		EndDate:       &sub.CurrentPeriodEnd,
		AddonStatuses: []types.AddonStatus{types.AddonStatusActive, types.AddonStatusCancelled},
		// A cancellation dated at period end keeps the entitlement to the boundary the
		// customer paid through; one dated mid-period revokes it there. Both write
		// addon_status=cancelled, so end_date is the only thing that tells them apart.
		ActiveAt: lo.ToPtr(at),
	})
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to get active addon associations").
			WithReportableDetails(map[string]interface{}{
				"subscription_id": sub.ID,
			}).
			Mark(ierr.ErrDatabase)
	}

	// Step 3: Extract unique addon IDs for bulk fetch
	addonIDs := lo.Uniq(lo.Map(activeAddons.Items, func(assoc *dto.AddonAssociationResponse, _ int) string {
		if assoc != nil && assoc.AddonID != "" {
			return assoc.AddonID
		}
		return ""
	}))
	addonIDs = lo.Filter(addonIDs, func(id string, _ int) bool { return id != "" })

	// Step 4: Fetch addon entitlements and expand by association count (multi-addon support)
	// When the same addon is attached multiple times (multiple_instance addon), each association
	// contributes its entitlement. We expand entitlements so 2x addon A = 2x addon A's limits.
	var addonEntitlements []*dto.EntitlementResponse
	if len(addonIDs) > 0 {
		addonEntFilter := types.NewNoLimitEntitlementFilter().
			WithEntityIDs(addonIDs).
			WithEntityType(types.ENTITLEMENT_ENTITY_TYPE_ADDON).
			WithStatus(types.StatusPublished).
			WithExpand(fmt.Sprintf("%s,%s,%s", types.ExpandFeatures, types.ExpandMeters, types.ExpandAddons))

		addonEntResp, err := entitlementService.ListEntitlements(ctx, addonEntFilter)
		if err != nil {
			return nil, err
		}

		// Build addonID -> entitlements map for lookup
		addonEntitlementsByID := make(map[string][]*dto.EntitlementResponse)
		for _, ent := range addonEntResp.Items {
			if ent != nil && ent.EntityID != "" {
				addonEntitlementsByID[ent.EntityID] = append(addonEntitlementsByID[ent.EntityID], ent)
			}
		}

		// Expand: add entitlements once per addon association (supports multi-addon)
		for _, assoc := range activeAddons.Items {
			if assoc == nil || assoc.AddonID == "" {
				continue
			}
			for _, ent := range addonEntitlementsByID[assoc.AddonID] {
				addonEntitlements = append(addonEntitlements, withAssociationWindow(ent, assoc))
			}
		}
	}

	// Step 5: Fetch subscription-scoped entitlement overrides
	subscriptionEntFilter := types.NewNoLimitEntitlementFilter().
		WithEntityIDs([]string{sub.ID}).
		WithEntityType(types.ENTITLEMENT_ENTITY_TYPE_SUBSCRIPTION).
		WithStatus(types.StatusPublished).
		WithExpand(fmt.Sprintf("%s,%s,%s", types.ExpandFeatures, types.ExpandMeters, types.ExpandAddons))

	subscriptionEntResp, err := entitlementService.ListEntitlements(ctx, subscriptionEntFilter)
	if err != nil {
		return nil, err
	}
	filter := func(ents []*dto.EntitlementResponse) []*dto.EntitlementResponse {
		return lo.Filter(ents, func(ent *dto.EntitlementResponse, _ int) bool {
			// Billing keeps every entitlement; customer-facing reads keep only active ones.
			return ent != nil && ent.Entitlement != nil && (!activeOnly || isEntitlementActive(ent.Entitlement, sub, at))
		})
	}
	planItems := filter(planEntitlements.Items)
	addonEntitlements = filter(addonEntitlements)
	subscriptionEntitlements := filter(subscriptionEntResp.Items)

	carryParentSourceToOverrides(planItems, addonEntitlements, subscriptionEntitlements)

	// Step 6: Filter out overridden entitlements and combine results
	finalEntitlements := s.filterOverriddenEntitlements(
		planItems,
		addonEntitlements,
		subscriptionEntitlements,
		sub.ID,
		at,
	)

	return finalEntitlements, nil
}

// isEntitlementActive reports whether customer-facing reads show e at at. A grant-backed
// entitlement stays until the cycle it ended in is over, so its grant state still shows.
func isEntitlementActive(e *entitlement.Entitlement, sub *subscription.Subscription, at time.Time) bool {
	if !e.HasGrantConfig() {
		return e.IsLiveAt(at)
	}
	hasStarted := e.StartDate == nil || !e.StartDate.After(at)
	endedBeforeThisCycle := e.EndDate != nil && !e.EndDate.After(sub.CurrentPeriodStart)
	return hasStarted && !endedBeforeThisCycle
}

// filterOverriddenEntitlements removes plan/addon entitlements that have been overridden
// by subscription-scoped entitlements and returns the combined final list
func (s *subscriptionService) filterOverriddenEntitlements(
	planEntitlements []*dto.EntitlementResponse,
	addonEntitlements []*dto.EntitlementResponse,
	subscriptionEntitlements []*dto.EntitlementResponse,
	subscriptionID string,
	now time.Time,
) []*dto.EntitlementResponse {
	// Build a map of parent_entitlement_id -> true for quick lookup
	// Only include subscription entitlements that are active at now (time-based check)
	overriddenIDs := make(map[string]bool)
	activeSubEntitlements := make([]*dto.EntitlementResponse, 0, len(subscriptionEntitlements))

	for _, subEnt := range subscriptionEntitlements {
		// Check if this subscription entitlement is currently active
		isActive := true

		// Check start_date: must be <= now (or NULL)
		if subEnt.StartDate != nil && subEnt.StartDate.After(now) {
			isActive = false
			s.Logger.Debug(context.Background(), "subscription entitlement not yet active",
				"entitlement_id", subEnt.ID,
				"start_date", subEnt.StartDate,
				"now", now)
		}

		// Check end_date: must be > now (or NULL)
		if isActive && subEnt.EndDate != nil && !subEnt.EndDate.After(now) {
			isActive = false
			s.Logger.Debug(context.Background(), "subscription entitlement expired",
				"entitlement_id", subEnt.ID,
				"end_date", subEnt.EndDate,
				"now", now)
		}

		// Only use active subscription entitlements for overriding
		if isActive {
			activeSubEntitlements = append(activeSubEntitlements, subEnt)
			if subEnt.ParentEntitlementID != nil && *subEnt.ParentEntitlementID != "" {
				overriddenIDs[*subEnt.ParentEntitlementID] = true
			}
		} else {
			s.Logger.Info(context.Background(), "skipping inactive subscription entitlement, will use plan entitlement instead",
				"entitlement_id", subEnt.ID,
				"parent_entitlement_id", subEnt.ParentEntitlementID,
				"start_date", subEnt.StartDate,
				"end_date", subEnt.EndDate)
		}
	}

	// Replace subscriptionEntitlements with only active ones
	subscriptionEntitlements = activeSubEntitlements

	// If no overrides exist, just combine all entitlements
	if len(overriddenIDs) == 0 {
		allEntitlements := make([]*dto.EntitlementResponse, 0, len(planEntitlements)+len(addonEntitlements)+len(subscriptionEntitlements))
		allEntitlements = append(allEntitlements, planEntitlements...)
		allEntitlements = append(allEntitlements, addonEntitlements...)
		allEntitlements = append(allEntitlements, subscriptionEntitlements...)
		return allEntitlements
	}

	// Filter plan entitlements - exclude overridden ones
	filteredPlanEnts := make([]*dto.EntitlementResponse, 0, len(planEntitlements))
	planOverrideCount := 0
	for _, planEnt := range planEntitlements {
		if !overriddenIDs[planEnt.ID] {
			filteredPlanEnts = append(filteredPlanEnts, planEnt)
		} else {
			planOverrideCount++
		}
	}

	// Filter addon entitlements - exclude overridden ones
	filteredAddonEnts := make([]*dto.EntitlementResponse, 0, len(addonEntitlements))
	addonOverrideCount := 0
	for _, addonEnt := range addonEntitlements {
		if !overriddenIDs[addonEnt.ID] {
			filteredAddonEnts = append(filteredAddonEnts, addonEnt)
		} else {
			addonOverrideCount++
		}
	}

	// Log override statistics
	if planOverrideCount > 0 || addonOverrideCount > 0 {
		s.Logger.Info(context.Background(), "filtered overridden entitlements",
			"subscription_id", subscriptionID,
			"plan_overrides", planOverrideCount,
			"addon_overrides", addonOverrideCount,
			"total_subscription_entitlements", len(subscriptionEntitlements))
	}

	// Combine filtered plan entitlements, filtered addon entitlements, and all subscription overrides
	finalEntitlements := make([]*dto.EntitlementResponse, 0,
		len(filteredPlanEnts)+len(filteredAddonEnts)+len(subscriptionEntitlements))
	finalEntitlements = append(finalEntitlements, filteredPlanEnts...)
	finalEntitlements = append(finalEntitlements, filteredAddonEnts...)
	finalEntitlements = append(finalEntitlements, subscriptionEntitlements...)

	return finalEntitlements
}

// GetAggregatedSubscriptionEntitlementsForSubscription retrieves and aggregates all entitlements for a subscription
// and returns them in a structured response format with aggregated features
func (s *subscriptionService) GetAggregatedSubscriptionEntitlementsForSubscription(ctx context.Context, sub *subscription.Subscription, req *dto.GetSubscriptionEntitlementsRequest) (*dto.SubscriptionEntitlementsResponse, error) {
	if sub == nil {
		return nil, ierr.NewError("subscription is required").
			WithHint("A subscription must be provided to resolve entitlements").
			Mark(ierr.ErrValidation)
	}
	// Validate request if provided
	if req != nil {
		if err := req.Validate(); err != nil {
			return nil, err
		}
	} else {
		// Initialize with empty request if none provided
		req = &dto.GetSubscriptionEntitlementsRequest{}
	}

	// Get all entitlements for the subscription
	entitlements, err := s.GetSubscriptionEntitlementsForSubscription(ctx, sub)
	if err != nil {
		return nil, err
	}
	return s.aggregateSubscriptionEntitlements(ctx, sub, req, entitlements), nil
}

// GetActiveAggregatedSubscriptionEntitlements is the aggregated view as of now, for customer-facing
// reads; billing keeps GetAggregatedSubscriptionEntitlementsForSubscription.
func (s *subscriptionService) GetActiveAggregatedSubscriptionEntitlements(ctx context.Context, subscriptionID string, req *dto.GetSubscriptionEntitlementsRequest) (*dto.SubscriptionEntitlementsResponse, error) {
	if req == nil {
		req = &dto.GetSubscriptionEntitlementsRequest{}
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	sub, err := s.SubRepo.Get(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}
	entitlements, err := s.GetActiveSubscriptionEntitlementsForSubscription(ctx, sub, clock.Now())
	if err != nil {
		return nil, err
	}
	return s.aggregateSubscriptionEntitlements(ctx, sub, req, entitlements), nil
}

func (s *subscriptionService) aggregateSubscriptionEntitlements(ctx context.Context, sub *subscription.Subscription, req *dto.GetSubscriptionEntitlementsRequest, entitlements []*dto.EntitlementResponse) *dto.SubscriptionEntitlementsResponse {
	// Filter by feature IDs if specified
	if len(req.FeatureIDs) > 0 {
		filteredEntitlements := make([]*dto.EntitlementResponse, 0)
		for _, ent := range entitlements {
			if lo.Contains(req.FeatureIDs, ent.FeatureID) {
				filteredEntitlements = append(filteredEntitlements, ent)
			}
		}
		entitlements = filteredEntitlements
	}

	// Use the generic aggregation function from billing service
	billingService := NewBillingService(s.ServiceParams)
	aggregatedFeatures := billingService.AggregateEntitlements(&dto.AggregateEntitlementsParams{
		Entitlements:   entitlements,
		SubscriptionID: sub.ID,
	})

	// Ensure subscription ID is set in all sources
	for _, feature := range aggregatedFeatures {
		for _, source := range feature.Sources {
			if source.SubscriptionID == "" {
				source.SubscriptionID = sub.ID
			}
		}
	}

	// Window opening ignores status, so only live subscriptions are refreshed, as in the alert workflow.
	isLive := sub.SubscriptionStatus == types.SubscriptionStatusActive || sub.SubscriptionStatus == types.SubscriptionStatusTrialing
	if req != nil && req.RefreshGrants && s.Config.EntitlementGrants.RefreshOnRead && isLive {
		cust, err := s.CustomerRepo.Get(ctx, sub.CustomerID)
		if err == nil {
			err = NewAlertService(s.ServiceParams).EvaluateAndAlertEntitlementGrants(ctx, cust, []*subscription.Subscription{sub}, clock.Now())
		}
		if err != nil {
			s.Logger.Error(ctx, "entitlement grant refresh before read failed; returning stored usage",
				"error", err, "subscription_id", sub.ID)
		}
	}
	grantStates, err := NewEntitlementGrantService(s.ServiceParams).
		GrantStateByFeature(ctx, sub, clock.Now())
	if err != nil {
		s.Logger.Error(ctx, "failed to load entitlement grant state, returning entitlements without it",
			"error", err, "subscription_id", sub.ID)
	} else {
		for _, f := range aggregatedFeatures {
			if f.Feature == nil {
				continue
			}
			if state, ok := grantStates[f.Feature.ID]; ok && f.Entitlement != nil {
				f.Entitlement.GrantState = state
			}
		}
	}

	subscriptionEntitlementGrants, err := (&entitlementGrantService{ServiceParams: s.ServiceParams}).subscriptionEntitlementGrantsView(ctx, sub)
	if err != nil {
		s.Logger.Error(ctx, "failed to load subscription entitlement grants, returning entitlements without them",
			"error", err, "subscription_id", sub.ID)
	}

	// Build final response
	response := &dto.SubscriptionEntitlementsResponse{
		SubscriptionID:                sub.ID,
		PlanID:                        sub.PlanID,
		Features:                      aggregatedFeatures,
		SubscriptionEntitlementGrants: subscriptionEntitlementGrants,
	}

	return response
}

// GetAggregatedSubscriptionEntitlements retrieves and aggregates all entitlements for a subscription
// and returns them in a structured response format with aggregated features
func (s *subscriptionService) GetAggregatedSubscriptionEntitlements(ctx context.Context, subscriptionID string, req *dto.GetSubscriptionEntitlementsRequest) (*dto.SubscriptionEntitlementsResponse, error) {
	// Validate request if provided
	if req != nil {
		if err := req.Validate(); err != nil {
			return nil, err
		}
	} else {
		// Initialize with empty request if none provided
		req = &dto.GetSubscriptionEntitlementsRequest{}
	}

	// Get the subscription
	sub, err := s.SubRepo.Get(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}

	return s.GetAggregatedSubscriptionEntitlementsForSubscription(ctx, sub, req)
}

// ProcessSubscriptionEntitlementOverrides creates subscription-scoped entitlement overrides
// Only plan entitlements can be overridden, not addon entitlements
func (s *subscriptionService) ProcessSubscriptionEntitlementOverrides(
	ctx context.Context,
	sub *subscription.Subscription,
	overrideRequests []dto.OverrideEntitlementRequest,
) error {
	if len(overrideRequests) == 0 {
		return nil
	}

	s.Logger.Info(ctx, "processing entitlement overrides",
		"subscription_id", sub.ID,
		"override_count", len(overrideRequests))

	// Get plan entitlements to validate and copy from
	planEntitlements, err := s.EntitlementRepo.ListByPlanIDs(ctx, []string{sub.PlanID})
	if err != nil {
		return ierr.WithError(err).
			WithHint("Failed to fetch plan entitlements").
			Mark(ierr.ErrDatabase)
	}

	// Create a map for quick lookup
	entitlementMap := make(map[string]*entitlement.Entitlement)
	for _, ent := range planEntitlements {
		entitlementMap[ent.ID] = ent
	}

	// Validate that ONLY plan entitlements are being overridden (no addon entitlements)
	for _, override := range overrideRequests {
		// Validate the override request
		if err := override.Validate(); err != nil {
			return err
		}

		// Check if the entitlement exists in plan
		parentEnt, existsInPlan := entitlementMap[override.EntitlementID]

		if !existsInPlan {
			// The entitlement is not in the plan, check if it might be an addon entitlement
			// by fetching the entitlement directly to give a better error message
			checkEnt, err := s.EntitlementRepo.Get(ctx, override.EntitlementID)
			if err == nil && checkEnt != nil {
				// Entitlement exists but is not a plan entitlement
				if checkEnt.EntityType == types.ENTITLEMENT_ENTITY_TYPE_ADDON {
					return ierr.NewError("only plan entitlements can be overridden").
						WithHint("Addon entitlements cannot be overridden at subscription level. Only plan entitlements can be overridden.").
						WithReportableDetails(map[string]interface{}{
							"entitlement_id": override.EntitlementID,
							"entity_type":    checkEnt.EntityType,
							"entity_id":      checkEnt.EntityID,
							"plan_id":        sub.PlanID,
						}).
						Mark(ierr.ErrValidation)
				}
			}

			// Either entitlement doesn't exist or belongs to a different plan
			return ierr.NewError("entitlement not found").
				WithHint(fmt.Sprintf("Entitlement %s does not belong to plan %s", override.EntitlementID, sub.PlanID)).
				WithReportableDetails(map[string]interface{}{
					"entitlement_id":  override.EntitlementID,
					"subscription_id": sub.ID,
					"plan_id":         sub.PlanID,
				}).
				Mark(ierr.ErrNotFound)
		}

		// Double-check entity type (should always be PLAN at this point, but defensive programming)
		if parentEnt.EntityType != types.ENTITLEMENT_ENTITY_TYPE_PLAN {
			return ierr.NewError("only plan entitlements can be overridden").
				WithHint("Only plan entitlements can be overridden at subscription level.").
				WithReportableDetails(map[string]interface{}{
					"entitlement_id": override.EntitlementID,
					"entity_type":    parentEnt.EntityType,
					"plan_id":        sub.PlanID,
				}).
				Mark(ierr.ErrValidation)
		}
	}

	// Process each override request
	for _, override := range overrideRequests {
		// Get the parent entitlement (already validated above)
		parentEnt := entitlementMap[override.EntitlementID]

		newEnt := &entitlement.Entitlement{
			ID:                      types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ENTITLEMENT),
			EntityType:              types.ENTITLEMENT_ENTITY_TYPE_SUBSCRIPTION,
			EntityID:                sub.ID,
			FeatureID:               parentEnt.FeatureID,
			FeatureType:             parentEnt.FeatureType,
			UsageResetPeriod:        parentEnt.UsageResetPeriod,
			IsSoftLimit:             parentEnt.IsSoftLimit,
			DisplayOrder:            parentEnt.DisplayOrder,
			ParentEntitlementID:     &parentEnt.ID,
			StartDate:               &sub.StartDate, // Set start date to subscription start
			EndDate:                 nil,            // No end date - persists across billing periods
			EnvironmentID:           parentEnt.EnvironmentID,
			GrantMeasure:            parentEnt.GrantMeasure,
			GrantDurationValue:      parentEnt.GrantDurationValue,
			GrantDurationUnit:       parentEnt.GrantDurationUnit,
			GrantAllocationBehavior: parentEnt.GrantAllocationBehavior,
			GrantQuota:              parentEnt.GrantQuota,
			AggregationMode:         parentEnt.AggregationMode,
			BaseModel:               types.GetDefaultBaseModel(ctx),
		}

		if override.GrantMeasure != nil {
			newEnt.GrantMeasure = *override.GrantMeasure
		}
		if override.GrantDurationValue != nil {
			newEnt.GrantDurationValue = override.GrantDurationValue
		}
		if override.GrantDurationUnit != nil {
			newEnt.GrantDurationUnit = *override.GrantDurationUnit
		}
		if override.GrantAllocationBehavior != nil {
			newEnt.GrantAllocationBehavior = *override.GrantAllocationBehavior
		}
		if override.GrantQuota != nil {
			newEnt.GrantQuota = override.GrantQuota
		}
		// Only this can clear an inherited ceiling: a nil grant_quota means inherit.
		if override.GrantUnlimited != nil {
			if *override.GrantUnlimited {
				if newEnt.GrantDurationUnit != types.EntitlementGrantDurationUnitSubscriptionPeriod {
					return ierr.NewError("an unlimited allowance must reset once per billing period").
						WithHint("Send grant_duration_unit=subscription_period alongside grant_unlimited").
						WithReportableDetails(map[string]interface{}{
							"entitlement_id":      override.EntitlementID,
							"grant_duration_unit": newEnt.GrantDurationUnit,
						}).
						Mark(ierr.ErrValidation)
				}
				newEnt.GrantQuota = nil
			} else if newEnt.GrantQuota == nil && override.GrantQuota == nil {
				return ierr.NewError("grant_quota is required to put a ceiling back on an allowance").
					WithHint("Send grant_quota alongside grant_unlimited: false").
					WithReportableDetails(map[string]interface{}{
						"entitlement_id":  override.EntitlementID,
						"subscription_id": sub.ID,
					}).
					Mark(ierr.ErrValidation)
			}
		}
		if override.AggregationMode != nil {
			newEnt.AggregationMode = *override.AggregationMode
		}

		// A cycle-long window has no stride to size or anchor; the parent's are inherited
		// above and would not survive validation.
		if newEnt.GrantDurationUnit == types.EntitlementGrantDurationUnitSubscriptionPeriod {
			newEnt.GrantDurationValue = nil
			newEnt.GrantAllocationBehavior = ""
		}

		// Apply overrides - ONLY these 3 fields can be overridden
		// Filter based on feature type since for metered features, nil is also a valid value
		switch parentEnt.FeatureType {
		case types.FeatureTypeMetered:
			// For metered features, UsageLimit can be overridden (including nil for unlimited)
			// Simply use whatever value is provided (even if nil)
			newEnt.UsageLimit = override.UsageLimit
		default:
			// For non-metered features, UsageLimit is not relevant, leave as nil
			newEnt.UsageLimit = nil
		}

		if override.IsEnabled != nil {
			newEnt.IsEnabled = *override.IsEnabled
		} else {
			newEnt.IsEnabled = parentEnt.IsEnabled
		}

		if override.StaticValue != nil {
			newEnt.StaticValue = *override.StaticValue
		} else {
			newEnt.StaticValue = parentEnt.StaticValue
		}

		if override.ConfigValue != nil {
			newEnt.ConfigValue = override.ConfigValue
		} else {
			newEnt.ConfigValue = parentEnt.ConfigValue
		}

		// Validate based on feature type
		switch parentEnt.FeatureType {
		case types.FeatureTypeMetered:
			// For metered features, usage_limit and is_enabled are relevant
			if override.StaticValue != nil {
				return ierr.NewError("static_value cannot be set for metered features").
					WithHint("Only usage_limit and is_enabled can be overridden for metered features").
					Mark(ierr.ErrValidation)
			}
			// Ensure UsageResetPeriod is set for metered features
			// If parent has empty reset period, default to MONTHLY
			if newEnt.UsageResetPeriod == "" {
				newEnt.UsageResetPeriod = types.ENTITLEMENT_USAGE_RESET_PERIOD_MONTHLY
				s.Logger.Info(context.Background(), "subscription entitlement override: parent entitlement had empty usage_reset_period, defaulting to MONTHLY",
					"subscription_id", sub.ID,
					"parent_entitlement_id", parentEnt.ID,
					"feature_id", parentEnt.FeatureID)
			}
			if override.ConfigValue != nil {
				return ierr.NewError("config_value cannot be set for metered features").
					WithHint("Only usage_limit and is_enabled can be overridden for metered features").
					Mark(ierr.ErrValidation)
			}
		case types.FeatureTypeStatic:
			// For static features, static_value is required
			if newEnt.StaticValue == "" {
				return ierr.NewError("static_value is required for static features").
					WithHint("Please provide static_value for this feature type").
					Mark(ierr.ErrValidation)
			}
			if override.UsageLimit != nil {
				return ierr.NewError("usage_limit cannot be set for static features").
					WithHint("Only static_value and is_enabled can be overridden for static features").
					Mark(ierr.ErrValidation)
			}
			if override.ConfigValue != nil {
				return ierr.NewError("config_value cannot be set for static features").
					WithHint("Only static_value and is_enabled can be overridden for static features").
					Mark(ierr.ErrValidation)
			}
		case types.FeatureTypeConfig:
			if override.UsageLimit != nil {
				return ierr.NewError("usage_limit cannot be set for config features").
					WithHint("Only config_value can be overridden for config features").
					Mark(ierr.ErrValidation)
			}
			if override.StaticValue != nil {
				return ierr.NewError("static_value cannot be set for config features").
					WithHint("Only config_value can be overridden for config features").
					Mark(ierr.ErrValidation)
			}
			if override.IsEnabled != nil {
				return ierr.NewError("is_enabled cannot be set for config features").
					WithHint("Only config_value can be overridden for config features").
					Mark(ierr.ErrValidation)
			}
		}

		// Field coherence on the merged row: an override can move a quota or a
		// duration into an invalid combination even though the parent was valid.
		newEnt.ApplyGrantDefaults()

		if err := newEnt.Validate(); err != nil {
			return err
		}

		// The meter and price rules too — an override can introduce grant config on
		// a feature whose meter cannot carry one, and billing would then decline to
		// fold it and fall through to the legacy path, charging nothing.
		if err := NewEntitlementService(s.ServiceParams).ValidateGrantShape(ctx, newEnt); err != nil {
			return err
		}

		// Create the subscription-scoped entitlement
		_, err := s.EntitlementRepo.Create(ctx, newEnt)
		if err != nil {
			return ierr.WithError(err).
				WithHint("Failed to create subscription entitlement override").
				WithReportableDetails(map[string]interface{}{
					"subscription_id":       sub.ID,
					"parent_entitlement_id": parentEnt.ID,
					"feature_id":            parentEnt.FeatureID,
				}).
				Mark(ierr.ErrDatabase)
		}

		s.Logger.Info(ctx, "created subscription-scoped entitlement override",
			"subscription_id", sub.ID,
			"entitlement_id", newEnt.ID,
			"parent_entitlement_id", parentEnt.ID,
			"feature_id", parentEnt.FeatureID,
			"usage_limit_override", override.UsageLimit != nil,
			"is_enabled_override", override.IsEnabled != nil,
			"static_value_override", override.StaticValue != nil,
			"grant_config_inherited", newEnt.HasGrantConfig())
	}

	return nil
}

func (s *subscriptionService) GetSubscriptionsForBillingPeriodUpdate(ctx context.Context, filter *types.SubscriptionFilter) (*dto.ListSubscriptionsResponse, error) {
	if filter == nil {
		filter = types.NewNoLimitSubscriptionFilter()
	}
	subs, err := s.SubRepo.GetSubscriptionsForBillingPeriodUpdate(ctx, filter)
	if err != nil {
		return nil, err
	}
	response := &dto.ListSubscriptionsResponse{
		Items: make([]*dto.SubscriptionResponse, len(subs)),
	}
	for i, sub := range subs {
		response.Items[i] = &dto.SubscriptionResponse{
			Subscription: sub,
		}
	}
	return response, nil
}
func (s *subscriptionService) GetUpcomingCreditGrantApplications(ctx context.Context, req *dto.GetUpcomingCreditGrantApplicationsRequest) (*dto.ListCreditGrantApplicationsResponse, error) {
	// Validate request
	if err := req.Validate(); err != nil {
		return nil, err
	}

	// Verify each subscription exists — include trialing so in-trial subs are not 404'd
	subFilter := types.NewNoLimitSubscriptionFilter()
	subFilter.SubscriptionIDs = req.SubscriptionIDs
	subFilter.SubscriptionStatus = []types.SubscriptionStatus{
		types.SubscriptionStatusActive,
		types.SubscriptionStatusTrialing,
	}
	subscriptions, err := s.SubRepo.List(ctx, subFilter)
	if err != nil {
		return nil, err
	}

	subscriptionIDToSubscriptionMap := make(map[string]*subscription.Subscription, len(subscriptions))
	for _, sub := range subscriptions {
		subscriptionIDToSubscriptionMap[sub.ID] = sub
	}

	for _, subscriptionID := range req.SubscriptionIDs {
		if _, exists := subscriptionIDToSubscriptionMap[subscriptionID]; !exists {
			return nil, ierr.NewError("subscription not found").
				WithHint("Please verify the subscription ID is correct").
				WithReportableDetails(map[string]interface{}{
					"subscription_id":  subscriptionID,
					"subscription_ids": req.SubscriptionIDs,
				}).
				Mark(ierr.ErrNotFound)
		}
	}

	// Get credit grant service
	creditGrantService := NewCreditGrantService(s.ServiceParams)

	// Create filter for upcoming grants
	// Include pending and failed statuses (failed ones can be retried)
	now := clock.Now()
	filter := types.NewNoLimitCreditGrantApplicationFilter()
	filter.SubscriptionIDs = req.SubscriptionIDs
	filter.ApplicationStatuses = []types.ApplicationStatus{
		types.ApplicationStatusPending,
		types.ApplicationStatusFailed,
	}

	// Get all applications for the specified subscriptions with pending/failed status
	response, err := creditGrantService.ListCreditGrantApplications(ctx, filter)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to list credit grant applications").
			WithReportableDetails(map[string]interface{}{
				"subscription_ids": req.SubscriptionIDs,
			}).
			Mark(ierr.ErrDatabase)
	}

	// Filter to only include upcoming grants (scheduled_for > now)
	upcomingItems := make([]*dto.CreditGrantApplicationResponse, 0)
	for _, item := range response.Items {
		if item.CreditGrantApplication != nil && item.ScheduledFor.After(now) {
			upcomingItems = append(upcomingItems, item)
		}
	}

	// Sort by scheduled_for date (ascending - earliest first)
	sort.Slice(upcomingItems, func(i, j int) bool {
		return upcomingItems[i].ScheduledFor.Before(upcomingItems[j].ScheduledFor)
	})

	// Update response with filtered items
	response.Items = upcomingItems
	response.Pagination.Total = len(upcomingItems)

	return response, nil
}

// ListByCustomerID retrieves all active subscriptions for a customer
// This method returns subscriptions with Active or Trialing status and includes line items
func (s *subscriptionService) ListByCustomerID(ctx context.Context, customerID string) ([]*subscription.Subscription, error) {
	if customerID == "" {
		return nil, ierr.NewError("customer ID is required").
			WithHint("Please provide a valid customer ID").
			Mark(ierr.ErrValidation)
	}

	subscriptions, err := s.SubRepo.ListByCustomerID(ctx, customerID)
	if err != nil {
		return nil, err
	}

	return subscriptions, nil
}

func (s *subscriptionService) GetActiveAddonAssociations(ctx context.Context, subscriptionID string) (*dto.ListAddonAssociationsResponse, error) {
	addonService := NewAddonService(s.ServiceParams)
	associations, err := addonService.GetActiveAddonAssociation(ctx, dto.GetActiveAddonAssociationRequest{
		EntityID:   subscriptionID,
		EntityType: types.AddonAssociationEntityTypeSubscription,
	})
	if err != nil {
		return nil, err
	}
	return associations, nil
}

// Calculate Billing Periods
func (s *subscriptionService) CalculateBillingPeriods(ctx context.Context, subscriptionID string) ([]dto.Period, error) {
	sub, err := s.SubRepo.Get(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}

	currentStart := sub.CurrentPeriodStart
	currentEnd := sub.CurrentPeriodEnd

	// Inverted stored period can't be billed; fail loudly. Zero-width is allowed (terminal sentinel).
	if currentEnd.Before(currentStart) {
		return nil, ierr.NewError("subscription has an inverted current billing period").
			WithHint("current_period_end is at or before current_period_start; repair the subscription's stored period before billing").
			WithReportableDetails(map[string]interface{}{
				"subscription_id":      sub.ID,
				"current_period_start": currentStart.UTC().Format(time.RFC3339Nano),
				"current_period_end":   currentEnd.UTC().Format(time.RFC3339Nano),
			}).
			Mark(ierr.ErrValidation)
	}

	// Close the period at end_date when it falls inside; an end_date at/before the start is unrepairable.
	if sub.EndDate != nil && sub.EndDate.Before(currentEnd) {
		if !sub.EndDate.After(currentStart) {
			return nil, ierr.NewError("subscription end date precedes its current billing period").
				WithHint("end_date is at or before current_period_start; repair the subscription before billing").
				WithReportableDetails(map[string]interface{}{
					"subscription_id":      sub.ID,
					"current_period_start": currentStart.UTC().Format(time.RFC3339Nano),
					"end_date":             sub.EndDate.UTC().Format(time.RFC3339Nano),
				}).
				Mark(ierr.ErrValidation)
		}
		currentEnd = *sub.EndDate
	}

	periods := make([]dto.Period, 0)

	periods = append(periods, dto.Period{
		Start: currentStart,
		End:   currentEnd,
	})

	now := clock.Now()

	for currentEnd.Before(now) {
		nextStart := currentEnd
		nextEnd, err := types.NextBillingDate(&types.NextBillingDateParams{
			CurrentPeriodStart:  nextStart,
			BillingAnchor:       sub.BillingAnchor,
			Unit:                sub.BillingPeriodCount,
			Period:              sub.BillingPeriod,
			SubscriptionEndDate: sub.EndDate,
			Timezone:            sub.Timezone,
		})
		if err != nil {
			return nil, err
		}

		periods = append(periods, dto.Period{
			Start: nextStart,
			End:   nextEnd,
		})

		if sub.CancelAtPeriodEnd && sub.CancelAt != nil && !sub.CancelAt.After(nextEnd) {
			s.Logger.Info(ctx, "subscription cancelled at period end",
				"subscription_id", sub.ID,
				"cancel_at", sub.CancelAt,
				"next_end", nextEnd)
			break
		}

		// in case of end date reached or next end is equal to current end, we break the loop
		// nextEnd will be equal to currentEnd in case of end date reached
		if nextEnd.Equal(currentEnd) {
			s.Logger.Info(ctx, "stopped period generation - reached subscription end date",
				"subscription_id", sub.ID,
				"end_date", sub.EndDate,
				"final_period_end", currentEnd)
			break
		}

		currentEnd = nextEnd
	}

	return periods, nil
}

// subscriptionOriginalState holds the original subscription state before cancellation
type subscriptionOriginalState struct {
	CancelAtPeriodEnd        bool
	CancelAt                 *time.Time
	EndDate                  *time.Time
	OriginalCurrentPeriodEnd time.Time
	// Note: CancelledAt is not tracked because it should never be set for end_of_period cancellations
}

// createCancellationSchedule creates a subscription schedule entry for end_of_period cancellation
func (s *subscriptionService) createCancellationSchedule(
	ctx context.Context,
	sub *subscription.Subscription,
	req *dto.CancelSubscriptionRequest,
	effectiveDate time.Time,
	originalState *subscriptionOriginalState,
) error {
	// Store original subscription state before cancellation
	config := &subscription.CancellationConfiguration{
		CancellationType:          req.CancellationType,
		Reason:                    req.Reason,
		ProrationBehavior:         req.ProrationBehavior,
		OriginalCancelAtPeriodEnd: originalState.CancelAtPeriodEnd,
		OriginalCancelAt:          originalState.CancelAt,
		OriginalEndDate:           originalState.EndDate,
		OriginalCurrentPeriodEnd:  &originalState.OriginalCurrentPeriodEnd,
	}

	// Create the schedule entry
	schedule := &subscription.SubscriptionSchedule{
		ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_SCHEDULE),
		SubscriptionID: sub.ID,
		ScheduleType:   types.SubscriptionScheduleChangeTypeCancellation,
		ScheduledAt:    effectiveDate,
		Status:         types.ScheduleStatusPending,
		TenantID:       sub.TenantID,
		EnvironmentID:  sub.EnvironmentID,
		CreatedAt:      clock.Now(),
		UpdatedAt:      clock.Now(),
		CreatedBy:      types.GetUserID(ctx),
		UpdatedBy:      types.GetUserID(ctx),
		StatusColumn:   types.StatusPublished,
	}

	// Set the configuration
	if err := schedule.SetCancellationConfig(config); err != nil {
		return ierr.WithError(err).
			WithHint("Failed to serialize cancellation configuration").
			Mark(ierr.ErrInternal)
	}

	// Save to database
	if err := s.SubScheduleRepo.Create(ctx, schedule); err != nil {
		return ierr.WithError(err).
			WithHint("Failed to create cancellation schedule").
			Mark(ierr.ErrDatabase)
	}

	s.Logger.Info(ctx, "cancellation schedule created",
		"schedule_id", schedule.ID,
		"subscription_id", sub.ID,
		"scheduled_at", effectiveDate,
		"reason", req.Reason)

	return nil
}

// TriggerSubscriptionWorkflow triggers the subscription billing workflow for a given subscription
func (s *subscriptionService) TriggerSubscriptionWorkflow(ctx context.Context, subscriptionID string) (*dto.TriggerSubscriptionWorkflowResponse, error) {
	// Validate subscription ID
	if subscriptionID == "" {
		return nil, ierr.NewError("subscription_id is required").
			WithHint("Please provide a valid subscription ID").
			Mark(ierr.ErrValidation)
	}

	// Fetch the subscription to get current period details
	sub, err := s.SubRepo.Get(ctx, subscriptionID)
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to fetch subscription").
			WithReportableDetails(map[string]interface{}{
				"subscription_id": subscriptionID,
			}).
			Mark(ierr.ErrNotFound)
	}

	// Get tenant and environment from context
	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)
	userID := types.GetUserID(ctx)

	s.Logger.Info(ctx, "triggering subscription billing workflow",
		"subscription_id", subscriptionID,
		"tenant_id", tenantID,
		"environment_id", environmentID,
		"user_id", userID,
		"current_period_start", sub.CurrentPeriodStart,
		"current_period_end", sub.CurrentPeriodEnd)

	// Prepare workflow input
	workflowInput := subscriptionModels.ProcessSubscriptionBillingWorkflowInput{
		SubscriptionID: subscriptionID,
		TenantID:       tenantID,
		EnvironmentID:  environmentID,
		UserID:         userID,
		PeriodStart:    sub.CurrentPeriodStart,
		PeriodEnd:      sub.CurrentPeriodEnd,
	}

	// Validate workflow input
	if err := workflowInput.Validate(); err != nil {
		s.Logger.Error(ctx, "invalid workflow input", "error", err)
		return nil, ierr.WithError(err).
			WithHint("Invalid workflow input").
			Mark(ierr.ErrValidation)
	}

	temporalSvc := temporalservice.GetGlobalTemporalService()
	if temporalSvc == nil {
		return nil, ierr.NewError("temporal service not available").
			WithHint("Temporal service not available").
			Mark(ierr.ErrInternal)
	}

	// Execute workflow asynchronously
	workflowRun, err := temporalSvc.ExecuteWorkflow(
		ctx,
		types.TemporalProcessSubscriptionBillingWorkflow,
		workflowInput,
	)
	// Conflict error already carries workflow_id.
	if ierr.IsAlreadyExists(err) {
		return nil, err
	}
	if err != nil {
		s.Logger.Error(ctx, "failed to trigger subscription billing workflow",
			"error", err,
			"subscription_id", subscriptionID)
		return nil, ierr.WithError(err).
			WithHint("Failed to trigger subscription billing workflow").
			Mark(ierr.ErrInternal)
	}

	s.Logger.Info(ctx, "successfully triggered subscription billing workflow",
		"subscription_id", subscriptionID,
		"workflow_id", workflowRun.GetID(),
		"run_id", workflowRun.GetRunID())

	response := &dto.TriggerSubscriptionWorkflowResponse{
		WorkflowID: workflowRun.GetID(),
		RunID:      workflowRun.GetRunID(),
		Message:    fmt.Sprintf("Successfully triggered subscription billing workflow for subscription %s", subscriptionID),
	}

	return response, nil
}

// TriggerSubscriptionDraftAndComputeWorkflow starts DraftAndComputeSubscriptionInvoiceWorkflow: idempotent draft for the subscription's current period, then compute.
func (s *subscriptionService) TriggerSubscriptionDraftAndComputeWorkflow(ctx context.Context, subscriptionID string) (*dto.TriggerSubscriptionWorkflowResponse, error) {
	return s.TriggerSubscriptionDraftAndComputeWorkflowWithOptions(ctx, subscriptionID, interfaces.DraftAndComputeOptions{})
}

// TriggerSubscriptionDraftAndComputeWorkflowWithOptions starts a configurable workflow.
func (s *subscriptionService) TriggerSubscriptionDraftAndComputeWorkflowWithOptions(
	ctx context.Context, subscriptionID string, opts interfaces.DraftAndComputeOptions,
) (*dto.TriggerSubscriptionWorkflowResponse, error) {
	if subscriptionID == "" {
		return nil, ierr.NewError("subscription_id is required").
			WithHint("Please provide a valid subscription ID").
			Mark(ierr.ErrValidation)
	}

	tenantID := types.GetTenantID(ctx)
	environmentID := types.GetEnvironmentID(ctx)
	userID := types.GetUserID(ctx)

	s.Logger.Info(ctx, "triggering draft-and-compute subscription invoice workflow",
		"subscription_id", subscriptionID,
		"tenant_id", tenantID,
		"environment_id", environmentID,
		"user_id", userID,
		"skip_if_already_invoiced", opts.SkipIfAlreadyInvoiced,
		"recompute_past_period_drafts", opts.RecomputePastPeriodDrafts)

	workflowInput := invoiceTemporalModels.DraftAndComputeSubscriptionInvoiceWorkflowInput{
		SubscriptionID:            subscriptionID,
		TenantID:                  tenantID,
		EnvironmentID:             environmentID,
		UserID:                    userID,
		SkipIfAlreadyInvoiced:     opts.SkipIfAlreadyInvoiced,
		RecomputePastPeriodDrafts: opts.RecomputePastPeriodDrafts,
	}
	if err := workflowInput.Validate(); err != nil {
		return nil, ierr.WithError(err).WithHint("Invalid workflow input").Mark(ierr.ErrValidation)
	}

	temporalSvc := temporalservice.GetGlobalTemporalService()
	if temporalSvc == nil {
		return nil, ierr.NewError("temporal service not available").
			WithHint("Temporal service not available").
			Mark(ierr.ErrInternal)
	}

	workflowRun, err := temporalSvc.ExecuteWorkflow(
		ctx,
		types.TemporalDraftAndComputeSubscriptionInvoiceWorkflow,
		workflowInput,
	)
	if err != nil {
		s.Logger.Error(ctx, "failed to trigger draft-and-compute subscription invoice workflow",
			"error", err,
			"subscription_id", subscriptionID)
		return nil, ierr.WithError(err).
			WithHint("Failed to trigger draft-and-compute subscription invoice workflow").
			Mark(ierr.ErrInternal)
	}

	s.Logger.Info(ctx, "successfully triggered draft-and-compute subscription invoice workflow",
		"subscription_id", subscriptionID,
		"workflow_id", workflowRun.GetID(),
		"run_id", workflowRun.GetRunID())

	return &dto.TriggerSubscriptionWorkflowResponse{
		WorkflowID: workflowRun.GetID(),
		RunID:      workflowRun.GetRunID(),
		Message:    fmt.Sprintf("Successfully triggered draft-and-compute invoice workflow for subscription %s", subscriptionID),
	}, nil
}

// cancelAllLineItemsForSubscription sets EndDate on plan and subscription-scoped line
// items for the subscription up to effectiveDate. Items that have not yet started
// (StartDate > effectiveDate) are skipped because they never became active; the
// subscription-level EndDate already protects billing.
// Uses direct repository update (not DeleteSubscriptionLineItem) to avoid the effectiveFrom
// validation in that service function.
//
// Setting EndDate on subscription-scoped line items is required so that meter usage queries
// (see GetSubscriptionMeterUsage) clip the ClickHouse query window at the cancellation date —
// without it, usage events after cancellation would still be picked up.
func (s *subscriptionService) cancelAllLineItemsForSubscription(
	ctx context.Context,
	subscriptionID string,
	effectiveDate time.Time,
) error {
	logger := s.Logger.With(
		"subscription_id", subscriptionID,
		"effective_date", effectiveDate,
	)

	terminated, err := s.SubscriptionLineItemRepo.BulkTerminate(ctx, subscriptionID, effectiveDate)
	if err != nil {
		logger.Error(ctx, "failed to terminate line items for subscription", "error", err)
		return ierr.WithError(err).
			WithHint("Failed to terminate line items for subscription").
			Mark(ierr.ErrDatabase)
	}

	logger.Info(ctx, "terminated line items for subscription", "line_items_terminated", terminated)
	return nil
}

// resolveExternalCustomersForInheritance resolves published customers by external ID and validates
// they may receive an inherited subscription (same rules as subscription create).
func (s *subscriptionService) resolveExternalCustomersForInheritance(ctx context.Context, parentCustomerID string, externalIDs []string) ([]string, error) {
	// Drop empty strings and short-circuit on empty input. Without this, the customer
	// repo's `if len(ExternalIDs) > 0` guard treats an empty slice as "no filter" and,
	// combined with NewNoLimitCustomerFilter, loads every customer in the tenant/env.
	externalIDs = lo.Compact(externalIDs)
	if len(externalIDs) == 0 {
		return nil, nil
	}

	// Step 1: fetch all subscription IDs belonging to the parent customer.
	// These are used to distinguish "already under this parent" (allowed) from
	// "under a different parent" (blocked).
	parentSubFilter := types.NewNoLimitSubscriptionFilter()
	parentSubFilter.CustomerID = parentCustomerID
	parentSubFilter.Status = lo.ToPtr(types.StatusPublished)
	parentSubFilter.SubscriptionStatus = []types.SubscriptionStatus{
		types.SubscriptionStatusActive,
		types.SubscriptionStatusDraft,
		types.SubscriptionStatusTrialing,
	}
	parentSubFilter.WithLineItems = false
	parentSubs, err := s.SubRepo.List(ctx, parentSubFilter)
	if err != nil {
		return nil, err
	}
	parentSubIDs := make(map[string]bool, len(parentSubs))
	for _, sub := range parentSubs {
		parentSubIDs[sub.ID] = true
	}

	// Step 2: resolve child customers by external ID.
	childFilter := types.NewNoLimitCustomerFilter()
	childFilter.ExternalIDs = externalIDs
	childFilter.Status = lo.ToPtr(types.StatusPublished)
	customers, err := s.CustomerRepo.ListAll(ctx, childFilter)
	if err != nil {
		return nil, err
	}

	byExternalID := make(map[string]*customer.Customer, len(customers))
	for _, cust := range customers {
		byExternalID[cust.ExternalID] = cust
	}

	childCustomerIDs := make([]string, 0, len(externalIDs))
	for _, extID := range externalIDs {
		cust, ok := byExternalID[extID]
		if !ok {
			return nil, ierr.NewError("customer not found").
				WithHint("No customer exists for the given external id in this environment").
				WithReportableDetails(map[string]interface{}{"external_id": extID}).
				Mark(ierr.ErrNotFound)
		}
		if cust.ID == parentCustomerID {
			return nil, ierr.NewError("cannot inherit onto itself").
				WithHint("The subscriber cannot appear in external_customer_ids_to_inherit_subscription").
				WithReportableDetails(map[string]interface{}{"external_id": extID, "customer_id": cust.ID}).
				Mark(ierr.ErrValidation)
		}
		if cust.Status != types.StatusPublished {
			return nil, ierr.NewError("customer is not active").
				WithHint("The customer must be active").
				WithReportableDetails(map[string]interface{}{"external_id": extID, "status": cust.Status}).
				Mark(ierr.ErrValidation)
		}

		// Step 3: fetch all active/draft/trialing published subscriptions for the child.
		childSubFilter := types.NewNoLimitSubscriptionFilter()
		childSubFilter.CustomerID = cust.ID
		childSubFilter.Status = lo.ToPtr(types.StatusPublished)
		childSubFilter.SubscriptionStatus = []types.SubscriptionStatus{
			types.SubscriptionStatusActive,
			types.SubscriptionStatusDraft,
			types.SubscriptionStatusTrialing,
		}
		childSubFilter.WithLineItems = false
		childSubs, err := s.SubRepo.List(ctx, childSubFilter)
		if err != nil {
			return nil, err
		}

		// Step 4: check each subscription of the child.
		// Block if:
		//   - subscription has no parent (child has their own standalone/parent subscription), OR
		//   - subscription's parent belongs to a different parent customer (not parentSubIDs)
		for _, childSub := range childSubs {
			if childSub.ParentSubscriptionID == nil {
				// Child has a standalone or parent subscription of their own
				return nil, ierr.NewError("child customer has standalone or parent subscriptions").
					WithHint("The child customer cannot have standalone or parent subscriptions").
					WithReportableDetails(map[string]interface{}{"external_id": extID, "customer_id": cust.ID}).
					Mark(ierr.ErrValidation)
			}
			if !parentSubIDs[*childSub.ParentSubscriptionID] {
				// Child is already inherited under a different parent
				return nil, ierr.NewError("child customer already has a parent subscription").
					WithHint("A customer can only be inherited under one parent").
					WithReportableDetails(map[string]interface{}{"external_id": extID, "customer_id": cust.ID}).
					Mark(ierr.ErrValidation)
			}
		}

		childCustomerIDs = append(childCustomerIDs, cust.ID)
	}
	return childCustomerIDs, nil
}

// validateSubscriptionBillingCurrency checks the subscription can be converted to its invoicing
// customer's billing currency. It returns that currency when inline fx_rates should be created for it.
func (s *subscriptionService) validateSubscriptionBillingCurrency(
	ctx context.Context,
	sub *subscription.Subscription,
	subscriber *customer.Customer,
	ccCfg types.CustomCurrencyConfig,
	fxRates []dto.InlineFXRate,
) (string, error) {
	invoicingCust := subscriber
	if id := sub.GetInvoicingCustomerID(); id != subscriber.ID {
		c, err := s.CustomerRepo.Get(ctx, id)
		if err != nil {
			return "", err
		}
		invoicingCust = c
	}

	billing := lo.FromPtr(invoicingCust.BillingCurrency)
	needsConversion := billing != "" && !types.IsMatchingCurrency(billing, sub.Currency)

	if len(fxRates) > 0 && (!needsConversion || ccCfg.IsCustom(sub.Currency)) {
		return "", ierr.NewError("fx_rates is not applicable").
			WithHint("fx_rates can only be set on a fiat subscription billed in another currency.").
			Mark(ierr.ErrValidation)
	}
	if !needsConversion {
		return "", nil
	}

	ok, err := conversionAvailable(ctx, s.ServiceParams, ccCfg, sub.Currency, billing)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", ierr.NewErrorf("no conversion configured from %s to %s", sub.Currency, billing).
			WithHintf("%s before creating this subscription.", missingConversionHint(ccCfg, sub.Currency, billing)).
			WithReportableDetails(map[string]any{"from": sub.Currency, "to": billing, "missing_pairs": []string{fxPairKey(sub.Currency, billing)}}).
			Mark(ierr.ErrValidation)
	}

	if len(fxRates) == 0 {
		return "", nil
	}
	return billing, nil
}

// handleFxOverride creates one subscription-scope rate per inline fx_rates entry; no-op without a target.
func (s *subscriptionService) handleFxOverride(ctx context.Context, sub *subscription.Subscription, target string, fxRates []dto.InlineFXRate) error {
	if target == "" {
		return nil
	}
	fxRateService := NewFXRateService(s.ServiceParams)
	for _, r := range fxRates {
		if _, err := fxRateService.CreateFXRate(ctx, dto.CreateFXRateRequest{
			Scope:        types.FXRateScopeSubscription,
			ScopeID:      sub.ID,
			FromCurrency: sub.Currency,
			ToCurrency:   target,
			Rate:         lo.ToPtr(r.Rate),
			StartDate:    r.StartDate,
			EndDate:      r.EndDate,
		}); err != nil {
			return err
		}
	}
	return nil
}

// validateAutoInvoiceThresholdForCreate enforces auto_invoice_threshold before create: the effective
// subscription type (same rules as prepareSubscriptionInheritanceForCreate) must be standalone, and
// every plan line item must be usage-based.
func (s *subscriptionService) validateAutoInvoiceThresholdForCreate(sub *subscription.Subscription) error {
	if !sub.HasPositiveAutoInvoiceThreshold() {
		return nil
	}

	if sub.SubscriptionType != types.SubscriptionTypeStandalone {
		return ierr.NewError("auto_invoice_threshold is only allowed for standalone subscriptions").
			WithHint("Remove auto_invoice_threshold or create the subscription without parent/inheritance, delegated invoicing, or grouped invoicing").
			WithReportableDetails(map[string]interface{}{
				"subscription_type": sub.SubscriptionType,
			}).
			Mark(ierr.ErrValidation)
	}

	for _, li := range sub.LineItems {
		if li.PriceType != types.PRICE_TYPE_USAGE {
			return ierr.NewError("auto_invoice_threshold is not allowed when the plan includes non-usage prices").
				WithHint("Use a plan with only usage-based prices for auto-invoice threshold billing, or remove fixed and other non-usage prices from this subscription's plan line items").
				WithReportableDetails(map[string]interface{}{
					"price_id":   li.PriceID,
					"price_type": li.PriceType,
				}).
				Mark(ierr.ErrValidation)
		}
	}
	return nil
}

// prepareSubscriptionInheritanceForCreate validates inheritance, applies parent-link invoicing,
// resolves invoicing/child customers by external ID, and sets subscription type for parent rows.
// Call before SubRepo.CreateWithLineItems so InvoicingCustomerID and SubscriptionType persist.
// Returns groupedInvoicingSubIDs (existing standalone subs to convert post-create) and
// childCustomerIDs (internal customer IDs for inherited subscriptions to create after invoice/activation).
func (s *subscriptionService) prepareSubscriptionInheritanceForCreate(ctx context.Context, req *dto.CreateSubscriptionRequest, sub *subscription.Subscription) (groupedInvoicingSubIDs []string, childCustomerIDs []string, err error) {
	if req.Inheritance == nil {
		sub.SubscriptionType = types.SubscriptionTypeStandalone
		return nil, nil, s.validateNoInheritedSubForSubscriber(ctx, sub)
	}

	inh := req.Inheritance
	if err := inh.Validate(); err != nil {
		return nil, nil, err
	}

	// Auto-detection path (the only path): interpret inheritance fields and set SubscriptionType.
	if inh.ParentSubscriptionID != "" {
		parentSub, err := s.SubRepo.Get(ctx, inh.ParentSubscriptionID)
		if err != nil {
			return nil, nil, err
		}

		isCheckoutGatedChild := req.Checkout != nil &&
			sub.SubscriptionType == types.SubscriptionTypeGroupedInvoicing &&
			parentSub.SubscriptionStatus == types.SubscriptionStatusDraft

		if parentSub.SubscriptionStatus != types.SubscriptionStatusActive && !isCheckoutGatedChild {
			return nil, nil, ierr.NewError("parent subscription is not active").
				WithHint("The parent subscription must be active").
				WithReportableDetails(map[string]interface{}{"parent_subscription_id": inh.ParentSubscriptionID, "subscription_status": parentSub.SubscriptionStatus}).
				Mark(ierr.ErrValidation)
		}
		sub.InvoicingCustomerID = parentSub.InvoicingCustomerID
		sub.ParentSubscriptionID = lo.ToPtr(inh.ParentSubscriptionID)
		// Preserve a pre-set GroupedInvoicing type (set internally by
		// createGroupedInvoicingChildren, never settable from external requests since
		// CreateSubscriptionRequest.SubscriptionType is json:"-") instead of defaulting to
		// Inherited.
		if sub.SubscriptionType != types.SubscriptionTypeGroupedInvoicing {
			sub.SubscriptionType = types.SubscriptionTypeInherited
		} else if err := requireSameBillingEntity(ctx, s.ServiceParams, sub.CustomerID, parentSub.CustomerID); err != nil {
			return nil, nil, err
		}
	}

	if inh.InvoicingCustomerExternalID != nil {
		invoicingCustomer, err := s.CustomerRepo.GetByLookupKey(ctx, lo.FromPtr(inh.InvoicingCustomerExternalID))
		if err != nil {
			return nil, nil, err
		}
		if invoicingCustomer.Status != types.StatusPublished {
			return nil, nil, ierr.NewError("invoicing customer is not active").
				WithHint("The invoicing customer must be active").
				WithReportableDetails(map[string]interface{}{"external_id": lo.FromPtr(inh.InvoicingCustomerExternalID), "status": invoicingCustomer.Status}).
				Mark(ierr.ErrValidation)
		}
		if err := requireSameBillingEntity(ctx, s.ServiceParams, sub.CustomerID, invoicingCustomer.ID); err != nil {
			return nil, nil, err
		}
		sub.InvoicingCustomerID = lo.ToPtr(invoicingCustomer.ID)
	}

	if len(inh.ExternalCustomerIDsToInheritSubscription) > 0 {
		resolved, err := s.resolveExternalCustomersForInheritance(ctx, sub.CustomerID, inh.ExternalCustomerIDsToInheritSubscription)
		if err != nil {
			return nil, nil, err
		}
		childCustomerIDs = resolved
	}

	// SubIDsForGroupedInvoicing are processed post-create (parent.ID not known yet at this point).
	groupedInvoicingSubIDs = inh.SubscriptionsIDsForGroupedInvoicing

	if len(childCustomerIDs) > 0 || len(groupedInvoicingSubIDs) > 0 || len(inh.GroupedInvoicingChildrenToCreate) > 0 {
		sub.SubscriptionType = types.SubscriptionTypeParent
	} else if sub.SubscriptionType == "" {
		sub.SubscriptionType = types.SubscriptionTypeStandalone
	}

	return groupedInvoicingSubIDs, childCustomerIDs, s.validateNoInheritedSubForSubscriber(ctx, sub)
}

// validateNoInheritedSubForSubscriber rejects standalone/parent/delegated creation when
// the subscriber already has an inherited subscription under another parent.
func (s *subscriptionService) validateNoInheritedSubForSubscriber(ctx context.Context, sub *subscription.Subscription) error {
	skipTypes := map[types.SubscriptionType]bool{
		types.SubscriptionTypeInherited:        true,
		types.SubscriptionTypeGroupedInvoicing: true,
	}
	if skipTypes[sub.SubscriptionType] {
		return nil
	}
	subscriberFilter := types.NewSubscriptionFilter()
	subscriberFilter.CustomerID = sub.CustomerID
	subscriberFilter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeInherited}
	subscriberFilter.Status = lo.ToPtr(types.StatusPublished)
	subscriberFilter.SubscriptionStatus = []types.SubscriptionStatus{
		types.SubscriptionStatusActive,
		types.SubscriptionStatusDraft,
		types.SubscriptionStatusTrialing,
	}
	subscriberFilter.WithLineItems = false
	subscriberFilter.Limit = lo.ToPtr(1)
	count, err := s.SubRepo.Count(ctx, subscriberFilter)
	if err != nil {
		return err
	}
	if count > 0 {
		return ierr.NewError("customer already has an inherited subscription").
			WithHint("A customer that receives a subscription through hierarchy cannot create a standalone, parent, or delegated subscription.").
			WithReportableDetails(map[string]interface{}{"customer_id": sub.CustomerID}).
			Mark(ierr.ErrValidation)
	}
	return nil
}

func (s *subscriptionService) createInheritedSubscriptions(ctx context.Context, parent *subscription.Subscription, childCustomerID string) error {
	inheritedSub := &subscription.Subscription{
		ID:                     types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
		CustomerID:             childCustomerID,
		PlanID:                 parent.PlanID,
		Currency:               parent.Currency,
		LookupKey:              "",
		SubscriptionStatus:     parent.SubscriptionStatus,
		BillingAnchor:          parent.BillingAnchor,
		BillingCycle:           parent.BillingCycle,
		StartDate:              parent.StartDate,
		EndDate:                parent.EndDate,
		CurrentPeriodStart:     parent.CurrentPeriodStart,
		CurrentPeriodEnd:       parent.CurrentPeriodEnd,
		BillingCadence:         parent.BillingCadence,
		BillingPeriod:          parent.BillingPeriod,
		BillingPeriodCount:     parent.BillingPeriodCount,
		Version:                1,
		EnvironmentID:          parent.EnvironmentID,
		PauseStatus:            parent.PauseStatus,
		PaymentBehavior:        parent.PaymentBehavior,
		CollectionMethod:       parent.CollectionMethod,
		GatewayPaymentMethodID: parent.GatewayPaymentMethodID,
		Timezone:               parent.Timezone,
		ProrationBehavior:      parent.ProrationBehavior,
		ParentSubscriptionID:   &parent.ID,
		SubscriptionType:       types.SubscriptionTypeInherited,
		PaymentTermsType:       parent.PaymentTermsType,
		PaymentTermsDays:       parent.PaymentTermsDays,
		EnableTrueUp:           parent.EnableTrueUp,
		SyncedPriceSequence:    parent.SyncedPriceSequence,
		BaseModel:              types.GetDefaultBaseModel(ctx),
	}

	if err := s.SubRepo.Create(ctx, inheritedSub); err != nil {
		return ierr.WithError(err).
			WithHint("Failed to create inherited subscription for child customer").
			WithReportableDetails(map[string]any{
				"parent_subscription_id": parent.ID,
				"child_customer_id":      childCustomerID,
			}).
			Mark(ierr.ErrDatabase)
	}
	return nil
}

// createGroupedInvoicingChildren creates grouped_invoicing child subscriptions inside the caller's
// transaction. Children suppress their own opening invoice (charges fold into the parent's);
// post-tx side effects (webhooks, HubSpot/Paddle sync) run only from the parent's block.
func (s *subscriptionService) createGroupedInvoicingChildren(
	ctx context.Context,
	parent *subscription.Subscription,
	childRequests []dto.GroupedInvoicingChildRequest,
	checkout *dto.CheckoutParams,
) error {
	for _, c := range childRequests {
		startDate := parent.StartDate

		// BillingAnchor is only valid for anniversary billing; pass nil for calendar to avoid validation failure.
		var billingAnchor *time.Time
		if parent.BillingCycle == types.BillingCycleAnniversary {
			anchor := parent.BillingAnchor
			billingAnchor = &anchor
		}

		childReq := dto.CreateSubscriptionRequest{
			ExternalCustomerID:         c.ExternalCustomerID,
			PlanID:                     c.PlanID,
			Currency:                   parent.Currency,
			StartDate:                  &startDate,
			BillingPeriod:              parent.BillingPeriod,
			BillingPeriodCount:         parent.BillingPeriodCount,
			BillingCycle:               parent.BillingCycle,
			BillingAnchor:              billingAnchor,
			ProrationBehavior:          c.ProrationBehavior,
			SubscriptionType:           types.SubscriptionTypeGroupedInvoicing,
			SubscriptionCreationConfig: c.SubscriptionCreationConfig,
			Checkout:                   checkout,
			Inheritance: &dto.SubscriptionInheritanceConfig{
				ParentSubscriptionID: parent.ID,
			},
		}
		if _, err := s.createSubscription(ctx, childReq); err != nil {
			return err
		}
	}
	return nil
}

// usageCustomerIDsForSubscription returns internal customer IDs whose feature_usage rows are
// attributed to this subscription (subscription owner plus inherited child customers for parent subscriptions).
func (s *subscriptionService) usageCustomerIDsForSubscription(ctx context.Context, sub *subscription.Subscription) ([]string, error) {
	ids := []string{sub.CustomerID}
	if sub.SubscriptionType != types.SubscriptionTypeParent {
		return lo.Uniq(ids), nil
	}
	children, err := s.getInheritedSubscriptions(ctx, sub.ID)
	if err != nil {
		return nil, err
	}
	for _, ch := range children {
		ids = append(ids, ch.CustomerID)
	}
	return lo.Uniq(ids), nil
}

// ExternalCustomerIDsForSubscription returns distinct non-empty external customer IDs
// for the subscription owner plus all active/trialing/draft inherited children.
func (s *subscriptionService) ExternalCustomerIDsForSubscription(ctx context.Context, sub *subscription.Subscription) ([]string, error) {
	internalIDs, err := s.usageCustomerIDsForSubscription(ctx, sub)
	if err != nil {
		return nil, err
	}
	custFilter := types.NewNoLimitCustomerFilter()
	custFilter.CustomerIDs = internalIDs
	customers, err := s.CustomerRepo.List(ctx, custFilter)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(customers))
	for _, c := range customers {
		if c.ExternalID != "" {
			out = append(out, c.ExternalID)
		}
	}
	return lo.Uniq(out), nil
}

// getInheritedSubscriptions retrieves all INHERITED child subscriptions for a parent subscription.
func (s *subscriptionService) getInheritedSubscriptions(ctx context.Context, parentSubID string) ([]*subscription.Subscription, error) {
	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{parentSubID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeInherited}
	filter.SubscriptionStatus = []types.SubscriptionStatus{
		types.SubscriptionStatusActive,
		types.SubscriptionStatusTrialing,
		types.SubscriptionStatusDraft,
	}

	return s.SubRepo.List(ctx, filter)
}

// getInheritedSubscriptionsIncludingPaused retrieves INHERITED children including paused ones, for the
// parent's pause, resume and cancel. getInheritedSubscriptions leaves paused children out of usage.
func (s *subscriptionService) getInheritedSubscriptionsIncludingPaused(ctx context.Context, parentSubID string) ([]*subscription.Subscription, error) {
	filter := types.NewNoLimitSubscriptionFilter()
	filter.ParentSubscriptionIDs = []string{parentSubID}
	filter.SubscriptionTypes = []types.SubscriptionType{types.SubscriptionTypeInherited}
	filter.SubscriptionStatus = []types.SubscriptionStatus{
		types.SubscriptionStatusActive,
		types.SubscriptionStatusTrialing,
		types.SubscriptionStatusDraft,
		types.SubscriptionStatusPaused,
	}

	return s.SubRepo.List(ctx, filter)
}

// syncTrialingStateFromCreateRequest lines up trialing status and the current period with the trial window.
// Skips draft subs. If the caller already set subscription_status to something other than trialing, respect it.
func syncTrialingStateFromCreateRequest(req *dto.CreateSubscriptionRequest, sub *subscription.Subscription) {
	if sub.TrialStart == nil || sub.TrialEnd == nil {
		return
	}
	if req.SubscriptionStatus == types.SubscriptionStatusDraft || sub.SubscriptionStatus == types.SubscriptionStatusDraft {
		return
	}
	// While trialing, "current period" is the trial, not the normal billing interval.
	promoteToTrialingAndAlignCurrentPeriod := func() {
		sub.SubscriptionStatus = types.SubscriptionStatusTrialing
		sub.CurrentPeriodStart = lo.FromPtr(sub.TrialStart)
		sub.CurrentPeriodEnd = lo.FromPtr(sub.TrialEnd)
	}
	switch {
	case req.SubscriptionStatus == types.SubscriptionStatusTrialing:
		promoteToTrialingAndAlignCurrentPeriod()
	case !lo.IsEmpty(req.SubscriptionStatus):
		// They asked for something specific (active, etc.) — keep it.
		return
	default:
		// No status on the request but we have a trial window — treat as trialing.
		promoteToTrialingAndAlignCurrentPeriod()
	}
}

// cascadePauseToInherited mirrors pause status on all INHERITED child subscriptions.
func (s *subscriptionService) cascadePauseToInherited(ctx context.Context, parentSub *subscription.Subscription) error {
	children, err := s.getInheritedSubscriptionsIncludingPaused(ctx, parentSub.ID)
	if err != nil {
		return err
	}
	for _, child := range children {
		child.SubscriptionStatus = parentSub.SubscriptionStatus
		child.PauseStatus = parentSub.PauseStatus
		child.ActivePauseID = nil
		if err := s.SubRepo.Update(ctx, child); err != nil {
			return ierr.WithError(err).
				WithHintf("Failed to cascade pause to inherited subscription %s", child.ID).
				Mark(ierr.ErrInternal)
		}
	}
	return nil
}

// cascadeResumeToInherited mirrors resume on all INHERITED child subscriptions.
func (s *subscriptionService) cascadeResumeToInherited(ctx context.Context, parentSub *subscription.Subscription) error {
	children, err := s.getInheritedSubscriptionsIncludingPaused(ctx, parentSub.ID)
	if err != nil {
		return err
	}
	for _, child := range children {
		child.SubscriptionStatus = parentSub.SubscriptionStatus
		child.PauseStatus = parentSub.PauseStatus
		child.ActivePauseID = nil
		child.CurrentPeriodStart = parentSub.CurrentPeriodStart
		child.CurrentPeriodEnd = parentSub.CurrentPeriodEnd
		if err := s.SubRepo.Update(ctx, child); err != nil {
			return ierr.WithError(err).
				WithHintf("Failed to cascade resume to inherited subscription %s", child.ID).
				Mark(ierr.ErrInternal)
		}
	}
	return nil
}

// ProcessAutoInvoiceThresholdBilling checks active, published subscriptions that have auto_invoice_threshold
// set on the subscription (not inherited from a plan) and runs auto invoice threshold billing:
// mid-period invoices when current-period usage has crossed that threshold.
func (s *subscriptionService) ProcessAutoInvoiceThresholdBilling(ctx context.Context) (*dto.AutoInvoiceThresholdBillingResult, error) {
	const batchSize = 1000
	effectiveTime := clock.Now()

	s.Logger.Info(ctx, "starting auto invoice threshold billing run", "effective_time", effectiveTime)

	result := &dto.AutoInvoiceThresholdBillingResult{
		Items: make([]*dto.AutoInvoiceThresholdBillingResultItem, 0),
	}

	offset := 0
	for {
		subs, err := s.SubRepo.GetSubscriptionsWithAutoInvoiceThreshold(ctx, batchSize, offset)
		if err != nil {
			return nil, err
		}
		if len(subs) == 0 {
			break
		}

		for _, sub := range subs {
			subCtx := context.WithValue(ctx, types.CtxTenantID, sub.TenantID)
			subCtx = context.WithValue(subCtx, types.CtxEnvironmentID, sub.EnvironmentID)
			subCtx = context.WithValue(subCtx, types.CtxUserID, sub.CreatedBy)

			result.TotalChecked++
			item := &dto.AutoInvoiceThresholdBillingResultItem{SubscriptionID: sub.ID}

			if err := s.processAutoInvoiceThresholdSubscription(subCtx, sub, effectiveTime, item); err != nil {
				s.Logger.Error(subCtx, "auto invoice threshold billing failed for subscription",
					"subscription_id", sub.ID, "error", err)
				result.TotalFailed++
				item.Error = err.Error()
			} else if item.Invoiced {
				result.TotalInvoiced++
			} else {
				result.TotalSkipped++
			}
			result.Items = append(result.Items, item)
		}

		offset += len(subs)
		if len(subs) < batchSize {
			break
		}
	}

	s.Logger.Info(ctx, "auto invoice threshold billing run complete",
		"total_checked", result.TotalChecked,
		"total_invoiced", result.TotalInvoiced,
		"total_skipped", result.TotalSkipped,
		"total_failed", result.TotalFailed)

	return result, nil
}

// processAutoInvoiceThresholdSubscription implements one subscription's auto invoice threshold billing run;
// plan-level thresholds are not used.
func (s *subscriptionService) processAutoInvoiceThresholdSubscription(
	ctx context.Context,
	sub *subscription.Subscription,
	effectiveTime time.Time,
	item *dto.AutoInvoiceThresholdBillingResultItem,
) error {

	// Calculate current-period usage amount using the same per-cadence-group
	// fan-out that invoice generation uses (see billingService.calculateMeterUsageCharges).
	// Matters for mixed-cadence subs (e.g. monthly meter on quarterly sub with tiered
	// pricing): a single GetMeterUsageBySubscription over the whole period wouldn't
	// reset tiers per sub-window, so the threshold check could drift from the
	// amount the resulting invoice actually charges.
	//
	// The batched loader (GetSubscriptionsWithAutoInvoiceThreshold) doesn't populate
	// LineItems, so reload the sub here.
	subWithItems, lineItems, err := s.SubRepo.GetWithLineItems(ctx, sub.ID)
	if err != nil {
		return err
	}
	subWithItems.LineItems = lineItems
	billingSvc := NewBillingService(s.ServiceParams)
	usageAmount, err := billingSvc.SumUsageAmountForSubscription(ctx, subWithItems, sub.CurrentPeriodStart, effectiveTime)
	if err != nil {
		return err
	}
	if usageAmount.LessThan(lo.FromPtr(sub.AutoInvoiceThreshold)) {
		return nil
	}
	// The threshold invoice finalizes at once, so it waits for an expiring credit the job hasn't applied.
	pending, err := NewWalletService(s.ServiceParams).HasPendingExpiringCredit(ctx, sub.GetInvoicingCustomerID(), sub.Currency, sub.CurrentPeriodStart, effectiveTime)
	if err != nil || pending {
		return err
	}

	invoiceService := NewInvoiceService(s.ServiceParams)

	paymentParams := dto.NewPaymentParametersFromSubscription(sub.CollectionMethod, sub.PaymentBehavior, sub.GatewayPaymentMethodID)
	paymentParams = paymentParams.NormalizePaymentParameters()

	var inv *dto.InvoiceResponse
	if err := s.DB.WithTx(ctx, func(ctx context.Context) error {
		// The period restarts at effectiveTime, so the open draft becomes the threshold invoice.
		if _, err := invoiceService.MoveCycleDraft(ctx, sub, effectiveTime, types.InvoiceBillingReasonAutoInvoiceThreshold); err != nil {
			return err
		}

		inv, _, err = invoiceService.CreateSubscriptionInvoice(ctx, &dto.CreateSubscriptionInvoiceRequest{
			SubscriptionID: sub.ID,
			PeriodStart:    sub.CurrentPeriodStart,
			PeriodEnd:      effectiveTime,
			ReferencePoint: types.ReferencePointPeriodEnd,
			BillingReason:  types.InvoiceBillingReasonAutoInvoiceThreshold,
		}, paymentParams, types.InvoiceFlowRenewal, false)

		if err != nil {
			return err
		}

		// Advance current_period_start only after successful invoice creation.
		sub.CurrentPeriodStart = effectiveTime
		if err := s.SubRepo.Update(ctx, sub); err != nil {
			return err
		}
		return nil
	}); err != nil {
		return err
	}

	item.Invoiced = true
	if inv != nil {
		item.InvoiceID = inv.ID
	}
	return nil
}

// runPaddleSubscriptionSync bootstraps Paddle inline (not via Temporal) so checkout metadata is
// available in the create response. Errors are soft-fail — subscription is already persisted.
func (s *subscriptionService) runPaddleSubscriptionSync(ctx context.Context, sub *subscription.Subscription) {
	if s.IntegrationFactory == nil {
		return
	}
	ctx, err := NewBillingEntityService(s.ServiceParams).ScopeToSubscription(ctx, sub.ID)
	if err != nil {
		s.Logger.Error(ctx, "failed to resolve billing entity for paddle inline sync, subscription created without checkout URL",
			"error", err,
			"subscription_id", sub.ID)
		return
	}
	paddleInt, err := s.IntegrationFactory.GetPaddleIntegration(ctx)
	if err != nil {
		if ierr.IsNotFound(err) {
			return // Paddle not configured for this environment — skip silently
		}
		s.Logger.Info(ctx, "failed to get Paddle integration for inline sync, subscription created without checkout URL",
			"subscription_id", sub.ID, "error", err)
		return
	}

	reloadedSub, lineItems, err := s.SubRepo.GetWithLineItems(ctx, sub.ID)
	if err != nil {
		s.Logger.Info(ctx, "failed to reload subscription for paddle inline sync",
			"subscription_id", sub.ID, "error", err)
		return
	}
	reloadedSub.LineItems = lineItems

	productItems := make([]paddleint.EnsureBulkProductSyncedItem, 0, len(reloadedSub.LineItems))
	for _, li := range reloadedSub.LineItems {
		if li == nil || li.PriceID == "" {
			continue
		}
		name := li.PriceID
		if li.DisplayName != "" {
			name = li.DisplayName
		}
		productItems = append(productItems, paddleint.EnsureBulkProductSyncedItem{
			PriceID: li.PriceID,
			Name:    name,
		})
	}

	productsResp, err := paddleInt.SyncSvc.EnsureBulkProductSynced(ctx, paddleint.EnsureBulkProductSyncedRequest{Items: productItems})
	if err != nil {
		s.Logger.Info(ctx, "paddle product sync failed during inline subscription sync",
			"subscription_id", sub.ID, "error", err)
		return
	}

	_, err = paddleInt.SyncSvc.EnsureSubscriptionSynced(ctx, paddleint.EnsureSubscriptionSyncedRequest{
		Subscription:       reloadedSub,
		PriceIDToProductID: productsResp.PriceIDToPaddleProductID,
	})
	if err != nil {
		s.Logger.Info(ctx, "paddle subscription sync failed during inline subscription sync",
			"subscription_id", sub.ID, "error", err)
		return
	}

	// EnsureSubscriptionSynced mutates metadata on reloadedSub; copy to caller sub for response.
	if reloadedSub.Metadata != nil {
		if sub.Metadata == nil {
			sub.Metadata = make(types.Metadata)
		}
		if v := reloadedSub.Metadata[paddleint.MetaKeyPaddleTransactionID]; v != "" {
			sub.Metadata[paddleint.MetaKeyPaddleTransactionID] = v
		}
		if v := reloadedSub.Metadata[paddleint.MetaKeyPaddleCheckoutURL]; v != "" {
			sub.Metadata[paddleint.MetaKeyPaddleCheckoutURL] = v
		}
	}

	s.Logger.Info(ctx, "paddle subscription synced synchronously",
		"subscription_id", sub.ID,
		"checkout_url_present", sub.Metadata[paddleint.MetaKeyPaddleCheckoutURL] != "")
}

func (s *subscriptionService) HasMarketplaceMapping(ctx context.Context, subscriptionID string) (bool, error) {
	mappings, err := s.EntityIntegrationMappingRepo.List(ctx, &types.EntityIntegrationMappingFilter{
		QueryFilter: types.NewNoLimitPublishedQueryFilter(),
		EntityID:    subscriptionID,
		EntityType:  types.IntegrationEntityTypeSubscription,
		ProviderTypes: []string{
			string(types.SecretProviderAWSMarketplace),
			string(types.SecretProviderGCPMarketplace),
			string(types.SecretProviderAzureMarketplace),
		},
	})
	if err != nil {
		return false, err
	}
	return len(mappings) > 0, nil
}

// triggerMarketplaceSubscriptionFinalUsageFlushWorkflow starts the cancellation flush. cancelAt must be
// the marketplace's own cancellation instant, not the time Flexprice processed it: the later instant
// would place the final usage after the cancellation the provider recorded.
func (s *subscriptionService) triggerMarketplaceSubscriptionFinalUsageFlushWorkflow(ctx context.Context, subscriptionID string, cancelAt time.Time) {
	temporalSvc := temporalservice.GetGlobalTemporalService()
	if temporalSvc == nil {
		s.Logger.Info(ctx, "temporal service not available for marketplace subscription flush",
			"subscription_id", subscriptionID)
		return
	}

	input := models.MarketplaceSubscriptionFinalUsageFlushWorkflowInput{
		SubscriptionID: subscriptionID,
		CancelAt:       cancelAt,
	}

	workflowRun, err := temporalSvc.ExecuteWorkflow(
		ctx,
		types.TemporalMarketplaceSubscriptionFinalUsageFlushWorkflow,
		input,
	)
	if err != nil {
		s.Logger.Error(ctx, "failed to start marketplace subscription flush workflow",
			"error", err,
			"subscription_id", subscriptionID)
		return
	}

	s.Logger.Info(ctx, "marketplace subscription flush workflow started successfully",
		"subscription_id", subscriptionID,
		"workflow_id", workflowRun.GetID())
}

func (s *subscriptionService) processPendingPlanChangeV2(
	ctx context.Context,
	sub *subscription.Subscription,
) error {
	schedule, err := s.SubScheduleRepo.GetPendingBySubscriptionAndType(
		ctx, sub.ID, types.SubscriptionScheduleChangeTypePlanChange,
	)
	if err != nil {
		return err
	}
	if schedule == nil || schedule.ScheduledAt.After(clock.Now()) {
		return nil
	}

	config, err := schedule.GetPlanChangeV2Config()
	if err != nil {
		return err
	}
	if !config.IsV2() {
		return nil
	}

	s.Logger.Info(ctx, "executing pending v2 plan change before period invoices",
		"schedule_id", schedule.ID,
		"subscription_id", sub.ID,
		"scheduled_at", schedule.ScheduledAt)

	return s.ExecuteScheduledPlanChangeV2(ctx, schedule, config, sub)
}

// validateAddonAttachSubscriptionEntitlementGrant refuses an addon whose lines or feature entitlement grants would break the subscription entitlement grant.
func (s *subscriptionService) validateAddonAttachSubscriptionEntitlementGrant(ctx context.Context, sub *subscription.Subscription, addonID string, items []*subscription.SubscriptionLineItem) error {
	grants := &entitlementGrantService{ServiceParams: s.ServiceParams}
	granted, err := grants.hasSubscriptionScopedEntitlement(ctx, sub.ID)
	if err != nil {
		return err
	}
	if !granted {
		return nil
	}
	addonEntitlements, err := NewEntitlementService(s.ServiceParams).GetAddonEntitlements(ctx, addonID)
	if err != nil {
		return err
	}
	return grants.validateChange(ctx, sub, subscriptionEntitlementGrantChange{
		items: items,
		entitlements: lo.Map(addonEntitlements.Items, func(r *dto.EntitlementResponse, _ int) *entitlement.Entitlement {
			return r.Entitlement
		}),
	})
}

const renewalSubscriptionPageSize = 100

// RaiseDueRenewalInvoices drafts, computes, and (when auto-finalize is on) finalizes and collects
// the advance renewal invoice of each eligible subscription inside its renewal_invoice_lead_days window.
func (s *subscriptionService) RaiseDueRenewalInvoices(ctx context.Context) error {
	configs, err := s.SettingsRepo.ListAllTenantEnvSettingsByKey(ctx, types.SettingKeySubscriptionConfig)
	if err != nil {
		return err
	}

	var failures []error
	for _, stored := range configs {
		if ctx.Err() != nil {
			break
		}
		if stored.TenantID == "" || stored.EnvironmentID == "" {
			continue
		}

		envCtx := types.SetEnvironmentID(types.SetTenantID(ctx, stored.TenantID), stored.EnvironmentID)
		config, err := utils.ToStruct[types.SubscriptionConfig](stored.Config)
		if err != nil {
			s.Logger.Error(envCtx, "failed to read subscription config for renewal invoices", "error", err)
			failures = append(failures, err)
			continue
		}
		if config.RenewalInvoiceLeadDays <= 0 {
			continue
		}

		if err := s.raiseEnvironmentRenewalInvoices(envCtx, config.RenewalInvoiceLeadDays); err != nil {
			s.Logger.Error(envCtx, "failed to raise renewal invoices for environment", "error", err)
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (s *subscriptionService) raiseEnvironmentRenewalInvoices(ctx context.Context, leadDays int) error {
	settingsSvc := NewSettingsService(s.ServiceParams).(*settingsService)
	invoiceConfig, err := GetSetting[types.InvoiceConfig](settingsSvc, ctx, types.SettingKeyInvoiceConfig)
	if err != nil {
		return err
	}

	now := clock.Now()
	filter := &types.SubscriptionFilter{
		QueryFilter: &types.QueryFilter{
			Limit:  lo.ToPtr(renewalSubscriptionPageSize),
			Status: lo.ToPtr(types.StatusPublished),
		},
		CurrentPeriodEndGT: &now,
		SubscriptionStatus: []types.SubscriptionStatus{types.SubscriptionStatusActive},
		SubscriptionTypes: []types.SubscriptionType{
			types.SubscriptionTypeStandalone,
			types.SubscriptionTypeParent,
		},
		TimeRangeFilter: &types.TimeRangeFilter{
			EndTime: lo.ToPtr(now.AddDate(0, 0, leadDays)),
		},
		Sort: []*types.SortCondition{
			{Field: "current_period_end", Direction: types.SortDirectionAsc},
			{Field: "id", Direction: types.SortDirectionAsc},
		},
	}

	for offset := 0; ; offset += renewalSubscriptionPageSize {
		filter.QueryFilter.Offset = lo.ToPtr(offset)
		subs, err := s.SubRepo.List(ctx, filter)
		if err != nil {
			return err
		}

		for _, sub := range subs {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			subCtx := types.SetUserID(ctx, sub.CreatedBy)
			if err := s.raiseRenewalInvoice(subCtx, sub, leadDays, invoiceConfig.AutoFinalize); err != nil {
				s.Logger.Error(subCtx, "failed to raise renewal invoice",
					"error", err,
					"subscription_id", sub.ID,
					"renews_at", sub.CurrentPeriodEnd)
			}
		}

		if len(subs) < renewalSubscriptionPageSize {
			return nil
		}
	}
}

// raiseRenewalInvoice drafts, computes, and optionally finalizes and collects the subscription's renewal invoice.
func (s *subscriptionService) raiseRenewalInvoice(ctx context.Context, sub *subscription.Subscription, leadDays int, autoFinalize bool) error {
	ctx, err := NewBillingEntityService(s.ServiceParams).ScopeToSubscription(ctx, sub.ID)
	if err != nil {
		return err
	}
	ctx = types.WithForceWriter(ctx)
	inv, err := findRenewalInvoice(ctx, s.InvoiceRepo, sub.ID, sub.CurrentPeriodEnd)
	if err != nil {
		return err
	}
	existingDraft := inv != nil
	if inv == nil {
		inv, err = s.renewalDraft(ctx, sub.ID, leadDays)
		if err != nil || inv == nil {
			return err
		}
	}
	if inv.InvoiceStatus != types.InvoiceStatusDraft {
		return nil
	}

	invoices := NewInvoiceService(s.ServiceParams)
	if inv.LastComputedAt == nil {
		if existingDraft {
			// Re-check under the subscription lock in case cancellation or changes made this draft ineligible.
			eligible, err := s.isRenewalStillEligible(ctx, sub.ID, leadDays)
			if err != nil || !eligible {
				return err
			}
		}
		computed, skipped, err := invoices.ComputeInvoice(ctx, inv.ID, nil)
		if err != nil || skipped {
			return err
		}
		s.Logger.Info(ctx, "raised advance renewal invoice",
			"subscription_id", sub.ID,
			"invoice_id", inv.ID,
			"period_start", lo.FromPtr(computed.PeriodStart))
	}

	if !autoFinalize {
		return nil
	}
	payment := dto.NewPaymentParametersFromSubscription(sub.CollectionMethod, sub.PaymentBehavior, sub.GatewayPaymentMethodID)
	return invoices.ProcessDraftInvoice(ctx, inv.ID, payment.NormalizePaymentParameters(), sub, types.InvoiceFlowRenewal)
}

func (s *subscriptionService) isRenewalStillEligible(ctx context.Context, subscriptionID string, leadDays int) (bool, error) {
	var eligible bool
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		lockedSub, txErr := s.SubRepo.GetForUpdate(txCtx, subscriptionID)
		if txErr != nil {
			return txErr
		}
		_, ok, txErr := s.renewalPeriodEnd(txCtx, lockedSub, leadDays, clock.Now())
		eligible = ok
		return txErr
	})
	return eligible, err
}

// renewalDraft creates and returns a renewal draft for the subscription if eligible, or returns an existing one.
func (s *subscriptionService) renewalDraft(ctx context.Context, subscriptionID string, leadDays int) (*invoice.Invoice, error) {
	var result *invoice.Invoice
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		// Locked so a cancellation or change committing now is seen before the renewal is drafted.
		sub, err := s.SubRepo.GetForUpdate(txCtx, subscriptionID)
		if err != nil {
			return err
		}

		existing, err := findRenewalInvoice(txCtx, s.InvoiceRepo, sub.ID, sub.CurrentPeriodEnd)
		if err != nil || existing != nil {
			result = existing
			return err
		}

		periodEnd, eligible, err := s.renewalPeriodEnd(txCtx, sub, leadDays, clock.Now())
		if err != nil || !eligible {
			return err
		}

		draft, err := NewInvoiceService(s.ServiceParams).CreateDraftInvoiceForSubscription(txCtx, dto.CreateSubscriptionDraftInvoiceRequest{
			SubscriptionID: sub.ID,
			PeriodStart:    sub.CurrentPeriodEnd,
			PeriodEnd:      periodEnd,
			ReferencePoint: types.ReferencePointPeriodStart,
			BillingReason:  types.InvoiceBillingReasonSubscriptionRenewal,
		})
		if err != nil {
			return err
		}
		result = &draft.Invoice
		return nil
	})
	return result, err
}

// renewalPeriodEnd returns the end of the period a renewal invoice would bill, and whether the subscription may receive
// one now: it is active, renews into that period inside the lead window, the lead is shorter than both periods, and its
// own line items in that period bill only in advance.
func (s *subscriptionService) renewalPeriodEnd(
	ctx context.Context,
	sub *subscription.Subscription,
	leadDays int,
	now time.Time,
) (time.Time, bool, error) {
	renewsAt := sub.CurrentPeriodEnd
	windowOpensAt := renewsAt.AddDate(0, 0, -leadDays)
	if now.Before(windowOpensAt) || !now.Before(renewsAt) {
		return time.Time{}, false, nil
	}
	return renewalEligiblePeriodEnd(ctx, s.SubscriptionLineItemRepo, sub, leadDays)
}

// renewalEligiblePeriodEnd returns the next period's end date and whether sub qualifies for an advance renewal
// under leadDays, independent of whether the lead window has opened yet.
func renewalEligiblePeriodEnd(
	ctx context.Context,
	lineItemRepo subscription.LineItemRepository,
	sub *subscription.Subscription,
	leadDays int,
) (time.Time, bool, error) {
	renewsAt := sub.CurrentPeriodEnd
	windowOpensAt := renewsAt.AddDate(0, 0, -leadDays)

	if sub.SubscriptionStatus != types.SubscriptionStatusActive ||
		(sub.SubscriptionType != types.SubscriptionTypeStandalone && sub.SubscriptionType != types.SubscriptionTypeParent) {
		return time.Time{}, false, nil
	}
	if !windowOpensAt.After(sub.CurrentPeriodStart) || cancelsBy(sub, renewsAt) {
		return time.Time{}, false, nil
	}

	periodEnd, err := types.NextBillingDate(&types.NextBillingDateParams{
		CurrentPeriodStart:  renewsAt,
		BillingAnchor:       sub.BillingAnchor,
		Unit:                sub.BillingPeriodCount,
		Period:              sub.BillingPeriod,
		SubscriptionEndDate: sub.EndDate,
		Timezone:            sub.Timezone,
	})
	if err != nil {
		return time.Time{}, false, ierr.WithError(err).
			WithHint("Failed to calculate the renewal period").
			Mark(ierr.ErrSystem)
	}
	if !renewsAt.AddDate(0, 0, leadDays).Before(periodEnd) {
		return time.Time{}, false, nil
	}

	lineItems, err := listActiveLineItems(ctx, lineItemRepo, sub.ID, renewsAt)
	if err != nil {
		return time.Time{}, false, err
	}
	for _, item := range renewalLineItems(lineItems, renewsAt, periodEnd) {
		if item.InvoiceCadence != types.InvoiceCadenceAdvance {
			return time.Time{}, false, nil
		}
	}
	return periodEnd, true, nil
}

// findRenewalInvoice returns the subscription's renewal invoice for the period starting at periodStart, voided
// included, or nil when there is none.
func findRenewalInvoice(ctx context.Context, repo invoice.Repository, subscriptionID string, periodStart time.Time) (*invoice.Invoice, error) {
	filter := renewalInvoiceFilter()
	filter.Limit = lo.ToPtr(1)
	filter.SubscriptionID = subscriptionID
	filter.PeriodStartGTE = &periodStart
	filter.PeriodStartLTE = &periodStart

	// Read from the writer: at the period boundary a replica can miss a renewal computed moments ago.
	renewals, err := repo.List(types.WithForceWriter(ctx), filter)
	if err != nil || len(renewals) == 0 {
		return nil, err
	}
	return renewals[0], nil
}

// findRenewalCoveringTime returns the renewal invoice whose period [period_start, period_end) contains at.
func findRenewalCoveringTime(ctx context.Context, repo invoice.Repository, subscriptionID string, at time.Time) (*invoice.Invoice, error) {
	filter := renewalInvoiceFilter()
	filter.Limit = lo.ToPtr(1)
	filter.SubscriptionID = subscriptionID
	filter.PeriodStartLTE = &at
	filter.PeriodEndGT = &at

	renewals, err := repo.List(types.WithForceWriter(ctx), filter)
	if err != nil || len(renewals) == 0 {
		return nil, err
	}
	return renewals[0], nil
}

func renewalInvoiceFilter() *types.InvoiceFilter {
	filter := types.NewNoLimitInvoiceFilter()
	filter.InvoiceType = types.InvoiceTypeSubscription
	filter.BillingReason = types.InvoiceBillingReasonSubscriptionRenewal
	filter.InvoiceStatus = []types.InvoiceStatus{
		types.InvoiceStatusDraft,
		types.InvoiceStatusFinalized,
		types.InvoiceStatusSkipped,
		types.InvoiceStatusVoided,
	}
	filter.SkipLineItems = true
	filter.Sort = []*types.SortCondition{
		{Field: "period_start", Direction: types.SortDirectionDesc},
		{Field: "created_at", Direction: types.SortDirectionAsc},
	}
	return filter
}

// renewalBillsAdvanceCharges reports whether a renewal invoice computed charges, which it keeps even once voided.
func renewalBillsAdvanceCharges(renewal *invoice.Invoice) bool {
	return renewal != nil && renewal.LastComputedAt != nil && renewal.InvoiceStatus != types.InvoiceStatusSkipped
}

// renewalAwaitingPayment reports whether a renewal with computed charges is still unpaid (neither voided nor settled).
func renewalAwaitingPayment(renewal *invoice.Invoice) bool {
	return renewalBillsAdvanceCharges(renewal) &&
		renewal.InvoiceStatus != types.InvoiceStatusVoided &&
		(renewal.InvoiceStatus != types.InvoiceStatusFinalized || renewal.AmountRemaining.IsPositive())
}

// renewalLineItems keeps the line items that bill in [periodStart, periodEnd). A line ending at periodStart leaves the
// period to its replacement.
func renewalLineItems(lineItems []*subscription.SubscriptionLineItem, periodStart, periodEnd time.Time) []*subscription.SubscriptionLineItem {
	applicable := make([]*subscription.SubscriptionLineItem, 0, len(lineItems))
	for _, item := range lineItems {
		if !item.StartDate.Before(periodEnd) {
			continue
		}
		if !item.EndDate.IsZero() && !item.EndDate.After(periodStart) {
			continue
		}
		applicable = append(applicable, item)
	}
	return applicable
}

func cancelsBy(sub *subscription.Subscription, at time.Time) bool {
	if endsBy(sub.EndDate, at) || endsBy(sub.CancelAt, at) {
		return true
	}
	return sub.CancelAtPeriodEnd && (sub.CancelAt == nil || !sub.CancelAt.After(at))
}

func endsBy(end *time.Time, at time.Time) bool {
	return end != nil && !end.After(at)
}

// StartMarketplaceFlushOnCancellation starts the final usage flush for a cancelled, marketplace-linked
// subscription, ending at CancelAt or else EndDate. Inside a transaction it starts only after commit:
// a plan change cancels the old subscription in its own transaction, and a rollback must not report
// final usage for a subscription that stays active.
func (s *subscriptionService) StartMarketplaceFlushOnCancellation(ctx context.Context, sub *subscription.Subscription) {
	if sub.SubscriptionStatus != types.SubscriptionStatusCancelled {
		return
	}

	endedAt := sub.CancelAt
	if endedAt == nil {
		endedAt = sub.EndDate
	}
	if endedAt == nil {
		return
	}

	// The hook runs after the transaction has finished, so it must not read through it.
	flushCtx := types.WithoutDBTransaction(ctx)
	startFlush := func() {
		mapped, err := s.HasMarketplaceMapping(flushCtx, sub.ID)
		if err != nil {
			s.Logger.Error(flushCtx, "failed to look up marketplace mappings for subscription flush",
				"error", err,
				"subscription_id", sub.ID)
			return
		}
		if !mapped {
			s.Logger.Info(flushCtx, "no published marketplace mapping, skipping marketplace subscription flush",
				"subscription_id", sub.ID)
			return
		}

		s.triggerMarketplaceSubscriptionFinalUsageFlushWorkflow(flushCtx, sub.ID, *endedAt)
	}

	if !types.RegisterPostCommit(ctx, startFlush) {
		startFlush()
	}
}
