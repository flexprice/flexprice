package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/coupon"
	"github.com/flexprice/flexprice/internal/domain/coupon_association"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/entitlement"
	"github.com/flexprice/flexprice/internal/domain/entitlementgrant"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/feature"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/usageanalytics"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

// UsageAnalyticsSuite runs the usage breakdown over in-memory stores, with the in-memory reference
// standing in for ClickHouse, and checks it against billing on the same data.
type UsageAnalyticsSuite struct {
	testutil.BaseServiceTestSuite
	params  ServiceParams
	svc     UsageAnalyticsService
	billing BillingService
	parent  *subscription.Subscription
	child   *subscription.Subscription
}

func TestUsageAnalytics(t *testing.T) {
	suite.Run(t, new(UsageAnalyticsSuite))
}

var (
	queryOct1  = time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	queryOct15 = time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)
	queryNov1  = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
)

func (s *UsageAnalyticsSuite) GetContext() context.Context {
	return types.SetEnvironmentID(s.BaseServiceTestSuite.GetContext(), "env_cost")
}

func (s *UsageAnalyticsSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.BaseServiceTestSuite.ClearStores()
	stores := s.GetStores()
	s.params = ServiceParams{
		Logger:                   s.GetLogger(),
		Config:                   s.GetConfig(),
		DB:                       s.GetDB(),
		SubRepo:                  stores.SubscriptionRepo,
		SubscriptionLineItemRepo: stores.SubscriptionLineItemRepo,
		SubscriptionPhaseRepo:    stores.SubscriptionPhaseRepo,
		SubScheduleRepo:          stores.SubscriptionScheduleRepo,
		PlanRepo:                 stores.PlanRepo,
		PriceRepo:                stores.PriceRepo,
		PriceUnitRepo:            stores.PriceUnitRepo,
		EventRepo:                stores.EventRepo,
		MeterRepo:                stores.MeterRepo,
		MeterUsageRepo:           stores.MeterUsageRepo,
		CustomerRepo:             stores.CustomerRepo,
		InvoiceRepo:              stores.InvoiceRepo,
		InvoiceLineItemRepo:      stores.InvoiceLineItemRepo,
		EntitlementRepo:          stores.EntitlementRepo,
		EntitlementGrantRepo:     stores.EntitlementGrantRepo,
		EnvironmentRepo:          stores.EnvironmentRepo,
		FeatureRepo:              stores.FeatureRepo,
		AddonAssociationRepo:     stores.AddonAssociationRepo,
		TenantRepo:               stores.TenantRepo,
		WalletRepo:               stores.WalletRepo,
		CouponRepo:               stores.CouponRepo,
		CouponAssociationRepo:    stores.CouponAssociationRepo,
		CouponApplicationRepo:    stores.CouponApplicationRepo,
		TaxRateRepo:              stores.TaxRateRepo,
		TaxAppliedRepo:           stores.TaxAppliedRepo,
		TaxAssociationRepo:       stores.TaxAssociationRepo,
		CreditGrantRepo:          stores.CreditGrantRepo,
		SettingsRepo:             stores.SettingsRepo,
		CommitmentRepo:           stores.CommitmentRepo,
		BillingTermRepo:          stores.BillingTermRepo,
		BillingInstalmentRepo:    stores.BillingInstalmentRepo,
		AlertLogsRepo:            stores.AlertLogsRepo,
		EventPublisher:           s.GetPublisher(),
		WebhookPublisher:         s.GetWebhookPublisher(),
		ProrationCalculator:      s.GetCalculator(),
	}
	usage := stores.MeterUsageRepo.(*testutil.InMemoryMeterUsageStore)
	s.params.UsageAnalyticsRepo = testutil.NewInMemoryUsageAnalyticsStore(usage)
	s.svc = NewUsageAnalyticsService(s.params, &testutil.InMemoryRollupConfigStore{})
	s.billing = NewBillingService(s.params)
	s.seed()
}

// seed builds a parent (acme) with one inherited child (acme_child) on a monthly plan:
// tokens (SUM, price change on Oct 15), calls (COUNT), scaled (SUM_WITH_MULTIPLIER), tiered (excluded).
func (s *UsageAnalyticsSuite) seed() {
	ctx := s.GetContext()
	st := s.GetStores()
	base := func() types.BaseModel { return types.GetDefaultBaseModel(ctx) }

	for _, c := range []*customer.Customer{
		{ID: "cust_parent", ExternalID: "acme", Name: "Acme", BaseModel: base()},
		{ID: "cust_child", ExternalID: "acme_child", Name: "Acme child", BaseModel: base()},
	} {
		s.NoError(st.CustomerRepo.Create(ctx, c))
	}
	s.NoError(st.PlanRepo.Create(ctx, &plan.Plan{ID: "plan_usage", Name: "Amount plan", BaseModel: base()}))

	meters := map[string]types.AggregationType{
		"m_tokens": types.AggregationSum, "m_calls": types.AggregationCount,
		"m_scaled": types.AggregationSumWithMultiplier, "m_tiered": types.AggregationSum,
	}
	for id, agg := range meters {
		m := &meter.Meter{ID: id, Name: id, EventName: id, Aggregation: meter.Aggregation{Type: agg, Field: "qty"}, BaseModel: base()}
		if agg == types.AggregationSumWithMultiplier {
			m.Aggregation.Multiplier = lo.ToPtr(decimal.NewFromInt(10))
		}
		s.NoError(st.MeterRepo.CreateMeter(ctx, m))
		s.NoError(st.FeatureRepo.Create(ctx, &feature.Feature{
			ID: "f_" + id[2:], Name: id, Type: types.FeatureTypeMetered, MeterID: id, BaseModel: base(),
		}))
	}

	flat := func(id, meterID, amount string) *price.Price {
		return &price.Price{
			ID: id, Amount: decimal.RequireFromString(amount), Currency: "usd",
			EntityType: types.PRICE_ENTITY_TYPE_PLAN, EntityID: "plan_usage", Type: types.PRICE_TYPE_USAGE,
			BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1, BillingModel: types.BILLING_MODEL_FLAT_FEE,
			BillingCadence: types.BILLING_CADENCE_RECURRING, InvoiceCadence: types.InvoiceCadenceArrear,
			MeterID: meterID, BaseModel: base(),
		}
	}
	tiered := flat("p_tiered", "m_tiered", "0")
	tiered.BillingModel, tiered.TierMode = types.BILLING_MODEL_TIERED, types.BILLING_TIER_SLAB
	tiered.Tiers = []price.PriceTier{{UpTo: lo.ToPtr(uint64(100)), UnitAmount: decimal.NewFromInt(1)}, {UnitAmount: decimal.RequireFromString("0.5")}}
	// A price change ends the old price when the new one starts.
	tokOld := flat("p_tok_old", "m_tokens", "0.002")
	tokOld.EndDate = lo.ToPtr(queryOct15)
	prices := []*price.Price{
		tokOld, flat("p_tok_new", "m_tokens", "0.0025"),
		flat("p_calls", "m_calls", "0.01"), flat("p_scaled", "m_scaled", "0.5"), tiered,
	}
	for _, p := range prices {
		s.NoError(st.PriceRepo.Create(ctx, p))
	}

	s.parent = &subscription.Subscription{
		ID: "sub_parent", PlanID: "plan_usage", CustomerID: "cust_parent", StartDate: queryOct1,
		BillingAnchor: queryOct1, CurrentPeriodStart: queryOct1, CurrentPeriodEnd: queryNov1, Currency: "usd",
		BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1,
		SubscriptionStatus: types.SubscriptionStatusActive, SubscriptionType: types.SubscriptionTypeParent, BaseModel: base(),
	}
	line := func(id, priceID, meterID string, start time.Time, end time.Time) *subscription.SubscriptionLineItem {
		return &subscription.SubscriptionLineItem{
			ID: id, SubscriptionID: s.parent.ID, CustomerID: s.parent.CustomerID, EntityID: "plan_usage",
			EntityType: types.SubscriptionLineItemEntityTypePlan, PriceID: priceID, PriceType: types.PRICE_TYPE_USAGE,
			MeterID: meterID, DisplayName: id, Currency: "usd", BillingPeriod: types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1, InvoiceCadence: types.InvoiceCadenceArrear, StartDate: start, EndDate: end, BaseModel: base(),
		}
	}
	s.NoError(st.SubscriptionRepo.CreateWithLineItems(ctx, s.parent, []*subscription.SubscriptionLineItem{
		line("li_tok_old", "p_tok_old", "m_tokens", queryOct1, queryOct15),
		line("li_tok_new", "p_tok_new", "m_tokens", queryOct15, time.Time{}),
		line("li_calls", "p_calls", "m_calls", queryOct1, time.Time{}),
		line("li_scaled", "p_scaled", "m_scaled", queryOct1, time.Time{}),
		line("li_tiered", "p_tiered", "m_tiered", queryOct1, time.Time{}),
	}))

	s.child = &subscription.Subscription{
		ID: "sub_child", PlanID: "plan_usage", CustomerID: "cust_child", StartDate: queryOct1,
		BillingAnchor: queryOct1, CurrentPeriodStart: queryOct1, CurrentPeriodEnd: queryNov1, Currency: "usd",
		BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1,
		SubscriptionStatus: types.SubscriptionStatusActive, SubscriptionType: types.SubscriptionTypeInherited,
		ParentSubscriptionID: lo.ToPtr(s.parent.ID), BaseModel: base(),
	}
	s.NoError(st.SubscriptionRepo.CreateWithLineItems(ctx, s.child, nil))

	// The PRD example: alice $2,000 + $5,000 across the price change, bob $6,000 from the child.
	s.usage("m_tokens", "acme", time.Date(2026, 10, 10, 9, 0, 0, 0, time.UTC), "1000000", map[string]any{"user": "alice"})
	s.usage("m_tokens", "acme_child", time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC), "3000000", map[string]any{"user": "bob"})
	s.usage("m_tokens", "acme", time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC), "2000000", map[string]any{"user": "alice"})
	// Calls: a numeric user id and one event without a user.
	for i := 0; i < 3; i++ {
		s.usage("m_calls", "acme", queryOct1.Add(time.Duration(i)*time.Hour), "1", map[string]any{"user": 123})
	}
	s.usage("m_calls", "acme_child", queryOct1.Add(5*time.Hour), "1", map[string]any{})
	// SUM_WITH_MULTIPLIER rows carry the scaled quantity (field × 10).
	s.usage("m_scaled", "acme", queryOct1.Add(2*24*time.Hour), "40", map[string]any{"user": "alice"})
	s.usage("m_tiered", "acme", queryOct1.Add(3*24*time.Hour), "500", map[string]any{"user": "alice"})
	// Outside the period, never counted.
	s.usage("m_tokens", "acme", queryNov1.Add(time.Hour), "999", map[string]any{"user": "alice"})
}

func (s *UsageAnalyticsSuite) usage(meterID, customerID string, ts time.Time, qty string, props map[string]any) {
	ctx := s.GetContext()
	id := types.GenerateUUIDWithPrefix("mu")
	s.NoError(s.GetStores().MeterUsageRepo.BulkInsertMeterUsage(ctx, []*events.MeterUsage{{
		Event: events.Event{
			ID: id, TenantID: types.GetTenantID(ctx), EnvironmentID: types.GetEnvironmentID(ctx), EventName: meterID,
			ExternalCustomerID: customerID, Timestamp: ts, IngestedAt: ts, Properties: props, Source: "api",
		},
		MeterID: meterID, QtyTotal: decimal.RequireFromString(qty), UniqueHash: fmt.Sprintf("%s:%s", meterID, id),
	}}))
}

// supportedMeters are the fixture's flat-priced meters; an unfiltered request omits m_tiered.
var supportedMeters = []string{"m_tokens", "m_calls", "m_scaled"}

func (s *UsageAnalyticsSuite) query(mutate func(r *dto.UsageAnalyticsRequest)) (*dto.UsageAnalyticsResponse, error) {
	req := &dto.UsageAnalyticsRequest{
		ExternalCustomerID: "acme",
		StartTime:          lo.ToPtr(queryOct1),
		EndTime:            lo.ToPtr(queryNov1),
		MeterIDs:           supportedMeters,
		GroupBy:            []string{"properties.user"},
		Deduplicate:        true,
		Limit:              100,
	}
	if mutate != nil {
		mutate(req)
	}
	return s.svc.GetBreakdown(s.GetContext(), req)
}

func amountByGroup(resp *dto.UsageAnalyticsResponse, key string) map[string]string {
	return lo.SliceToMap(resp.Items, func(i dto.UsageAnalyticsItem) (string, string) { return i.Group[key], i.Amount })
}

func (s *UsageAnalyticsSuite) TestPriceChangeAttributesEachEventAtItsOwnPrice() {
	resp, err := s.query(func(r *dto.UsageAnalyticsRequest) { r.MeterIDs = []string{"m_tokens"} })
	s.NoError(err)
	s.Equal(map[string]string{"alice": "7000.00", "bob": "6000.00"}, amountByGroup(resp, "properties.user"))
	s.Equal("13000.00", resp.Totals.Amount)
	usage := lo.SliceToMap(resp.Items, func(i dto.UsageAnalyticsItem) (string, string) { return i.Group["properties.user"], i.Usage })
	s.Equal(map[string]string{"alice": "3000000", "bob": "3000000"}, usage)
	s.Equal("6000000", resp.Totals.Usage)
	s.Equal("usd", resp.Currency)
	s.Equal("alice", resp.Items[0].Group["properties.user"], "default sort is total amount, descending")
}

// assertLinesEqualInvoice checks that every line in the breakdown amounts exactly what the October
// invoice charges for it, and returns how many lines there were.
func (s *UsageAnalyticsSuite) assertLinesEqualInvoice(meterIDs ...string) int {
	sub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), s.parent.ID)
	s.NoError(err)
	inv, err := s.billing.PrepareSubscriptionInvoiceRequest(s.GetContext(), &dto.PrepareSubscriptionInvoiceRequestParams{
		Subscription: sub, PeriodStart: queryOct1, PeriodEnd: queryNov1, ReferencePoint: types.ReferencePointPeriodEnd,
	})
	s.NoError(err)
	invoiced := map[string]decimal.Decimal{}
	for _, li := range inv.LineItems {
		if li.PriceID != nil {
			invoiced[*li.PriceID] = invoiced[*li.PriceID].Add(li.Amount)
		}
	}

	resp, err := s.query(func(r *dto.UsageAnalyticsRequest) {
		r.GroupBy = []string{"sub_line_item_id"}
		r.Expand = []types.ExpandableField{types.ExpandPrices}
		if len(meterIDs) > 0 {
			r.MeterIDs = meterIDs
		}
	})
	s.NoError(err)
	for _, item := range resp.Items {
		s.Len(item.PriceIDs, 1)
		want, ok := invoiced[item.PriceIDs[0]]
		s.True(ok, "line %s has no invoice line", item.Group["sub_line_item_id"])
		s.Equal(want.StringFixed(2), item.Amount, "line %s", item.Group["sub_line_item_id"])
	}
	return len(resp.Items)
}

func (s *UsageAnalyticsSuite) TestFullPeriodLineTotalsEqualTheInvoice() {
	s.Equal(4, s.assertLinesEqualInvoice(), "tok_old, tok_new, calls, scaled; tiered is excluded")
}

func (s *UsageAnalyticsSuite) TestGroupByDefaultsToMeter() {
	resp, err := s.query(func(r *dto.UsageAnalyticsRequest) { r.GroupBy = nil })
	s.NoError(err)
	// 13,000 tokens, 4 calls × 0.01, 40 scaled × 0.5.
	s.Equal(map[string]string{"m_tokens": "13000.00", "m_calls": "0.04", "m_scaled": "20.00"}, amountByGroup(resp, "meter_id"))
}

func (s *UsageAnalyticsSuite) TestUnsupportedMeterIsOmittedAndListed() {
	all, err := s.query(func(r *dto.UsageAnalyticsRequest) { r.MeterIDs = nil })
	s.NoError(err)
	s.Equal(map[string]string{"m_tiered": excludedNotFlatPrice}, all.OmittedMeters)

	supported, err := s.query(nil)
	s.NoError(err)
	s.Nil(supported.OmittedMeters)
	// 13,000 tokens + 4 calls × 0.01 + 40 scaled × 0.5; the tiered $ never appears.
	for _, resp := range []*dto.UsageAnalyticsResponse{all, supported} {
		s.Equal("13020.04", resp.Totals.Amount)
		s.Equal(map[string]string{"alice": "7020.00", "bob": "6000.00", "123": "0.03", dto.UsageNoneValue: "0.01"}, amountByGroup(resp, "properties.user"))
	}
}

func (s *UsageAnalyticsSuite) TestEntitlementsAndGrantsExcludeTheirMeters() {
	ctx := s.GetContext()
	_, err := s.GetStores().EntitlementRepo.Create(ctx, &entitlement.Entitlement{
		ID: "ent_calls", EntityType: types.ENTITLEMENT_ENTITY_TYPE_PLAN, EntityID: "plan_usage", FeatureID: "f_calls",
		FeatureType: types.FeatureTypeMetered, IsEnabled: true, UsageLimit: lo.ToPtr(int64(100)),
		UsageResetPeriod: types.ENTITLEMENT_USAGE_RESET_PERIOD_MONTHLY, BaseModel: types.GetDefaultBaseModel(ctx),
	})
	s.NoError(err)
	_, err = s.GetStores().EntitlementGrantRepo.Create(ctx, &entitlementgrant.EntitlementGrant{
		ID: "eg_scaled", CustomerID: "cust_parent", SubscriptionID: "sub_parent",
		ScopeEntityType: types.EntitlementGrantScopeFeature, ScopeEntityID: "f_scaled",
		Measure: types.EntitlementGrantMeasureQuantity, Quota: decimal.NewFromInt(10),
		ValidFrom: queryOct1, ValidTo: queryNov1, BaseModel: types.GetDefaultBaseModel(ctx),
	})
	s.NoError(err)

	all, err := s.query(nil)
	s.NoError(err)
	s.Equal(map[string]string{"m_calls": excludedEntitlement, "m_scaled": excludedEntitlement}, all.OmittedMeters)
	s.Equal("13000.00", all.Totals.Amount)

	resp, err := s.query(func(r *dto.UsageAnalyticsRequest) { r.MeterIDs = []string{"m_tokens"} })
	s.NoError(err)
	s.Equal("13000.00", resp.Totals.Amount)
}

func (s *UsageAnalyticsSuite) TestSubscriptionGrantExcludesTheLinesBillingLowered() {
	ctx := s.GetContext()
	// Billing refuses subscription grants next to a tiered line, so end it before the period.
	tiered, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, "li_tiered")
	s.NoError(err)
	tiered.EndDate = queryOct1
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, tiered))
	_, err = s.GetStores().EntitlementGrantRepo.Create(ctx, &entitlementgrant.EntitlementGrant{
		ID: "eg_sub", CustomerID: "cust_parent", SubscriptionID: "sub_parent",
		ScopeEntityType: types.EntitlementGrantScopeSubscription, ScopeEntityID: "sub_parent",
		Measure: types.EntitlementGrantMeasureAmount, Quota: decimal.NewFromInt(10),
		ValidFrom: queryOct1, ValidTo: queryNov1, BaseModel: types.GetDefaultBaseModel(ctx),
	})
	s.NoError(err)
	// Billing applies the grant from its stored usage, which the invoice run refreshes.
	sub, err := s.GetStores().SubscriptionRepo.Get(ctx, s.parent.ID)
	s.NoError(err)
	_, err = s.billing.PrepareSubscriptionInvoiceRequest(ctx, &dto.PrepareSubscriptionInvoiceRequestParams{
		Subscription: sub, PeriodStart: queryOct1, PeriodEnd: queryNov1, ReferencePoint: types.ReferencePointPeriodEnd,
	})
	s.NoError(err)

	// Billing spreads the $10 over the tokens and scaled lines; calls stay at their flat price.
	all, err := s.query(nil)
	s.NoError(err)
	s.Equal(map[string]string{"m_scaled": excludedEntitlement, "m_tokens": excludedEntitlement}, all.OmittedMeters)
	s.Equal("0.04", all.Totals.Amount)

	resp, err := s.query(func(r *dto.UsageAnalyticsRequest) { r.MeterIDs = []string{"m_calls"} })
	s.NoError(err)
	s.Equal("0.04", resp.Totals.Amount)
	s.Equal(1, s.assertLinesEqualInvoice("m_calls"), "the calls line equals its invoice line")
}

// finalRecorder records whether each multi-meter usage read deduplicates with FINAL.
type finalRecorder struct {
	*testutil.InMemoryMeterUsageStore
	useFinal []bool
}

func (r *finalRecorder) GetUsageMultiMeter(ctx context.Context, params *events.MeterUsageQueryParams) ([]*events.MeterUsageAggregationResult, error) {
	r.useFinal = append(r.useFinal, params.UseFinal)
	return r.InMemoryMeterUsageStore.GetUsageMultiMeter(ctx, params)
}

func (s *UsageAnalyticsSuite) TestOnlyInvoicesReadUsageWithFinal() {
	ctx := s.GetContext()
	params := s.params
	recorder := &finalRecorder{InMemoryMeterUsageStore: s.GetStores().MeterUsageRepo.(*testutil.InMemoryMeterUsageStore)}
	params.MeterUsageRepo = recorder

	_, err := NewUsageAnalyticsService(params, &testutil.InMemoryRollupConfigStore{}).GetBreakdown(ctx, &dto.UsageAnalyticsRequest{
		ExternalCustomerID: "acme", StartTime: lo.ToPtr(queryOct1), EndTime: lo.ToPtr(queryNov1), MeterIDs: supportedMeters, Limit: 100,
	})
	s.NoError(err)
	s.NotEmpty(recorder.useFinal)
	s.NotContains(recorder.useFinal, true, "analytics reads billing usage without FINAL")

	recorder.useFinal = nil
	sub, err := s.GetStores().SubscriptionRepo.Get(ctx, s.parent.ID)
	s.NoError(err)
	_, err = NewBillingService(params).PrepareSubscriptionInvoiceRequest(ctx, &dto.PrepareSubscriptionInvoiceRequestParams{
		Subscription: sub, PeriodStart: queryOct1, PeriodEnd: queryNov1, ReferencePoint: types.ReferencePointPeriodEnd,
	})
	s.NoError(err)
	s.NotEmpty(recorder.useFinal)
	s.NotContains(recorder.useFinal, false, "invoices read usage with FINAL")
}

func (s *UsageAnalyticsSuite) TestChildSeesOnlyItsOwnEventsAtTheParentsPrices() {
	resp, err := s.query(func(r *dto.UsageAnalyticsRequest) {
		r.ExternalCustomerID = "acme_child"
		r.Expand = []types.ExpandableField{types.ExpandSubscription, types.ExpandPlans}
	})
	s.NoError(err)
	s.Equal(map[string]string{"bob": "6000.00", dto.UsageNoneValue: "0.01"}, amountByGroup(resp, "properties.user"))
	s.Equal([]string{"sub_parent"}, resp.Items[0].SubscriptionIDs, "priced on the parent's lines")
	s.Equal([]string{"plan_usage"}, resp.Items[0].PlanIDs)
}

func (s *UsageAnalyticsSuite) TestPausedChildHasNoAmountAsTheParentInvoiceSkipsIt() {
	child := *s.child
	child.SubscriptionStatus = types.SubscriptionStatusPaused
	s.NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), &child))

	resp, err := s.query(func(r *dto.UsageAnalyticsRequest) { r.ExternalCustomerID = "acme_child" })
	s.NoError(err)
	s.Empty(resp.Items)
	s.Equal("0.00", resp.Totals.Amount)
}

func (s *UsageAnalyticsSuite) TestPercentageCouponsDiscountEachLineAsTheInvoiceDoes() {
	ctx := s.GetContext()
	st := s.GetStores()
	addCoupon := func(id string, typ types.CouponType, cadence types.CouponCadence, amount string, lineID *string) {
		c := &coupon.Coupon{ID: id, Name: id, Type: typ, Cadence: cadence, Currency: "usd", BaseModel: types.GetDefaultBaseModel(ctx)}
		if typ == types.CouponTypePercentage {
			c.PercentageOff = lo.ToPtr(decimal.RequireFromString(amount))
		} else {
			c.AmountOff = lo.ToPtr(decimal.RequireFromString(amount))
		}
		s.NoError(st.CouponRepo.Create(ctx, c))
		s.NoError(st.CouponAssociationRepo.Create(ctx, &coupon_association.CouponAssociation{
			ID: "ca_" + id, CouponID: id, SubscriptionID: s.parent.ID, SubscriptionLineItemID: lineID,
			StartDate: queryOct1, BaseModel: types.GetDefaultBaseModel(ctx),
		}))
	}
	addCoupon("c_line20", types.CouponTypePercentage, types.CouponCadenceForever, "20", lo.ToPtr("li_tok_new"))
	addCoupon("c_sub10", types.CouponTypePercentage, types.CouponCadenceRepeated, "10", nil)
	addCoupon("c_fixed5", types.CouponTypeFixed, types.CouponCadenceForever, "5", nil)

	tokens := func(apply bool) *dto.UsageAnalyticsResponse {
		resp, err := s.query(func(r *dto.UsageAnalyticsRequest) {
			r.MeterIDs = []string{"m_tokens"}
			r.ApplyDiscounts = apply
		})
		s.NoError(err)
		return resp
	}

	// alice: $2,000 on the old line × 0.9, plus $5,000 on the new line × 0.8 × 0.9; bob: $6,000 × 0.9.
	resp := tokens(true)
	s.Equal(map[string]string{"alice": "5400.00", "bob": "5400.00"}, amountByGroup(resp, "properties.user"))
	s.Equal(dto.UsageAmounts{Subtotal: "13000.00", Discount: "2200.00", Amount: "10800.00"}, resp.Totals.UsageAmounts)
	s.Equal([]string{"c_fixed5"}, resp.UnappliedCouponIDs, "a fixed-amount coupon cannot be spread over events")

	resp = tokens(false)
	s.Equal(map[string]string{"alice": "7000.00", "bob": "6000.00"}, amountByGroup(resp, "properties.user"))
	s.Equal(dto.UsageAmounts{Subtotal: "13000.00", Discount: "0.00", Amount: "13000.00"}, resp.Totals.UsageAmounts, "no discount without the flag")
	s.Empty(resp.UnappliedCouponIDs)
}

// A second, quarterly subscription on m_calls overlaps the monthly one: both charge the same events,
// but the events and their usage count once unless rows are split by line.
func (s *UsageAnalyticsSuite) TestOverlappingSubscriptionsCountEachEventOnce() {
	ctx := s.GetContext()
	st := s.GetStores()
	base := types.GetDefaultBaseModel(ctx)
	s.NoError(st.PriceRepo.Create(ctx, &price.Price{
		ID: "p_calls_q", Amount: decimal.RequireFromString("0.02"), Currency: "usd",
		EntityType: types.PRICE_ENTITY_TYPE_PLAN, EntityID: "plan_usage", Type: types.PRICE_TYPE_USAGE,
		BillingPeriod: types.BILLING_PERIOD_QUARTER, BillingPeriodCount: 1, BillingModel: types.BILLING_MODEL_FLAT_FEE,
		BillingCadence: types.BILLING_CADENCE_RECURRING, InvoiceCadence: types.InvoiceCadenceArrear,
		MeterID: "m_calls", BaseModel: base,
	}))
	quarterly := &subscription.Subscription{
		ID: "sub_quarterly", PlanID: "plan_usage", CustomerID: "cust_parent", StartDate: queryOct1,
		BillingAnchor: queryOct1, CurrentPeriodStart: queryOct1, CurrentPeriodEnd: queryOct1.AddDate(0, 3, 0), Currency: "usd",
		BillingPeriod: types.BILLING_PERIOD_QUARTER, BillingPeriodCount: 1,
		SubscriptionStatus: types.SubscriptionStatusActive, SubscriptionType: types.SubscriptionTypeStandalone, BaseModel: base,
	}
	s.NoError(st.SubscriptionRepo.CreateWithLineItems(ctx, quarterly, []*subscription.SubscriptionLineItem{{
		ID: "li_calls_q", SubscriptionID: quarterly.ID, CustomerID: quarterly.CustomerID, EntityID: "plan_usage",
		EntityType: types.SubscriptionLineItemEntityTypePlan, PriceID: "p_calls_q", PriceType: types.PRICE_TYPE_USAGE,
		MeterID: "m_calls", DisplayName: "li_calls_q", Currency: "usd", BillingPeriod: types.BILLING_PERIOD_QUARTER,
		BillingPeriodCount: 1, InvoiceCadence: types.InvoiceCadenceArrear, StartDate: queryOct1, BaseModel: base,
	}}))

	// 15 days inside both subscriptions.
	window := func(r *dto.UsageAnalyticsRequest) {
		r.MeterIDs = []string{"m_calls"}
		r.StartTime, r.EndTime = lo.ToPtr(queryOct1), lo.ToPtr(queryOct15)
	}

	// Monthly: acme's 3 calls + the child's 1 at $0.01; quarterly: acme's 3 calls at $0.02.
	resp, err := s.query(func(r *dto.UsageAnalyticsRequest) { window(r); r.GroupBy = []string{"meter_id"} })
	s.NoError(err)
	s.Require().Len(resp.Items, 1)
	row := resp.Items[0]
	s.Equal("0.10", row.Amount, "both subscriptions charge the events")
	s.Equal("4", row.Usage, "each event counts once")
	s.EqualValues(4, row.EventCount)
	s.Equal([]string{"sub_parent", "sub_quarterly"}, row.SubscriptionIDs)
	s.Equal("4", resp.Totals.Usage)

	resp, err = s.query(func(r *dto.UsageAnalyticsRequest) { window(r); r.GroupBy = []string{"sub_line_item_id"} })
	s.NoError(err)
	byLine := lo.SliceToMap(resp.Items, func(i dto.UsageAnalyticsItem) (string, [2]string) {
		return i.Group["sub_line_item_id"], [2]string{i.Amount, i.Usage}
	})
	s.Equal(map[string][2]string{"li_calls": {"0.04", "4"}, "li_calls_q": {"0.06", "3"}}, byLine, "split by line, each line counts its own events")
	s.Equal("7", resp.Totals.Usage, "totals add up the lines")

	resp, err = s.query(func(r *dto.UsageAnalyticsRequest) {
		window(r)
		r.GroupBy = []string{"meter_id"}
		r.Filters = []dto.UsageAnalyticsFilter{{Key: "sub_line_item_id", Op: "in", Values: []string{"li_calls_q"}}}
	})
	s.NoError(err)
	s.Require().Len(resp.Items, 1)
	s.Equal([2]string{"0.06", "3"}, [2]string{resp.Items[0].Amount, resp.Items[0].Usage}, "the filtered line's events count")
}

func (s *UsageAnalyticsSuite) TestSourcesKeepOnlyTheirEvents() {
	resp, err := s.query(func(r *dto.UsageAnalyticsRequest) { r.Sources = []string{"api"} })
	s.NoError(err)
	s.Equal("13020.04", resp.Totals.Amount, "every fixture event comes from api")

	resp, err = s.query(func(r *dto.UsageAnalyticsRequest) { r.Sources = []string{"sdk"} })
	s.NoError(err)
	s.Equal("0.00", resp.Totals.Amount)
	s.Empty(resp.Items)
}

func (s *UsageAnalyticsSuite) TestRowsAlwaysCarryIDsAndExpandAddsObjectMaps() {
	resp, err := s.query(func(r *dto.UsageAnalyticsRequest) {
		r.MeterIDs = []string{"m_tokens"}
		r.GroupBy = []string{"meter_id"}
	})
	s.NoError(err)
	s.Require().Len(resp.Items, 1)
	row := resp.Items[0]
	s.Equal([]string{"p_tok_new", "p_tok_old"}, row.PriceIDs, "IDs come back without expand")
	s.Equal([]string{"plan_usage"}, row.PlanIDs)
	s.Equal([]string{"sub_parent"}, row.SubscriptionIDs)
	s.Nil(resp.Prices)
	s.Nil(resp.Plans)

	resp, err = s.query(func(r *dto.UsageAnalyticsRequest) {
		r.MeterIDs = []string{"m_tokens"}
		r.GroupBy = []string{"meter_id"}
		r.Expand = []types.ExpandableField{types.ExpandPrices, types.ExpandPlans, types.ExpandAddons,
			types.ExpandSubscription, types.ExpandMeters, types.ExpandFeatures}
	})
	s.NoError(err)
	s.ElementsMatch([]string{"p_tok_new", "p_tok_old"}, lo.Keys(resp.Prices))
	s.Equal("0.0025", resp.Prices["p_tok_new"].Amount.String())
	s.Equal([]string{"plan_usage"}, lo.Keys(resp.Plans))
	s.Empty(resp.Addons, "no add-on priced these rows")
	s.Equal([]string{"sub_parent"}, lo.Keys(resp.Subscriptions))
	s.Equal([]string{"m_tokens"}, lo.Keys(resp.Meters))
	s.Equal([]string{"f_tokens"}, lo.Keys(resp.Features))
}

func (s *UsageAnalyticsSuite) TestCancelledChildKeepsTheAmountOfPeriodsItsParentInvoiced() {
	cancel := func(at time.Time) {
		child := *s.child
		child.SubscriptionStatus = types.SubscriptionStatusCancelled
		child.CancelledAt = lo.ToPtr(at)
		s.NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), &child))
	}
	tokens := func(customer string) map[string]string {
		resp, err := s.query(func(r *dto.UsageAnalyticsRequest) {
			r.ExternalCustomerID = customer
			r.MeterIDs = []string{"m_tokens"}
		})
		s.NoError(err)
		return amountByGroup(resp, "properties.user")
	}

	// Cancelled after October: the October invoice, computed on Nov 1, still charged bob.
	cancel(queryNov1.AddDate(0, 0, 4))
	s.Equal(map[string]string{"bob": "6000.00"}, tokens("acme_child"))
	s.Equal(map[string]string{"alice": "7000.00", "bob": "6000.00"}, tokens("acme"))

	// Cancelled during October: the October invoice left the child out.
	cancel(queryOct15.AddDate(0, 0, 5))
	s.Empty(tokens("acme_child"))
	s.Equal(map[string]string{"alice": "7000.00"}, tokens("acme"))
	s.Positive(s.assertLinesEqualInvoice(), "billing's own October invoice agrees")
}

func (s *UsageAnalyticsSuite) TestColumnsMetricsAndPaging() {
	resp, err := s.query(func(r *dto.UsageAnalyticsRequest) {
		r.GroupBy = []string{"meter_id"}
		r.Columns = "properties.user"
		r.Metrics = []dto.UsageAnalyticsMetric{{Type: types.AggregationCountUnique, Key: "properties.user"}}
		r.Limit = 1
		r.Offset = 1
	})
	s.NoError(err)
	s.Equal(types.PaginationResponse{Total: 3, Limit: 1, Offset: 1}, resp.Pagination, "offset echoes the request")
	s.Len(resp.Items, 1)
	s.Equal([]string{"alice", "bob", "123", dto.UsageNoneValue}, resp.ColumnValues, "ordered by total amount")
	s.Equal("13020.04", resp.Totals.Amount, "totals cover every row, not the page")

	row := resp.Items[0]
	s.Equal("m_scaled", row.Group["meter_id"])
	s.Equal(map[string]dto.UsageColumn{"alice": {Amount: "20.00"}}, row.Columns)
	s.Equal(dto.UsageAnalyticsValue{Count: 1, Values: []string{"alice"}}, row.Metrics["COUNT_UNIQUE:properties.user"])
}

func (s *UsageAnalyticsSuite) TestWeeklyPointsListEveryWindow() {
	resp, err := s.query(func(r *dto.UsageAnalyticsRequest) {
		r.MeterIDs = []string{"m_tokens"}
		r.WindowSize = types.WindowSizeWeek
	})
	s.NoError(err)

	type point struct{ start, amount string }
	points := func(ps []dto.UsagePoint) []point {
		return lo.Map(ps, func(p dto.UsagePoint, _ int) point { return point{p.Timestamp.Format(time.DateOnly), p.Amount} })
	}
	// Weeks start on Sunday; Oct 1 2026 is a Thursday, so the first window starts Sep 27.
	byUser := lo.SliceToMap(resp.Items, func(i dto.UsageAnalyticsItem) (string, []point) { return i.Group["properties.user"], points(i.Points) })
	s.Equal([]point{{"2026-09-27", "0.00"}, {"2026-10-04", "2000.00"}, {"2026-10-11", "0.00"}, {"2026-10-18", "5000.00"}, {"2026-10-25", "0.00"}}, byUser["alice"])
	s.Equal([]point{{"2026-09-27", "0.00"}, {"2026-10-04", "0.00"}, {"2026-10-11", "6000.00"}, {"2026-10-18", "0.00"}, {"2026-10-25", "0.00"}}, byUser["bob"])
}

func (s *UsageAnalyticsSuite) TestRejectedRequests() {
	tests := []struct {
		name   string
		mutate func(r *dto.UsageAnalyticsRequest)
	}{
		{"usage sort across meters", func(r *dto.UsageAnalyticsRequest) { r.Sort = &dto.UsageAnalyticsSort{Field: "usage"} }},
		{"unknown metric", func(r *dto.UsageAnalyticsRequest) {
			r.Metrics = []dto.UsageAnalyticsMetric{{Type: "percentile", Key: "properties.user"}}
		}},
		{"unknown key", func(r *dto.UsageAnalyticsRequest) { r.GroupBy = []string{"customer"} }},
		{"only start_time", func(r *dto.UsageAnalyticsRequest) { r.EndTime = nil }},
		{"unknown timezone", func(r *dto.UsageAnalyticsRequest) { r.Timezone = "Mars/Base" }},
		{"unknown expand", func(r *dto.UsageAnalyticsRequest) { r.Expand = []types.ExpandableField{"wallet"} }},
		{"line item columns", func(r *dto.UsageAnalyticsRequest) { r.Columns = "sub_line_item_id" }},
		{"hourly windows", func(r *dto.UsageAnalyticsRequest) { r.WindowSize = types.WindowSizeHour }},
		{"more than 400 daily windows", func(r *dto.UsageAnalyticsRequest) {
			r.WindowSize = types.WindowSizeDay
			r.StartTime = lo.ToPtr(queryOct1.AddDate(-2, 0, 0))
		}},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			_, err := s.query(tt.mutate)
			s.True(ierr.IsValidation(err), "want validation error, got %v", err)
		})
	}
}

func (s *UsageAnalyticsSuite) TestUnsupportedKeyNamesTheSupportedOnes() {
	tests := []struct {
		name   string
		mutate func(r *dto.UsageAnalyticsRequest)
		want   string
	}{
		{"group_by", func(r *dto.UsageAnalyticsRequest) { r.GroupBy = []string{"customer"} },
			`unsupported group_by "customer"; supported: properties.<name>, source, meter_id, feature_id, sub_line_item_id`},
		{"month in group_by", func(r *dto.UsageAnalyticsRequest) { r.GroupBy = []string{"month"} },
			`unsupported group_by "month"; supported: properties.<name>, source, meter_id, feature_id, sub_line_item_id`},
		{"columns", func(r *dto.UsageAnalyticsRequest) { r.Columns = "feature_id" },
			`unsupported columns "feature_id"; supported: properties.<name>, source, meter_id, month`},
		{"filters", func(r *dto.UsageAnalyticsRequest) {
			r.Filters = []dto.UsageAnalyticsFilter{{Key: "month", Op: "in", Values: []string{"2026-10"}}}
		}, `unsupported filters "month"; supported: properties.<name>, source, meter_id, feature_id, sub_line_item_id`},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			_, err := s.query(tt.mutate)
			s.True(ierr.IsValidation(err), "want validation error, got %v", err)
			s.ErrorContains(err, tt.want)
		})
	}
}

func (s *UsageAnalyticsSuite) TestFilterOnMissingValueAndSingleMeterUsageSort() {
	resp, err := s.query(func(r *dto.UsageAnalyticsRequest) {
		r.MeterIDs = []string{"m_calls"}
		r.Filters = []dto.UsageAnalyticsFilter{{Key: "properties.user", Op: "in", Values: []string{dto.UsageNoneValue}}}
		r.Sort = &dto.UsageAnalyticsSort{Field: "usage"}
	})
	s.NoError(err)
	s.Equal(map[string]string{dto.UsageNoneValue: "0.01"}, amountByGroup(resp, "properties.user"))
}

func TestSplitByBillingPeriod(t *testing.T) {
	sub := &subscription.Subscription{
		ID: "sub", StartDate: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), BillingAnchor: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC),
		BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1,
	}
	cs := billedSubscription{sub: sub, owner: sub, start: time.Date(2026, 9, 20, 0, 0, 0, 0, time.UTC), end: time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC)}
	segs, err := splitByBillingPeriod(cs)
	if err != nil {
		t.Fatal(err)
	}

	if len(segs) != 2 {
		t.Fatalf("want 2 segments, got %d", len(segs))
	}
	sep1, oct1 := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	if !segs[0].PeriodStart.Equal(sep1) || !segs[0].PeriodEnd.Equal(oct1) || !segs[0].Start.Equal(cs.start) || !segs[0].End.Equal(oct1) {
		t.Fatalf("segment 1 wrong: %+v", segs[0])
	}
	if !segs[1].Start.Equal(oct1) || !segs[1].End.Equal(cs.end) || !segs[1].PeriodEnd.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("segment 2 wrong: %+v", segs[1])
	}

	start := time.Date(2027, time.March, 1, 12, 0, 0, 0, time.UTC)
	renewal := time.Date(2027, time.March, 3, 0, 0, 0, 0, time.UTC)
	latest := &subscription.Subscription{
		ID: "latest", PricingMode: types.SubscriptionPricingLatest, StartDate: start,
		BillingAnchor: types.CalculateCalendarBillingAnchor(start, types.BILLING_PERIOD_DAILY, "UTC"),
		BillingPeriod: types.BILLING_PERIOD_DAILY, BillingPeriodCount: 2, Timezone: "UTC",
	}
	segs, err = splitByBillingPeriod(billedSubscription{sub: latest, owner: latest, start: start, end: renewal})
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 1 || !segs[0].PeriodStart.Equal(start) || !segs[0].PeriodEnd.Equal(renewal) {
		t.Fatalf("expected one segment through the two-day renewal, got %+v", segs)
	}

	// Billing cannot invoice a subscription without a valid schedule, so neither can usage analytics.
	broken := *sub
	broken.BillingPeriod = "FORTNIGHTLY"
	if _, err := splitByBillingPeriod(billedSubscription{sub: &broken, owner: &broken, start: cs.start, end: cs.end}); err == nil {
		t.Fatal("want an error for an invalid billing period")
	}
}

type rollupQuerySpy struct {
	usageanalytics.Repository
	rollup *usageanalytics.RollupRead
}

func (r *rollupQuerySpy) GetBreakdown(ctx context.Context, params *usageanalytics.QueryParams) (*usageanalytics.Result, error) {
	r.rollup = params.Rollup
	return r.Repository.GetBreakdown(ctx, params)
}

func (s *UsageAnalyticsSuite) TestRollupReusesSubscriptionCustomerZones() {
	ctx := s.GetContext()
	params := s.params
	child, err := params.CustomerRepo.Get(ctx, "cust_child")
	s.Require().NoError(err)
	child.Timezone = "Asia/Kolkata"
	s.Require().NoError(params.CustomerRepo.Update(ctx, child))

	queries := &rollupQuerySpy{Repository: params.UsageAnalyticsRepo}
	params.UsageAnalyticsRepo = queries
	configs := &testutil.InMemoryRollupConfigStore{}
	cfg, err := NewAnalyticsRollupConfigService(configs).Create(ctx, []types.PropertyMapping{
		{Column: "property_3", EventProperty: "user"},
	})
	s.Require().NoError(err)
	s.Require().NoError(configs.MarkBackfilled(ctx, cfg.ID, cfg.Version))
	s.svc = NewUsageAnalyticsService(params, configs)

	checkZones := func() {
		queries.rollup = nil
		_, err := s.query(nil)
		s.Require().NoError(err)
		s.Require().NotNil(queries.rollup)
		s.Equal(time.UTC, queries.rollup.Zones["acme"])
		s.Equal("Asia/Kolkata", queries.rollup.Zones["acme_child"].String())
	}
	checkZones()
	cancelled := *s.child
	cancelled.SubscriptionStatus = types.SubscriptionStatusCancelled
	cancelled.CancelledAt = lo.ToPtr(queryNov1.AddDate(0, 0, 4))
	s.Require().NoError(params.SubRepo.Update(ctx, &cancelled))
	checkZones()
}

func (s *UsageAnalyticsSuite) TestRollupConfiguration() {
	ctx := s.GetContext()
	repo := &testutil.InMemoryRollupConfigStore{}
	cfg := NewAnalyticsRollupConfigService(repo)
	s.svc = NewUsageAnalyticsService(s.params, repo)
	req := []types.PropertyMapping{
		{Column: "property_3", EventProperty: "user"},
	}
	_, err := cfg.Create(ctx, req)
	s.Require().NoError(err)
	s.Require().NoError(cfg.Delete(ctx))
	source := func(r *dto.UsageAnalyticsRequest) { r.Sources = []string{"api"} }
	_, err = s.query(source)
	s.Require().NoError(err)
	restored, err := cfg.Create(ctx, req)
	s.Require().NoError(err)
	_, err = s.query(source)
	s.Require().NoError(err)
	s.Require().NoError(repo.MarkBackfilled(ctx, restored.ID, restored.Version))
	result, err := s.query(nil)
	s.Require().NoError(err)
	s.Equal("13020.04", result.Totals.Amount)
	s.Require().NoError(s.params.MeterRepo.CreateMeter(ctx, &meter.Meter{ID: "max_meter", EventName: "max_evt", Aggregation: meter.Aggregation{Type: types.AggregationMax}, BaseModel: types.GetDefaultBaseModel(ctx)}))
	for _, change := range []func(*dto.UsageAnalyticsRequest){
		source,
		func(r *dto.UsageAnalyticsRequest) { r.GroupBy = []string{"properties.project"} },
		func(r *dto.UsageAnalyticsRequest) {
			r.Metrics = []dto.UsageAnalyticsMetric{{Type: types.AggregationCountUnique, Key: "properties.project"}}
		},
		func(r *dto.UsageAnalyticsRequest) { r.MeterIDs = []string{"max_meter"} },
	} {
		_, err = s.query(change)
		s.True(ierr.IsValidation(err), "expected validation error, got %v", err)
	}
}

func (s *UsageAnalyticsSuite) TestRollupValidatesOnlyIncludedMeters() {
	ctx := s.GetContext()
	repo := &testutil.InMemoryRollupConfigStore{}
	cfg, err := NewAnalyticsRollupConfigService(repo).Create(ctx, []types.PropertyMapping{
		{Column: "property_1", EventProperty: "user"},
	})
	s.Require().NoError(err)
	s.Require().NoError(repo.MarkBackfilled(ctx, cfg.ID, cfg.Version))
	s.svc = NewUsageAnalyticsService(s.params, repo)
	m, err := s.params.MeterRepo.GetMeter(ctx, "m_scaled")
	s.Require().NoError(err)
	m.Aggregation.Type = types.AggregationMax
	for _, tc := range []struct {
		op, id string
		reject bool
	}{
		{"in", "m_tokens", false},
		{"not_in", "m_scaled", false},
		{"in", "m_scaled", true},
		{"not_in", "m_tokens", true},
	} {
		result, err := s.query(func(r *dto.UsageAnalyticsRequest) {
			r.MeterIDs = nil
			r.Filters = []dto.UsageAnalyticsFilter{{Key: "meter_id", Op: tc.op, Values: []string{tc.id}}}
		})
		if tc.reject {
			s.True(ierr.IsValidation(err), "%s %s: %v", tc.op, tc.id, err)
			continue
		}
		s.Require().NoError(err)
		s.NotEmpty(result.Items)
	}
}

func (s *UsageAnalyticsSuite) TestLatestUsageBilledByEventTime() {
	for _, tc := range []struct {
		name                 string
		model                types.BillingModel
		tier                 types.BillingTier
		bucket               types.WindowSize
		oldAmount, newAmount string
	}{
		{"flat", types.BILLING_MODEL_FLAT_FEE, "", "", "14.00", "11.20"},
		{"slab", types.BILLING_MODEL_TIERED, types.BILLING_TIER_SLAB, "", "12.00", "9.60"},
		{"volume", types.BILLING_MODEL_TIERED, types.BILLING_TIER_VOLUME, "", "7.00", "5.60"},
		{"package", types.BILLING_MODEL_PACKAGE, "", "", "20.00", "16.00"},
		{"hourly slab", types.BILLING_MODEL_TIERED, types.BILLING_TIER_SLAB, types.WindowSizeHour, "13.00", "10.80"},
	} {
		s.Run(tc.name, func() {
			ctx, st := s.GetContext(), s.GetStores()
			cust := &customer.Customer{ID: types.GenerateUUIDWithPrefix("cust"), ExternalID: types.GenerateUUID(), Name: "Usage", BaseModel: types.GetDefaultBaseModel(ctx)}
			s.Require().NoError(st.CustomerRepo.Create(ctx, cust))
			sub := *s.parent
			sub.ID, sub.CustomerID, sub.PlanID = types.GenerateUUIDWithPrefix("subs"), cust.ID, types.GenerateUUIDWithPrefix("plan")
			sub.SubscriptionType, sub.PricingMode = types.SubscriptionTypeStandalone, types.SubscriptionPricingLatest
			sub.LineItems = nil
			s.Require().NoError(st.SubscriptionRepo.Create(ctx, &sub))
			template, err := st.PriceRepo.Get(ctx, "p_tok_old")
			s.Require().NoError(err)
			makeRate := func(cents int64) price.Price {
				p := *template
				p.ID, p.EntityID = types.GenerateUUIDWithPrefix("price"), sub.PlanID
				p.BillingModel, p.TierMode, p.BucketSize = tc.model, tc.tier, tc.bucket
				p.Amount = decimal.New(cents, -2)
				switch tc.model {
				case types.BILLING_MODEL_TIERED:
					p.Tiers = price.JSONBTiers{{UpTo: lo.ToPtr(uint64(100)), UnitAmount: p.Amount}, {UnitAmount: p.Amount.Div(decimal.NewFromInt(2))}}
				case types.BILLING_MODEL_PACKAGE:
					p.Amount = decimal.NewFromInt(cents)
					p.TransformQuantity = price.JSONBTransformQuantity{DivideBy: 100, Round: types.ROUND_UP}
				}
				return p
			}
			cut := queryOct15.Add(30 * time.Minute)
			a, b := makeRate(10), makeRate(8)
			a.EndDate = &cut
			b.ParentPriceID, b.StartDate, b.EndDate = a.ID, &cut, nil
			s.Require().NoError(st.PriceRepo.Create(ctx, &a))
			s.Require().NoError(st.PriceRepo.Create(ctx, &b))
			// The switch splits an hour. Each version also sees a second bucket.
			s.usage("m_tokens", cust.ExternalID, cut, "110", map[string]any{})
			s.usage("m_tokens", cust.ExternalID, cut.Add(time.Hour), "30", map[string]any{})
			s.usage("m_tokens", cust.ExternalID, cut.Add(-time.Second), "120", map[string]any{})
			s.usage("m_tokens", cust.ExternalID, cut.Add(-time.Hour), "20", map[string]any{})
			inv, err := s.billing.PrepareSubscriptionInvoiceRequest(ctx, &dto.PrepareSubscriptionInvoiceRequestParams{
				Subscription: &sub, PeriodStart: queryOct1, PeriodEnd: queryNov1, ReferencePoint: types.ReferencePointPeriodEnd,
			})
			s.Require().NoError(err)
			s.Require().Len(inv.LineItems, 2)
			amounts := map[string]string{}
			for _, line := range inv.LineItems {
				s.Equal(sub.ID, subscription.ProjectedLineItemOwnerID(lo.FromPtr(line.SubscriptionLineItemID)))
				amounts[lo.FromPtr(line.PriceID)] = line.Amount.StringFixed(2)
			}
			s.Equal(map[string]string{a.ID: tc.oldAmount, b.ID: tc.newAmount}, amounts)
		})
	}
}
