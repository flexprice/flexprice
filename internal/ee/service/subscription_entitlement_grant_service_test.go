package service

import (
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/addonassociation"
	"github.com/flexprice/flexprice/internal/domain/entitlement"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

func (s *EntitlementGrantSuite) TestSubscriptionEntitlementGrant_GetSkipsFeatureLookup() {
	s.enableEntitlementAlerts()
	fx := s.newSubGrantSubscription("api-get")
	created, err := s.entService.CreateEntitlement(s.GetContext(), subscriptionEntitlementGrantRequest(fx.sub.ID, 50, ""))
	s.Require().NoError(err)

	got, err := s.entService.GetEntitlement(s.GetContext(), created.ID)
	s.Require().NoError(err)
	s.Nil(got.Feature)
	s.Equal(types.EntitlementGrantScopeSubscription, got.GrantScope)
}

func (s *EntitlementGrantSuite) TestSubscriptionEntitlementGrant_ReadSectionShowsLedger() {
	s.enableEntitlementAlerts()
	fx := s.newSubGrantSubscription("api-read")
	created, err := s.entService.CreateEntitlement(s.GetContext(), subscriptionEntitlementGrantRequest(fx.sub.ID, 50, ""))
	s.Require().NoError(err)
	window := s.seedEvaluatedSubGrantWindow("eg-api-read", fx, fx.sub.CurrentPeriodStart, fx.sub.CurrentPeriodEnd, 50, 20)

	view, err := (&entitlementGrantService{ServiceParams: s.buildServiceParams()}).subscriptionEntitlementGrantsView(s.GetContext(), fx.sub)
	s.Require().NoError(err)
	s.Require().NotNil(view)
	s.Require().Len(view.Entitlements, 1)
	s.Equal(created.ID, view.Entitlements[0].ID)
	s.Require().NotNil(view.GrantState)
	s.Require().Len(view.GrantState.Allowances, 1)
	allowance := view.GrantState.Allowances[0]
	s.Equal(window.ID, allowance.GrantID)
	s.True(decimal.NewFromInt(30).Equal(lo.FromPtr(allowance.Remaining)), "remaining: got %s", lo.FromPtr(allowance.Remaining))
	s.True(allowance.IsActive)

	plain := s.newSubGrantSubscription("api-read-plain")
	none, err := (&entitlementGrantService{ServiceParams: s.buildServiceParams()}).subscriptionEntitlementGrantsView(s.GetContext(), plain.sub)
	s.Require().NoError(err)
	s.Nil(none, "no section without a subscription entitlement grant")
}

func (s *EntitlementGrantSuite) TestSubscriptionEntitlementGrant_RefusesPlanChangesThatBreakIt() {
	s.enableEntitlementAlerts()
	fx := s.newSubGrantSubscription("api-plan")
	_, err := s.entService.CreateEntitlement(s.GetContext(), subscriptionEntitlementGrantRequest(fx.sub.ID, 50, ""))
	s.Require().NoError(err)
	ctx := s.GetContext()

	// A feature entitlement grant on the plan reaches the subscription.
	f := s.simpleFeature("feat-api-plan", fx.callsMeter)
	_, err = s.entService.CreateEntitlement(ctx, dto.CreateEntitlementRequest{
		PlanID:      fx.sub.PlanID,
		FeatureID:   f.ID,
		FeatureType: types.FeatureTypeMetered,
		UsageLimit:  lo.ToPtr(int64(100)),
	})
	s.Require().Error(err)
	s.Contains(err.Error(), "feature entitlement grants")

	planPrice := func(id string, model types.BillingModel, period types.BillingPeriod) *price.Price {
		return &price.Price{
			ID: id, Amount: decimal.NewFromInt(1), Currency: "usd", Type: types.PRICE_TYPE_USAGE,
			BillingModel: model, BillingPeriod: period, BillingPeriodCount: 1, MeterID: fx.callsMeter,
			EntityType: types.PRICE_ENTITY_TYPE_PLAN, EntityID: fx.sub.PlanID,
		}
	}
	guard := &priceService{ServiceParams: s.buildServiceParams()}

	// A tiered usage price on the plan lands on the subscription.
	tiered := planPrice("price-api-plan-tiered", types.BILLING_MODEL_TIERED, fx.sub.BillingPeriod)
	err = guard.validateNewPriceSubscriptionEntitlementGrant(ctx, tiered)
	s.Require().Error(err)
	s.Contains(err.Error(), "tiered")

	// A price on another billing period never lands on this subscription.
	other := lo.Ternary(fx.sub.BillingPeriod == types.BILLING_PERIOD_ANNUAL, types.BILLING_PERIOD_MONTHLY, types.BILLING_PERIOD_ANNUAL)
	s.NoError(guard.validateNewPriceSubscriptionEntitlementGrant(ctx,
		planPrice("price-api-plan-other", types.BILLING_MODEL_TIERED, other)))
}

// Bulk price create runs the same guard as a single create.
func (s *EntitlementGrantSuite) TestSubscriptionEntitlementGrantGuard_BulkPriceCreate() {
	s.enableEntitlementAlerts()
	fx := s.newSubGrantSubscription("api-bulk-price")
	_, err := s.entService.CreateEntitlement(s.GetContext(), subscriptionEntitlementGrantRequest(fx.sub.ID, 50, ""))
	s.Require().NoError(err)

	_, err = NewPriceService(s.buildServiceParams()).CreateBulkPrice(s.GetContext(), dto.CreateBulkPriceRequest{
		Items: []dto.CreatePriceRequest{{
			Currency:           "usd",
			EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
			EntityID:           fx.sub.PlanID,
			Type:               types.PRICE_TYPE_USAGE,
			MeterID:            fx.callsMeter,
			BillingPeriod:      fx.sub.BillingPeriod,
			BillingPeriodCount: 1,
			BillingModel:       types.BILLING_MODEL_TIERED,
			TierMode:           types.BILLING_TIER_SLAB,
			InvoiceCadence:     types.InvoiceCadenceArrear,
			Tiers: []dto.CreatePriceTier{
				{UpTo: lo.ToPtr(uint64(10)), UnitAmount: decimal.NewFromInt(2)},
				{UnitAmount: decimal.NewFromInt(1)},
			},
		}},
	})
	s.Require().Error(err)
	s.Contains(err.Error(), "tiered")
}

func (s *SubscriptionServiceSuite) enableSubscriptionGrants() {
	ctx := s.GetContext()
	cfg := s.GetConfig()
	prev := cfg.UsageAlerts
	cfg.UsageAlerts.Enabled = true
	cfg.UsageAlerts.EntitlementAlertsEnabled = true
	s.T().Cleanup(func() { cfg.UsageAlerts = prev })
	s.Require().NoError(s.GetStores().SettingsRepo.Create(ctx, &settings.Setting{
		ID:            types.GenerateUUIDWithPrefix("setting"),
		Key:           types.SettingKeyEntitlementAlertConfig,
		Value:         map[string]interface{}{"alert_enabled": true},
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}))

}

// The test DB has no real transactions, so this checks the refusal; Postgres rolls the subscription back.
func (s *SubscriptionServiceSuite) TestCreateSubscription_RefusesIncompatibleSubscriptionEntitlementGrant() {
	ctx := s.GetContext()
	s.enableSubscriptionGrants()
	// The test plan carries a tiered usage price, which a subscription entitlement grant cannot cover.
	_, err := s.service.CreateSubscription(ctx, dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		SubscriptionEntitlementGrants: []dto.CreateSubscriptionEntitlementGrantRequest{{
			GrantQuota:        lo.ToPtr(decimal.NewFromInt(50)),
			GrantDurationUnit: types.EntitlementGrantDurationUnitSubscriptionPeriod,
		}},
	})
	s.Require().Error(err)
	s.Contains(err.Error(), "tiered")
}

func (s *SubscriptionServiceSuite) TestCreateSubscription_RefusesGrantsWithCommitments() {
	_, err := s.service.CreateSubscription(s.GetContext(), dto.CreateSubscriptionRequest{
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		StartDate:          lo.ToPtr(s.testData.now),
		Currency:           "usd",
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCycle:       types.BillingCycleAnniversary,
		SubscriptionEntitlementGrants: []dto.CreateSubscriptionEntitlementGrantRequest{{
			GrantQuota:        lo.ToPtr(decimal.NewFromInt(50)),
			GrantDurationUnit: types.EntitlementGrantDurationUnitSubscriptionPeriod,
		}},
		Commitments: []dto.CreateCommitmentRequest{{}},
	})
	s.Require().Error(err)
	s.Contains(err.Error(), "cannot be combined with commitments")
}

func (s *SubscriptionServiceSuite) TestLatestSubscriptionGrantFollowsCompatiblePlanPrices() {
	ctx := s.GetContext()
	s.enableSubscriptionGrants()
	plan := s.seedUsageOnlyPlan(types.GenerateUUID())
	req := s.checkoutCreateRequest(plan.ID)
	req.Checkout = nil
	req.PricingMode = types.SubscriptionPricingLatest
	req.SubscriptionEntitlementGrants = []dto.CreateSubscriptionEntitlementGrantRequest{{
		GrantQuota:        lo.ToPtr(decimal.NewFromInt(50)),
		GrantDurationUnit: types.EntitlementGrantDurationUnitSubscriptionPeriod,
	}}
	sub, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)
	grants, err := s.GetStores().EntitlementRepo.List(ctx, subscriptionEntitlementGrantConfigFilter(sub.ID))
	s.Require().NoError(err)
	s.Require().Len(grants, 1)
	s.True(grants[0].GrantQuota.Equal(decimal.NewFromInt(50)))
	lines, err := s.GetStores().SubscriptionLineItemRepo.ListBySubscription(ctx, sub.Subscription)
	s.Require().NoError(err)
	s.Require().Len(lines, 1)
	s.Equal("price_"+plan.ID, lines[0].PriceID)

	prices := NewPriceService(s.service.(*subscriptionService).ServiceParams)
	change := tieredGrantPlanPrice(plan.ID, lines[0].MeterID)
	_, err = prices.CreatePrice(ctx, change)
	s.Require().ErrorContains(err, "tiered")
	change.BillingPeriodCount = 3
	_, err = prices.CreatePrice(ctx, change)
	s.Require().NoError(err)
	lines, err = s.GetStores().SubscriptionLineItemRepo.ListBySubscription(ctx, sub.Subscription)
	s.Require().NoError(err)
	s.Require().Len(lines, 1)
}

func tieredGrantPlanPrice(planID, meterID string) dto.CreatePriceRequest {
	return dto.CreatePriceRequest{
		Currency: "usd", EntityType: types.PRICE_ENTITY_TYPE_PLAN, EntityID: planID,
		Type: types.PRICE_TYPE_USAGE, MeterID: meterID,
		BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1,
		BillingModel: types.BILLING_MODEL_TIERED, TierMode: types.BILLING_TIER_SLAB,
		InvoiceCadence: types.InvoiceCadenceArrear,
		Tiers: []dto.CreatePriceTier{
			{UpTo: lo.ToPtr(uint64(10)), UnitAmount: decimal.NewFromInt(2)},
			{UnitAmount: decimal.NewFromInt(1)},
		},
	}
}

func (s *SubscriptionServiceSuite) TestLatestGrantPricePublicationUsesCoveredCycles() {
	ctx := s.GetContext()
	s.enableSubscriptionGrants()
	prices := NewPriceService(s.service.(*subscriptionService).ServiceParams)
	march := time.Date(clock.Now().Year()+1, time.March, 1, 0, 0, 0, 0, time.UTC)
	april := march.AddDate(0, 1, 0)

	for _, tc := range []struct {
		name                      string
		start                     time.Time
		end                       *time.Time
		priceFirst, bulk, wantErr bool
	}{
		{"publication before grant creation", april, nil, true, false, false},
		{"publication after grant creation", april, nil, false, false, false},
		{"bulk publication after grant creation", april, nil, false, true, false},
		{"price ends at grant cycle start", march.AddDate(0, -1, 0), &march, false, false, false},
		{"price overlaps last covered cycle", april.Add(-time.Second), nil, false, false, true},
		{"bulk price overlaps last covered cycle", april.Add(-time.Second), nil, false, true, true},
	} {
		s.Run(tc.name, func() {
			plan := s.seedUsageOnlyPlan(types.GenerateUUID())
			change := tieredGrantPlanPrice(plan.ID, s.testData.meters.apiCalls.ID)
			change.StartDate, change.EndDate = &tc.start, tc.end
			if tc.priceFirst {
				_, err := prices.CreatePrice(ctx, change)
				s.Require().NoError(err)
			}

			req := s.checkoutCreateRequest(plan.ID)
			req.Checkout = nil
			req.PricingMode = types.SubscriptionPricingLatest
			req.BillingCycle = types.BillingCycleCalendar
			req.SubscriptionEntitlementGrants = []dto.CreateSubscriptionEntitlementGrantRequest{{
				GrantQuota:        lo.ToPtr(decimal.NewFromInt(50)),
				GrantDurationUnit: types.EntitlementGrantDurationUnitSubscriptionPeriod,
				StartDate:         &march,
				EndDate:           lo.ToPtr(march.AddDate(0, 0, 14)),
			}}
			_, err := s.service.CreateSubscription(ctx, req)
			s.Require().NoError(err)
			if tc.priceFirst {
				return
			}

			if tc.bulk {
				_, err = prices.CreateBulkPrice(ctx, dto.CreateBulkPriceRequest{Items: []dto.CreatePriceRequest{change}})
			} else {
				_, err = prices.CreatePrice(ctx, change)
			}
			if tc.wantErr {
				s.Require().ErrorContains(err, "tiered")
				return
			}
			s.Require().NoError(err)
		})
	}
}

func (s *SubscriptionServiceSuite) TestLatestDraftGrantChecksActivatedSchedule() {
	ctx := s.GetContext()
	s.enableSubscriptionGrants()
	start := clock.Now().UTC().Truncate(time.Second)
	earlier := start.AddDate(0, 0, -7)
	grant := dto.CreateSubscriptionEntitlementGrantRequest{
		GrantQuota:        lo.ToPtr(decimal.NewFromInt(50)),
		GrantDurationUnit: types.EntitlementGrantDurationUnitSubscriptionPeriod,
		StartDate:         &earlier,
	}
	for _, tc := range []struct {
		name       string
		grantFirst bool
	}{
		{"activation sees the existing grant", true},
		{"grant creation sees the completed activation", false},
	} {
		s.Run(tc.name, func() {
			plan := s.seedUsageOnlyPlan(types.GenerateUUID())
			flat, err := s.GetStores().PriceRepo.Get(ctx, "price_"+plan.ID)
			s.Require().NoError(err)
			previous := flat.CopyWith(ctx, nil)
			previous.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE)
			previous.BillingModel = types.BILLING_MODEL_TIERED
			previous.TierMode = types.BILLING_TIER_SLAB
			previous.StartDate = &earlier
			previous.EndDate = &start
			s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, previous))
			flat = flat.CopyWith(ctx, nil)
			flat.StartDate = &start
			s.Require().NoError(s.GetStores().PriceRepo.Update(ctx, flat, false))

			req := s.checkoutCreateRequest(plan.ID)
			req.Checkout = nil
			req.PricingMode = types.SubscriptionPricingLatest
			req.SubscriptionStatus = types.SubscriptionStatusDraft
			req.StartDate = &start
			if tc.grantFirst {
				req.SubscriptionEntitlementGrants = []dto.CreateSubscriptionEntitlementGrantRequest{grant}
			}
			draft, err := s.service.CreateSubscription(ctx, req)
			s.Require().NoError(err)
			_, err = s.service.ActivateDraftSubscription(ctx, draft.ID, dto.ActivateDraftSubscriptionRequest{StartDate: &earlier})
			if tc.grantFirst {
				s.Require().ErrorContains(err, "tiered")
				saved, err := s.GetStores().SubscriptionRepo.Get(ctx, draft.ID)
				s.Require().NoError(err)
				s.Equal(types.SubscriptionStatusDraft, saved.SubscriptionStatus)
				s.True(saved.StartDate.Equal(start))
				s.Nil(saved.ActivatedAt)
				s.Empty(s.invoicesForSubscription(draft.ID))
				_, err = s.service.ActivateDraftSubscription(ctx, draft.ID, dto.ActivateDraftSubscriptionRequest{StartDate: &start})
				s.Require().NoError(err)
				return
			}
			s.Require().NoError(err)
			// The grant request loaded the draft before activation acquired the subscription lock.
			svc := NewEntitlementService(s.service.(*subscriptionService).ServiceParams)
			_, err = svc.CreateSubscriptionEntitlementGrant(ctx, grant.ToCreateEntitlementRequest(draft.ID), draft.Subscription)
			s.Require().ErrorContains(err, "tiered")
			configs, err := s.GetStores().EntitlementRepo.List(ctx, subscriptionEntitlementGrantConfigFilter(draft.ID))
			s.Require().NoError(err)
			s.Empty(configs)
		})
	}
}

func (s *SubscriptionServiceSuite) TestLatestScheduledGrantMustFitEveryCoveredPeriod() {
	ctx := s.GetContext()
	s.enableSubscriptionGrants()
	march := time.Date(2028, time.March, 1, 0, 0, 0, 0, time.UTC)
	april := march.AddDate(0, 1, 0)
	may := march.AddDate(0, 2, 0)
	june := march.AddDate(0, 3, 0)

	for _, tc := range []struct {
		name                      string
		days                      int
		grantEnd, subscriptionEnd *time.Time
		wantErr                   bool
	}{
		{"ends exactly before April", 30, &april, nil, false},
		{"April equals the window", 30, &may, nil, true},
		{"shorter interior month between two 31-day months", 30, &june, nil, true},
		{"ends inside a full March cycle", 30, lo.ToPtr(march.AddDate(0, 0, 10)), nil, false},
		{"subscription ends seven days into April", 7, nil, lo.ToPtr(april.AddDate(0, 0, 7)), true},
		{"subscription ends after grant coverage", 30, &april, lo.ToPtr(april.AddDate(0, 0, 7)), false},
		{"open-ended eventually meets a 28-day February", 28, nil, nil, true},
		{"open-ended shorter than every month", 27, nil, nil, false},
	} {
		s.Run(tc.name, func() {
			plan := s.seedUsageOnlyPlan(types.GenerateUUID())
			req := s.checkoutCreateRequest(plan.ID)
			req.Checkout = nil
			req.PricingMode = types.SubscriptionPricingLatest
			req.SubscriptionStatus = types.SubscriptionStatusDraft
			req.BillingCycle = types.BillingCycleCalendar
			req.StartDate = lo.ToPtr(march.AddDate(0, 0, -2))
			req.EndDate = tc.subscriptionEnd
			req.SubscriptionEntitlementGrants = []dto.CreateSubscriptionEntitlementGrantRequest{{
				GrantQuota:         lo.ToPtr(decimal.NewFromInt(50)),
				GrantDurationUnit:  types.EntitlementGrantDurationUnitDay,
				GrantDurationValue: &tc.days,
				StartDate:          &march,
				EndDate:            tc.grantEnd,
			}}

			_, err := s.service.CreateSubscription(ctx, req)
			if tc.wantErr {
				s.Require().ErrorContains(err, "grant window")
				return
			}
			s.Require().NoError(err)
		})
	}
}

func (s *SubscriptionServiceSuite) TestLatestDraftGrantWindowMustFitNewPeriod() {
	ctx := s.GetContext()
	s.enableSubscriptionGrants()
	plan := s.seedUsageOnlyPlan(types.GenerateUUID())
	march := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	february := march.AddDate(0, -1, 0)
	req := s.checkoutCreateRequest(plan.ID)
	req.Checkout = nil
	req.PricingMode = types.SubscriptionPricingLatest
	req.SubscriptionStatus = types.SubscriptionStatusDraft
	req.StartDate = &march
	req.SubscriptionEntitlementGrants = []dto.CreateSubscriptionEntitlementGrantRequest{{
		GrantQuota:         lo.ToPtr(decimal.NewFromInt(50)),
		GrantDurationUnit:  types.EntitlementGrantDurationUnitDay,
		GrantDurationValue: lo.ToPtr(30),
		StartDate:          &february,
		EndDate:            lo.ToPtr(march.AddDate(0, 1, 0)),
	}}
	draft, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)

	// A checkout can complete from this draft without changing its start date.
	shortEnd := march.AddDate(0, 0, 29)
	_, err = s.service.UpdateSubscription(ctx, draft.ID, dto.UpdateSubscriptionRequest{CancelAt: &shortEnd})
	s.Require().ErrorContains(err, "grant window")

	_, err = s.service.ActivateDraftSubscription(ctx, draft.ID, dto.ActivateDraftSubscriptionRequest{StartDate: &february})
	s.Require().ErrorContains(err, "grant window")
	saved, err := s.GetStores().SubscriptionRepo.Get(ctx, draft.ID)
	s.Require().NoError(err)
	s.Equal(types.SubscriptionStatusDraft, saved.SubscriptionStatus)
	s.Nil(saved.EndDate)
	s.True(saved.StartDate.Equal(march))
}

func (s *SubscriptionServiceSuite) TestLatestDraftGrantChecksOnlyCoveredPeriods() {
	ctx := s.GetContext()
	s.enableSubscriptionGrants()
	march := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	opening := march.AddDate(0, 0, -2)
	april := march.AddDate(0, 1, 0)

	for _, tc := range []struct {
		name               string
		days               int
		tierStart, tierEnd time.Time
		wantErr            string
	}{
		{"seven day grant starts after the short February opening", 7, time.Time{}, time.Time{}, ""},
		{"tiered price ends exactly when the first grant period starts", 0, opening, march, ""},
		{"tiered price enters the first grant period", 0, opening, march.Add(time.Hour), "tiered"},
		{"tiered price starts when grant coverage ends", 0, april, april.AddDate(0, 1, 0), ""},
		{"scheduled price overlaps the end of the grant period", 0, april.Add(-time.Hour), april.AddDate(0, 1, 0), "tiered"},
	} {
		s.Run(tc.name, func() {
			plan := s.seedUsageOnlyPlan(types.GenerateUUID())
			grant := dto.CreateSubscriptionEntitlementGrantRequest{
				GrantQuota:        lo.ToPtr(decimal.NewFromInt(50)),
				GrantDurationUnit: types.EntitlementGrantDurationUnitSubscriptionPeriod,
				StartDate:         &march,
				EndDate:           &april,
			}
			if tc.days > 0 {
				grant.GrantDurationUnit = types.EntitlementGrantDurationUnitDay
				grant.GrantDurationValue = &tc.days
			}

			req := s.checkoutCreateRequest(plan.ID)
			req.Checkout = nil
			req.PricingMode = types.SubscriptionPricingLatest
			req.SubscriptionStatus = types.SubscriptionStatusDraft
			req.BillingCycle = types.BillingCycleCalendar
			req.StartDate = &march
			req.SubscriptionEntitlementGrants = []dto.CreateSubscriptionEntitlementGrantRequest{grant}
			draft, err := s.service.CreateSubscription(ctx, req)
			s.Require().NoError(err)

			if !tc.tierEnd.IsZero() {
				flat, err := s.GetStores().PriceRepo.Get(ctx, "price_"+plan.ID)
				s.Require().NoError(err)
				tier := flat.CopyWith(ctx, nil)
				tier.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE)
				tier.BillingModel = types.BILLING_MODEL_TIERED
				tier.TierMode = types.BILLING_TIER_SLAB
				tier.StartDate = &tc.tierStart
				tier.EndDate = &tc.tierEnd
				s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, tier))
			}

			_, err = s.service.ActivateDraftSubscription(ctx, draft.ID, dto.ActivateDraftSubscriptionRequest{StartDate: &opening})
			if tc.wantErr != "" {
				s.Require().ErrorContains(err, tc.wantErr)
				return
			}
			s.Require().NoError(err)
			active, err := s.GetStores().SubscriptionRepo.Get(ctx, draft.ID)
			s.Require().NoError(err)
			s.Equal(types.SubscriptionStatusActive, active.SubscriptionStatus)
			s.True(active.CurrentPeriodEnd.Equal(march))
		})
	}
}

func (s *SubscriptionServiceSuite) TestLatestPricePublicationKeepsAlreadyEarnedGrantInCurrentCycle() {
	ctx := s.GetContext()
	s.enableSubscriptionGrants()
	plan := s.seedUsageOnlyPlan(types.GenerateUUID())
	start := clock.Now().UTC().Truncate(time.Second).AddDate(0, 0, -5)

	req := s.checkoutCreateRequest(plan.ID)
	req.Checkout = nil
	req.StartDate = &start
	req.PricingMode = types.SubscriptionPricingLatest
	req.SubscriptionEntitlementGrants = []dto.CreateSubscriptionEntitlementGrantRequest{{
		GrantQuota:        lo.ToPtr(decimal.NewFromInt(50)),
		GrantDurationUnit: types.EntitlementGrantDurationUnitSubscriptionPeriod,
		StartDate:         &start,
		EndDate:           lo.ToPtr(start.AddDate(0, 0, 2)),
	}}
	sub, err := s.service.CreateSubscription(ctx, req)
	s.Require().NoError(err)

	prices := NewPriceService(s.service.(*subscriptionService).ServiceParams)
	change := tieredGrantPlanPrice(plan.ID, s.testData.meters.apiCalls.ID)
	_, err = prices.CreatePrice(ctx, change)
	s.Require().ErrorContains(err, "tiered")

	change.StartDate = &sub.CurrentPeriodEnd
	_, err = prices.CreatePrice(ctx, change)
	s.Require().NoError(err)
}

func (s *SubscriptionServiceSuite) TestLatestGrantTermExtensionRechecksPublishedRates() {
	ctx := s.GetContext()
	s.enableSubscriptionGrants()
	params := s.service.(*subscriptionService).ServiceParams
	prices := NewPriceService(params)
	schedules := NewSubscriptionScheduleService(params, NewSubscriptionChangeService(params))

	for _, tc := range []struct {
		name                          string
		scheduled, extend, compatible bool
	}{
		{"clear cancellation", false, false, false},
		{"move cancellation beyond a new rate", false, true, false},
		{"cancel scheduled cancellation", true, false, false},
		{"clear cancellation with compatible rates", false, false, true},
		{"restore compatible scheduled cancellation", true, false, true},
	} {
		s.Run(tc.name, func() {
			plan := s.seedUsageOnlyPlan(types.GenerateUUID())
			req := s.checkoutCreateRequest(plan.ID)
			req.Checkout = nil
			req.PricingMode = types.SubscriptionPricingLatest
			req.SubscriptionEntitlementGrants = []dto.CreateSubscriptionEntitlementGrantRequest{{
				GrantQuota:        lo.ToPtr(decimal.NewFromInt(50)),
				GrantDurationUnit: types.EntitlementGrantDurationUnitSubscriptionPeriod,
			}}
			sub, err := s.service.CreateSubscription(ctx, req)
			s.Require().NoError(err)
			end := sub.CurrentPeriodStart.AddDate(0, 0, 10)
			if tc.scheduled {
				_, err = s.service.CancelSubscription(ctx, sub.ID, &dto.CancelSubscriptionRequest{
					CancellationType: types.CancellationTypeScheduledDate, CancelAt: &end, Reason: "scheduled",
				})
			} else {
				_, err = s.service.UpdateSubscription(ctx, sub.ID, dto.UpdateSubscriptionRequest{CancelAt: &end})
			}
			s.Require().NoError(err)

			if !tc.compatible {
				change := tieredGrantPlanPrice(plan.ID, s.testData.meters.apiCalls.ID)
				change.StartDate = &end
				_, err = prices.CreatePrice(ctx, change)
				s.Require().NoError(err)
			}

			switch {
			case tc.scheduled:
				err = schedules.CancelBySubscriptionAndType(ctx, sub.ID, types.SubscriptionScheduleChangeTypeCancellation)
			case tc.extend:
				_, err = s.service.UpdateSubscription(ctx, sub.ID, dto.UpdateSubscriptionRequest{CancelAt: lo.ToPtr(end.AddDate(0, 0, 1))})
			default:
				_, err = s.service.UpdateSubscription(ctx, sub.ID, dto.UpdateSubscriptionRequest{CancelAtPeriodEnd: lo.ToPtr(false)})
			}
			if tc.compatible {
				s.Require().NoError(err)
			} else {
				s.Require().ErrorContains(err, "tiered")
			}

			saved, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
			s.Require().NoError(err)
			if tc.compatible {
				s.Nil(saved.EndDate)
				s.True(saved.CurrentPeriodEnd.Equal(sub.CurrentPeriodEnd))
				return
			}
			s.True(lo.FromPtr(saved.EndDate).Equal(end))
			s.True(lo.FromPtr(saved.CancelAt).Equal(end))
			s.True(saved.CurrentPeriodEnd.Equal(end))
			if tc.scheduled {
				pending, err := schedules.GetPendingBySubscriptionAndType(ctx, sub.ID, types.SubscriptionScheduleChangeTypeCancellation)
				s.Require().NoError(err)
				s.Require().NotNil(pending)
			}
		})
	}
}

func (s *SubscriptionServiceSuite) TestLatestGrantMultiDayBillingBoundaries() {
	start := time.Date(2027, time.March, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name                  string
		period                types.BillingPeriod
		firstDays, windowDays int
	}{
		{"two days", types.BILLING_PERIOD_DAILY, 2, 1},
		{"two weeks starting on Monday", types.BILLING_PERIOD_WEEKLY, 14, 7},
	} {
		s.Run(tc.name, func() {
			anchor := types.CalculateCalendarBillingAnchor(start, tc.period, "UTC")
			sub := &subscription.Subscription{
				PricingMode: types.SubscriptionPricingLatest,
				StartDate:   start, CurrentPeriodStart: start, BillingAnchor: anchor, BillingPeriod: tc.period,
				BillingPeriodCount: 2, Timezone: "UTC", BillingCycle: types.BillingCycleCalendar,
			}
			end, err := types.NextBillingDate(&types.NextBillingDateParams{
				CurrentPeriodStart: start, BillingAnchor: anchor, Period: tc.period, Unit: 2, Timezone: "UTC",
			})
			s.Require().NoError(err)
			sub.CurrentPeriodEnd = end
			s.Require().True(end.Equal(start.Truncate(24*time.Hour).AddDate(0, 0, tc.firstDays)))

			grant := &entitlement.Entitlement{GrantDurationUnit: types.EntitlementGrantDurationUnitDay, GrantDurationValue: &tc.windowDays, EndDate: &anchor}
			periods, err := latestGrantPeriods(sub, []*entitlement.Entitlement{grant})
			s.Require().NoError(err)
			s.Require().Equal([]types.Period{{Start: start, End: end}}, periods)

			grant.GrantDurationUnit = types.EntitlementGrantDurationUnitSubscriptionPeriod
			grant.GrantDurationValue = nil
			periods, err = latestGrantPeriods(sub, []*entitlement.Entitlement{grant})
			s.Require().NoError(err)
			s.True(overlapsGrantPeriod(periods, anchor.Add(time.Hour), time.Time{}))
			s.False(overlapsGrantPeriod(periods, end, time.Time{}))

			grant.StartDate = &end
			grant.EndDate = lo.ToPtr(end.Add(time.Hour))
			next := end.AddDate(0, 0, tc.firstDays)
			periods, err = latestGrantPeriods(sub, []*entitlement.Entitlement{grant})
			s.Require().NoError(err)
			s.Equal([]types.Period{{Start: end, End: next}}, periods)
		})
	}
}

func (s *SubscriptionServiceSuite) TestLatestGrantAndFixedTermExtensionBothOrders() {
	ctx := s.GetContext()
	s.enableSubscriptionGrants()
	params := s.service.(*subscriptionService).ServiceParams
	end := clock.Now().Truncate(time.Second).AddDate(0, 0, 10)
	later := end.AddDate(0, 0, 1)
	grant := dto.CreateSubscriptionEntitlementGrantRequest{
		GrantQuota:        lo.ToPtr(decimal.NewFromInt(50)),
		GrantDurationUnit: types.EntitlementGrantDurationUnitSubscriptionPeriod,
	}
	for _, tc := range []struct {
		name       string
		grantFirst bool
	}{
		{"scheduled date extends a finite subscription", true},
		{"grant request read the old end before extension", false},
	} {
		s.Run(tc.name, func() {
			plan := s.seedUsageOnlyPlan(types.GenerateUUID())
			req := s.checkoutCreateRequest(plan.ID)
			req.Checkout = nil
			req.PricingMode = types.SubscriptionPricingLatest
			req.EndDate = &end
			if tc.grantFirst {
				req.SubscriptionEntitlementGrants = []dto.CreateSubscriptionEntitlementGrantRequest{grant}
			}
			sub, err := s.service.CreateSubscription(ctx, req)
			s.Require().NoError(err)

			change := tieredGrantPlanPrice(plan.ID, s.testData.meters.apiCalls.ID)
			change.StartDate = &end
			_, err = NewPriceService(params).CreatePrice(ctx, change)
			s.Require().NoError(err)

			_, err = s.service.CancelSubscription(ctx, sub.ID, &dto.CancelSubscriptionRequest{
				CancellationType: types.CancellationTypeScheduledDate, CancelAt: &later, Reason: "scheduled",
			})
			if tc.grantFirst {
				s.Require().ErrorContains(err, "tiered")
				saved, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
				s.Require().NoError(err)
				s.True(lo.FromPtr(saved.EndDate).Equal(end))
				s.Nil(saved.CancelAt)
				return
			}

			s.Require().NoError(err)
			svc := NewEntitlementService(params)
			_, err = svc.CreateSubscriptionEntitlementGrant(ctx, grant.ToCreateEntitlementRequest(sub.ID), sub.Subscription)
			s.Require().ErrorContains(err, "tiered")
		})
	}
}

func (s *EntitlementGrantSuite) TestGrantEligibilityOnlyLoadsAffectedSubscriptions() {
	s.enableEntitlementAlerts()
	ctx := s.GetContext()
	target := s.newSubGrantSubscription("target").sub
	other := s.newSubGrantSubscription("other").sub
	for _, sub := range []*subscription.Subscription{target, other} {
		_, err := s.entService.CreateEntitlement(ctx, subscriptionEntitlementGrantRequest(sub.ID, 50, ""))
		s.Require().NoError(err)
	}

	assoc := &addonassociation.AddonAssociation{
		ID:            "assoc-target",
		EnvironmentID: types.GetEnvironmentID(ctx),
		EntityID:      target.ID,
		EntityType:    types.AddonAssociationEntityTypeSubscription,
		AddonID:       "addon-target",
		StartDate:     &target.StartDate,
		AddonStatus:   types.AddonStatusActive,
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().AddonAssociationRepo.Create(ctx, assoc))

	grants := &entitlementGrantService{ServiceParams: s.buildServiceParams()}
	for _, tc := range []struct {
		owner types.EntitlementEntityType
		id    string
	}{
		{types.ENTITLEMENT_ENTITY_TYPE_PLAN, target.PlanID},
		{types.ENTITLEMENT_ENTITY_TYPE_ADDON, assoc.AddonID},
	} {
		s.Run(string(tc.owner), func() {
			subs, configs, err := grants.subscriptionsWithSubscriptionScopedEntitlementOn(ctx, tc.owner, tc.id)
			s.Require().NoError(err)
			s.Require().Len(subs, 1)
			s.Equal(target.ID, subs[0].ID)
			s.Len(configs[target.ID], 1)
			s.NotContains(configs, other.ID)
		})
	}
}
