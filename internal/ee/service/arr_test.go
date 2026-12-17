package service

import (
	"context"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/domain/coupon"
	"github.com/flexprice/flexprice/internal/domain/coupon_association"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

type ARRServiceSuite struct {
	testutil.BaseServiceTestSuite
	arrService ARRService
}

func TestARRServiceSuite(t *testing.T) {
	suite.Run(t, new(ARRServiceSuite))
}

func (s *ARRServiceSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.arrService = NewARRService(ServiceParams{
		Logger:                   s.GetLogger(),
		Config:                   s.GetConfig(),
		DB:                       s.GetDB(),
		SubRepo:                  s.GetStores().SubscriptionRepo,
		SubscriptionLineItemRepo: s.GetStores().SubscriptionLineItemRepo,
		PriceRepo:                s.GetStores().PriceRepo,
		MeterRepo:                s.GetStores().MeterRepo,
		CommitmentRepo:           s.GetStores().CommitmentRepo,
		CouponRepo:               s.GetStores().CouponRepo,
		CouponAssociationRepo:    s.GetStores().CouponAssociationRepo,
		SettingsRepo:             s.GetStores().SettingsRepo,
		ARRFactRepo:              s.GetStores().ARRFactRepo,
	})
}

func (s *ARRServiceSuite) mustCreatePrice(p *price.Price) *price.Price {
	ctx := s.GetContext()
	if p.Status == "" {
		p.BaseModel = types.GetDefaultBaseModel(ctx)
	}
	if p.EnvironmentID == "" {
		p.EnvironmentID = types.GetEnvironmentID(ctx)
	}
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, p))
	return p
}

func (s *ARRServiceSuite) mustCreateSub(sub *subscription.Subscription, lines []*subscription.SubscriptionLineItem) {
	ctx := s.GetContext()
	if sub.Status == "" {
		sub.BaseModel = types.GetDefaultBaseModel(ctx)
	}
	if sub.EnvironmentID == "" {
		sub.EnvironmentID = types.GetEnvironmentID(ctx)
	}
	for _, li := range lines {
		if li.Status == "" {
			li.BaseModel = types.GetDefaultBaseModel(ctx)
		}
		if li.EnvironmentID == "" {
			li.EnvironmentID = types.GetEnvironmentID(ctx)
		}
		li.SubscriptionID = sub.ID
		li.CustomerID = sub.CustomerID
	}
	s.Require().NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, lines))
}

// TestComputeSubscription_AcmeERDExample verifies the ERD section 7 worked example:
// platform $1,000/mo with 20% recurring coupon, 10→20 seats @ $50/mo on Mar 15,
// binding $5,000/mo commitment until 2027-06-01.
func (s *ARRServiceSuite) TestComputeSubscription_AcmeERDExample() {
	ctx := s.GetContext()

	platformPrice := s.mustCreatePrice(&price.Price{
		ID:                 "price_platform",
		ProductID:          "prod_platform",
		Type:               types.PRICE_TYPE_FIXED,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		Amount:             decimal.NewFromInt(1000),
		Currency:           "usd",
	})
	seatPrice := s.mustCreatePrice(&price.Price{
		ID:                 "price_seats",
		ProductID:          "prod_seats",
		Type:               types.PRICE_TYPE_FIXED,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		Amount:             decimal.NewFromInt(50),
		Currency:           "usd",
	})

	start := arrDate(2025, 6, 1)
	mar15 := arrDate(2026, 3, 15)
	commitEnd := arrDate(2027, 6, 1)

	sub := &subscription.Subscription{
		ID:                 "sub_acme",
		CustomerID:         "cus_acme",
		PlanID:             "plan_ent",
		SubscriptionStatus: types.SubscriptionStatusActive,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		StartDate:          start,
		Timezone:           "UTC",
	}
	lines := []*subscription.SubscriptionLineItem{
		{
			ID:                 "li_platform",
			PriceID:            platformPrice.ID,
			PriceType:          types.PRICE_TYPE_FIXED,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Quantity:           decimal.NewFromInt(1),
			StartDate:          start,
		},
		{
			ID:                 "li_seats_10",
			PriceID:            seatPrice.ID,
			PriceType:          types.PRICE_TYPE_FIXED,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Quantity:           decimal.NewFromInt(10),
			StartDate:          start,
			EndDate:            mar15,
		},
		{
			ID:                 "li_seats_20",
			PriceID:            seatPrice.ID,
			PriceType:          types.PRICE_TYPE_FIXED,
			BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
			BillingPeriodCount: 1,
			Quantity:           decimal.NewFromInt(20),
			StartDate:          mar15,
		},
	}
	s.mustCreateSub(sub, lines)

	_, err := s.GetStores().CommitmentRepo.Create(ctx, &commitment.Commitment{
		ID:               "cmt_acme",
		SubscriptionID:   sub.ID,
		CustomerID:       sub.CustomerID,
		ProductID:        lo.ToPtr("prod_commit"),
		Currency:         "usd",
		ScopeEntityType:  types.CommitmentScopeSubscription,
		ScopeEntityID:    sub.ID,
		Type:             types.COMMITMENT_TYPE_AMOUNT,
		Value:            decimal.NewFromInt(5000),
		Measurement:      types.CommitmentMeasurementBillingPeriod,
		Binding:          true,
		StartDate:        start,
		EndDate:          &commitEnd,
		CommitmentStatus: types.CommitmentStatusActive,
		EnvironmentID:    types.GetEnvironmentID(ctx),
		BaseModel:        types.GetDefaultBaseModel(ctx),
	})
	s.Require().NoError(err)

	cpn := &coupon.Coupon{
		ID:            "cpn_20pct",
		Name:          "20% forever",
		Type:          types.CouponTypePercentage,
		Cadence:       types.CouponCadenceForever,
		PercentageOff: lo.ToPtr(decimal.NewFromInt(20)),
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CouponRepo.Create(ctx, cpn))
	s.Require().NoError(s.GetStores().CouponAssociationRepo.Create(ctx, &coupon_association.CouponAssociation{
		ID:                     "ca_platform_20",
		CouponID:               cpn.ID,
		SubscriptionID:         sub.ID,
		SubscriptionLineItemID: lo.ToPtr("li_platform"),
		StartDate:              start,
		EnvironmentID:          types.GetEnvironmentID(ctx),
		BaseModel:              types.GetDefaultBaseModel(ctx),
	}))

	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))

	facts, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(facts, 4)

	// Ordered by (product_id, segment_start): prod_commit, prod_platform, prod_seats (10), prod_seats (20).
	s.Equal("prod_commit", facts[0].ProductID())
	s.Equal(start, facts[0].SegmentStart())
	s.Equal(&commitEnd, facts[0].SegmentEnd())
	s.True(facts[0].GrossAmount().Equal(decimal.NewFromInt(60000)))
	s.True(facts[0].Discount().IsZero())

	s.Equal("prod_platform", facts[1].ProductID())
	s.Equal(start, facts[1].SegmentStart())
	s.Nil(facts[1].SegmentEnd())
	s.True(facts[1].GrossAmount().Equal(decimal.NewFromInt(12000)))
	s.True(facts[1].Discount().Equal(decimal.NewFromInt(2400)))

	s.Equal("prod_seats", facts[2].ProductID())
	s.Equal(start, facts[2].SegmentStart())
	s.Equal(&mar15, facts[2].SegmentEnd())
	s.True(facts[2].GrossAmount().Equal(decimal.NewFromInt(6000)))
	s.True(facts[2].Discount().IsZero())

	s.Equal("prod_seats", facts[3].ProductID())
	s.Equal(mar15, facts[3].SegmentStart())
	s.Nil(facts[3].SegmentEnd())
	s.True(facts[3].GrossAmount().Equal(decimal.NewFromInt(12000)))
	s.True(facts[3].Discount().IsZero())
}

func (s *ARRServiceSuite) TestComputeSubscription_IdempotentAndPreservesIDOnUpdate() {
	ctx := s.GetContext()

	p := s.mustCreatePrice(&price.Price{
		ID:            "price_1",
		ProductID:     "prod_a",
		Type:          types.PRICE_TYPE_FIXED,
		BillingModel:  types.BILLING_MODEL_FLAT_FEE,
		BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		Amount:        decimal.NewFromInt(100),
		Currency:      "usd",
	})
	start := arrDate(2026, 1, 1)
	li := &subscription.SubscriptionLineItem{
		ID:            "li_1",
		PriceID:       p.ID,
		PriceType:     types.PRICE_TYPE_FIXED,
		BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		Quantity:      decimal.NewFromInt(2),
		StartDate:     start,
	}
	sub := &subscription.Subscription{
		ID:                 "sub_idem",
		CustomerID:         "cus_1",
		PlanID:             "plan_1",
		SubscriptionStatus: types.SubscriptionStatusActive,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		StartDate:          start,
		Timezone:           "UTC",
	}
	s.mustCreateSub(sub, []*subscription.SubscriptionLineItem{li})

	// Initial compute.
	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	first, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(first, 1)
	origID := first[0].ID()
	s.True(first[0].GrossAmount().Equal(decimal.NewFromInt(2400)))

	// Re-run unchanged: same ID, same values.
	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	second, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(second, 1)
	s.Equal(origID, second[0].ID())

	// Update rate (quantity 2 -> 5): existing row ID must be preserved for PeerDB.
	li.Quantity = decimal.NewFromInt(5)
	s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, li))
	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	updated, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(updated, 1)
	s.Equal(origID, updated[0].ID())
	s.True(updated[0].GrossAmount().Equal(decimal.NewFromInt(6000)))

	// Move to draft: deletes stale rows.
	sub.SubscriptionStatus = types.SubscriptionStatusDraft
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	afterDraft, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Empty(afterDraft)
}

func (s *ARRServiceSuite) TestComputeSubscription_ProductRollupPauseAndCouponExpiry() {
	ctx := s.GetContext()

	p1 := s.mustCreatePrice(&price.Price{
		ID:            "price_p1",
		ProductID:     "prod_core",
		Type:          types.PRICE_TYPE_FIXED,
		BillingModel:  types.BILLING_MODEL_FLAT_FEE,
		BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		Amount:        decimal.NewFromInt(100),
		Currency:      "usd",
	})
	p2 := s.mustCreatePrice(&price.Price{
		ID:            "price_p2",
		ProductID:     "prod_core",
		Type:          types.PRICE_TYPE_FIXED,
		BillingModel:  types.BILLING_MODEL_FLAT_FEE,
		BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		Amount:        decimal.NewFromInt(50),
		Currency:      "usd",
	})

	start := arrDate(2026, 1, 1)
	apr1 := arrDate(2026, 4, 1)
	jun1 := arrDate(2026, 6, 1)
	jul1 := arrDate(2026, 7, 1)

	sub := &subscription.Subscription{
		ID:                 "sub_rollup",
		CustomerID:         "cus_rollup",
		PlanID:             "plan_core",
		SubscriptionStatus: types.SubscriptionStatusActive,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		StartDate:          start,
		Timezone:           "UTC",
		EnableTrueUp:       true,
		CommitmentAmount:   lo.ToPtr(decimal.NewFromInt(200)), // legacy sub commitment -> prod "" = 2400/yr
	}
	s.mustCreateSub(sub, []*subscription.SubscriptionLineItem{
		{
			ID:            "li_1",
			PriceID:       p1.ID,
			PriceType:     types.PRICE_TYPE_FIXED,
			BillingPeriod: types.BILLING_PERIOD_MONTHLY,
			Quantity:      decimal.NewFromInt(1), // 1200/yr
			StartDate:     start,
		},
		{
			ID:            "li_2",
			PriceID:       p2.ID,
			PriceType:     types.PRICE_TYPE_FIXED,
			BillingPeriod: types.BILLING_PERIOD_MONTHLY,
			Quantity:      decimal.NewFromInt(2), // 1200/yr -> rolled up with li_1 to 2400/yr on prod_core
			StartDate:     start,
		},
	})

	// Completed pause [Jun 1, Jul 1).
	s.Require().NoError(s.GetStores().SubscriptionRepo.CreatePause(ctx, &subscription.SubscriptionPause{
		ID:             "pause_1",
		SubscriptionID: sub.ID,
		PauseStatus:    types.PauseStatusCompleted,
		PauseStart:     jun1,
		ResumedAt:      &jul1,
		EnvironmentID:  types.GetEnvironmentID(ctx),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}))

	// 3-month repeated 10% subscription coupon [Jan 1, Apr 1).
	cpn := &coupon.Coupon{
		ID:            "cpn_rep10",
		Name:          "10% for 3 months",
		Type:          types.CouponTypePercentage,
		Cadence:       types.CouponCadenceRepeated,
		PercentageOff: lo.ToPtr(decimal.NewFromInt(10)),
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CouponRepo.Create(ctx, cpn))
	s.Require().NoError(s.GetStores().CouponAssociationRepo.Create(ctx, &coupon_association.CouponAssociation{
		ID:             "ca_rep10",
		CouponID:       cpn.ID,
		SubscriptionID: sub.ID,
		StartDate:      start,
		EndDate:        &apr1,
		EnvironmentID:  types.GetEnvironmentID(ctx),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}))

	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))

	facts, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)

	// Expect:
	// - product "" (legacy sub commitment): [Jan 1, Jun 1) $2400, [Jul 1, nil) $2400 (Apr 1 coupon cut merges away!)
	// - product "prod_core": [Jan 1, Apr 1) $2400/$240, [Apr 1, Jun 1) $2400/$0, [Jul 1, nil) $2400/$0
	s.Require().Len(facts, 5)

	// Legacy sub commitment (product_id = ""): 2 segments across the pause.
	s.Equal("", facts[0].ProductID())
	s.Equal(start, facts[0].SegmentStart())
	s.Equal(&jun1, facts[0].SegmentEnd())
	s.True(facts[0].GrossAmount().Equal(decimal.NewFromInt(2400)))
	s.True(facts[0].Discount().IsZero())

	s.Equal("", facts[1].ProductID())
	s.Equal(jul1, facts[1].SegmentStart())
	s.Nil(facts[1].SegmentEnd())
	s.True(facts[1].GrossAmount().Equal(decimal.NewFromInt(2400)))

	// Rolled-up prod_core: 3 segments (coupon expiry on Apr 1 + pause Jun 1..Jul 1).
	s.Equal("prod_core", facts[2].ProductID())
	s.Equal(start, facts[2].SegmentStart())
	s.Equal(&apr1, facts[2].SegmentEnd())
	s.True(facts[2].GrossAmount().Equal(decimal.NewFromInt(2400)))
	s.True(facts[2].Discount().Equal(decimal.NewFromInt(240)))

	s.Equal("prod_core", facts[3].ProductID())
	s.Equal(apr1, facts[3].SegmentStart())
	s.Equal(&jun1, facts[3].SegmentEnd())
	s.True(facts[3].GrossAmount().Equal(decimal.NewFromInt(2400)))
	s.True(facts[3].Discount().IsZero())

	s.Equal("prod_core", facts[4].ProductID())
	s.Equal(jul1, facts[4].SegmentStart())
	s.Nil(facts[4].SegmentEnd())
	s.True(facts[4].GrossAmount().Equal(decimal.NewFromInt(2400)))
	s.True(facts[4].Discount().IsZero())
}

func (s *ARRServiceSuite) TestComputeSubscription_CancelAndArchiveDeletesStale() {
	ctx := s.GetContext()

	p := s.mustCreatePrice(&price.Price{
		ID:            "price_c",
		ProductID:     "prod_c",
		Type:          types.PRICE_TYPE_FIXED,
		BillingModel:  types.BILLING_MODEL_FLAT_FEE,
		BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		Amount:        decimal.NewFromInt(100),
		Currency:      "usd",
	})
	start := arrDate(2026, 1, 1)
	cancelDay := arrDate(2026, 3, 1)

	sub := &subscription.Subscription{
		ID:                 "sub_cancel",
		CustomerID:         "cus_c",
		PlanID:             "plan_c",
		SubscriptionStatus: types.SubscriptionStatusActive,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		StartDate:          start,
		Timezone:           "UTC",
	}
	s.mustCreateSub(sub, []*subscription.SubscriptionLineItem{
		{
			ID:            "li_c",
			PriceID:       p.ID,
			PriceType:     types.PRICE_TYPE_FIXED,
			BillingPeriod: types.BILLING_PERIOD_MONTHLY,
			Quantity:      decimal.NewFromInt(1),
			StartDate:     start,
		},
	})

	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(facts, 1)
	s.Nil(facts[0].SegmentEnd())

	// Cancel on Mar 1 -> closes segment at Mar 1.
	sub.SubscriptionStatus = types.SubscriptionStatusCancelled
	sub.CancelledAt = &cancelDay
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err = s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(facts, 1)
	s.Equal(&cancelDay, facts[0].SegmentEnd())

	// Archive subscription (not found in GetWithLineItems) -> cleans up all rows.
	s.Require().NoError(s.GetStores().SubscriptionRepo.Delete(ctx, sub.ID))
	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err = s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Empty(facts)
}

func (s *ARRServiceSuite) TestComputeSubscription_TimezoneAndTrialAndFutureStart() {
	ctx := s.GetContext()

	p := s.mustCreatePrice(&price.Price{
		ID:            "price_tz",
		ProductID:     "prod_tz",
		Type:          types.PRICE_TYPE_FIXED,
		BillingModel:  types.BILLING_MODEL_FLAT_FEE,
		BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		Amount:        decimal.NewFromInt(100),
		Currency:      "usd",
	})

	// Signed in Asia/Kolkata: StartDate 2026-01-31 19:00 UTC (= Feb 1 00:30 IST),
	// TrialEnd 2026-02-14 20:00 UTC (= Feb 15 01:30 IST). Segment must start on Feb 15.
	subStart := time.Date(2026, 1, 31, 19, 0, 0, 0, time.UTC)
	trialEnd := time.Date(2026, 2, 14, 20, 0, 0, 0, time.UTC)
	sub := &subscription.Subscription{
		ID:                 "sub_tz_trial",
		CustomerID:         "cus_tz",
		PlanID:             "plan_tz",
		SubscriptionStatus: types.SubscriptionStatusActive,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		StartDate:          subStart,
		TrialEnd:           &trialEnd,
		Timezone:           "Asia/Kolkata",
	}
	s.mustCreateSub(sub, []*subscription.SubscriptionLineItem{
		{
			ID:            "li_tz",
			PriceID:       p.ID,
			PriceType:     types.PRICE_TYPE_FIXED,
			BillingPeriod: types.BILLING_PERIOD_MONTHLY,
			Quantity:      decimal.NewFromInt(1),
			StartDate:     subStart,
		},
	})

	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(facts, 1)
	s.Equal(arrDate(2026, 2, 15), facts[0].SegmentStart())
	s.Nil(facts[0].SegmentEnd())

	// Cancelled during trial -> deletes stale row.
	cancelInTrial := time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC)
	sub.SubscriptionStatus = types.SubscriptionStatusCancelled
	sub.CancelledAt = &cancelInTrial
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err = s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Empty(facts)
}

func (s *ARRServiceSuite) TestComputeSubscription_ScheduledCancelAndIncompleteReactivation() {
	ctx := s.GetContext()

	p := s.mustCreatePrice(&price.Price{
		ID:            "price_inc",
		ProductID:     "prod_inc",
		Type:          types.PRICE_TYPE_FIXED,
		BillingModel:  types.BILLING_MODEL_FLAT_FEE,
		BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		Amount:        decimal.NewFromInt(100),
		Currency:      "usd",
	})

	start := arrDate(2026, 1, 1)
	futureCancel := arrDate(2026, 5, 1)
	sub := &subscription.Subscription{
		ID:                 "sub_sched",
		CustomerID:         "cus_sched",
		PlanID:             "plan_sched",
		SubscriptionStatus: types.SubscriptionStatusActive,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		StartDate:          start,
		CancelAtPeriodEnd:  true,
		CancelAt:           &futureCancel,
		CurrentPeriodEnd:   futureCancel,
		Timezone:           "UTC",
	}
	s.mustCreateSub(sub, []*subscription.SubscriptionLineItem{
		{
			ID:            "li_sched",
			PriceID:       p.ID,
			PriceType:     types.PRICE_TYPE_FIXED,
			BillingPeriod: types.BILLING_PERIOD_MONTHLY,
			Quantity:      decimal.NewFromInt(1),
			StartDate:     start,
		},
	})

	// Active with scheduled future cancel stays open-ended (no flicker if uncanceled).
	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(facts, 1)
	s.Nil(facts[0].SegmentEnd())

	// Move to INCOMPLETE on Feb 10 -> caps segment at Feb 10.
	feb10 := arrDate(2026, 2, 10)
	sub.SubscriptionStatus = types.SubscriptionStatusIncomplete
	sub.UpdatedAt = feb10
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err = s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(facts, 1)
	s.Equal(&feb10, facts[0].SegmentEnd())

	// Reactivate (INCOMPLETE -> ACTIVE) -> heals back to open-ended, preserving row ID.
	origID := facts[0].ID()
	sub.SubscriptionStatus = types.SubscriptionStatusActive
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err = s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(facts, 1)
	s.Equal(origID, facts[0].ID())
	s.Nil(facts[0].SegmentEnd())
}

func (s *ARRServiceSuite) TestComputeSubscription_SubCouponRespreadsWhenSecondLineStarts() {
	ctx := s.GetContext()

	pA := s.mustCreatePrice(&price.Price{
		ID:            "price_a",
		ProductID:     "prod_a",
		Type:          types.PRICE_TYPE_FIXED,
		BillingModel:  types.BILLING_MODEL_FLAT_FEE,
		BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		Amount:        decimal.NewFromInt(100), // 1200/yr
		Currency:      "usd",
	})
	pB := s.mustCreatePrice(&price.Price{
		ID:            "price_b",
		ProductID:     "prod_b",
		Type:          types.PRICE_TYPE_FIXED,
		BillingModel:  types.BILLING_MODEL_FLAT_FEE,
		BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		Amount:        decimal.NewFromInt(100), // 1200/yr
		Currency:      "usd",
	})

	jan1 := arrDate(2026, 1, 1)
	mar1 := arrDate(2026, 3, 1)

	sub := &subscription.Subscription{
		ID:                 "sub_spread",
		CustomerID:         "cus_spread",
		PlanID:             "plan_spread",
		SubscriptionStatus: types.SubscriptionStatusActive,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		StartDate:          jan1,
		Timezone:           "UTC",
	}
	s.mustCreateSub(sub, []*subscription.SubscriptionLineItem{
		{
			ID:            "li_a",
			PriceID:       pA.ID,
			PriceType:     types.PRICE_TYPE_FIXED,
			BillingPeriod: types.BILLING_PERIOD_MONTHLY,
			Quantity:      decimal.NewFromInt(1),
			StartDate:     jan1,
		},
		{
			ID:            "li_b",
			PriceID:       pB.ID,
			PriceType:     types.PRICE_TYPE_FIXED,
			BillingPeriod: types.BILLING_PERIOD_MONTHLY,
			Quantity:      decimal.NewFromInt(1),
			StartDate:     mar1,
		},
	})

	// $50/mo ($600/yr) FOREVER subscription coupon:
	// [Jan 1, Mar 1): only prod_a active -> prod_a gets full $600 discount.
	// [Mar 1, nil): prod_a and prod_b both active (equal gross) -> $300 discount each.
	cpn := &coupon.Coupon{
		ID:            "cpn_sub50",
		Name:          "$50/mo off",
		Type:          types.CouponTypeFixed,
		Cadence:       types.CouponCadenceForever,
		AmountOff:     lo.ToPtr(decimal.NewFromInt(50)),
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CouponRepo.Create(ctx, cpn))
	s.Require().NoError(s.GetStores().CouponAssociationRepo.Create(ctx, &coupon_association.CouponAssociation{
		ID:             "ca_sub50",
		CouponID:       cpn.ID,
		SubscriptionID: sub.ID,
		StartDate:      jan1,
		EnvironmentID:  types.GetEnvironmentID(ctx),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}))

	// ONCE coupon must be completely ignored.
	onceCpn := &coupon.Coupon{
		ID:            "cpn_once",
		Name:          "50% once",
		Type:          types.CouponTypePercentage,
		Cadence:       types.CouponCadenceOnce,
		PercentageOff: lo.ToPtr(decimal.NewFromInt(50)),
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CouponRepo.Create(ctx, onceCpn))
	s.Require().NoError(s.GetStores().CouponAssociationRepo.Create(ctx, &coupon_association.CouponAssociation{
		ID:             "ca_once",
		CouponID:       onceCpn.ID,
		SubscriptionID: sub.ID,
		StartDate:      jan1,
		EnvironmentID:  types.GetEnvironmentID(ctx),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}))

	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(facts, 3)

	// prod_a [Jan 1, Mar 1): gross 1200, discount 600.
	s.Equal("prod_a", facts[0].ProductID())
	s.Equal(jan1, facts[0].SegmentStart())
	s.Equal(&mar1, facts[0].SegmentEnd())
	s.True(facts[0].Discount().Equal(decimal.NewFromInt(600)))

	// prod_a [Mar 1, nil): gross 1200, discount 300.
	s.Equal("prod_a", facts[1].ProductID())
	s.Equal(mar1, facts[1].SegmentStart())
	s.Nil(facts[1].SegmentEnd())
	s.True(facts[1].Discount().Equal(decimal.NewFromInt(300)))

	// prod_b [Mar 1, nil): gross 1200, discount 300.
	s.Equal("prod_b", facts[2].ProductID())
	s.Equal(mar1, facts[2].SegmentStart())
	s.Nil(facts[2].SegmentEnd())
	s.True(facts[2].Discount().Equal(decimal.NewFromInt(300)))
}

func (s *ARRServiceSuite) TestComputeSubscription_CommitmentsWindowTerminatedLegacyAndSkipped() {
	ctx := s.GetContext()

	mtr := &meter.Meter{
		ID:            "mtr_gpu",
		Name:          "GPU Hours",
		EventName:     "gpu_usage",
		Aggregation:   meter.Aggregation{Type: types.AggregationMax, BucketSize: types.WindowSizeHour},
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, mtr))

	usagePrice := s.mustCreatePrice(&price.Price{
		ID:            "price_gpu",
		ProductID:     "prod_gpu",
		Type:          types.PRICE_TYPE_USAGE,
		MeterID:       mtr.ID,
		BillingModel:  types.BILLING_MODEL_FLAT_FEE,
		BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		Amount:        decimal.NewFromInt(2),
		Currency:      "usd",
	})
	oneTimePrice := s.mustCreatePrice(&price.Price{
		ID:            "price_setup",
		ProductID:     "prod_setup",
		Type:          types.PRICE_TYPE_FIXED,
		BillingModel:  types.BILLING_MODEL_FLAT_FEE,
		BillingPeriod: types.BILLING_PERIOD_ONETIME,
		Amount:        decimal.NewFromInt(5000),
		Currency:      "usd",
	})
	costSheetPrice := s.mustCreatePrice(&price.Price{
		ID:            "price_cs",
		ProductID:     "prod_cs",
		Type:          types.PRICE_TYPE_FIXED,
		EntityType:    types.PRICE_ENTITY_TYPE_COSTSHEET,
		BillingModel:  types.BILLING_MODEL_FLAT_FEE,
		BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		Amount:        decimal.NewFromInt(100),
		Currency:      "usd",
	})

	jan1 := arrDate(2026, 1, 1)
	apr1 := arrDate(2026, 4, 1)
	dec1 := arrDate(2026, 12, 1)

	sub := &subscription.Subscription{
		ID:                 "sub_cmt",
		CustomerID:         "cus_cmt",
		PlanID:             "plan_cmt",
		SubscriptionStatus: types.SubscriptionStatusActive,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		StartDate:          jan1,
		Timezone:           "UTC",
	}
	s.mustCreateSub(sub, []*subscription.SubscriptionLineItem{
		{
			ID:                      "li_gpu",
			PriceID:                 usagePrice.ID,
			PriceType:               types.PRICE_TYPE_USAGE,
			MeterID:                 mtr.ID,
			BillingPeriod:           types.BILLING_PERIOD_MONTHLY,
			StartDate:               jan1,
			CommitmentType:          types.COMMITMENT_TYPE_AMOUNT,
			CommitmentAmount:        lo.ToPtr(decimal.NewFromInt(100)), // legacy line-item: 1200/yr on prod_gpu
			CommitmentTrueUpEnabled: true,
		},
		{
			ID:            "li_onetime",
			PriceID:       oneTimePrice.ID,
			PriceType:     types.PRICE_TYPE_FIXED,
			BillingPeriod: types.BILLING_PERIOD_ONETIME,
			Quantity:      decimal.NewFromInt(1),
			StartDate:     jan1,
		},
		{
			ID:            "li_cs",
			PriceID:       costSheetPrice.ID,
			PriceType:     types.PRICE_TYPE_FIXED,
			BillingPeriod: types.BILLING_PERIOD_MONTHLY,
			Quantity:      decimal.NewFromInt(1),
			StartDate:     jan1,
		},
	})

	// Binding window commitment on prod_gpu ($10/hr × 8h/day = $29,200/yr), terminated early on Apr 1.
	_, err := s.GetStores().CommitmentRepo.Create(ctx, &commitment.Commitment{
		ID:               "cmt_win",
		SubscriptionID:   sub.ID,
		CustomerID:       sub.CustomerID,
		ProductID:        lo.ToPtr("prod_gpu"),
		Currency:         "usd",
		ScopeEntityType:  types.CommitmentScopeMeter,
		ScopeEntityID:    mtr.ID,
		Type:             types.COMMITMENT_TYPE_AMOUNT,
		Value:            decimal.NewFromInt(10),
		Measurement:      types.CommitmentMeasurementWindow,
		ActiveWindows:    types.ActiveWindows{{Start: types.Bucket{Hour: 9}, End: types.Bucket{Hour: 17}}},
		Binding:          true,
		StartDate:        jan1,
		EndDate:          &dec1,
		TerminatedAt:     &apr1,
		CommitmentStatus: types.CommitmentStatusTerminated,
		EnvironmentID:    types.GetEnvironmentID(ctx),
		BaseModel:        types.GetDefaultBaseModel(ctx),
	})
	s.Require().NoError(err)

	// Non-binding commitment must be excluded.
	_, err = s.GetStores().CommitmentRepo.Create(ctx, &commitment.Commitment{
		ID:               "cmt_nonbind",
		SubscriptionID:   sub.ID,
		CustomerID:       sub.CustomerID,
		ProductID:        lo.ToPtr("prod_gpu"),
		Currency:         "usd",
		ScopeEntityType:  types.CommitmentScopeSubscription,
		ScopeEntityID:    sub.ID,
		Type:             types.COMMITMENT_TYPE_AMOUNT,
		Value:            decimal.NewFromInt(9999),
		Measurement:      types.CommitmentMeasurementBillingPeriod,
		Binding:          false,
		StartDate:        jan1,
		CommitmentStatus: types.CommitmentStatusActive,
		EnvironmentID:    types.GetEnvironmentID(ctx),
		BaseModel:        types.GetDefaultBaseModel(ctx),
	})
	s.Require().NoError(err)

	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	// Only prod_gpu exists (one-time, cost-sheet, non-binding excluded):
	// [Jan 1, Apr 1): 1200 (legacy) + 29200 (window) = 30400
	// [Apr 1, nil): 1200 (legacy continues after window commitment terminated)
	s.Require().Len(facts, 2)
	s.Equal("prod_gpu", facts[0].ProductID())
	s.Equal(jan1, facts[0].SegmentStart())
	s.Equal(&apr1, facts[0].SegmentEnd())
	s.True(facts[0].GrossAmount().Equal(decimal.NewFromInt(30400)))

	s.Equal("prod_gpu", facts[1].ProductID())
	s.Equal(apr1, facts[1].SegmentStart())
	s.Nil(facts[1].SegmentEnd())
	s.True(facts[1].GrossAmount().Equal(decimal.NewFromInt(1200)))
}

func (s *ARRServiceSuite) TestComputeSubscription_TenantIsolationAndCalcVersion() {
	ctxA := s.GetContext()
	ctxB := context.WithValue(ctxA, types.CtxTenantID, "tenant_other")

	// Default CalcVersion from config (1).
	s.Equal(1, s.arrService.CalcVersion(ctxA))

	// Global config override (3).
	s.GetConfig().ARR.CalcVersion = 3
	s.Equal(3, s.arrService.CalcVersion(ctxA))
	s.Equal(3, s.arrService.CalcVersion(ctxB))

	// Per-tenant×env override in arr_config (7) applies only to ctxA, not ctxB.
	s.Require().NoError(s.GetStores().SettingsRepo.Create(ctxA, &settings.Setting{
		ID:            "set_arr_a",
		Key:           types.SettingKeyARRConfig,
		Value:         map[string]interface{}{"enabled": true, "calc_version": 7},
		EnvironmentID: types.GetEnvironmentID(ctxA),
		BaseModel:     types.GetDefaultBaseModel(ctxA),
	}))
	s.Equal(7, s.arrService.CalcVersion(ctxA))
	s.Equal(3, s.arrService.CalcVersion(ctxB))

	// Validate ARRConfig rejects calc_version < 1.
	s.Error(types.ValidateSettingValue(types.SettingKeyARRConfig, map[string]interface{}{"enabled": true, "calc_version": 0}))
	s.NoError(types.ValidateSettingValue(types.SettingKeyARRConfig, map[string]interface{}{"enabled": true, "calc_version": 2}))

	// Tenant isolation: computing sub_iso in ctxA does not appear in ctxB.
	p := s.mustCreatePrice(&price.Price{
		ID:            "price_iso",
		ProductID:     "prod_iso",
		Type:          types.PRICE_TYPE_FIXED,
		BillingModel:  types.BILLING_MODEL_FLAT_FEE,
		BillingPeriod: types.BILLING_PERIOD_MONTHLY,
		Amount:        decimal.NewFromInt(100),
		Currency:      "usd",
	})
	start := arrDate(2026, 1, 1)
	s.mustCreateSub(&subscription.Subscription{
		ID:                 "sub_iso",
		CustomerID:         "cus_iso",
		PlanID:             "plan_iso",
		SubscriptionStatus: types.SubscriptionStatusActive,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		StartDate:          start,
		Timezone:           "UTC",
	}, []*subscription.SubscriptionLineItem{
		{
			ID:            "li_iso",
			PriceID:       p.ID,
			PriceType:     types.PRICE_TYPE_FIXED,
			BillingPeriod: types.BILLING_PERIOD_MONTHLY,
			Quantity:      decimal.NewFromInt(1),
			StartDate:     start,
		},
	})

	s.Require().NoError(s.arrService.ComputeSubscription(ctxA, "sub_iso"))
	factsA, err := s.GetStores().ARRFactRepo.ListBySubscription(ctxA, "sub_iso")
	s.Require().NoError(err)
	s.Require().Len(factsA, 1)

	factsB, err := s.GetStores().ARRFactRepo.ListBySubscription(ctxB, "sub_iso")
	s.Require().NoError(err)
	s.Empty(factsB)
}
