package service

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/samber/lo"
	"github.com/shopspring/decimal"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/price"
	domainSettings "github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
)

func (s *SubscriptionChangeV2Suite) portalParams() ServiceParams {
	params := s.serviceParams()
	params.EntityIntegrationMappingRepo = s.GetStores().EntityIntegrationMappingRepo
	return params
}

func (s *SubscriptionChangeV2Suite) portalService() *customerPortalService {
	params := s.portalParams()
	return NewCustomerPortalService(params, NewCustomerService(params), nil).(*customerPortalService)
}

func (s *SubscriptionChangeV2Suite) portalContext(customerID string) context.Context {
	ctx := context.WithValue(s.GetContext(), types.CtxCustomerID, customerID)
	return types.SetActor(ctx, types.Actor{Type: types.ActorTypeCustomer, ID: customerID}, types.SourceCustomerPortal)
}

func (s *SubscriptionChangeV2Suite) savePlanChangeConfig(mutate func(c *domainSettings.CustomerPortalPlanChange)) {
	cfg := domainSettings.DefaultCustomerPortalPlanChange()
	cfg.Enabled = lo.ToPtr(true)
	cfg.Plans = []domainSettings.CustomerPortalPlanOffer{
		{PlanID: s.td.starter.ID, Tier: lo.ToPtr(1)},
		{PlanID: s.td.pro.ID, Tier: lo.ToPtr(2)},
	}
	if mutate != nil {
		mutate(&cfg)
	}

	raw, err := json.Marshal(map[string]any{"plan_change": cfg})
	s.Require().NoError(err)
	var value map[string]any
	s.Require().NoError(json.Unmarshal(raw, &value))

	_, err = NewSettingsService(s.portalParams()).UpdateSettingByKey(s.GetContext(), types.SettingKeyCustomerPortalConfig, &dto.UpdateSettingRequest{Value: value})
	s.Require().NoError(err)
}

func (s *SubscriptionChangeV2Suite) enableCheckout() {
	s.GetIntegrationFactory().SetCheckoutProvider(&fakeCheckoutProvider{})
	seedCheckoutConnections(&s.BaseServiceTestSuite)
}

func (s *SubscriptionChangeV2Suite) portalCheckout() *dto.PortalCheckoutParams {
	return &dto.PortalCheckoutParams{PaymentProvider: lo.ToPtr(types.PaymentGatewayTypeRazorpay)}
}

func (s *SubscriptionChangeV2Suite) currentPlanID() string {
	sub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), s.td.sub.ID)
	s.Require().NoError(err)
	return sub.PlanID
}

func (s *SubscriptionChangeV2Suite) TestPortalPlanOptions_ListsOfferedPlansWithTheirRules() {
	ctx := s.GetContext()
	enterprise := s.createPlan("Enterprise", "enterprise")
	s.createFixedPrice(enterprise.ID, "base_fee", 200)
	archived := s.createPlan("Archived", "archived")
	s.createFixedPrice(archived.ID, "base_fee", 30)
	annualOnly := s.createPlan("Annual", "annual")
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, &price.Price{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE), Amount: decimal.NewFromInt(500), Currency: "usd",
		Type: types.PRICE_TYPE_FIXED, EntityType: types.PRICE_ENTITY_TYPE_PLAN, EntityID: annualOnly.ID,
		BillingPeriod: types.BILLING_PERIOD_ANNUAL, BillingPeriodCount: 1, BillingModel: types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence: types.InvoiceCadenceAdvance, BaseModel: types.GetDefaultBaseModel(ctx),
	}))

	s.savePlanChangeConfig(func(c *domainSettings.CustomerPortalPlanChange) {
		c.Plans = append(c.Plans,
			domainSettings.CustomerPortalPlanOffer{PlanID: enterprise.ID, Tier: lo.ToPtr(3)},
			domainSettings.CustomerPortalPlanOffer{PlanID: archived.ID, Tier: lo.ToPtr(2)},
			domainSettings.CustomerPortalPlanOffer{PlanID: annualOnly.ID, Tier: lo.ToPtr(4)},
		)
		c.Exceptions = []domainSettings.CustomerPortalPlanChangeException{
			{FromPlanID: s.td.starter.ID, ToPlanID: enterprise.ID, Rule: types.PlanChangeTimingNotAllowed},
		}
	})
	archivedPlan, err := s.GetStores().PlanRepo.Get(ctx, archived.ID)
	s.Require().NoError(err)
	archivedPlan.Status = types.StatusArchived
	s.Require().NoError(s.GetStores().PlanRepo.Update(ctx, archivedPlan))

	resp, err := s.portalService().ListPlanOptions(s.portalContext(s.td.customer.ID), s.td.sub.ID)
	s.Require().NoError(err)

	optionsByPlan := lo.KeyBy(resp.Options, func(o *dto.PortalPlanOption) string { return o.Plan.ID })
	s.Len(resp.Options, 3, "an archived plan and a plan without a monthly usd price are not offered")
	s.NotContains(optionsByPlan, archived.ID)
	s.NotContains(optionsByPlan, annualOnly.ID)

	s.True(optionsByPlan[s.td.starter.ID].IsCurrent)
	s.Empty(optionsByPlan[s.td.starter.ID].Timing)

	pro := optionsByPlan[s.td.pro.ID]
	s.Equal(types.SubscriptionChangeTypeUpgrade, pro.ChangeType)
	s.Equal(types.PlanChangeTimingNowProrated, pro.Timing)
	s.Nil(pro.BlockedReason)
	s.Require().Len(pro.Prices, 1)
	s.Equal(s.td.proBase.ID, pro.Prices[0].ID)

	enterpriseOption := optionsByPlan[enterprise.ID]
	s.Equal(types.PlanChangeTimingNotAllowed, enterpriseOption.Timing)
	s.Equal(lo.ToPtr(types.PlanChangeBlockedReasonNotAllowed), enterpriseOption.BlockedReason)

	paused, err := s.GetStores().SubscriptionRepo.Get(ctx, s.td.sub.ID)
	s.Require().NoError(err)
	paused.PauseStatus = types.PauseStatusActive
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, paused))
	resp, err = s.portalService().ListPlanOptions(s.portalContext(s.td.customer.ID), s.td.sub.ID)
	s.Require().NoError(err)
	pro = lo.KeyBy(resp.Options, func(o *dto.PortalPlanOption) string { return o.Plan.ID })[s.td.pro.ID]
	s.Equal(lo.ToPtr(types.PlanChangeBlockedReasonNotEligible), pro.BlockedReason, "a paused subscription cannot act on any option")
}

func (s *SubscriptionChangeV2Suite) TestPortalPlanChange_RejectsBeforeAnyWrite() {
	otherCustomer := &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: "cust_other",
		BaseModel:  types.GetDefaultBaseModel(s.GetContext()),
	}
	s.Require().NoError(s.GetStores().CustomerRepo.Create(s.GetContext(), otherCustomer))
	unoffered := s.createPlan("Unoffered", "unoffered")
	s.createFixedPrice(unoffered.ID, "base_fee", 40)

	tests := []struct {
		name       string
		config     func(c *domainSettings.CustomerPortalPlanChange)
		customerID string
		target     string
		wantErr    func(error) bool
	}{
		{
			name:       "plan changes disabled",
			config:     func(c *domainSettings.CustomerPortalPlanChange) { c.Enabled = lo.ToPtr(false) },
			customerID: s.td.customer.ID,
			target:     s.td.pro.ID,
			wantErr:    ierr.IsPermissionDenied,
		},
		{
			name:       "subscription of another customer",
			customerID: otherCustomer.ID,
			target:     s.td.pro.ID,
			wantErr:    ierr.IsNotFound,
		},
		{
			name:       "plan not on offer",
			customerID: s.td.customer.ID,
			target:     unoffered.ID,
			wantErr:    ierr.IsNotFound,
		},
		{
			name:       "direction not allowed",
			config:     func(c *domainSettings.CustomerPortalPlanChange) { c.Upgrade = types.PlanChangeTimingNotAllowed },
			customerID: s.td.customer.ID,
			target:     s.td.pro.ID,
			wantErr:    ierr.IsPermissionDenied,
		},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.savePlanChangeConfig(tt.config)
			ctx := s.portalContext(tt.customerID)

			_, previewErr := s.portalService().PreviewPlanChange(ctx, s.td.sub.ID, &dto.PortalPlanChangeRequest{TargetPlanID: tt.target})
			_, changeErr := s.portalService().ChangePlan(ctx, s.td.sub.ID, &dto.PortalPlanChangeRequest{TargetPlanID: tt.target})

			s.True(tt.wantErr(previewErr), "preview error: %v", previewErr)
			s.True(tt.wantErr(changeErr), "change error: %v", changeErr)
			s.Equal(s.td.starter.ID, s.currentPlanID())
		})
	}
}

func (s *SubscriptionChangeV2Suite) TestPortalPreviewPlanChange_QuotesTheConfiguredTiming() {
	s.savePlanChangeConfig(func(c *domainSettings.CustomerPortalPlanChange) { c.Upgrade = types.PlanChangeTimingAtRenewal })

	resp, err := s.portalService().PreviewPlanChange(s.portalContext(s.td.customer.ID), s.td.sub.ID, &dto.PortalPlanChangeRequest{TargetPlanID: s.td.pro.ID})
	s.Require().NoError(err)

	s.Equal(types.SubscriptionChangeTypeUpgrade, resp.ChangeType)
	s.Equal(types.PlanChangeTimingAtRenewal, resp.Timing)
	s.True(resp.IsScheduled)
	s.True(resp.ScheduledAt.Equal(s.td.periodEnd))
	s.Equal(s.td.starter.ID, s.currentPlanID(), "preview writes nothing")
}

func (s *SubscriptionChangeV2Suite) TestPortalChangePlan_AtRenewalSchedulesAndCanBeCancelled() {
	tests := []struct {
		name          string
		allowCancel   bool
		scheduleFirst bool
		wantCancelErr func(error) bool
		wantCancelled bool
	}{
		{name: "cancel allowed", allowCancel: true, scheduleFirst: true, wantCancelled: true},
		{name: "cancel disabled by tenant", allowCancel: false, scheduleFirst: true, wantCancelErr: ierr.IsPermissionDenied},
		{name: "nothing scheduled", allowCancel: true, scheduleFirst: false, wantCancelErr: ierr.IsNotFound},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			s.savePlanChangeConfig(func(c *domainSettings.CustomerPortalPlanChange) {
				c.Upgrade = types.PlanChangeTimingAtRenewal
				c.AllowCancelScheduled = lo.ToPtr(tt.allowCancel)
			})
			ctx := s.portalContext(s.td.customer.ID)
			svc := s.portalService()

			if tt.scheduleFirst {
				resp, err := svc.ChangePlan(ctx, s.td.sub.ID, &dto.PortalPlanChangeRequest{TargetPlanID: s.td.pro.ID})
				s.Require().NoError(err)
				s.True(resp.IsScheduled)
				s.Nil(resp.CheckoutSession, "a change at renewal is billed by the renewal invoice")
				s.Equal(s.td.starter.ID, s.currentPlanID(), "the plan changes only at the period end")
			}

			err := svc.CancelScheduledPlanChange(ctx, s.td.sub.ID)
			if tt.wantCancelErr != nil {
				s.True(tt.wantCancelErr(err), "cancel error: %v", err)
			} else {
				s.Require().NoError(err)
			}

			pending, err := s.GetStores().SubscriptionScheduleRepo.GetPendingBySubscriptionAndType(s.GetContext(), s.td.sub.ID, types.SubscriptionScheduleChangeTypePlanChange)
			s.Require().NoError(err)
			s.Equal(tt.scheduleFirst && !tt.wantCancelled, pending != nil)
		})
	}
}

func (s *SubscriptionChangeV2Suite) TestPortalChangePlan_ScheduledChangePolicy() {
	tests := []struct {
		name    string
		policy  types.ScheduledPlanChangePolicy
		wantErr func(error) bool
	}{
		{name: "cancel_first refuses a second change", policy: types.ScheduledPlanChangePolicyCancelFirst, wantErr: ierr.IsAlreadyExists},
		{name: "replace supersedes the scheduled change", policy: types.ScheduledPlanChangePolicyReplace},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			lateral := s.createPlan("Pro EU", "pro_eu")
			s.createFixedPrice(lateral.ID, "base_fee", 20)
			s.savePlanChangeConfig(func(c *domainSettings.CustomerPortalPlanChange) {
				c.Upgrade = types.PlanChangeTimingAtRenewal
				c.OnScheduledChange = tt.policy
				c.Plans = append(c.Plans, domainSettings.CustomerPortalPlanOffer{PlanID: lateral.ID, Tier: lo.ToPtr(1)})
			})
			ctx := s.portalContext(s.td.customer.ID)
			svc := s.portalService()

			_, err := svc.ChangePlan(ctx, s.td.sub.ID, &dto.PortalPlanChangeRequest{TargetPlanID: s.td.pro.ID})
			s.Require().NoError(err)

			options, err := svc.ListPlanOptions(ctx, s.td.sub.ID)
			s.Require().NoError(err)
			s.Require().NotNil(options.ScheduledChange)
			s.Equal(s.td.pro.ID, options.ScheduledChange.TargetPlanID)

			_, err = svc.ChangePlan(ctx, s.td.sub.ID, &dto.PortalPlanChangeRequest{TargetPlanID: lateral.ID})
			if tt.wantErr != nil {
				s.True(tt.wantErr(err), "error: %v", err)
				return
			}
			s.Require().NoError(err)
			replaced, err := svc.ListPlanOptions(ctx, s.td.sub.ID)
			s.Require().NoError(err)
			s.Require().NotNil(replaced.ScheduledChange)
			s.Equal(lateral.ID, replaced.ScheduledChange.TargetPlanID, "the new switch replaces the scheduled upgrade")
			s.Equal(s.td.starter.ID, s.currentPlanID())
		})
	}
}

func (s *SubscriptionChangeV2Suite) startPortalUpgradeCheckout() (string, string) {
	s.enableCheckout()
	s.savePlanChangeConfig(nil)

	resp, err := s.portalService().ChangePlan(s.portalContext(s.td.customer.ID), s.td.sub.ID, &dto.PortalPlanChangeRequest{
		TargetPlanID: s.td.pro.ID,
		Checkout:     s.portalCheckout(),
	})
	s.Require().NoError(err)
	s.Require().NotNil(resp.CheckoutSession, "a prorated upgrade with a charge is paid first")
	return resp.CheckoutSession.ID, lo.FromPtr(resp.CheckoutSession.CheckoutInvoiceID)
}

func (s *SubscriptionChangeV2Suite) TestPortalChangePlan_ChargedUpgradeWaitsForPayment() {
	ctx := s.GetContext()
	invoicesBefore := s.countInvoices()

	sessionID, invoiceID := s.startPortalUpgradeCheckout()

	s.Equal(s.td.starter.ID, s.currentPlanID(), "an unpaid upgrade is never applied")
	s.Len(s.liveLineItems(), 1)
	s.Equal(s.td.starterBase.ID, s.liveLineItems()[0].PriceID)

	draft, err := s.GetStores().InvoiceRepo.Get(ctx, invoiceID)
	s.Require().NoError(err)
	s.Equal(types.InvoiceStatusDraft, draft.InvoiceStatus)
	s.True(draft.Total.IsPositive())
	s.Equal(invoicesBefore+1, s.countInvoices())

	session, err := s.GetStores().CheckoutSessionRepo.Get(ctx, sessionID)
	s.Require().NoError(err)
	s.Equal(types.CheckoutActionChangePlan, session.Action)
	params := session.Configuration.ChangePlanParams
	s.Require().NotNil(params)
	s.Equal(s.td.starter.ID, params.FromPlanID)

	_, err = s.portalService().ChangePlan(s.portalContext(s.td.customer.ID), s.td.sub.ID, &dto.PortalPlanChangeRequest{
		TargetPlanID: s.td.pro.ID,
		Checkout:     s.portalCheckout(),
	})
	s.True(ierr.IsAlreadyExists(err), "a second payment-gated change waits for the open checkout: %v", err)
	_, err = s.portalService().PreviewPlanChange(s.portalContext(s.td.customer.ID), s.td.sub.ID, &dto.PortalPlanChangeRequest{TargetPlanID: s.td.pro.ID})
	s.True(ierr.IsAlreadyExists(err), "a preview is refused while the checkout is open: %v", err)
}

type renewingSubscriptionRepo struct {
	subscription.Repository
	renewOnLock int
	locks       int
	renew       func()
}

func (r *renewingSubscriptionRepo) GetForUpdate(ctx context.Context, id string) (*subscription.Subscription, error) {
	r.locks++
	if r.locks == r.renewOnLock {
		r.renew()
	}
	return r.Repository.GetForUpdate(ctx, id)
}

func (s *SubscriptionChangeV2Suite) TestPortalChangePlan_RenewalMidRequestNeverAppliesAnUnpaidUpgrade() {
	ctx := s.GetContext()
	s.enableCheckout()
	s.savePlanChangeConfig(nil)
	repo := s.GetStores().SubscriptionRepo
	sub := s.currentSub()
	periodStart, periodEnd := sub.CurrentPeriodStart, sub.CurrentPeriodEnd
	sub.CurrentPeriodStart = periodStart.AddDate(0, 0, -30)
	sub.CurrentPeriodEnd = periodStart
	s.Require().NoError(repo.Update(ctx, sub))

	renewing := &renewingSubscriptionRepo{Repository: repo, renewOnLock: 2, renew: func() {
		renewed := s.currentSub()
		renewed.CurrentPeriodStart, renewed.CurrentPeriodEnd = periodStart, periodEnd
		s.Require().NoError(repo.Update(ctx, renewed))
	}}
	params := s.portalParams()
	params.SubRepo = renewing
	svc := NewCustomerPortalService(params, NewCustomerService(params), nil)

	req := &dto.PortalPlanChangeRequest{TargetPlanID: s.td.pro.ID, Checkout: s.portalCheckout()}
	_, err := svc.ChangePlan(s.portalContext(s.td.customer.ID), sub.ID, req)

	s.Require().GreaterOrEqual(renewing.locks, 2, "the renewal must land between the quote and the change")
	s.True(ierr.IsVersionConflict(err), "error: %v", err)
	s.Equal(s.td.starter.ID, s.currentPlanID(), "an unpaid upgrade is never applied")
	s.Equal(0, s.countInvoices())

	retried, err := svc.ChangePlan(s.portalContext(s.td.customer.ID), sub.ID, req)
	s.Require().NoError(err)
	s.NotNil(retried.CheckoutSession, "trying again collects the payment first")
	s.Equal(s.td.starter.ID, s.currentPlanID())
}

func (s *SubscriptionChangeV2Suite) TestPortalPreviewPlanChange_ListsTheAddonsItRemoves() {
	tests := []struct {
		policy types.PlanSwitchAddonPolicy
		timing types.PlanChangeTiming
		want   []string
	}{
		{policy: types.PlanSwitchAddonPolicyRemove, timing: types.PlanChangeTimingNowProrated, want: []string{"priority_support", "extra_seats"}},
		{policy: types.PlanSwitchAddonPolicyRemove, timing: types.PlanChangeTimingAtRenewal, want: []string{"priority_support", "extra_seats"}},
		{policy: types.PlanSwitchAddonPolicyKeep, timing: types.PlanChangeTimingNowProrated},
	}
	for _, tt := range tests {
		s.Run(string(tt.policy)+" "+string(tt.timing), func() {
			s.SetupTest()
			s.savePlanChangeConfig(func(c *domainSettings.CustomerPortalPlanChange) {
				c.AddonsOnSwitch = tt.policy
				c.Upgrade = tt.timing
			})
			s.attachAddon("priority_support", 10)
			s.attachAddon("extra_seats", 5)

			preview, err := s.portalService().PreviewPlanChange(s.portalContext(s.td.customer.ID), s.td.sub.ID, &dto.PortalPlanChangeRequest{TargetPlanID: s.td.pro.ID})

			s.Require().NoError(err)
			names := lo.Map(preview.RemovedAddons, func(a *dto.PortalRemovedAddon, _ int) string { return a.Name })
			s.ElementsMatch(tt.want, names)
		})
	}
}

func (s *SubscriptionChangeV2Suite) TestPortalChangePlan_ChargedUpgradeNeedsCheckout() {
	s.enableCheckout()
	s.savePlanChangeConfig(nil)

	_, err := s.portalService().ChangePlan(s.portalContext(s.td.customer.ID), s.td.sub.ID, &dto.PortalPlanChangeRequest{TargetPlanID: s.td.pro.ID})

	s.True(ierr.IsValidation(err), "error: %v", err)
	s.Equal(s.td.starter.ID, s.currentPlanID())
	s.Equal(0, s.countInvoices())
}

func (s *SubscriptionChangeV2Suite) TestPortalChangePlan_PaidCheckoutAppliesTheChangeOnce() {
	ctx := s.GetContext()
	sessionID, invoiceID := s.startPortalUpgradeCheckout()
	draft, err := s.GetStores().InvoiceRepo.Get(ctx, invoiceID)
	s.Require().NoError(err)
	invoicesBefore := s.countInvoices()
	s.GetWebhookPublisher().(interface{ Reset() }).Reset()
	checkoutSvc := &checkoutSessionService{ServiceParams: s.portalParams()}
	webhookCtx := types.SetActor(ctx, types.Actor{Type: types.ActorTypeSystem, ID: "razorpay"}, types.SourceWebhook)

	session, err := s.GetStores().CheckoutSessionRepo.Get(ctx, sessionID)
	s.Require().NoError(err)
	subSvc := &subscriptionService{ServiceParams: s.portalParams()}
	s.Require().NoError(subSvc.applyChangePlanCheckoutParams(webhookCtx, session.Configuration.ChangePlanParams, invoiceID), "an earlier delivery applied the change and stopped before finalizing")

	s.Require().NoError(checkoutSvc.CompleteCheckoutSession(webhookCtx, sessionID, &types.CheckoutProviderResult{ProviderPaymentIntentID: "pi_plan_change"}),
		"the next delivery resumes at finalization instead of refusing its own change")
	err = checkoutSvc.CompleteCheckoutSession(webhookCtx, sessionID, &types.CheckoutProviderResult{ProviderPaymentIntentID: "pi_plan_change"})
	s.True(ierr.IsAlreadyExists(err), "a replayed completion stops at the session layer: %v", err)

	s.Equal(s.td.pro.ID, s.currentPlanID())
	live := s.liveLineItems()
	s.Require().Len(live, 1, "the second completion must not swap the plan again")
	s.Equal(s.td.proBase.ID, live[0].PriceID)

	paid, err := s.GetStores().InvoiceRepo.Get(ctx, invoiceID)
	s.Require().NoError(err)
	s.Equal(types.InvoiceStatusFinalized, paid.InvoiceStatus)
	s.Equal(types.PaymentStatusSucceeded, paid.PaymentStatus)
	invoiceItems, err := s.GetStores().InvoiceLineItemRepo.ListByInvoiceID(ctx, invoiceID)
	s.Require().NoError(err)
	for _, item := range invoiceItems {
		if item.Amount.IsPositive() && item.SubscriptionLineItemID != nil {
			persisted, getErr := s.GetStores().SubscriptionLineItemRepo.Get(ctx, *item.SubscriptionLineItemID)
			s.Require().NoError(getErr, "a paid charge must reference a persisted subscription item")
			s.Equal(lo.FromPtr(item.PriceID), persisted.PriceID)
		}
	}
	s.True(paid.Total.Equal(draft.Total), "the customer pays exactly the quoted amount")
	s.Equal(invoicesBefore, s.countInvoices(), "the paid change issues no second invoice")

	planChanged := lo.Filter(s.GetPublishedWebhooks(), func(e *types.WebhookEvent, _ int) bool {
		return e.EventName == types.WebhookEventSubscriptionPlanChanged
	})
	s.Require().Len(planChanged, 1)
}

func (s *SubscriptionChangeV2Suite) TestPortalChangePlan_UnpaidCheckoutLeavesThePlan() {
	tests := []struct {
		name   string
		reason error
	}{
		{"abandoned", nil},
		{"payment failed", errors.New("card_declined")},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			ctx := s.GetContext()
			sessionID, invoiceID := s.startPortalUpgradeCheckout()
			checkoutSvc := &checkoutSessionService{ServiceParams: s.portalParams()}
			session, err := s.GetStores().CheckoutSessionRepo.Get(ctx, sessionID)
			s.Require().NoError(err)

			s.Require().NoError(checkoutSvc.cleanupCheckoutSession(ctx, session, tt.reason, false))

			s.Equal(s.td.starter.ID, s.currentPlanID())
			s.Equal(s.td.starterBase.ID, s.liveLineItems()[0].PriceID)
			draft, err := s.GetStores().InvoiceRepo.Get(ctx, invoiceID)
			s.Require().NoError(err)
			s.Equal(types.InvoiceStatusDraft, draft.InvoiceStatus, "the unpaid draft is never finalized")
			s.NotEqual(types.StatusPublished, draft.Status, "the unpaid draft is no longer collectable")
		})
	}
}

func (s *SubscriptionChangeV2Suite) TestPortalPlanChange_HidesMarkupWithoutChangingStoredSubscription() {
	for _, timing := range []types.PlanChangeTiming{types.PlanChangeTimingNow, types.PlanChangeTimingAtRenewal, types.PlanChangeTimingNowProrated} {
		s.Run(string(timing), func() {
			s.SetupTest()
			s.enableCheckout()
			s.savePlanChangeConfig(func(c *domainSettings.CustomerPortalPlanChange) { c.Upgrade = timing })
			sub := s.currentSub()
			sub.MarkupPercent = lo.ToPtr(decimal.NewFromInt(20))
			s.Require().NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), sub))
			ctx := s.portalContext(s.td.customer.ID)

			preview, err := s.portalService().PreviewPlanChange(ctx, sub.ID, &dto.PortalPlanChangeRequest{TargetPlanID: s.td.pro.ID})
			s.Require().NoError(err)
			s.NotNil(preview)
			_, err = s.portalService().ChangePlan(ctx, sub.ID, &dto.PortalPlanChangeRequest{TargetPlanID: s.td.pro.ID, Checkout: s.portalCheckout()})
			s.Require().NoError(err)
			s.Require().NotNil(s.currentSub().MarkupPercent)
			s.True(s.currentSub().MarkupPercent.Equal(decimal.NewFromInt(20)))
		})
	}
}

func (s *SubscriptionChangeV2Suite) TestPortalChangePlan_ImmediateChangeKeepsTrialEnd() {
	ctx := s.GetContext()
	trialEnd := s.td.periodEnd
	sub, err := s.GetStores().SubscriptionRepo.Get(ctx, s.td.sub.ID)
	s.Require().NoError(err)
	sub.SubscriptionStatus = types.SubscriptionStatusTrialing
	sub.TrialStart = lo.ToPtr(s.td.periodStart)
	sub.TrialEnd = lo.ToPtr(trialEnd)
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
	s.savePlanChangeConfig(func(c *domainSettings.CustomerPortalPlanChange) { c.Upgrade = types.PlanChangeTimingNow })

	resp, err := s.portalService().ChangePlan(s.portalContext(s.td.customer.ID), s.td.sub.ID, &dto.PortalPlanChangeRequest{TargetPlanID: s.td.pro.ID})
	s.Require().NoError(err)
	s.Nil(resp.CheckoutSession, "a change with no proration settles no charge")

	got, err := s.GetStores().SubscriptionRepo.Get(ctx, s.td.sub.ID)
	s.Require().NoError(err)
	s.Equal(s.td.pro.ID, got.PlanID)
	s.Equal(types.SubscriptionStatusTrialing, got.SubscriptionStatus)
	s.Require().NotNil(got.TrialEnd)
	s.True(got.TrialEnd.Equal(trialEnd), "the trial ends when it was going to")
}

func (s *SubscriptionChangeV2Suite) TestPortalPlanOptions_MarksUpUsagePricesForCustomer() {
	ctx := s.GetContext()
	s.savePlanChangeConfig(nil)
	usage := s.createUsagePriceWithSequence(s.td.pro.ID, 1)
	sub := s.currentSub()
	sub.MarkupPercent = lo.ToPtr(decimal.NewFromInt(20))
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))

	resp, err := s.portalService().ListPlanOptions(s.portalContext(s.td.customer.ID), s.td.sub.ID)
	s.Require().NoError(err)

	pro := lo.KeyBy(resp.Options, func(o *dto.PortalPlanOption) string { return o.Plan.ID })[s.td.pro.ID]
	s.Require().NotNil(pro)
	byID := lo.KeyBy(pro.Prices, func(p *dto.PriceResponse) string { return p.ID })
	s.True(byID[s.td.proBase.ID].Amount.Equal(decimal.NewFromInt(50)), "fixed prices are not marked up")
	s.True(byID[usage.ID].Amount.Equal(decimal.NewFromFloat(1.2)),
		"usage prices show the marked-up rate, not the reseller's base: %s", byID[usage.ID].Amount)
}
