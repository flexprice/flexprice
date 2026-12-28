package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/clock"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/activity"
	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/addonassociation"
	"github.com/flexprice/flexprice/internal/domain/creditgrant"
	"github.com/flexprice/flexprice/internal/domain/entitlement"
	"github.com/flexprice/flexprice/internal/domain/entitlementgrant"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/idempotency"
	"github.com/flexprice/flexprice/internal/types"
)

type planChangeRequest struct {
	currentSub *subscription.Subscription
	updatedSub *subscription.Subscription

	fromPlan       *plan.Plan
	toPlan         *plan.Plan
	effectiveAt    time.Time
	behavior       types.ProrationBehavior
	idempotencyKey string

	carriedLineItems []LineItemProrationEntry
	closingLineItems []LineItemProrationEntry
	openingLineItems []LineItemProrationEntry

	creditGrants                *planChangeCreditGrants
	closingEntitlementOverrides []*entitlement.Entitlement

	anchorAtEffect bool

	// outgoingPeriod bills the period a reset cuts short and is set only under a reset; settlementQuote
	// is the net of credits against charges, nil when the change settles no money.
	outgoingPeriod  *dto.CreateInvoiceRequest
	settlementQuote *LineItemProrationSummary

	changes  []*dto.EntityChangeResult
	warnings []string

	changeType types.SubscriptionChangeType
}

// planChangeCreditGrants is the credit-grant migration a plan change performs. Plan-level
// grants are materialised per subscription at creation time.
type planChangeCreditGrants struct {
	// cancel holds the subscription's grants materialised from the outgoing plan.
	cancel []*creditgrant.CreditGrant

	// opening holds the target plan's grants.
	opening []*dto.CreditGrantResponse
}

func (s *subscriptionService) resolvePlanChange(
	ctx context.Context,
	sub *subscription.Subscription,
	req dto.SubscriptionChangeV2Request,
	effectiveAt time.Time,
) (*planChangeRequest, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	planSvc := NewPlanService(s.ServiceParams)
	toPlan, err := planSvc.GetPlan(ctx, req.TargetPlanID)
	if err != nil {
		return nil, err
	}
	fromPlan, err := planSvc.GetPlan(ctx, sub.PlanID)
	if err != nil {
		return nil, err
	}

	if err := s.checkPlanChangePreconditions(sub, req); err != nil {
		return nil, err
	}

	// Read before the prices so synced_price_sequence never claims a change the new line items missed.
	targetSeq, err := s.PlanPriceSyncRepo.CurrentPlanSequence(ctx, toPlan.Plan.ID)
	if err != nil {
		return nil, err
	}

	targetPrices, err := s.ValidateAndFilterPricesForSubscription(
		ctx, toPlan.Plan.ID, types.PRICE_ENTITY_TYPE_PLAN, sub, nil, req.IncludePriceIDs,
	)
	if err != nil {
		return nil, err
	}
	if req.IncludePriceIDs != nil {
		if err := rejectPricesEndingBy(effectiveAt, targetPrices); err != nil {
			return nil, err
		}
	}

	r := &planChangeRequest{
		currentSub:     sub,
		fromPlan:       fromPlan.Plan,
		toPlan:         toPlan.Plan,
		effectiveAt:    effectiveAt,
		behavior:       req.ProrationBehavior,
		idempotencyKey: lo.FromPtr(req.IdempotencyKey),
		anchorAtEffect: req.AnchorAtEffect() && !req.IsDeferred(),
	}

	updatedSub, err := projectSubscriptionAfterChange(r)
	if err != nil {
		return nil, err
	}
	updatedSub.SyncedPriceSequence = targetSeq
	r.updatedSub = updatedSub

	carriedLineItems, openingLineItems, closingLineItems, err := s.resolveLineItems(ctx, sub, targetPrices, toPlan, effectiveAt)
	if err != nil {
		return nil, err
	}

	closingAddonLineItems, addonsChanges, addonsWarnings, err := s.resolveAddonChanges(ctx, sub, req)
	if err != nil {
		return nil, err
	}

	r.carriedLineItems = carriedLineItems
	r.openingLineItems = openingLineItems
	r.closingLineItems = append(closingLineItems, closingAddonLineItems...)
	r.changes = addonsChanges
	r.warnings = addonsWarnings
	r.changeType = planChangeType(r)

	// The settlement is resolved here, before any write, so preview and execute quote the
	// same documents and settling them is order-independent.
	if r.anchorAtEffect {
		if r.outgoingPeriod, err = s.outgoingPeriodInvoiceRequest(ctx, r); err != nil {
			return nil, err
		}
		if r.settlementQuote, err = s.resetQuote(ctx, r); err != nil {
			return nil, err
		}
	} else if r.behavior == types.ProrationBehaviorCreateProrations {
		if r.settlementQuote, err = s.computePlanChange(ctx, r); err != nil {
			return nil, err
		}
	}

	if err := s.resolveCreditGrantMigration(ctx, r); err != nil {
		return nil, err
	}

	if err := s.resolveClosingEntitlements(ctx, r); err != nil {
		return nil, err
	}

	if err := s.validatePlanChangeSubscriptionEntitlementGrant(ctx, r, toPlan); err != nil {
		return nil, err
	}

	return r, nil
}

// rejectPricesEndingBy refuses listed prices that will have ended when the change takes effect. The price
// lookup only drops prices that have ended by now, and a deferred change takes effect later.
func rejectPricesEndingBy(effectiveAt time.Time, prices []*dto.PriceResponse) error {
	var ending []string
	for _, p := range prices {
		if p.Price.EndDate != nil && !p.Price.EndDate.After(effectiveAt) {
			ending = append(ending, p.Price.ID)
		}
	}
	if len(ending) == 0 {
		return nil
	}

	return ierr.NewErrorf("include_price_ids contains prices that end before the plan change takes effect: %v", ending).
		WithHint("Remove the prices that end before the plan change takes effect, or make the change sooner.").
		WithReportableDetails(map[string]any{
			"price_ids":    ending,
			"effective_at": effectiveAt,
		}).
		Mark(ierr.ErrValidation)
}

// validatePlanChangeSubscriptionEntitlementGrant refuses a plan change that would break the subscription entitlement grant: a
// target plan line or feature entitlement grant it cannot cover, or a period reset that would cut its window.
func (s *subscriptionService) validatePlanChangeSubscriptionEntitlementGrant(ctx context.Context, r *planChangeRequest, toPlan *dto.PlanResponse) error {
	grants := &entitlementGrantService{ServiceParams: s.ServiceParams}
	granted, err := grants.hasSubscriptionScopedEntitlement(ctx, r.currentSub.ID)
	if err != nil {
		return err
	}
	if !granted {
		return nil
	}
	if r.anchorAtEffect {
		return ierr.NewError("the billing period cannot be reset on a subscription with a subscription entitlement grant").
			WithHint("Use billing_period_behaviour='unchanged'. A reset would cut the grant's current window short.").
			WithReportableDetails(map[string]any{"subscription_id": r.currentSub.ID}).
			Mark(ierr.ErrValidation)
	}

	var change subscriptionEntitlementGrantChange
	for _, e := range r.closingLineItems {
		ended := *e.LineItem
		ended.EndDate = r.effectiveAt
		change.items = append(change.items, &ended)
	}
	for _, e := range r.openingLineItems {
		change.items = append(change.items, e.LineItem)
		change.prices = append(change.prices, e.NewPrice)
	}
	for _, e := range toPlan.Entitlements {
		if e != nil {
			change.entitlements = append(change.entitlements, e.Entitlement)
		}
	}
	return grants.validateChange(ctx, r.currentSub, change)
}

// resolveCreditGrantMigration works out which grants leave with the old plan and which
// arrive with the new one. Preview and execute both call it; only execute applies it.
func (s *subscriptionService) resolveCreditGrantMigration(ctx context.Context, r *planChangeRequest) error {
	filter := types.NewNoLimitCreditGrantFilter()
	filter.SubscriptionIDs = []string{r.currentSub.ID}
	filter.PlanIDs = []string{r.fromPlan.ID}
	filter.WithStatus(types.StatusPublished)

	outgoing, err := s.CreditGrantRepo.List(ctx, filter)
	if err != nil {
		return err
	}

	targetGrants, err := NewCreditGrantService(s.ServiceParams).GetCreditGrantsByPlan(ctx, r.toPlan.ID)
	if err != nil {
		return err
	}

	grants := &planChangeCreditGrants{}
	for _, cg := range outgoing {
		// Already closed at or before the change instant: nothing future to cancel.
		if cg.EndDate != nil && !cg.EndDate.After(r.effectiveAt) {
			continue
		}
		grants.cancel = append(grants.cancel, cg)
	}

	for _, cg := range targetGrants.Items {
		if cg == nil || cg.CreditGrant == nil {
			continue
		}
		grants.opening = append(grants.opening, cg)
	}
	r.creditGrants = grants

	for _, cg := range grants.cancel {
		r.changes = append(r.changes, &dto.EntityChangeResult{
			EntityType:  types.SubscriptionChangeEntityTypeCreditGrant,
			ReferenceID: r.fromPlan.ID,
			EntityID:    cg.ID,
			Behaviour:   types.EntityChangeBehaviourDrop,
		})
	}

	for _, cg := range grants.opening {
		r.changes = append(r.changes, &dto.EntityChangeResult{
			EntityType:  types.SubscriptionChangeEntityTypeCreditGrant,
			ReferenceID: r.toPlan.ID,
			EntityID:    cg.ID,
			Behaviour:   types.EntityChangeBehaviourAdd,
		})
	}

	return nil
}

// resolveClosingEntitlements finds what the outgoing plan leaves behind on the subscription:
// subscription-scoped entitlements whose parent is one of its entitlements, and the grant
// windows opened from either. After the swap they suppress nothing and stack with the new
// plan's entitlement on the same feature, so they must be closed.
func (s *subscriptionService) resolveClosingEntitlements(ctx context.Context, r *planChangeRequest) error {
	entitlementSvc := NewEntitlementService(s.ServiceParams)

	fromPlanEnts, err := entitlementSvc.ListEntitlements(ctx, types.NewNoLimitEntitlementFilter().
		WithEntityIDs([]string{r.fromPlan.ID}).
		WithEntityType(types.ENTITLEMENT_ENTITY_TYPE_PLAN).
		WithStatus(types.StatusPublished))
	if err != nil {
		return err
	}
	if len(fromPlanEnts.Items) == 0 {
		return nil
	}

	fromPlanEntIDs := make(map[string]bool, len(fromPlanEnts.Items))
	for _, ent := range fromPlanEnts.Items {
		if ent != nil {
			fromPlanEntIDs[ent.ID] = true
		}
	}

	subEnts, err := entitlementSvc.ListEntitlements(ctx, types.NewNoLimitEntitlementFilter().
		WithEntityIDs([]string{r.currentSub.ID}).
		WithEntityType(types.ENTITLEMENT_ENTITY_TYPE_SUBSCRIPTION).
		WithStatus(types.StatusPublished))
	if err != nil {
		return err
	}

	for _, ent := range subEnts.Items {
		if ent == nil || ent.Entitlement == nil {
			continue
		}
		if !fromPlanEntIDs[lo.FromPtr(ent.ParentEntitlementID)] {
			continue
		}
		// Already closed at or before the change instant: nothing left to suppress.
		if ent.EndDate != nil && !ent.EndDate.After(r.effectiveAt) {
			continue
		}

		r.closingEntitlementOverrides = append(r.closingEntitlementOverrides, ent.Entitlement)
		r.changes = append(r.changes, &dto.EntityChangeResult{
			EntityType:  types.SubscriptionChangeEntityTypeEntitlement,
			ReferenceID: ent.FeatureID,
			EntityID:    ent.ID,
			Behaviour:   types.EntityChangeBehaviourDrop,
		})
	}

	return nil
}

// migrateCreditGrants cancels the outgoing plan's grants and materialises the target
// plan's, both dated at the change instant.
//
// TODO: a change landing mid-period under the default billing_period_behaviour
// ("unchanged") grants the target plan's first period in full even though only part of
// that period remains. creditGrantProration (subscription_grants.go) already solves this
// exact shape for addons and is the intended reuse.
func (s *subscriptionService) migrateCreditGrants(ctx context.Context, r *planChangeRequest) error {
	if r.creditGrants == nil {
		return nil
	}

	if len(r.creditGrants.cancel) > 0 {
		if err := NewCreditGrantService(s.ServiceParams).CancelFutureSubscriptionGrants(ctx, dto.CancelFutureSubscriptionGrantsRequest{
			SubscriptionID: r.currentSub.ID,
			PlanID:         lo.ToPtr(r.fromPlan.ID),
			EffectiveDate:  lo.ToPtr(r.effectiveAt),
		}); err != nil {
			return err
		}
	}

	create := make([]dto.CreateCreditGrantRequest, 0, len(r.creditGrants.opening))
	for _, cg := range r.creditGrants.opening {
		create = append(create, dto.NewSubscriptionScopedCreditGrantRequest(cg, r.currentSub.ID, r.toPlan.ID))
	}

	if err := NewCreditGrantService(s.ServiceParams).CreateSubscriptionCreditGrants(ctx, dto.CreateSubscriptionCreditGrantsRequest{
		Subscription: r.updatedSub,
		Grants:       create,
		StartDate:    r.effectiveAt,
	}); err != nil {
		return err
	}

	s.Logger.Info(ctx, "migrated credit grants for plan change",
		"subscription_id", r.currentSub.ID,
		"from_plan_id", r.fromPlan.ID,
		"to_plan_id", r.toPlan.ID,
		"cancelled_grants", len(r.creditGrants.cancel),
		"created_grants", len(r.creditGrants.opening),
		"effective_at", r.effectiveAt)

	return nil
}

// closeEntitlementOverrides end-dates the overrides resolved above at the change instant.
func (s *subscriptionService) closeEntitlementOverrides(ctx context.Context, r *planChangeRequest) error {
	for _, ent := range r.closingEntitlementOverrides {
		closed := entitlement.NewEntitlementBuilder(ent).
			WithEndDate(r.effectiveAt).
			WithUpdatedBy(types.GetUserID(ctx)).
			Build()

		if _, err := s.EntitlementRepo.Update(ctx, closed); err != nil {
			return err
		}

		s.Logger.Info(ctx, "closed subscription entitlement override on plan change",
			"subscription_id", r.currentSub.ID,
			"entitlement_id", closed.ID,
			"feature_id", closed.FeatureID,
			"from_plan_id", r.fromPlan.ID,
			"effective_at", r.effectiveAt)
	}

	return nil
}

// applyPlanChangeEntitlementGrants uses the addon change flow to close outgoing
// allowances and open incoming ones with carry-forward and optional proration.
func (s *subscriptionService) applyPlanChangeEntitlementGrants(ctx context.Context, r *planChangeRequest) error {
	grantSvc := newSubscriptionGrantService(s.ServiceParams)
	outgoing, err := NewEntitlementService(s.ServiceParams).GetPlanEntitlements(ctx, r.fromPlan.ID)
	if err != nil {
		return err
	}
	removed := append(dto.ToEntitlements(outgoing), r.closingEntitlementOverrides...)
	ecsByFeature, err := grantSvc.GetSubscriptionGrantECsByFeature(ctx, r.updatedSub)
	if err != nil {
		return err
	}
	incoming := make([]*entitlement.Entitlement, 0)
	surviving := make(map[string][]*entitlement.Entitlement)
	for featureID, ecs := range ecsByFeature {
		for _, ec := range ecs {
			if ec.EntityType == types.ENTITLEMENT_ENTITY_TYPE_PLAN && ec.EntityID == r.toPlan.ID {
				incoming = append(incoming, ec)
			} else {
				surviving[featureID] = append(surviving[featureID], ec)
			}
		}
	}
	grants, err := grantSvc.resolveGrantProration(ctx, r.updatedSub, incoming, surviving,
		r.effectiveAt, r.behavior, grantProrationSourcePlanChange)
	if err != nil {
		return err
	}
	for i, g := range grants {
		grants[i] = entitlementgrant.NewEntitlementGrantBuilder(g).
			WithWindow(types.LatestOf(r.effectiveAt, g.ValidFrom), g.ValidTo).
			Build()
	}
	return grantSvc.applyEntitlementGrantChange(ctx, &GrantChangeConfig{
		sub: r.updatedSub, incomingECs: incoming, survivingECsByFeature: surviving,
		entitlementGrantsToAdd: grants, entitlementsToRemove: removed,
		entitlementChangeAt: r.effectiveAt, entitlementChangeOrigin: grantProrationSourcePlanChange,
	})
}

func (s *subscriptionService) checkPlanChangePreconditions(
	sub *subscription.Subscription,
	req dto.SubscriptionChangeV2Request,
) error {
	fail := func(msg, hint string, details map[string]any) error {
		return ierr.NewError(msg).WithHint(hint).WithReportableDetails(details).Mark(ierr.ErrValidation)
	}

	if sub.PlanID == req.TargetPlanID {
		return fail("subscription is already on the target plan",
			"The subscription is already on this plan",
			map[string]any{"subscription_id": sub.ID, "plan_id": sub.PlanID})
	}

	if err := checkSubscriptionCanChangePlan(sub); err != nil {
		return err
	}

	if req.AnchorAtEffect() && sub.BillingCycle == types.BillingCycleCalendar {
		return fail("the billing period cannot be reset on a calendar-aligned subscription",
			"Calendar billing keeps every period on a calendar boundary. Use billing_period_behaviour='unchanged', or move the subscription to anniversary billing.",
			map[string]any{"subscription_id": sub.ID, "billing_cycle": sub.BillingCycle})
	}

	return nil
}

func checkSubscriptionCanChangePlan(sub *subscription.Subscription) error {
	fail := func(msg, hint string, details map[string]any) error {
		return ierr.NewError(msg).WithHint(hint).WithReportableDetails(details).Mark(ierr.ErrValidation)
	}

	if sub.SubscriptionStatus != types.SubscriptionStatusActive &&
		sub.SubscriptionStatus != types.SubscriptionStatusTrialing {
		return fail("subscription is not active",
			"Only active or trialing subscriptions can change plan",
			map[string]any{"subscription_id": sub.ID, "subscription_status": sub.SubscriptionStatus})
	}

	if sub.PauseStatus == types.PauseStatusActive || sub.PauseStatus == types.PauseStatusScheduled {
		return fail("subscription is paused",
			"Resume the subscription before changing its plan",
			map[string]any{"subscription_id": sub.ID, "pause_status": sub.PauseStatus})
	}

	if sub.SubscriptionType != types.SubscriptionTypeStandalone {
		return fail("subscription is part of a hierarchy",
			"Hierarchy subscriptions are not supported by this endpoint. Use the v1 change endpoint.",
			map[string]any{"subscription_id": sub.ID, "subscription_type": sub.SubscriptionType})
	}

	if sub.CancelAtPeriodEnd || sub.CancelAt != nil {
		return fail("subscription has a pending cancellation",
			"Clear the pending cancellation before changing plan",
			map[string]any{"subscription_id": sub.ID})
	}

	for _, item := range sub.LineItems {
		if item.SubscriptionPhaseID != nil {
			return fail("subscription has phases",
				"Phased subscriptions are not supported by this endpoint. Use the v1 change endpoint.",
				map[string]any{"subscription_id": sub.ID})
		}
	}

	return nil
}

func (s *subscriptionService) resolveLineItems(
	ctx context.Context,
	sub *subscription.Subscription,
	targetPrices []*dto.PriceResponse,
	toPlan *dto.PlanResponse,
	effectiveAt time.Time,
) ([]LineItemProrationEntry, []LineItemProrationEntry, []LineItemProrationEntry, error) {
	priceSvc := NewPriceService(s.ServiceParams)
	var carried, opening, closing []LineItemProrationEntry

	current := make([]LineItemProrationEntry, 0, len(sub.LineItems))
	for _, item := range sub.LineItems {
		if item.EntityType != types.SubscriptionLineItemEntityTypePlan || !item.EndDate.IsZero() {
			continue
		}
		p, err := priceSvc.GetPrice(ctx, item.PriceID)
		if err != nil {
			return nil, nil, nil, err
		}
		current = append(current, LineItemProrationEntry{
			LineItem:        item,
			CurrentPrice:    p.Price,
			CurrentQuantity: item.Quantity,
		})
	}

	matchedTarget := make([]bool, len(targetPrices))
	matchedCurrent := make([]bool, len(current))

	for i, live := range current {
		for j, target := range targetPrices {
			if matchedTarget[j] || !live.CurrentPrice.BillsIdenticallyTo(target.Price) {
				continue
			}

			matchedTarget[j], matchedCurrent[i] = true, true
			carried = append(carried, LineItemProrationEntry{
				LineItem:        live.LineItem,
				CurrentPrice:    target.Price,
				CurrentQuantity: live.LineItem.Quantity,
				NewPrice:        target.Price,
				NewQuantity:     live.LineItem.Quantity,
			})
			break
		}
	}

	for i, live := range current {
		// If the current line item is not matched to a target price, it is being removed otherwise it is being carried.
		if !matchedCurrent[i] {
			live.Action = types.ProrationActionRemoveItem
			closing = append(closing, live)
		}
	}

	subResp := &dto.SubscriptionResponse{Subscription: sub}
	for j, target := range targetPrices {
		if matchedTarget[j] {
			continue
		}
		item, err := buildPlanChangeLineItem(ctx, subResp, target, toPlan, effectiveAt)
		if err != nil {
			return nil, nil, nil, err
		}

		opening = append(opening, LineItemProrationEntry{
			LineItem:    item,
			Action:      types.ProrationActionAddItem,
			NewPrice:    target.Price,
			NewQuantity: item.Quantity,
		})
	}

	return carried, opening, closing, nil
}

func buildPlanChangeLineItem(
	ctx context.Context,
	subResp *dto.SubscriptionResponse,
	target *dto.PriceResponse,
	toPlan *dto.PlanResponse,
	effectiveAt time.Time,
) (*subscription.SubscriptionLineItem, error) {
	lineItemReq := &dto.CreateSubscriptionLineItemRequest{
		PriceID:   target.Price.ID,
		StartDate: &effectiveAt,
	}
	if err := lineItemReq.Validate(target.Price, subResp.Subscription); err != nil {
		return nil, err
	}

	item := lineItemReq.ToSubscriptionLineItem(ctx, dto.LineItemParams{
		Subscription: subResp,
		Price:        target,
		Plan:         toPlan,
		EntityType:   types.SubscriptionLineItemEntityTypePlan,
	})

	item.BillingPeriodCount = target.Price.BillingPeriodCount
	return item, nil
}

// Compares annualized recurring amounts, so neither proration nor a mix of cadences changes the type.
// One-time prices annualize to zero.
func planChangeType(r *planChangeRequest) types.SubscriptionChangeType {
	oldTotal, newTotal := decimal.Zero, decimal.Zero
	for _, item := range r.closingLineItems {
		if item.LineItem.EntityType == types.SubscriptionLineItemEntityTypeAddon {
			continue
		}
		amount := item.CurrentPrice.Amount.Mul(item.LineItem.Quantity)
		oldTotal = oldTotal.Add(types.Annualize(amount, item.CurrentPrice.BillingPeriod, item.CurrentPrice.BillingPeriodCount))
	}

	for _, item := range r.openingLineItems {
		amount := item.NewPrice.Amount.Mul(item.LineItem.Quantity)
		newTotal = newTotal.Add(types.Annualize(amount, item.NewPrice.BillingPeriod, item.NewPrice.BillingPeriodCount))
	}

	// Annualizing a multi-year price divides, so equal totals can differ in the last digits.
	oldTotal, newTotal = oldTotal.Round(12), newTotal.Round(12)

	switch {
	case newTotal.GreaterThan(oldTotal):
		return types.SubscriptionChangeTypeUpgrade
	case newTotal.LessThan(oldTotal):
		return types.SubscriptionChangeTypeDowngrade
	default:
		return types.SubscriptionChangeTypeLateral
	}
}

func (s *subscriptionService) resolveAddonChanges(
	ctx context.Context,
	sub *subscription.Subscription,
	req dto.SubscriptionChangeV2Request,
) ([]LineItemProrationEntry, []*dto.EntityChangeResult, []string, error) {
	var changes []*dto.EntityChangeResult
	var closing []LineItemProrationEntry
	var warnings []string

	var policy *dto.EntityChangePolicy
	if req.EntityPolicies != nil {
		policy = req.EntityPolicies.Addons
	}

	associations, err := s.activeAddonAssociations(ctx, sub.ID)
	if err != nil {
		return nil, nil, nil, err
	}

	seen := make(map[string]bool, len(associations))
	for _, association := range associations {
		seen[association.ID] = true

		behaviour := policy.BehaviourFor(association.ID)
		changes = append(changes, &dto.EntityChangeResult{
			EntityType:  types.SubscriptionChangeEntityTypeAddonAssociation,
			ReferenceID: association.AddonID,
			EntityID:    association.ID,
			Behaviour:   behaviour,
		})

		if behaviour != types.EntityChangeBehaviourDrop {
			continue
		}

		droppedItems, err := s.addonLineItemsToClose(ctx, sub.ID, association)
		if err != nil {
			return nil, nil, nil, err
		}
		closing = append(closing, droppedItems...)
	}

	// Stale override keys (e.g. preview→execute race) warn instead of failing.
	if policy != nil {
		for entityID := range policy.Overrides {
			if !seen[entityID] {
				warnings = append(warnings,
					"ignored addon behaviour for unknown or inactive association "+entityID)
			}
		}
	}

	return closing, changes, warnings, nil
}

func (s *subscriptionService) activeAddonAssociations(
	ctx context.Context,
	subscriptionID string,
) ([]*addonassociation.AddonAssociation, error) {
	resp, err := NewAddonService(s.ServiceParams).GetActiveAddonAssociation(ctx, dto.GetActiveAddonAssociationRequest{
		EntityID:   subscriptionID,
		EntityType: types.AddonAssociationEntityTypeSubscription,
	})
	if err != nil {
		return nil, err
	}

	associations := make([]*addonassociation.AddonAssociation, 0, len(resp.Items))
	for _, item := range resp.Items {
		if item.AddonAssociation != nil {
			associations = append(associations, item.AddonAssociation)
		}
	}
	return associations, nil
}

func (s *subscriptionService) addonLineItemsToClose(
	ctx context.Context,
	subscriptionID string,
	association *addonassociation.AddonAssociation,
) ([]LineItemProrationEntry, error) {
	filter := types.NewSubscriptionLineItemFilter()
	filter.SubscriptionIDs = []string{subscriptionID}
	filter.AddonAssociationIDs = []string{association.ID}

	items, err := s.SubscriptionLineItemRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}

	priceSvc := NewPriceService(s.ServiceParams)
	closing := make([]LineItemProrationEntry, 0, len(items))
	for _, item := range items {
		if !item.EndDate.IsZero() {
			continue
		}
		p, err := priceSvc.GetPrice(ctx, item.PriceID)
		if err != nil {
			return nil, err
		}
		closing = append(closing, LineItemProrationEntry{
			LineItem:        item,
			Action:          types.ProrationActionRemoveItem,
			CurrentPrice:    p.Price,
			CurrentQuantity: item.Quantity,
		})
	}
	return closing, nil
}

func (s *subscriptionService) applyDroppedAddons(ctx context.Context, r *planChangeRequest) error {
	ids := make([]string, 0, len(r.changes))
	for _, change := range r.changes {
		if change.EntityType == types.SubscriptionChangeEntityTypeAddonAssociation &&
			change.Behaviour == types.EntityChangeBehaviourDrop {
			ids = append(ids, change.EntityID)
		}
	}
	if len(ids) == 0 {
		return nil
	}

	dropped, err := s.AddonAssociationRepo.GetByIDs(ctx, ids)
	if err != nil {
		return err
	}

	for _, existing := range dropped {
		association := addonassociation.NewAddonAssociationBuilder(existing).
			WithCancellation(r.effectiveAt, "plan change").
			Build()
		if err := s.AddonAssociationRepo.Update(ctx, association); err != nil {
			return err
		}

		// KNOWN LIMITATION: grants are tagged by addon_id only, so concurrent
		// attachments of the same addon cannot be cancelled independently.
		if err := NewCreditGrantService(s.ServiceParams).CancelFutureSubscriptionGrants(ctx, dto.CancelFutureSubscriptionGrantsRequest{
			SubscriptionID: r.currentSub.ID,
			AddonIDs:       []string{association.AddonID},
			EffectiveDate:  lo.ToPtr(r.effectiveAt),
		}); err != nil {
			return err
		}
	}

	return nil
}

func (s *subscriptionService) computePlanChange(
	ctx context.Context,
	r *planChangeRequest,
) (*LineItemProrationSummary, error) {
	entries := make([]LineItemProrationEntry, 0, len(r.closingLineItems)+len(r.openingLineItems))
	entries = append(entries, r.closingLineItems...)
	entries = append(entries, r.openingLineItems...)

	if len(entries) == 0 {
		return emptyProrationSummary(r.currentSub), nil
	}

	return NewLineItemProrationService(s.ServiceParams).Compute(ctx, LineItemProrationRequest{
		Subscription:  r.currentSub,
		Entries:       entries,
		EffectiveDate: r.effectiveAt,
		Behavior:      r.behavior,
		Reason:        "plan change",
	})
}

func (s *subscriptionService) PreviewPlanChange(
	ctx context.Context,
	subscriptionID string,
	req dto.SubscriptionChangeV2Request,
) (*dto.SubscriptionChangeV2Response, error) {
	sub, err := s.loadSubscriptionForChange(ctx, subscriptionID, false)
	if err != nil {
		return nil, err
	}

	if err := ensureNoPendingCheckoutSession(ctx, s.ServiceParams, subscriptionID); err != nil {
		return nil, err
	}

	superseded, err := s.planChangeScheduleToSupersede(ctx, subscriptionID, req, "")
	if err != nil {
		return nil, err
	}

	r, err := s.resolvePlanChange(ctx, sub, req, resolveEffectiveAt(sub, req))
	if err != nil {
		return nil, err
	}

	preview, err := s.settlePlanChange(ctx, r, true)
	if err != nil {
		return nil, err
	}

	// A deferred request only records a schedule, so the subscription it leaves behind
	// is the untouched one and nothing settles until the boundary.
	responseSub := r.updatedSub
	if req.IsDeferred() {
		responseSub = sub
	}

	resp := buildPlanChangeResponse(r, responseSub, req)
	resp.ChangedResources.LineItems = planChangeChangedLineItems(r)
	resp.ChangedResources.Invoices = preview
	if superseded != nil {
		resp.SupersededSchedules = []string{superseded.ID}
	}

	if req.IsDeferred() {
		resp.IsScheduled = true
		resp.ScheduledAt = lo.ToPtr(r.effectiveAt)
	}

	return resp, nil
}

func (s *subscriptionService) ExecutePlanChange(
	ctx context.Context,
	subscriptionID string,
	req dto.SubscriptionChangeV2Request,
	effectiveAt time.Time,
) (*dto.SubscriptionChangeV2Response, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	if req.IsDeferred() {
		return s.schedulePlanChangeForPeriodEnd(ctx, subscriptionID, req)
	}

	return s.executePlanChangeAt(ctx, subscriptionID, req, planChangeExecution{effectiveAt: effectiveAt})
}

func (s *subscriptionService) executeUnchargedPlanChange(
	ctx context.Context,
	subscriptionID string,
	req dto.SubscriptionChangeV2Request,
) (*dto.SubscriptionChangeV2Response, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	if req.IsDeferred() {
		return s.schedulePlanChangeForPeriodEnd(ctx, subscriptionID, req)
	}

	return s.executePlanChangeAt(ctx, subscriptionID, req, planChangeExecution{
		effectiveAt:  clock.Now(),
		refuseCharge: true,
	})
}

type planChangeExecution struct {
	effectiveAt         time.Time
	executingScheduleID string
	refuseCharge        bool
}

func (s *subscriptionService) executePlanChangeAt(
	ctx context.Context,
	subscriptionID string,
	req dto.SubscriptionChangeV2Request,
	execution planChangeExecution,
) (*dto.SubscriptionChangeV2Response, error) {
	var resp *dto.SubscriptionChangeV2Response

	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		txCtx = activity.WithAction(txCtx, subscriptionID, activity.SubscriptionPlanChanged)
		sub, err := s.loadSubscriptionForChange(txCtx, subscriptionID, true)
		if err != nil {
			return err
		}

		if execution.executingScheduleID == "" {
			if err := ensureNoPendingCheckoutSession(txCtx, s.ServiceParams, subscriptionID); err != nil {
				return err
			}
		}

		superseded, err := s.resolvePendingPlanChangeSchedule(txCtx, subscriptionID, req, execution.executingScheduleID)
		if err != nil {
			return err
		}

		r, err := s.resolvePlanChange(txCtx, sub, req, execution.effectiveAt)
		if err != nil {
			return err
		}
		if execution.refuseCharge && planChangeNeedsPayment(r) {
			return errPlanChangeNowNeedsPayment(r)
		}

		if err := s.applyResolvedPlanChange(txCtx, r); err != nil {
			return err
		}

		changedInvoices, err := s.settlePlanChange(txCtx, r, false)
		if err != nil {
			return err
		}

		resp = buildPlanChangeResponse(r, r.updatedSub, req)
		resp.ChangedResources.LineItems = planChangeChangedLineItems(r)
		resp.ChangedResources.Invoices = changedInvoices
		resp.SupersededSchedules = superseded
		return nil
	})
	if err != nil {
		return nil, err
	}

	s.Logger.Info(ctx, "subscription plan changed",
		"subscription_id", subscriptionID,
		"from_plan_id", resp.FromPlan.ID,
		"to_plan_id", resp.ToPlan.ID,
		"change_type", resp.ChangeType)

	s.attemptPlanChangePayment(ctx, resp)

	s.publishSystemEvent(ctx, types.WebhookEventSubscriptionPlanChanged, subscriptionID)

	return resp, nil
}

type planChangeCheckoutResult struct {
	change          *dto.SubscriptionChangeV2Response
	checkoutSession *dto.CheckoutSessionResponse
}

func (s *subscriptionService) executePlanChangePayFirst(
	ctx context.Context,
	subscriptionID string,
	req dto.SubscriptionChangeV2Request,
	checkout *dto.CheckoutParams,
) (*planChangeCheckoutResult, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	var (
		r     *planChangeRequest
		draft *dto.InvoiceResponse
	)
	effectiveAt := clock.Now()
	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		sub, err := s.loadSubscriptionForChange(txCtx, subscriptionID, true)
		if err != nil {
			return err
		}

		if err := ensureNoPendingCheckoutSession(txCtx, s.ServiceParams, subscriptionID); err != nil {
			return err
		}

		r, err = s.resolvePlanChange(txCtx, sub, req, effectiveAt)
		if err != nil {
			return err
		}
		if !planChangeNeedsPayment(r) {
			return nil
		}

		if err := validatePlanChangeCheckout(r, req, checkout); err != nil {
			return err
		}

		if _, err := s.planChangeScheduleToSupersede(txCtx, subscriptionID, req, ""); err != nil {
			return err
		}

		settleReq := planChangeSettleRequest(r, SettleModeDraft)
		settleReq.IdempotencyKey = planChangeIdempotencyKey(r, "checkout:"+effectiveAt.Format(time.RFC3339Nano))
		settled, err := NewLineItemProrationService(s.ServiceParams).Settle(txCtx, settleReq)
		if err != nil {
			return err
		}
		draft = settled.GetDraft()
		return nil
	})
	if err != nil {
		return nil, err
	}

	if draft == nil {
		return nil, nil
	}

	session, err := NewCheckoutSessionService(s.ServiceParams).StartPayFirstCheckoutSession(ctx, &dto.PayFirstCheckoutRequest{
		CustomerID:    r.currentSub.CustomerID,
		Action:        types.CheckoutActionChangePlan,
		Configuration: types.CheckoutConfiguration{ChangePlanParams: planChangeCheckoutParams(r, req)},
		DraftInvoice:  &draft.Invoice,
		Checkout:      checkout,
	})
	if err != nil {
		return nil, err
	}

	change := buildPlanChangeResponse(r, r.currentSub, req)
	change.ChangedResources.LineItems = planChangeChangedLineItems(r)
	change.ChangedResources.Invoices = []dto.ChangedInvoice{{
		ID:      draft.ID,
		Action:  dto.ChangedInvoiceActionCreated,
		Status:  dto.ChangedInvoiceStatusFromPaymentStatus(draft.PaymentStatus),
		Invoice: draft,
	}}
	return &planChangeCheckoutResult{change: change, checkoutSession: session}, nil
}

func planChangeNeedsPayment(r *planChangeRequest) bool {
	return r.settlementQuote != nil && r.settlementQuote.NetAmount().IsPositive()
}

func errPlanChangeNowNeedsPayment(r *planChangeRequest) error {
	return ierr.NewError("this plan change now needs a payment").
		WithHint("Your subscription was updated while the plan was changing. Please try again").
		WithReportableDetails(map[string]any{
			"subscription_id": r.currentSub.ID,
			"target_plan_id":  r.toPlan.ID,
		}).
		Mark(ierr.ErrVersionConflict)
}

func validatePlanChangeCheckout(r *planChangeRequest, req dto.SubscriptionChangeV2Request, checkout *dto.CheckoutParams) error {
	details := map[string]any{"subscription_id": r.currentSub.ID, "target_plan_id": r.toPlan.ID}

	if checkout == nil {
		return ierr.NewError("this plan change needs a payment").
			WithHint("Provide checkout details to pay for the plan change").
			WithReportableDetails(details).
			Mark(ierr.ErrValidation)
	}
	if err := checkout.Validate(); err != nil {
		return err
	}

	if req.AnchorAtEffect() {
		return ierr.NewError("plan-change checkout does not support a billing period reset").
			WithHint("Use billing_period_behaviour 'unchanged', or apply the change without checkout").
			WithReportableDetails(details).
			Mark(ierr.ErrValidation)
	}

	if req.IncludePriceIDs != nil {
		return ierr.NewError("plan-change checkout does not support include_price_ids").
			WithHint("Remove include_price_ids, or apply the change without checkout").
			WithReportableDetails(details).
			Mark(ierr.ErrValidation)
	}

	if r.currentSub.GetInvoicingCustomerID() != r.currentSub.CustomerID {
		return ierr.NewError("plan-change checkout does not support a different invoice payer").
			WithHint("Apply the plan change without checkout, or invoice the subscription owner directly").
			WithReportableDetails(details).
			Mark(ierr.ErrValidation)
	}

	for _, entry := range r.closingLineItems {
		if entry.CurrentPrice.IsFixedArrear() {
			return errPlanChangeCheckoutArrear(entry.CurrentPrice, details)
		}
	}
	for _, entry := range r.openingLineItems {
		if entry.NewPrice.IsFixedArrear() {
			return errPlanChangeCheckoutArrear(entry.NewPrice, details)
		}
	}
	return nil
}

func errPlanChangeCheckoutArrear(p *price.Price, details map[string]any) error {
	details["price_id"] = p.ID
	return ierr.NewError("plan-change checkout supports only fixed charges billed in advance").
		WithHint("A fixed charge billed at period end cannot be collected through checkout").
		WithReportableDetails(details).
		Mark(ierr.ErrValidation)
}

func planChangeCheckoutParams(r *planChangeRequest, req dto.SubscriptionChangeV2Request) *types.ChangePlanParams {
	params := &types.ChangePlanParams{
		SubscriptionID:    r.currentSub.ID,
		FromPlanID:        r.fromPlan.ID,
		TargetPlanID:      r.toPlan.ID,
		QuotedPriceIDs:    planChangeOpeningPriceIDs(r),
		ProrationBehavior: req.ProrationBehavior,
		AddonBehaviour:    types.EntityChangeBehaviourCarry,
		OnPendingSchedule: types.OnPendingSchedulePolicyReject,
		EffectiveAt:       r.effectiveAt,
		IdempotencyKey:    req.IdempotencyKey,
	}
	if req.EntityPolicies != nil && req.EntityPolicies.Addons != nil {
		params.AddonOverrides = req.EntityPolicies.Addons.Overrides
		if req.EntityPolicies.Addons.DefaultBehaviour != "" {
			params.AddonBehaviour = req.EntityPolicies.Addons.DefaultBehaviour
		}
	}
	if req.SupersedesPendingSchedule() {
		params.OnPendingSchedule = types.OnPendingSchedulePolicySupersede
	}
	return params
}

func planChangeRequestFromCheckoutParams(params *types.ChangePlanParams) dto.SubscriptionChangeV2Request {
	return dto.SubscriptionChangeV2Request{
		TargetPlanID:      params.TargetPlanID,
		ProrationBehavior: params.ProrationBehavior,
		IdempotencyKey:    params.IdempotencyKey,
		ChangeAt:          lo.ToPtr(types.ScheduleTypeImmediate),
		EntityPolicies: &dto.SubscriptionChangeEntityPolicies{
			Addons: &dto.EntityChangePolicy{DefaultBehaviour: params.AddonBehaviour, Overrides: params.AddonOverrides},
		},
		OnConflictPolicies: &dto.SubscriptionChangeConflictPolicies{
			OnPendingSchedule: params.OnPendingSchedule,
		},
		BillingPeriodBehaviour: types.BillingPeriodBehaviourUnchanged,
	}
}

func (s *subscriptionService) applyChangePlanCheckoutParams(ctx context.Context, params *types.ChangePlanParams, invoiceID string) error {
	return s.DB.WithTx(ctx, func(txCtx context.Context) error {
		txCtx = activity.WithAction(txCtx, params.SubscriptionID, activity.SubscriptionPlanChanged)
		sub, err := s.loadSubscriptionForChange(txCtx, params.SubscriptionID, true)
		if err != nil {
			return err
		}

		invoiceLines, err := s.InvoiceLineItemRepo.ListByInvoiceID(txCtx, invoiceID)
		if err != nil {
			return err
		}

		paidLineItemIDs := paidPlanChangeLineItemIDs(invoiceLines)
		applied, err := s.planChangeAlreadyApplied(txCtx, paidLineItemIDs)
		if err != nil {
			return err
		}
		if applied {
			s.Logger.Info(txCtx, "plan change checkout already applied, nothing to do",
				"subscription_id", params.SubscriptionID,
				"invoice_id", invoiceID)
			return nil
		}

		req := planChangeRequestFromCheckoutParams(params)
		r, err := s.resolvePaidPlanChange(txCtx, sub, req, params)
		if err != nil {
			return err
		}
		if err := validatePaidPlanChange(r, params, invoiceLines); err != nil {
			return err
		}

		if _, err := s.resolvePendingPlanChangeSchedule(txCtx, params.SubscriptionID, req, ""); err != nil {
			return err
		}
		for _, entry := range r.openingLineItems {
			if id, ok := paidLineItemIDs[entry.LineItem.PriceID]; ok {
				entry.LineItem.ID = id
			}
		}
		return s.applyResolvedPlanChange(txCtx, r)
	})
}

func (s *subscriptionService) resolvePaidPlanChange(
	ctx context.Context,
	sub *subscription.Subscription,
	req dto.SubscriptionChangeV2Request,
	params *types.ChangePlanParams,
) (*planChangeRequest, error) {
	if sub.PlanID != params.FromPlanID || sub.CurrentPeriodStart.After(params.EffectiveAt) {
		return nil, errPaidPlanChangeStale(params, "The subscription changed plan or renewed while the checkout was open")
	}

	_, err := s.planChangeScheduleToSupersede(ctx, params.SubscriptionID, req, "")
	if ierr.IsValidation(err) {
		return nil, errPaidPlanChangeStale(params, "Another change was scheduled while the checkout was open")
	}
	if err != nil {
		return nil, err
	}

	r, err := s.resolvePlanChange(ctx, sub, req, params.EffectiveAt)
	if ierr.IsValidation(err) && sub.SubscriptionStatus != types.SubscriptionStatusPaused {
		return nil, errPaidPlanChangeStale(params, "The subscription can no longer change to this plan")
	}
	if err != nil {
		return nil, err
	}
	return r, nil
}

func validatePaidPlanChange(r *planChangeRequest, params *types.ChangePlanParams, invoiceLines []*invoice.InvoiceLineItem) error {
	if !creditedLineItemsStillRunning(invoiceLines, r.closingLineItems) {
		return errPaidPlanChangeStale(params, "A charge credited in the quote ended while the checkout was open")
	}
	if !lo.ElementsMatch(params.QuotedPriceIDs, planChangeOpeningPriceIDs(r)) {
		return errPaidPlanChangeStale(params, "The target plan's prices changed while the checkout was open")
	}
	return nil
}

func planChangeOpeningPriceIDs(r *planChangeRequest) []string {
	priceIDs := make([]string, 0, len(r.openingLineItems))
	for _, entry := range r.openingLineItems {
		priceIDs = append(priceIDs, entry.LineItem.PriceID)
	}
	return priceIDs
}

func creditedLineItemsStillRunning(invoiceLines []*invoice.InvoiceLineItem, closing []LineItemProrationEntry) bool {
	now := clock.Now()
	running := make(map[string]bool, len(closing))
	for _, entry := range closing {
		endDate := entry.LineItem.EndDate
		running[entry.LineItem.ID] = endDate.IsZero() || endDate.After(now)
	}

	for _, line := range invoiceLines {
		if line.Amount.IsNegative() && !running[lo.FromPtr(line.SubscriptionLineItemID)] {
			return false
		}
	}
	return true
}

func paidPlanChangeLineItemIDs(lines []*invoice.InvoiceLineItem) map[string]string {
	lineItemIDs := make(map[string]string, len(lines))
	for _, line := range lines {
		if line.Amount.IsPositive() && line.SubscriptionLineItemID != nil {
			lineItemIDs[lo.FromPtr(line.PriceID)] = *line.SubscriptionLineItemID
		}
	}
	return lineItemIDs
}

func (s *subscriptionService) planChangeAlreadyApplied(ctx context.Context, paidLineItemIDs map[string]string) (bool, error) {
	for _, id := range paidLineItemIDs {
		_, err := s.SubscriptionLineItemRepo.Get(ctx, id)
		if err == nil {
			return true, nil
		}
		if !ierr.IsNotFound(err) {
			return false, err
		}
	}
	return false, nil
}

func errPaidPlanChangeStale(params *types.ChangePlanParams, hint string) error {
	return ierr.NewError("the paid plan change no longer applies to this subscription").
		WithHint(hint).
		WithReportableDetails(map[string]any{
			"subscription_id": params.SubscriptionID,
			"from_plan_id":    params.FromPlanID,
			"target_plan_id":  params.TargetPlanID,
		}).
		Mark(ierr.ErrInvalidOperation)
}

func (s *subscriptionService) applyResolvedPlanChange(ctx context.Context, r *planChangeRequest) error {
	if err := s.applyPlanChangeLineItems(ctx, r); err != nil {
		return err
	}

	if err := s.applyDroppedAddons(ctx, r); err != nil {
		return err
	}

	swappedSub, err := s.applyPlanSwap(ctx, r)
	if err != nil {
		return err
	}

	anchoredSub, err := s.applyAnchorReset(ctx, r, swappedSub)
	if err != nil {
		return err
	}
	r.updatedSub = anchoredSub

	if err := s.migrateCreditGrants(ctx, r); err != nil {
		return err
	}

	if err := s.closeEntitlementOverrides(ctx, r); err != nil {
		return err
	}

	return s.applyPlanChangeEntitlementGrants(ctx, r)
}

func (s *subscriptionService) attemptPlanChangePayment(ctx context.Context, resp *dto.SubscriptionChangeV2Response) {
	invoiceSvc := NewInvoiceService(s.ServiceParams)
	for _, changed := range resp.ChangedResources.Invoices {
		if changed.Invoice == nil || changed.Invoice.ID == "" {
			continue
		}

		if err := invoiceSvc.AttemptPayment(ctx, changed.Invoice.ID); err != nil {
			s.Logger.Info(ctx, "plan change invoice created but payment attempt failed; invoice remains collectable",
				"error", err, "invoice_id", changed.Invoice.ID)
		}
	}
}

// forUpdate takes the row lock as the first read so concurrent changes serialize.
func (s *subscriptionService) loadSubscriptionForChange(
	ctx context.Context,
	subscriptionID string,
	forUpdate bool,
) (*subscription.Subscription, error) {
	var (
		sub *subscription.Subscription
		err error
	)
	if forUpdate {
		sub, err = s.SubRepo.GetForUpdate(ctx, subscriptionID)
	} else {
		sub, err = s.SubRepo.Get(ctx, subscriptionID)
	}
	if err != nil {
		return nil, err
	}
	if err := sub.PricingMode.RequireManual(types.ManualLineChanges); err != nil {
		return nil, err
	}

	lineItems, err := s.SubscriptionLineItemRepo.ListBySubscription(ctx, sub)
	if err != nil {
		return nil, err
	}
	sub.LineItems = lineItems
	return sub, nil
}

func (s *subscriptionService) applyPlanChangeLineItems(ctx context.Context, r *planChangeRequest) error {
	for _, move := range r.carriedLineItems {
		builder := subscription.NewSubscriptionLineItemBuilder(move.LineItem).
			WithPlan(r.toPlan.ID, r.toPlan.Name).
			WithPrice(move.NewPrice)
		// A target price scheduled to end ends the line carried onto it
		if move.NewPrice.EndDate != nil {
			builder = builder.WithEndDate(*move.NewPrice.EndDate)
		}
		updated := builder.Build()

		if err := s.SubscriptionLineItemRepo.Update(ctx, updated); err != nil {
			return err
		}
	}

	for _, move := range r.closingLineItems {
		ended := subscription.NewSubscriptionLineItemBuilder(move.LineItem).
			WithEndDate(r.effectiveAt).
			Build()

		if err := s.SubscriptionLineItemRepo.Update(ctx, ended); err != nil {
			return err
		}
	}

	if len(r.openingLineItems) == 0 {
		return nil
	}

	if r.currentSub.MarkupPercent != nil {
		opening := make([]*subscription.SubscriptionLineItem, 0, len(r.openingLineItems))
		targetPrices := make(map[string]*dto.PriceResponse, len(r.openingLineItems))
		for _, move := range r.openingLineItems {
			opening = append(opening, move.LineItem)
			targetPrices[move.NewPrice.ID] = &dto.PriceResponse{Price: move.NewPrice}
		}

		if err := s.applyMarkup(ctx, r.currentSub, opening, targetPrices); err != nil {
			return err
		}
	}

	toCreate := make([]*subscription.SubscriptionLineItem, 0, len(r.openingLineItems))
	for _, move := range r.openingLineItems {
		item := move.LineItem
		// A target price scheduled to end ends the line opened for it
		if priceEnd := move.NewPrice.EndDate; priceEnd != nil && (item.EndDate.IsZero() || priceEnd.Before(item.EndDate)) {
			item = subscription.NewSubscriptionLineItemBuilder(item).WithEndDate(*priceEnd).Build()
		}
		toCreate = append(toCreate, item)
	}
	return s.SubscriptionLineItemRepo.CreateBulk(ctx, toCreate)
}

func (s *subscriptionService) applyPlanSwap(
	ctx context.Context,
	r *planChangeRequest,
) (*subscription.Subscription, error) {
	if err := s.SubRepo.UpdatePlan(ctx, r.currentSub.ID, r.toPlan.ID); err != nil {
		return nil, err
	}

	targetSeq := r.updatedSub.SyncedPriceSequence
	if err := s.PlanPriceSyncRepo.ReanchorSubSyncedSequence(ctx, r.currentSub.ID, targetSeq); err != nil {
		return nil, err
	}

	swapped := *r.updatedSub
	swapped.PlanID = r.toPlan.ID
	return &swapped, nil
}

func (s *subscriptionService) applyAnchorReset(
	ctx context.Context,
	r *planChangeRequest,
	swapped *subscription.Subscription,
) (*subscription.Subscription, error) {
	if !r.anchorAtEffect {
		return swapped, nil
	}

	reset := *swapped
	reset.BillingAnchor = r.updatedSub.BillingAnchor
	reset.CurrentPeriodStart = r.updatedSub.CurrentPeriodStart
	reset.CurrentPeriodEnd = r.updatedSub.CurrentPeriodEnd

	if err := s.SubRepo.Update(ctx, &reset); err != nil {
		return nil, err
	}

	s.Logger.Info(ctx, "reset subscription billing anchor on plan change",
		"subscription_id", reset.ID,
		"billing_anchor", reset.BillingAnchor,
		"current_period_start", reset.CurrentPeriodStart,
		"current_period_end", reset.CurrentPeriodEnd,
		"previous_period_start", r.currentSub.CurrentPeriodStart,
		"previous_period_end", r.currentSub.CurrentPeriodEnd)

	return &reset, nil
}

// projectSubscriptionAfterChange is the subscription the change would leave behind,
// computed without writing anything. Under anchor_at_effect the term restarts at
// effectiveAt, so the new period is a full period and never the remainder of the old one.
func projectSubscriptionAfterChange(r *planChangeRequest) (*subscription.Subscription, error) {
	projected := *r.currentSub
	projected.PlanID = r.toPlan.ID

	if !r.anchorAtEffect {
		return &projected, nil
	}

	periodEnd, err := types.NextBillingDate(&types.NextBillingDateParams{
		CurrentPeriodStart:  r.effectiveAt,
		BillingAnchor:       r.effectiveAt,
		Unit:                projected.BillingPeriodCount,
		Period:              projected.BillingPeriod,
		SubscriptionEndDate: projected.EndDate,
		Timezone:            projected.Timezone,
	})
	if err != nil {
		return nil, ierr.WithError(err).
			WithHint("Failed to calculate the new billing period end after resetting the anchor").
			WithReportableDetails(map[string]any{
				"subscription_id": projected.ID,
				"effective_at":    r.effectiveAt,
			}).
			Mark(ierr.ErrSystem)
	}

	projected.BillingAnchor = r.effectiveAt
	projected.CurrentPeriodStart = r.effectiveAt
	projected.CurrentPeriodEnd = periodEnd
	return &projected, nil
}

// resetQuote prices the term restart against both snapshots: removals against the period
// the change interrupts (credit for time paid for but no longer covered), additions
// against the period it opens (a full period, because effectiveAt is its start).
func (s *subscriptionService) resetQuote(
	ctx context.Context,
	r *planChangeRequest,
) (*LineItemProrationSummary, error) {
	prorationSvc := NewLineItemProrationService(s.ServiceParams)

	creditEntries := make([]LineItemProrationEntry, 0, len(r.closingLineItems)+len(r.carriedLineItems))
	creditEntries = append(creditEntries, r.closingLineItems...)
	chargeEntries := make([]LineItemProrationEntry, 0, len(r.openingLineItems)+len(r.carriedLineItems))
	chargeEntries = append(chargeEntries, r.openingLineItems...)

	for _, carried := range r.carriedLineItems {
		credit := carried
		credit.Action = types.ProrationActionRemoveItem
		creditEntries = append(creditEntries, credit)

		carried.Action = types.ProrationActionAddItem
		chargeEntries = append(chargeEntries, carried)
	}

	var credit *LineItemProrationSummary
	if r.behavior == types.ProrationBehaviorCreateProrations {
		var err error
		credit, err = prorationSvc.Compute(ctx, LineItemProrationRequest{
			Subscription:  r.currentSub,
			Entries:       creditEntries,
			EffectiveDate: r.effectiveAt,
			Behavior:      types.ProrationBehaviorCreateProrations,
			Reason:        "plan change with billing period reset",
		})
		if err != nil {
			return nil, err
		}
	}

	charge, err := prorationSvc.Compute(ctx, LineItemProrationRequest{
		Subscription:  r.updatedSub,
		Entries:       chargeEntries,
		EffectiveDate: r.effectiveAt,
		Behavior:      types.ProrationBehaviorCreateProrations,
		Reason:        "plan change with billing period reset",
	})
	if err != nil {
		return nil, err
	}

	return emptyProrationSummary(r.currentSub).Merge(credit, charge), nil
}

// outgoingPeriodInvoiceRequest bills the period the reset cuts short, as an immediate cancel would:
// arrear charges up to the change. Without it that period is never invoiced: it never reaches its
// boundary, and the next roll's window starts at effectiveAt.
func (s *subscriptionService) outgoingPeriodInvoiceRequest(
	ctx context.Context,
	r *planChangeRequest,
) (*dto.CreateInvoiceRequest, error) {
	req, err := NewBillingService(s.ServiceParams).PrepareSubscriptionInvoiceRequest(ctx, &dto.PrepareSubscriptionInvoiceRequestParams{
		Subscription:   r.currentSub,
		PeriodStart:    r.currentSub.CurrentPeriodStart,
		PeriodEnd:      r.effectiveAt,
		ReferencePoint: types.ReferencePointCancel,
	})
	if err != nil {
		return nil, err
	}
	if !req.Total.IsPositive() {
		return nil, nil
	}
	req.BillingReason = types.InvoiceBillingReasonProration
	return req, nil
}

// billOutgoingPeriod raises the cut-short period's invoice the way an immediate cancel does: its open
// draft, which may hold credits applied at expiry, becomes that invoice. It is finalized here, unless
// auto finalization is off, and paid after commit with the change's other invoices.
func (s *subscriptionService) billOutgoingPeriod(ctx context.Context, r *planChangeRequest) (*dto.InvoiceResponse, error) {
	invoiceSvc := NewInvoiceService(s.ServiceParams)
	draft, err := invoiceSvc.MoveCycleDraft(ctx, r.currentSub, r.effectiveAt, types.InvoiceBillingReasonProration)
	if err != nil {
		return nil, err
	}
	// Nothing to bill and no draft holding credits applied at expiry.
	if draft == nil && r.outgoingPeriod == nil {
		return nil, nil
	}
	created, err := invoiceSvc.CreateDraftInvoiceForSubscription(ctx, dto.CreateSubscriptionDraftInvoiceRequest{
		SubscriptionID: r.currentSub.ID,
		PeriodStart:    r.currentSub.CurrentPeriodStart,
		PeriodEnd:      r.effectiveAt,
		ReferencePoint: types.ReferencePointCancel,
	})
	if err != nil {
		return nil, err
	}
	if _, skipped, err := invoiceSvc.ComputeInvoice(ctx, created.ID, nil); err != nil || skipped {
		return nil, err
	}

	settingsSvc := NewSettingsService(s.ServiceParams).(*settingsService)
	invoiceConfig, err := GetSetting[types.InvoiceConfig](settingsSvc, ctx, types.SettingKeyInvoiceConfig)
	if err != nil {
		return nil, err
	}
	if invoiceConfig.AutoFinalize {
		if err := invoiceSvc.FinalizeInvoice(ctx, created.ID, dto.FinalizeInvoiceRequest{}); err != nil {
			return nil, err
		}
	}

	inv, err := s.InvoiceRepo.Get(ctx, created.ID)
	if err != nil {
		return nil, err
	}
	return dto.NewInvoiceResponse(inv), nil
}

// settlePlanChange raises the settlement resolved for this change: the outgoing plan's
// usage as its own invoice, and the net of credits against charges as either an invoice or
// a wallet credit. With preview set it quotes the same documents without writing, so the
// two cannot describe different outcomes.
func (s *subscriptionService) settlePlanChange(
	ctx context.Context,
	r *planChangeRequest,
	preview bool,
) ([]dto.ChangedInvoice, error) {
	invoiceSvc := NewInvoiceService(s.ServiceParams)
	changed := make([]dto.ChangedInvoice, 0, 2)

	// raiseInvoice bills the period a reset cuts short: quoted on preview, billed from its open draft
	// on execute.
	raiseInvoice := func() error {
		if preview {
			if r.outgoingPeriod == nil {
				return nil
			}
			inv, err := invoiceSvc.CreatePreviewInvoice(ctx, *r.outgoingPeriod)
			if err != nil {
				return err
			}

			changed = append(changed, dto.ChangedInvoice{
				Action:  dto.ChangedInvoiceActionCreated,
				Status:  dto.ChangedInvoiceStatusPreview,
				Invoice: inv,
			})
			return nil
		}

		inv, err := s.billOutgoingPeriod(ctx, r)
		if err != nil || inv == nil {
			return err
		}

		changed = append(changed, dto.ChangedInvoice{
			ID:      inv.ID,
			Action:  dto.ChangedInvoiceActionCreated,
			Status:  dto.ChangedInvoiceStatusFromPaymentStatus(inv.PaymentStatus),
			Invoice: inv,
		})
		return nil
	}

	if r.anchorAtEffect {
		if err := raiseInvoice(); err != nil {
			return nil, err
		}
	}

	if r.settlementQuote == nil {
		return changed, nil
	}

	settleReq := planChangeSettleRequest(r, lo.Ternary(preview, SettleModePreview, SettleModeIssue))
	settled, err := NewLineItemProrationService(s.ServiceParams).Settle(ctx, settleReq)
	if err != nil {
		return nil, err
	}

	changed = append(changed, settled.Changed...)

	return changed, nil
}

func planChangeSettleRequest(r *planChangeRequest, mode SettleMode) *SettleProrationRequest {
	settleReq := NewSettleProrationRequest(
		r.currentSub, r.settlementQuote, r.effectiveAt, r.updatedSub.CurrentPeriodEnd,
		planChangeCollapsedInvoiceDisplayName(r), planChangeIdempotencyKey(r, ""),
		mode,
	)
	settleReq.BillingPeriod = r.updatedSub.BillingPeriod
	return settleReq
}

func planChangeCollapsedInvoiceDisplayName(r *planChangeRequest) string {
	from, to := "Plan", "Plan"
	if r.fromPlan != nil && strings.TrimSpace(r.fromPlan.Name) != "" {
		from = strings.TrimSpace(r.fromPlan.Name)
	}
	if r.toPlan != nil && strings.TrimSpace(r.toPlan.Name) != "" {
		to = strings.TrimSpace(r.toPlan.Name)
	}
	switch r.changeType {
	case types.SubscriptionChangeTypeUpgrade:
		return fmt.Sprintf("Upgrade: %s → %s", from, to)
	case types.SubscriptionChangeTypeDowngrade:
		return fmt.Sprintf("Downgrade: %s → %s", from, to)
	default:
		return fmt.Sprintf("Plan change: %s → %s", from, to)
	}
}

func buildPlanChangeResponse(
	r *planChangeRequest,
	sub *subscription.Subscription,
	req dto.SubscriptionChangeV2Request,
) *dto.SubscriptionChangeV2Response {
	return &dto.SubscriptionChangeV2Response{
		Subscription: &dto.SubscriptionResponse{Subscription: sub},
		ChangeType:   r.changeType,
		EffectiveAt:  r.effectiveAt,
		FromPlan:     planChangeSummary(r.fromPlan),
		ToPlan:       planChangeSummary(r.toPlan),
		BillingPeriod: dto.SubscriptionChangeBillingPeriodResult{
			Behaviour:          req.EffectiveBillingPeriodBehaviour(),
			BillingAnchor:      sub.BillingAnchor,
			CurrentPeriodStart: sub.CurrentPeriodStart,
			CurrentPeriodEnd:   sub.CurrentPeriodEnd,
		},
		EntityChanges: r.changes,
		Warnings:      r.warnings,
		Metadata:      req.Metadata,
	}
}

func planChangeSummary(p *plan.Plan) dto.PlanSummary {
	if p == nil {
		return dto.PlanSummary{}
	}
	return dto.PlanSummary{
		ID:          p.ID,
		Name:        p.Name,
		LookupKey:   p.LookupKey,
		Description: p.Description,
	}
}

// A wallet credit and a charge invoice are the two shapes of one settlement, so
// both are reported through ChangedInvoice (Action tells them apart).
func walletCreditChangedInvoice(txn *dto.WalletTransactionResponse, status dto.ChangedInvoiceStatus) dto.ChangedInvoice {
	credit := dto.ChangedInvoice{
		Action:            dto.ChangedInvoiceActionWalletCredit,
		Status:            status,
		WalletTransaction: txn,
	}

	if txn != nil && txn.Transaction != nil {
		credit.ID = txn.ID
	}

	return credit
}

func planChangeChangedLineItems(r *planChangeRequest) []dto.ChangedLineItem {
	items := make([]dto.ChangedLineItem, 0, len(r.carriedLineItems)+len(r.closingLineItems)+len(r.openingLineItems))
	for _, move := range r.carriedLineItems {
		items = append(items, dto.ChangedLineItem{
			ID:           move.LineItem.ID,
			PriceID:      move.NewPrice.ID,
			Quantity:     move.LineItem.Quantity,
			StartDate:    &move.LineItem.StartDate,
			ChangeAction: dto.ChangedLineItemActionUpdated,
		})
	}

	for _, move := range r.closingLineItems {
		endDate := r.effectiveAt
		items = append(items, dto.ChangedLineItem{
			ID:           move.LineItem.ID,
			PriceID:      move.LineItem.PriceID,
			Quantity:     move.LineItem.Quantity,
			StartDate:    &move.LineItem.StartDate,
			EndDate:      &endDate,
			ChangeAction: dto.ChangedLineItemActionEnded,
		})
	}

	for _, move := range r.openingLineItems {
		startDate := move.LineItem.StartDate
		items = append(items, dto.ChangedLineItem{
			ID:           move.LineItem.ID,
			PriceID:      move.LineItem.PriceID,
			Quantity:     move.LineItem.Quantity,
			StartDate:    &startDate,
			ChangeAction: dto.ChangedLineItemActionCreated,
		})
	}
	return items
}

// The key is what stops a retry double-billing: CreateInvoice returns an existing draft
// under the same key and rejects an existing finalized one, so two documents sharing a key
// would make the second fail as already-existing.
func planChangeIdempotencyKey(r *planChangeRequest, document string) string {
	inputs := map[string]interface{}{
		"subscription_id": r.currentSub.ID,
		"target_plan_id":  r.toPlan.ID,
	}

	if document != "" {
		inputs["document"] = document
	}

	if r.idempotencyKey != "" {
		inputs["client_key"] = r.idempotencyKey
	} else {
		inputs["subscription_version"] = r.currentSub.Version
		inputs["subscription_updated_at"] = r.currentSub.UpdatedAt.UTC().Format(time.RFC3339Nano)
	}

	return idempotency.NewGenerator().GenerateKey(idempotency.ScopePlanChange, inputs)
}

func PlanChangeV2RequestFromConfig(config *subscription.PlanChangeV2Configuration) dto.SubscriptionChangeV2Request {
	req := dto.SubscriptionChangeV2Request{
		TargetPlanID:    config.TargetPlanID,
		IncludePriceIDs: config.IncludePriceIDs,
		// Pinned, not replayed from the blob: a deferred change is only ever
		// accepted with none, and the boundary invoice already bills the new plan.
		ProrationBehavior:      types.ProrationBehaviorNone,
		IdempotencyKey:         config.IdempotencyKey,
		Metadata:               config.ChangeMetadata,
		BillingPeriodBehaviour: config.BillingPeriodBehaviour,
		ChangeAt:               lo.ToPtr(types.ScheduleTypePeriodEnd),
	}

	if config.EntityPolicies != nil && config.EntityPolicies.Addons != nil {
		req.EntityPolicies = &dto.SubscriptionChangeEntityPolicies{
			Addons: &dto.EntityChangePolicy{
				DefaultBehaviour: config.EntityPolicies.Addons.DefaultBehaviour,
				Overrides:        config.EntityPolicies.Addons.Overrides,
			},
		}
	}

	return req
}

func IsTerminalPlanChangeError(err error) bool {
	return ierr.IsValidation(err) || ierr.IsNotFound(err)
}

func (s *subscriptionService) ExecuteScheduledPlanChangeV2(
	ctx context.Context,
	schedule *subscription.SubscriptionSchedule,
	config *subscription.PlanChangeV2Configuration,
	sub *subscription.Subscription,
) error {
	if schedule.IsStaleFor(sub) {
		err := ierr.NewError("scheduled plan change missed its billing period boundary").
			WithHint("The boundary has already been invoiced. Schedule the change again to apply it at the next period end.").
			WithReportableDetails(map[string]any{
				"schedule_id":          schedule.ID,
				"subscription_id":      schedule.SubscriptionID,
				"scheduled_at":         schedule.ScheduledAt,
				"current_period_start": sub.CurrentPeriodStart,
			}).
			Mark(ierr.ErrValidation)

		s.failPlanChangeSchedule(ctx, schedule, err)
		return err
	}

	resp, err := s.executePlanChangeAt(
		ctx, schedule.SubscriptionID, PlanChangeV2RequestFromConfig(config),
		planChangeExecution{effectiveAt: schedule.ScheduledAt, executingScheduleID: schedule.ID},
	)
	if err != nil {
		if !IsTerminalPlanChangeError(err) {
			s.Logger.Error(ctx, "scheduled plan change failed, leaving schedule pending for retry",
				"error", err,
				"schedule_id", schedule.ID,
				"subscription_id", schedule.SubscriptionID)
			return err
		}

		s.failPlanChangeSchedule(ctx, schedule, err)
		return err
	}

	schedule.Status = types.ScheduleStatusExecuted
	schedule.ExecutedAt = lo.ToPtr(clock.Now())
	if err := schedule.SetPlanChangeV2Result(&subscription.PlanChangeV2Result{
		SubscriptionID: schedule.SubscriptionID,
		FromPlanID:     resp.FromPlan.ID,
		ToPlanID:       resp.ToPlan.ID,
		ChangeType:     string(resp.ChangeType),
		EffectiveDate:  resp.EffectiveAt,
	}); err != nil {
		s.Logger.Error(ctx, "failed to set scheduled plan change result",
			"error", err, "schedule_id", schedule.ID)
	}

	if err := s.SubScheduleRepo.Update(ctx, schedule); err != nil {
		s.Logger.Error(ctx, "failed to update schedule after plan change",
			"error", err, "schedule_id", schedule.ID)
		return err
	}

	return nil
}

func (s *subscriptionService) failPlanChangeSchedule(
	ctx context.Context,
	schedule *subscription.SubscriptionSchedule,
	cause error,
) {
	schedule.Status = types.ScheduleStatusFailed
	schedule.ExecutedAt = lo.ToPtr(clock.Now())
	schedule.ErrorMessage = lo.ToPtr(cause.Error())

	if err := s.SubScheduleRepo.Update(ctx, schedule); err != nil {
		s.Logger.Error(ctx, "failed to mark scheduled plan change as failed",
			"error", err,
			"schedule_id", schedule.ID,
			"subscription_id", schedule.SubscriptionID,
			"original_error", cause)
	}
}

func (s *subscriptionService) conflictingPlanChangeSchedule(
	ctx context.Context,
	subscriptionID string,
	executingScheduleID string,
) (*subscription.SubscriptionSchedule, error) {
	existing, err := s.SubScheduleRepo.GetPendingBySubscriptionAndType(
		ctx, subscriptionID, types.SubscriptionScheduleChangeTypePlanChange,
	)
	if err != nil {
		return nil, err
	}
	if existing == nil || existing.ID == executingScheduleID {
		return nil, nil
	}

	return existing, nil
}

// planChangeScheduleToSupersede returns the pending plan-change schedule this request has to
// clear, or the conflict error when the policy does not allow clearing it.
func (s *subscriptionService) planChangeScheduleToSupersede(
	ctx context.Context,
	subscriptionID string,
	req dto.SubscriptionChangeV2Request,
	executingScheduleID string,
) (*subscription.SubscriptionSchedule, error) {
	if err := rejectPendingMarkup(ctx, s.ServiceParams, subscriptionID); err != nil {
		return nil, err
	}
	existing, err := s.conflictingPlanChangeSchedule(ctx, subscriptionID, executingScheduleID)
	if err != nil || existing == nil {
		return nil, err
	}

	if !req.SupersedesPendingSchedule() {
		return nil, ierr.NewError("a plan change is already scheduled for this subscription").
			WithHint("Cancel the existing schedule first, or set on_conflict_policies.on_pending_schedule to 'supersede' to replace it with this request.").
			WithReportableDetails(map[string]any{
				"subscription_id": subscriptionID,
				"schedule_id":     existing.ID,
				"scheduled_at":    existing.ScheduledAt,
				"policy_field":    "on_conflict_policies.on_pending_schedule",
				"policy_value":    types.OnPendingSchedulePolicySupersede.String(),
			}).
			Mark(ierr.ErrValidation)
	}

	return existing, nil
}

func (s *subscriptionService) resolvePendingPlanChangeSchedule(
	ctx context.Context,
	subscriptionID string,
	req dto.SubscriptionChangeV2Request,
	executingScheduleID string,
) ([]string, error) {
	existing, err := s.planChangeScheduleToSupersede(ctx, subscriptionID, req, executingScheduleID)
	if err != nil || existing == nil {
		return nil, err
	}

	superseded := subscription.NewSubscriptionScheduleBuilder(existing).
		WithStatus(types.ScheduleStatusCancelled).
		WithCancelledAt(clock.Now()).
		WithUpdatedBy(types.GetUserID(ctx)).
		Build()

	if err := s.SubScheduleRepo.Update(ctx, superseded); err != nil {
		return nil, err
	}

	s.Logger.Info(ctx, "cancelled pending plan change superseded by a newer request",
		"subscription_id", subscriptionID,
		"schedule_id", superseded.ID,
		"scheduled_at", superseded.ScheduledAt,
		"target_plan_id", req.TargetPlanID)

	return []string{superseded.ID}, nil
}

// resolveEffectiveAt is the instant a request would take effect: the period boundary
// when deferred, otherwise now. Preview uses it so the quote is priced at the same
// instant the change will actually be applied.
func resolveEffectiveAt(sub *subscription.Subscription, req dto.SubscriptionChangeV2Request) time.Time {
	if req.IsDeferred() {
		return sub.CurrentPeriodEnd
	}

	return clock.Now()
}

// schedulePlanChangeForPeriodEnd records a deferred change.
func (s *subscriptionService) schedulePlanChangeForPeriodEnd(
	ctx context.Context,
	subscriptionID string,
	req dto.SubscriptionChangeV2Request,
) (*dto.SubscriptionChangeV2Response, error) {
	var (
		resp       *dto.SubscriptionChangeV2Response
		scheduleID string
		changeType types.SubscriptionChangeType
	)

	err := s.DB.WithTx(ctx, func(txCtx context.Context) error {
		sub, err := s.loadSubscriptionForChange(txCtx, subscriptionID, true)
		if err != nil {
			return err
		}

		if err := ensureNoPendingCheckoutSession(txCtx, s.ServiceParams, subscriptionID); err != nil {
			return err
		}

		superseded, err := s.resolvePendingPlanChangeSchedule(txCtx, subscriptionID, req, "")
		if err != nil {
			return err
		}

		scheduledAt := sub.CurrentPeriodEnd
		r, err := s.resolvePlanChange(txCtx, sub, req, scheduledAt)
		if err != nil {
			return err
		}

		config := &subscription.PlanChangeV2Configuration{
			TargetPlanID:           req.TargetPlanID,
			IncludePriceIDs:        req.IncludePriceIDs,
			IdempotencyKey:         req.IdempotencyKey,
			ChangeMetadata:         req.Metadata,
			BillingPeriodBehaviour: req.BillingPeriodBehaviour,
		}
		if req.EntityPolicies != nil && req.EntityPolicies.Addons != nil {
			config.EntityPolicies = &subscription.EntityChangePoliciesConfig{
				Addons: &subscription.EntityChangePolicyConfig{
					DefaultBehaviour: req.EntityPolicies.Addons.DefaultBehaviour,
					Overrides:        req.EntityPolicies.Addons.Overrides,
				},
			}
		}

		schedule := subscription.NewPendingScheduleBuilder(
			txCtx, sub, types.SubscriptionScheduleChangeTypePlanChange, scheduledAt,
		).Build()
		if err := schedule.SetPlanChangeV2Config(config); err != nil {
			return ierr.WithError(err).
				WithHint("Failed to serialize the plan change configuration").
				Mark(ierr.ErrInternal)
		}

		if err := s.SubScheduleRepo.Create(txCtx, schedule); err != nil {
			if ierr.IsAlreadyExists(err) {
				return ierr.WithError(err).
					WithHint("A plan change is already scheduled for this subscription. Cancel it before requesting another one.").
					WithReportableDetails(map[string]any{"subscription_id": subscriptionID}).
					Mark(ierr.ErrValidation)
			}
			return err
		}

		scheduleID = schedule.ID
		changeType = r.changeType

		resp = buildPlanChangeResponse(r, sub, req)
		resp.ChangedResources.LineItems = planChangeChangedLineItems(r)
		resp.IsScheduled = true
		resp.ScheduleID = &schedule.ID
		resp.ScheduledAt = &schedule.ScheduledAt
		resp.SupersededSchedules = superseded

		return nil
	})
	if err != nil {
		return nil, err
	}

	s.Logger.Info(ctx, "plan change scheduled for period end",
		"subscription_id", subscriptionID,
		"schedule_id", scheduleID,
		"scheduled_at", *resp.ScheduledAt,
		"target_plan_id", req.TargetPlanID,
		"change_type", changeType)

	return resp, nil
}
