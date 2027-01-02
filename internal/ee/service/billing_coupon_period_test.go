package service

// billing_coupon_period_test.go — regression test for a bug found by code
// review: CreateInvoiceRequestForCharges selected coupons using
// sub.CurrentPeriodStart/CurrentPeriodEnd instead of the invoice's actually
// REQUESTED period (params.PeriodStart/PeriodEnd). Retries, backfills, or
// delayed invoice generation for a period other than the subscription's
// current one would then attach the wrong (or no) coupon associations.
//
// This constructs a subscription whose CurrentPeriodStart/End differ from the
// requested invoice period, with a coupon association active ONLY during the
// requested period — proving the fix uses the correct period, not merely that
// the line executes.

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/coupon"
	"github.com/flexprice/flexprice/internal/domain/coupon_association"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

type BillingCouponPeriodSuite struct {
	testutil.BaseServiceTestSuite
	svc BillingService
}

func TestBillingCouponPeriod(t *testing.T) {
	suite.Run(t, new(BillingCouponPeriodSuite))
}

func (s *BillingCouponPeriodSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.svc = NewBillingService(ServiceParams{
		Logger:                   s.GetLogger(),
		Config:                   s.GetConfig(),
		DB:                       s.GetDB(),
		SubRepo:                  s.GetStores().SubscriptionRepo,
		SubscriptionLineItemRepo: s.GetStores().SubscriptionLineItemRepo,
		PlanRepo:                 s.GetStores().PlanRepo,
		PriceRepo:                s.GetStores().PriceRepo,
		EventRepo:                s.GetStores().EventRepo,
		MeterRepo:                s.GetStores().MeterRepo,
		CustomerRepo:             s.GetStores().CustomerRepo,
		InvoiceRepo:              s.GetStores().InvoiceRepo,
		EntitlementRepo:          s.GetStores().EntitlementRepo,
		EnvironmentRepo:          s.GetStores().EnvironmentRepo,
		FeatureRepo:              s.GetStores().FeatureRepo,
		TenantRepo:               s.GetStores().TenantRepo,
		UserRepo:                 s.GetStores().UserRepo,
		AuthRepo:                 s.GetStores().AuthRepo,
		WalletRepo:               s.GetStores().WalletRepo,
		PaymentRepo:              s.GetStores().PaymentRepo,
		CouponAssociationRepo:    s.GetStores().CouponAssociationRepo,
		CouponRepo:               s.GetStores().CouponRepo,
		CouponApplicationRepo:    s.GetStores().CouponApplicationRepo,
		AddonAssociationRepo:     s.GetStores().AddonAssociationRepo,
		TaxRateRepo:              s.GetStores().TaxRateRepo,
		TaxAssociationRepo:       s.GetStores().TaxAssociationRepo,
		TaxAppliedRepo:           s.GetStores().TaxAppliedRepo,
		SettingsRepo:             s.GetStores().SettingsRepo,
		EventPublisher:           s.GetPublisher(),
		WebhookPublisher:         s.GetWebhookPublisher(),
		ProrationCalculator:      s.GetCalculator(),
		AlertLogsRepo:            s.GetStores().AlertLogsRepo,
		MeterUsageRepo:           s.GetStores().MeterUsageRepo,
	})
}

// TestCouponSelectedForRequestedPeriodNotCurrentPeriod is the regression case:
// the subscription's CurrentPeriodStart/End is Jan 1 - Feb 1, but the invoice is
// being generated for the NEXT period (Feb 1 - Mar 1) — a plausible retry/backfill
// scenario. A subscription-level coupon is active ONLY Feb 1 onward. Before the
// fix, coupon selection queried Jan 1 - Feb 1 (sub.CurrentPeriodStart/End) and
// would have missed this coupon entirely.
func (s *BillingCouponPeriodSuite) TestCouponSelectedForRequestedPeriodNotCurrentPeriod() {
	ctx := s.GetContext()

	cust := &customer.Customer{ID: "cust_period_1", ExternalID: "ext_period_1", Name: "Period Test Customer", BaseModel: types.GetDefaultBaseModel(ctx)}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, cust))

	currentPeriodStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	currentPeriodEnd := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	requestedPeriodStart := currentPeriodEnd // the NEXT period, not the sub's current one
	requestedPeriodEnd := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

	sub := &subscription.Subscription{
		ID: "sub_period_1", CustomerID: cust.ID, Currency: "usd",
		SubscriptionStatus: types.SubscriptionStatusActive,
		CurrentPeriodStart: currentPeriodStart, CurrentPeriodEnd: currentPeriodEnd,
		BillingAnchor: currentPeriodStart, StartDate: currentPeriodStart,
		BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1,
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, sub))

	c := &coupon.Coupon{
		ID: "coupon_period_1", Name: "Next Period Only", Type: types.CouponTypePercentage,
		PercentageOff: lo.ToPtr(decimal.NewFromFloat(10)), Cadence: types.CouponCadenceForever,
		Currency: "usd", EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CouponRepo.Create(ctx, c))

	// StartDate is a full week into the requested period (not exactly at the period
	// boundary) so the two scenarios can't coincide under the inclusive-boundary
	// ActiveOnly semantics — it's unambiguously outside [currentPeriodStart,
	// currentPeriodEnd) and unambiguously inside [requestedPeriodStart, requestedPeriodEnd).
	couponStart := requestedPeriodStart.AddDate(0, 0, 7)
	assoc := &coupon_association.CouponAssociation{
		ID: "assoc_period_1", CouponID: c.ID, SubscriptionID: sub.ID,
		StartDate:     couponStart,
		EnvironmentID: types.GetEnvironmentID(ctx), Coupon: c, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CouponAssociationRepo.Create(ctx, assoc))

	result := &dto.BillingCalculationResult{
		TotalAmount: decimal.NewFromInt(100),
		Currency:    "usd",
		FixedCharges: []dto.CreateInvoiceLineItemRequest{
			{Amount: decimal.NewFromInt(100), Quantity: decimal.NewFromInt(1)},
		},
		UsageCharges: []dto.CreateInvoiceLineItemRequest{},
	}

	req, err := s.svc.CreateInvoiceRequestForCharges(ctx, &dto.CreateInvoiceRequestForChargesParams{
		Subscription: sub,
		Result:       result,
		PeriodStart:  requestedPeriodStart,
		PeriodEnd:    requestedPeriodEnd,
	})
	s.NoError(err)
	s.Require().NotNil(req)

	s.Require().Len(req.InvoiceCoupons, 1, "coupon active only during the REQUESTED period should be selected")
	s.Equal(c.ID, req.InvoiceCoupons[0].CouponID)

	// Sanity: the invoice request itself reflects the requested period, not the sub's current one.
	s.Require().NotNil(req.PeriodStart)
	s.True(req.PeriodStart.Equal(requestedPeriodStart), "req.PeriodStart want %s got %s", requestedPeriodStart, *req.PeriodStart)
}

// TestCouponNotSelectedForSubCurrentPeriodOnly is the inverse: a coupon active
// ONLY during the subscription's stale current period (not the requested one)
// must NOT be selected — proving the fix didn't just widen the window to match
// either period, but specifically uses the requested one.
func (s *BillingCouponPeriodSuite) TestCouponNotSelectedForSubCurrentPeriodOnly() {
	ctx := s.GetContext()

	cust := &customer.Customer{ID: "cust_period_2", ExternalID: "ext_period_2", Name: "Period Test Customer 2", BaseModel: types.GetDefaultBaseModel(ctx)}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, cust))

	currentPeriodStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	currentPeriodEnd := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	requestedPeriodStart := currentPeriodEnd
	requestedPeriodEnd := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

	sub := &subscription.Subscription{
		ID: "sub_period_2", CustomerID: cust.ID, Currency: "usd",
		SubscriptionStatus: types.SubscriptionStatusActive,
		CurrentPeriodStart: currentPeriodStart, CurrentPeriodEnd: currentPeriodEnd,
		BillingAnchor: currentPeriodStart, StartDate: currentPeriodStart,
		BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1,
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, sub))

	c := &coupon.Coupon{
		ID: "coupon_period_2", Name: "Current Period Only", Type: types.CouponTypePercentage,
		PercentageOff: lo.ToPtr(decimal.NewFromFloat(10)), Cadence: types.CouponCadenceForever,
		Currency: "usd", EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CouponRepo.Create(ctx, c))

	endsBeforeRequestedPeriod := requestedPeriodStart.Add(-time.Second)
	assoc := &coupon_association.CouponAssociation{
		ID: "assoc_period_2", CouponID: c.ID, SubscriptionID: sub.ID,
		StartDate: currentPeriodStart, EndDate: &endsBeforeRequestedPeriod, // expires right before the requested period starts
		EnvironmentID: types.GetEnvironmentID(ctx), Coupon: c, BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CouponAssociationRepo.Create(ctx, assoc))

	result := &dto.BillingCalculationResult{
		TotalAmount: decimal.NewFromInt(100), Currency: "usd",
		FixedCharges: []dto.CreateInvoiceLineItemRequest{{Amount: decimal.NewFromInt(100), Quantity: decimal.NewFromInt(1)}},
		UsageCharges: []dto.CreateInvoiceLineItemRequest{},
	}

	req, err := s.svc.CreateInvoiceRequestForCharges(ctx, &dto.CreateInvoiceRequestForChargesParams{
		Subscription: sub, Result: result, PeriodStart: requestedPeriodStart, PeriodEnd: requestedPeriodEnd,
	})
	s.NoError(err)
	s.Require().NotNil(req)
	s.Empty(req.InvoiceCoupons, "coupon expired before the requested period starts must not be selected")
}

// quarterlySub returns a quarterly subscription from 1 Jan 2026 with one monthly line.
func (s *BillingCouponPeriodSuite) quarterlySub(id string) *subscription.Subscription {
	jan1 := couponDay(1, 1)
	return &subscription.Subscription{
		ID: id, CustomerID: "cust_" + id, Currency: "inr",
		SubscriptionStatus: types.SubscriptionStatusActive,
		CurrentPeriodStart: jan1, CurrentPeriodEnd: couponDay(4, 1),
		BillingAnchor: jan1, StartDate: jan1,
		BillingPeriod: types.BILLING_PERIOD_QUARTER, BillingPeriodCount: 1,
		BaseModel: types.GetDefaultBaseModel(s.GetContext()),
		LineItems: []*subscription.SubscriptionLineItem{{
			ID: id + "_line", SubscriptionID: id, PriceID: "price_addon", Currency: "inr",
			PriceType: types.PRICE_TYPE_FIXED, InvoiceCadence: types.InvoiceCadenceAdvance,
			BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1, StartDate: jan1,
		}},
	}
}

func couponDay(month time.Month, day int) time.Time {
	return time.Date(2026, month, day, 0, 0, 0, 0, time.UTC)
}

// attach saves a coupon attached to sub's line, or to the whole subscription when lineID is nil.
func (s *BillingCouponPeriodSuite) attach(sub *subscription.Subscription, lineID *string, c coupon.Coupon, start time.Time, end *time.Time) *coupon_association.CouponAssociation {
	ctx := s.GetContext()
	c.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_COUPON)
	c.Currency, c.EnvironmentID, c.BaseModel = "inr", types.GetEnvironmentID(ctx), types.GetDefaultBaseModel(ctx)
	if c.AmountOff != nil {
		c.Type = types.CouponTypeFixed
	} else {
		c.Type = types.CouponTypePercentage
	}
	s.Require().NoError(s.GetStores().CouponRepo.Create(ctx, &c))

	a := &coupon_association.CouponAssociation{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_COUPON_ASSOCIATION), CouponID: c.ID, Coupon: &c,
		SubscriptionID: sub.ID, SubscriptionLineItemID: lineID, StartDate: start, EndDate: end,
		EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CouponAssociationRepo.Create(ctx, a))
	return a
}

// monthlyCharge is a ₹100 row of sub's line for the month starting at start.
func monthlyCharge(sub *subscription.Subscription, start time.Time) dto.CreateInvoiceLineItemRequest {
	end := start.AddDate(0, 1, 0)
	line := sub.LineItems[0]
	return dto.CreateInvoiceLineItemRequest{
		SubscriptionID: &sub.ID, SubscriptionLineItemID: &line.ID, PriceID: &line.PriceID,
		PriceType: lo.ToPtr(string(line.PriceType)), Amount: decimal.NewFromInt(100), Quantity: decimal.NewFromInt(1),
		PeriodStart: &start, PeriodEnd: &end,
	}
}

// bill saves an invoice for the rows and applies the coupons billing picks, returning the discount of
// each row and the whole-invoice discount.
func (s *BillingCouponPeriodSuite) bill(sub *subscription.Subscription, start, end time.Time, fixed, usage []dto.CreateInvoiceLineItemRequest) (*invoice.Invoice, []string, string) {
	ctx := s.GetContext()
	if _, err := s.GetStores().CustomerRepo.Get(ctx, sub.CustomerID); err != nil {
		s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, &customer.Customer{
			ID: sub.CustomerID, ExternalID: sub.CustomerID, BaseModel: types.GetDefaultBaseModel(ctx),
		}))
	}
	req, err := s.svc.CreateInvoiceRequestForCharges(ctx, &dto.CreateInvoiceRequestForChargesParams{
		Subscription: sub, PeriodStart: start, PeriodEnd: end,
		Result: &dto.BillingCalculationResult{Currency: "inr", FixedCharges: fixed, UsageCharges: usage},
	})
	s.Require().NoError(err)
	inv, err := req.ToInvoice(ctx)
	s.Require().NoError(err)
	s.Require().NoError(s.GetStores().InvoiceRepo.CreateWithLineItems(ctx, inv))

	params := s.svc.(*billingService).ServiceParams
	params.InvoiceLineItemRepo = s.GetStores().InvoiceLineItemRepo
	result, err := NewCouponApplicationService(params).ApplyCouponsToInvoice(ctx, dto.ApplyCouponsToInvoiceRequest{
		Invoice: inv, InvoiceCoupons: req.InvoiceCoupons, LineItemCoupons: req.LineItemCoupons,
	})
	s.Require().NoError(err)

	discounts := make([]string, 0, len(inv.LineItems))
	for _, li := range inv.LineItems {
		discounts = append(discounts, li.LineItemDiscount.String())
	}
	return inv, discounts, result.TotalInvoiceLevelDiscount.String()
}

func (s *BillingCouponPeriodSuite) TestLineCouponDiscountsEveryCoveredPeriod() {
	half := func(cadence types.CouponCadence, periods *int) coupon.Coupon {
		return coupon.Coupon{PercentageOff: lo.ToPtr(dec("50")), Cadence: cadence, DurationInPeriods: periods}
	}
	fixed := func(amount string, cadence types.CouponCadence) coupon.Coupon {
		return coupon.Coupon{AmountOff: lo.ToPtr(dec(amount)), Cadence: cadence}
	}
	forever, once, repeated := types.CouponCadenceForever, types.CouponCadenceOnce, types.CouponCadenceRepeated
	archived := half(forever, nil)
	archived.RedeemBefore, archived.MaxRedemptions, archived.TotalRedemptions = lo.ToPtr(couponDay(1, 2)), lo.ToPtr(1), 1

	tests := []struct {
		name   string
		coupon coupon.Coupon
		start  time.Time
		end    *time.Time
		want   []string
	}{
		{"planned end after month 2", half(forever, nil), couponDay(1, 1), lo.ToPtr(couponDay(3, 1)), []string{"50", "50", "0"}},
		{"from month 2", half(forever, nil), couponDay(2, 1), nil, []string{"0", "50", "50"}},
		{"all three months", half(forever, nil), couponDay(1, 1), nil, []string{"50", "50", "50"}},
		{"mid-month start discounts the whole month", half(forever, nil), couponDay(2, 10), nil, []string{"0", "50", "50"}},
		{"fixed amount each month", fixed("30", forever), couponDay(1, 1), nil, []string{"30", "30", "30"}},
		{"fixed amount above the charge", fixed("150", forever), couponDay(1, 1), nil, []string{"100", "100", "100"}},
		{"once takes the first covered month", half(once, nil), couponDay(2, 1), nil, []string{"0", "50", "0"}},
		{"fixed once is given one time", fixed("80", once), couponDay(1, 1), nil, []string{"80", "0", "0"}},
		{"repeated counts the line's months", half(repeated, lo.ToPtr(2)), couponDay(1, 1), nil, []string{"50", "50", "0"}},
		{"repeated stored with a quarterly end", half(repeated, lo.ToPtr(2)), couponDay(1, 1), lo.ToPtr(couponDay(7, 1)), []string{"50", "50", "0"}},
		{"repeated attached just before the line starts", half(repeated, lo.ToPtr(2)), couponDay(1, 1).Add(-time.Second), nil, []string{"50", "50", "0"}},
		{"fixed amount is rounded to the currency", fixed("30.006", forever), couponDay(1, 1), nil, []string{"30.01", "30.01", "30.01"}},
		{"removed from its own start", half(forever, nil), couponDay(2, 10), lo.ToPtr(couponDay(2, 10)), []string{"0", "0", "0"}},
		{"expired and full coupon stays attached", archived, couponDay(1, 1), nil, []string{"50", "50", "50"}},
	}
	for _, tc := range tests {
		s.Run(tc.name, func() {
			sub := s.quarterlySub(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION))
			s.attach(sub, &sub.LineItems[0].ID, tc.coupon, tc.start, tc.end)

			_, got, _ := s.bill(sub, couponDay(1, 1), couponDay(4, 1), []dto.CreateInvoiceLineItemRequest{
				monthlyCharge(sub, couponDay(1, 1)), monthlyCharge(sub, couponDay(2, 1)), monthlyCharge(sub, couponDay(3, 1)),
			}, nil)
			s.Equal(tc.want, got)
		})
	}
}

func (s *BillingCouponPeriodSuite) TestChargeWithoutDatesRunsForTheInvoicePeriod() {
	for _, tc := range []struct {
		cadence types.CouponCadence
		start   time.Time
		want    string
	}{
		{types.CouponCadenceForever, couponDay(3, 1), "50"},
		{types.CouponCadenceOnce, couponDay(3, 1), "50"},
		{types.CouponCadenceForever, couponDay(4, 1), "0"},
	} {
		sub := s.quarterlySub(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION))
		s.attach(sub, &sub.LineItems[0].ID, coupon.Coupon{PercentageOff: lo.ToPtr(dec("50")), Cadence: tc.cadence}, tc.start, nil)
		charge := monthlyCharge(sub, couponDay(1, 1))
		charge.PeriodStart, charge.PeriodEnd = nil, nil

		_, got, _ := s.bill(sub, couponDay(1, 1), couponDay(4, 1), []dto.CreateInvoiceLineItemRequest{charge}, nil)
		s.Equal([]string{tc.want}, got, "%s from %s", tc.cadence, tc.start)
	}
}

func (s *BillingCouponPeriodSuite) TestRepeatedLineCouponAddedAfterTheQuarterWasBilled() {
	for periods, want := range map[int][]string{2: {"0", "0", "0"}, 3: {"50", "0", "0"}} {
		sub := s.quarterlySub(types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION))
		s.attach(sub, &sub.LineItems[0].ID, coupon.Coupon{
			PercentageOff: lo.ToPtr(dec("50")), Cadence: types.CouponCadenceRepeated, DurationInPeriods: &periods,
		}, couponDay(2, 10), nil)

		_, got, _ := s.bill(sub, couponDay(1, 1), couponDay(4, 1), []dto.CreateInvoiceLineItemRequest{
			monthlyCharge(sub, couponDay(4, 1)), monthlyCharge(sub, couponDay(5, 1)), monthlyCharge(sub, couponDay(6, 1)),
		}, nil)
		s.Equal(want, got, "added 10 Feb for %d months", periods)
	}
}

func (s *BillingCouponPeriodSuite) TestOnceCouponIsUsedByTheFirstInvoiceUnlessVoided() {
	ctx := s.GetContext()
	sub := s.quarterlySub("sub_once")
	s.attach(sub, &sub.LineItems[0].ID, coupon.Coupon{PercentageOff: lo.ToPtr(dec("50")), Cadence: types.CouponCadenceOnce}, couponDay(1, 1), nil)
	q1 := []dto.CreateInvoiceLineItemRequest{monthlyCharge(sub, couponDay(1, 1))}
	q2 := []dto.CreateInvoiceLineItemRequest{monthlyCharge(sub, couponDay(4, 1))}

	first, got, _ := s.bill(sub, couponDay(1, 1), couponDay(4, 1), q1, nil)
	s.Equal([]string{"50"}, got)

	_, got, _ = s.bill(sub, couponDay(1, 1), couponDay(4, 1), q2, nil)
	s.Equal([]string{"0"}, got, "already used by the first invoice")

	first.InvoiceStatus = types.InvoiceStatusVoided
	s.Require().NoError(s.GetStores().InvoiceRepo.Update(ctx, first))
	_, got, _ = s.bill(sub, couponDay(1, 1), couponDay(4, 1), q1, nil)
	s.Equal([]string{"50"}, got, "the invoice replacing a voided one gets it again")
}

func (s *BillingCouponPeriodSuite) TestWholeSubscriptionCouponFollowsTheBillingCycle() {
	sub := s.quarterlySub("sub_whole")
	s.attach(sub, nil, coupon.Coupon{AmountOff: lo.ToPtr(dec("30")), Cadence: types.CouponCadenceRepeated, DurationInPeriods: lo.ToPtr(2)}, couponDay(1, 1), nil)

	usage := monthlyCharge(sub, couponDay(1, 1))
	usage.PriceType = lo.ToPtr(string(types.PRICE_TYPE_USAGE))
	usages := []dto.CreateInvoiceLineItemRequest{usage}

	_, _, got := s.bill(sub, couponDay(1, 1), couponDay(4, 1), []dto.CreateInvoiceLineItemRequest{monthlyCharge(sub, couponDay(1, 1))}, nil)
	s.Equal("30", got, "first cycle")
	_, _, got = s.bill(sub, couponDay(1, 1), couponDay(4, 1), []dto.CreateInvoiceLineItemRequest{monthlyCharge(sub, couponDay(4, 1))}, usages)
	s.Equal("30", got, "second cycle, with the first cycle's usage")
	_, _, got = s.bill(sub, couponDay(4, 1), couponDay(7, 1), []dto.CreateInvoiceLineItemRequest{monthlyCharge(sub, couponDay(7, 1))}, usages)
	s.Equal("0", got, "third cycle, although it carries the second cycle's usage")
	_, _, got = s.bill(sub, couponDay(4, 1), couponDay(7, 1), nil, usages)
	s.Equal("30", got, "with no advance charge the invoice bills the cycle that ended")
}
