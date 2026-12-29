package service

import (
	"context"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/addon"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/price"
	domainSettings "github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

type portalPlanChange struct {
	sub    *subscription.Subscription
	config domainSettings.CustomerPortalPlanChange
}

type portalPlanOptionState struct {
	hasScheduledChange bool
	eligible           bool
}

func (s *customerPortalService) ListPlanOptions(ctx context.Context, subscriptionID string) (*dto.PortalPlanOptionsResponse, error) {
	pc, err := s.loadPortalPlanChange(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}

	scheduled, err := s.SubScheduleRepo.GetPendingBySubscriptionAndType(ctx, pc.sub.ID, types.SubscriptionScheduleChangeTypePlanChange)
	if err != nil {
		return nil, err
	}

	plans, err := s.PlanRepo.ListByIDs(ctx, pc.config.PlanIDs())
	if err != nil {
		return nil, err
	}

	storedSub, err := s.SubRepo.Get(ctx, pc.sub.ID)
	if err != nil {
		return nil, err
	}

	pricesByPlanID, err := s.compatiblePricesByPlanID(ctx, pc.sub, storedSub.MarkupPercent, pc.config.PlanIDs())
	if err != nil {
		return nil, err
	}

	state := portalPlanOptionState{
		hasScheduledChange: scheduled != nil,
		eligible:           checkSubscriptionCanChangePlan(pc.sub) == nil,
	}
	plansByID := lo.KeyBy(plans, func(p *plan.Plan) string { return p.ID })
	options := make([]*dto.PortalPlanOption, 0, len(pc.config.Plans))
	for _, offer := range pc.config.Plans {
		offeredPlan, published := plansByID[offer.PlanID]
		prices := pricesByPlanID[offer.PlanID]
		if !published || len(prices) == 0 {
			continue
		}

		options = append(options, pc.option(offeredPlan, offer, prices, state))
	}

	return &dto.PortalPlanOptionsResponse{
		SubscriptionID:  pc.sub.ID,
		CurrentPlanID:   pc.sub.PlanID,
		ScheduledChange: pc.scheduledChange(scheduled),
		Options:         options,
	}, nil
}

func (s *customerPortalService) PreviewPlanChange(
	ctx context.Context,
	subscriptionID string,
	req *dto.PortalPlanChangeRequest,
) (*dto.PortalPlanChangeResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	pc, err := s.loadPortalPlanChange(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}

	rule, err := s.allowedPlanChangeRule(ctx, pc, req.TargetPlanID)
	if err != nil {
		return nil, err
	}

	subSvc := &subscriptionService{ServiceParams: s.ServiceParams}
	change, err := subSvc.PreviewPlanChange(ctx, pc.sub.ID, pc.changeRequest(req.TargetPlanID, rule, nil))
	if err != nil {
		return nil, err
	}

	resp := toPortalPlanChangeResponse(rule, change, nil)
	resp.RemovedAddons, err = s.removedAddons(ctx, change.EntityChanges)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (s *customerPortalService) removedAddons(ctx context.Context, changes []*dto.EntityChangeResult) ([]*dto.PortalRemovedAddon, error) {
	addonIDs := make([]string, 0, len(changes))
	for _, change := range changes {
		isAddon := change.EntityType == types.SubscriptionChangeEntityTypeAddonAssociation
		if isAddon && change.Behaviour == types.EntityChangeBehaviourDrop {
			addonIDs = append(addonIDs, change.ReferenceID)
		}
	}
	if len(addonIDs) == 0 {
		return nil, nil
	}

	filter := types.NewNoLimitAddonFilter()
	filter.AddonIDs = lo.Uniq(addonIDs)
	addons, err := s.AddonRepo.List(ctx, filter)
	if err != nil {
		return nil, err
	}
	addonsByID := lo.KeyBy(addons, func(a *addon.Addon) string { return a.ID })

	removed := make([]*dto.PortalRemovedAddon, 0, len(addonIDs))
	for _, id := range addonIDs {
		name := id
		if a, ok := addonsByID[id]; ok {
			name = a.Name
		}
		removed = append(removed, &dto.PortalRemovedAddon{AddonID: id, Name: name})
	}
	return removed, nil
}

func (s *customerPortalService) ChangePlan(
	ctx context.Context,
	subscriptionID string,
	req *dto.PortalPlanChangeRequest,
) (*dto.PortalPlanChangeResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}

	pc, err := s.loadPortalPlanChange(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}

	rule, err := s.allowedPlanChangeRule(ctx, pc, req.TargetPlanID)
	if err != nil {
		return nil, err
	}

	var checkout *dto.CheckoutParams
	if req.Checkout != nil {
		checkout, err = s.portalCheckoutParams(ctx, pc.sub.CustomerID, req.Checkout, req.IdempotencyKey)
		if err != nil {
			return nil, err
		}
	}

	subSvc := &subscriptionService{ServiceParams: s.ServiceParams}
	changeReq := pc.changeRequest(req.TargetPlanID, rule, req.IdempotencyKey)

	paid, err := subSvc.executePlanChangePayFirst(ctx, pc.sub.ID, changeReq, checkout)
	if err != nil {
		return nil, err
	}
	if paid != nil {
		return toPortalPlanChangeResponse(rule, paid.change, paid.checkoutSession), nil
	}

	change, err := subSvc.ExecutePlanChange(ctx, pc.sub.ID, changeReq, clock.Now())
	if err != nil {
		return nil, err
	}
	return toPortalPlanChangeResponse(rule, change, nil), nil
}

func toPortalPlanChangeResponse(
	rule domainSettings.PlanChangeRule,
	change *dto.SubscriptionChangeV2Response,
	session *dto.CheckoutSessionResponse,
) *dto.PortalPlanChangeResponse {
	return &dto.PortalPlanChangeResponse{
		ChangeType:          rule.ChangeType,
		Timing:              rule.Timing,
		FromPlan:            change.FromPlan,
		ToPlan:              change.ToPlan,
		EffectiveAt:         change.EffectiveAt,
		IsScheduled:         change.IsScheduled,
		ScheduleID:          change.ScheduleID,
		ScheduledAt:         change.ScheduledAt,
		SupersededSchedules: change.SupersededSchedules,
		ChangedResources:    change.ChangedResources,
		Warnings:            change.Warnings,
		CheckoutSession:     toPortalCheckoutSession(session),
	}
}

func (s *customerPortalService) CancelScheduledPlanChange(ctx context.Context, subscriptionID string) error {
	pc, err := s.loadPortalPlanChange(ctx, subscriptionID)
	if err != nil {
		return err
	}

	if !pc.config.CanCancelScheduled() {
		return ierr.NewError("cancelling a scheduled plan change is not allowed").
			WithHint("Contact support to cancel the scheduled plan change").
			WithReportableDetails(map[string]any{"subscription_id": pc.sub.ID}).
			Mark(ierr.ErrPermissionDenied)
	}

	scheduled, err := s.SubScheduleRepo.GetPendingBySubscriptionAndType(ctx, pc.sub.ID, types.SubscriptionScheduleChangeTypePlanChange)
	if err != nil {
		return err
	}
	if scheduled == nil || !scheduled.CanBeCancelled() {
		return ierr.NewError("no scheduled plan change to cancel").
			WithHint("This subscription has no pending plan change").
			WithReportableDetails(map[string]any{"subscription_id": pc.sub.ID}).
			Mark(ierr.ErrNotFound)
	}

	if err := NewSubscriptionScheduleService(s.ServiceParams, nil).Cancel(ctx, scheduled.ID); err != nil {
		return err
	}

	s.Logger.Info(ctx, "scheduled plan change cancelled from customer portal",
		"subscription_id", pc.sub.ID,
		"schedule_id", scheduled.ID)
	return nil
}

func (s *customerPortalService) loadPortalPlanChange(ctx context.Context, subscriptionID string) (*portalPlanChange, error) {
	owned, err := s.GetSubscription(ctx, subscriptionID)
	if err != nil {
		return nil, err
	}

	cfg, err := GetSetting[domainSettings.CustomerPortalConfig](&settingsService{ServiceParams: s.ServiceParams}, ctx, types.SettingKeyCustomerPortalConfig)
	if err != nil {
		return nil, err
	}

	if !cfg.PlanChange.IsEnabled() {
		return nil, ierr.NewError("plan changes are not enabled for this portal").
			WithHint("Ask the provider to enable plan changes in the customer portal").
			Mark(ierr.ErrPermissionDenied)
	}

	return &portalPlanChange{sub: owned.Subscription, config: cfg.PlanChange}, nil
}

func (s *customerPortalService) allowedPlanChangeRule(
	ctx context.Context,
	pc *portalPlanChange,
	targetPlanID string,
) (domainSettings.PlanChangeRule, error) {
	plans, err := s.PlanRepo.ListByIDs(ctx, []string{targetPlanID})
	if err != nil {
		return domainSettings.PlanChangeRule{}, err
	}

	if !pc.config.Offers(targetPlanID) || len(plans) == 0 {
		return domainSettings.PlanChangeRule{}, ierr.NewError("plan is not available").
			WithHint("Choose one of the plans offered in the portal").
			WithReportableDetails(map[string]any{"target_plan_id": targetPlanID}).
			Mark(ierr.ErrNotFound)
	}

	rule := pc.config.RuleFor(pc.sub.PlanID, targetPlanID)
	if !rule.Allowed {
		return domainSettings.PlanChangeRule{}, ierr.NewError("this plan change is not allowed").
			WithHint("The provider does not allow switching to this plan from the portal").
			WithReportableDetails(map[string]any{
				"from_plan_id":   pc.sub.PlanID,
				"target_plan_id": targetPlanID,
				"direction":      rule.ChangeType,
			}).
			Mark(ierr.ErrPermissionDenied)
	}

	if pc.config.OnScheduledChange.OnPendingSchedule() == types.OnPendingSchedulePolicyReject {
		scheduled, err := s.SubScheduleRepo.GetPendingBySubscriptionAndType(ctx, pc.sub.ID, types.SubscriptionScheduleChangeTypePlanChange)
		if err != nil {
			return domainSettings.PlanChangeRule{}, err
		}
		if scheduled != nil {
			return domainSettings.PlanChangeRule{}, ierr.NewError("a plan change is already scheduled").
				WithHint("Cancel the scheduled plan change before choosing another plan").
				WithReportableDetails(map[string]any{
					"subscription_id": pc.sub.ID,
					"schedule_id":     scheduled.ID,
				}).
				Mark(ierr.ErrAlreadyExists)
		}
	}

	return rule, nil
}

func (s *customerPortalService) compatiblePricesByPlanID(
	ctx context.Context,
	sub *subscription.Subscription,
	markupPercent *decimal.Decimal,
	planIDs []string,
) (map[string][]*dto.PriceResponse, error) {
	if len(planIDs) == 0 {
		return map[string][]*dto.PriceResponse{}, nil
	}

	filter := types.NewNoLimitPriceFilter().
		WithEntityIDs(planIDs).
		WithStatus(types.StatusPublished).
		WithEntityType(types.PRICE_ENTITY_TYPE_PLAN).
		WithBillingPeriods([]types.BillingPeriod{sub.BillingPeriod, types.BILLING_PERIOD_ONETIME})

	prices, err := NewPriceService(s.ServiceParams).GetPrices(ctx, filter)
	if err != nil {
		return nil, err
	}

	compatible := filterValidPricesForSubscription(prices.Items, sub, nil)
	markedUp := markedUpPortalPrices(compatible, markupPercent)
	return lo.GroupBy(markedUp, func(p *dto.PriceResponse) string { return p.Price.EntityID }), nil
}

func markedUpPortalPrices(prices []*dto.PriceResponse, markupPercent *decimal.Decimal) []*dto.PriceResponse {
	if markupPercent == nil {
		return prices
	}

	factor := decimal.NewFromInt(1).Add(markupPercent.Div(decimal.NewFromInt(100)))
	out := make([]*dto.PriceResponse, len(prices))
	for i, p := range prices {
		if p.Type != types.PRICE_TYPE_USAGE {
			out[i] = p
			continue
		}

		markedUp := *p.Price
		markedUp.Amount = markupAmount(markedUp.Amount, factor)
		markedUp.DisplayAmount = markedUp.GetDisplayAmount()
		markedUp.Tiers = markupPriceTiers(markedUp.Tiers, factor)
		markedUp.PriceUnitTiers = markupPriceTiers(markedUp.PriceUnitTiers, factor)
		if markedUp.PriceUnitAmount != nil {
			markedUp.PriceUnitAmount = lo.ToPtr(markupAmount(*markedUp.PriceUnitAmount, factor))
			symbol := ""
			if p.PricingUnit != nil && p.PricingUnit.PriceUnit != nil {
				symbol = p.PricingUnit.Symbol
			}
			markedUp.DisplayPriceUnitAmount = markedUp.GetDisplayPriceUnitAmount(symbol)
		}

		resp := *p
		resp.Price = &markedUp
		out[i] = &resp
	}
	return out
}

func markupPriceTiers(tiers price.JSONBTiers, factor decimal.Decimal) price.JSONBTiers {
	if len(tiers) == 0 {
		return tiers
	}

	scaled := make(price.JSONBTiers, len(tiers))
	for i, t := range tiers {
		scaled[i] = t
		scaled[i].UnitAmount = markupAmount(t.UnitAmount, factor)
		if t.FlatAmount != nil {
			scaled[i].FlatAmount = lo.ToPtr(markupAmount(*t.FlatAmount, factor))
		}
	}
	return scaled
}

func (pc *portalPlanChange) option(
	offeredPlan *plan.Plan,
	offer domainSettings.CustomerPortalPlanOffer,
	prices []*dto.PriceResponse,
	state portalPlanOptionState,
) *dto.PortalPlanOption {
	option := &dto.PortalPlanOption{
		Plan:   planChangeSummary(offeredPlan),
		Prices: prices,
		Tier:   offer.Tier,
	}

	if offeredPlan.ID == pc.sub.PlanID {
		option.IsCurrent = true
		return option
	}

	rule := pc.config.RuleFor(pc.sub.PlanID, offeredPlan.ID)
	option.ChangeType = rule.ChangeType
	option.Timing = rule.Timing

	switch {
	case !rule.Allowed:
		option.BlockedReason = lo.ToPtr(types.PlanChangeBlockedReasonNotAllowed)
	case !state.eligible:
		option.BlockedReason = lo.ToPtr(types.PlanChangeBlockedReasonNotEligible)
	case state.hasScheduledChange && pc.config.OnScheduledChange.OnPendingSchedule() == types.OnPendingSchedulePolicyReject:
		option.BlockedReason = lo.ToPtr(types.PlanChangeBlockedReasonChangeScheduled)
	}

	return option
}

func (pc *portalPlanChange) scheduledChange(scheduled *subscription.SubscriptionSchedule) *dto.PortalScheduledPlanChange {
	if scheduled == nil {
		return nil
	}

	change := &dto.PortalScheduledPlanChange{
		ScheduleID:  scheduled.ID,
		ScheduledAt: scheduled.ScheduledAt,
		Cancellable: pc.config.CanCancelScheduled() && scheduled.CanBeCancelled(),
	}
	if config, err := scheduled.GetPlanChangeV2Config(); err == nil {
		change.TargetPlanID = config.TargetPlanID
	}
	return change
}

func (pc *portalPlanChange) changeRequest(
	targetPlanID string,
	rule domainSettings.PlanChangeRule,
	idempotencyKey *string,
) dto.SubscriptionChangeV2Request {
	return dto.SubscriptionChangeV2Request{
		TargetPlanID:      targetPlanID,
		ProrationBehavior: rule.ProrationBehavior,
		IdempotencyKey:    idempotencyKey,
		ChangeAt:          lo.ToPtr(rule.ChangeAt),
		EntityPolicies: &dto.SubscriptionChangeEntityPolicies{
			Addons: &dto.EntityChangePolicy{DefaultBehaviour: pc.config.AddonsOnSwitch.EntityChangeBehaviour()},
		},
		OnConflictPolicies: &dto.SubscriptionChangeConflictPolicies{
			OnPendingSchedule: pc.config.OnScheduledChange.OnPendingSchedule(),
		},
		BillingPeriodBehaviour: types.BillingPeriodBehaviourUnchanged,
	}
}
