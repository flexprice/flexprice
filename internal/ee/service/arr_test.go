package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/domain/commitment"
	"github.com/flexprice/flexprice/internal/domain/coupon"
	"github.com/flexprice/flexprice/internal/domain/coupon_association"
	"github.com/flexprice/flexprice/internal/domain/invoice"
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
		InvoiceRepo:              s.GetStores().InvoiceRepo,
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

func (s *ARRServiceSuite) mustCreateFixedPrice(id, productID string, amount int64) *price.Price {
	return s.mustCreatePrice(&price.Price{
		ID:                 id,
		ProductID:          productID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		Amount:             decimal.NewFromInt(amount),
		Currency:           "usd",
	})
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

func (s *ARRServiceSuite) mustCreateCommitment(c *commitment.Commitment) {
	ctx := s.GetContext()
	if c.EnvironmentID == "" {
		c.EnvironmentID = types.GetEnvironmentID(ctx)
	}
	if c.Status == "" {
		c.BaseModel = types.GetDefaultBaseModel(ctx)
	}
	_, err := s.GetStores().CommitmentRepo.Create(ctx, c)
	s.Require().NoError(err)
}

func (s *ARRServiceSuite) mustCreateCouponAssoc(cpn *coupon.Coupon, ca *coupon_association.CouponAssociation) {
	ctx := s.GetContext()
	cpn.EnvironmentID = types.GetEnvironmentID(ctx)
	cpn.BaseModel = types.GetDefaultBaseModel(ctx)
	s.Require().NoError(s.GetStores().CouponRepo.Create(ctx, cpn))
	ca.CouponID = cpn.ID
	ca.EnvironmentID = types.GetEnvironmentID(ctx)
	ca.BaseModel = types.GetDefaultBaseModel(ctx)
	s.Require().NoError(s.GetStores().CouponAssociationRepo.Create(ctx, ca))
}

func fixedLine(id, priceID string, qty int64, start time.Time, end ...time.Time) *subscription.SubscriptionLineItem {
	li := &subscription.SubscriptionLineItem{
		ID:                 id,
		PriceID:            priceID,
		PriceType:          types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		Quantity:           decimal.NewFromInt(qty),
		StartDate:          start,
	}
	if len(end) > 0 {
		li.EndDate = end[0]
	}
	return li
}

func activeMonthlySub(id, customerID, planID string, start time.Time) *subscription.Subscription {
	return &subscription.Subscription{
		ID:                 id,
		CustomerID:         customerID,
		PlanID:             planID,
		SubscriptionStatus: types.SubscriptionStatusActive,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		StartDate:          start,
		BillingAnchor:      start,
		Timezone:           "UTC",
	}
}

// TestComputeSubscription_AcmeERDExample verifies the ERD section 7 worked example and
// that renewal advancing CurrentPeriodStart past a replaced line preserves historical ARR.
func (s *ARRServiceSuite) TestComputeSubscription_AcmeERDExample() {
	ctx := s.GetContext()
	platformPrice := s.mustCreateFixedPrice("price_platform", "prod_platform", 1000)
	seatPrice := s.mustCreateFixedPrice("price_seats", "prod_seats", 50)

	start := arrDate(2025, 6, 1)
	mar15 := arrDate(2026, 3, 15)
	commitEnd := arrDate(2027, 6, 1)

	sub := activeMonthlySub("sub_acme", "cus_acme", "plan_ent", start)
	sub.CurrentPeriodStart = arrDate(2026, 4, 1) // renewal moved past li_seats_10's Mar 15 end
	s.mustCreateSub(sub, []*subscription.SubscriptionLineItem{
		fixedLine("li_platform", platformPrice.ID, 1, start),
		fixedLine("li_seats_10", seatPrice.ID, 10, start, mar15),
		fixedLine("li_seats_20", seatPrice.ID, 20, mar15),
	})

	s.mustCreateCommitment(&commitment.Commitment{
		ID: "cmt_acme", SubscriptionID: sub.ID, CustomerID: sub.CustomerID,
		ProductID: lo.ToPtr("prod_commit"), Currency: "usd",
		ScopeEntityType: types.CommitmentScopeSubscription, ScopeEntityID: sub.ID,
		Type: types.COMMITMENT_TYPE_AMOUNT, Value: decimal.NewFromInt(5000),
		Measurement: types.CommitmentMeasurementBillingPeriod, Binding: true,
		StartDate: start, EndDate: &commitEnd, CommitmentStatus: types.CommitmentStatusActive,
	})
	s.mustCreateCouponAssoc(
		&coupon.Coupon{ID: "cpn_20pct", Name: "20% forever", Type: types.CouponTypePercentage, Cadence: types.CouponCadenceForever, PercentageOff: lo.ToPtr(decimal.NewFromInt(20))},
		&coupon_association.CouponAssociation{ID: "ca_platform_20", SubscriptionID: sub.ID, SubscriptionLineItemID: lo.ToPtr("li_platform"), StartDate: start},
	)

	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(facts, 4)

	s.Equal("prod_commit", facts[0].ProductID())
	s.True(facts[0].GrossAmount().Equal(decimal.NewFromInt(60000)))
	s.Equal(&commitEnd, facts[0].SegmentEnd())

	s.Equal("prod_platform", facts[1].ProductID())
	s.True(facts[1].GrossAmount().Equal(decimal.NewFromInt(12000)))
	s.True(facts[1].Discount().Equal(decimal.NewFromInt(2400)))
	s.Nil(facts[1].SegmentEnd())

	s.Equal("prod_seats", facts[2].ProductID())
	s.Equal(start, facts[2].SegmentStart())
	s.Equal(&mar15, facts[2].SegmentEnd())
	s.True(facts[2].GrossAmount().Equal(decimal.NewFromInt(6000)))

	s.Equal("prod_seats", facts[3].ProductID())
	s.Equal(mar15, facts[3].SegmentStart())
	s.Nil(facts[3].SegmentEnd())
	s.True(facts[3].GrossAmount().Equal(decimal.NewFromInt(12000)))
}

func (s *ARRServiceSuite) TestComputeSubscription_IdempotentAndPreservesIDOnUpdate() {
	ctx := s.GetContext()
	p := s.mustCreateFixedPrice("price_1", "prod_a", 100)
	start := arrDate(2026, 1, 1)
	li := fixedLine("li_1", p.ID, 2, start)
	sub := activeMonthlySub("sub_idem", "cus_1", "plan_1", start)
	s.mustCreateSub(sub, []*subscription.SubscriptionLineItem{li})

	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	first, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(first, 1)
	origID := first[0].ID()
	s.True(first[0].GrossAmount().Equal(decimal.NewFromInt(2400)))

	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	second, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Equal(origID, second[0].ID())

	li.Quantity = decimal.NewFromInt(5)
	s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(ctx, li))
	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	updated, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Equal(origID, updated[0].ID())
	s.True(updated[0].GrossAmount().Equal(decimal.NewFromInt(6000)))

	sub.SubscriptionStatus = types.SubscriptionStatusDraft
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	afterDraft, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Empty(afterDraft)
}

func (s *ARRServiceSuite) TestComputeSubscription_ProductRollupPauseAndCouponExpiry() {
	ctx := s.GetContext()
	p1 := s.mustCreateFixedPrice("price_p1", "prod_core", 100)
	p2 := s.mustCreateFixedPrice("price_p2", "prod_core", 50)
	start, apr1, jun1, jul1 := arrDate(2026, 1, 1), arrDate(2026, 4, 1), arrDate(2026, 6, 1), arrDate(2026, 7, 1)

	sub := activeMonthlySub("sub_rollup", "cus_rollup", "plan_core", start)
	sub.EnableTrueUp = true
	sub.CommitmentAmount = lo.ToPtr(decimal.NewFromInt(200))
	s.mustCreateSub(sub, []*subscription.SubscriptionLineItem{
		fixedLine("li_1", p1.ID, 1, start),
		fixedLine("li_2", p2.ID, 2, start),
	})

	s.Require().NoError(s.GetStores().SubscriptionRepo.CreatePause(ctx, &subscription.SubscriptionPause{
		ID: "pause_1", SubscriptionID: sub.ID, PauseStatus: types.PauseStatusCompleted,
		PauseStart: jun1, ResumedAt: &jul1, EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}))
	s.mustCreateCouponAssoc(
		&coupon.Coupon{ID: "cpn_rep10", Name: "10% for 3m", Type: types.CouponTypePercentage, Cadence: types.CouponCadenceRepeated, PercentageOff: lo.ToPtr(decimal.NewFromInt(10)), DurationInPeriods: lo.ToPtr(3)},
		&coupon_association.CouponAssociation{ID: "ca_rep10", SubscriptionID: sub.ID, StartDate: start},
	)

	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(facts, 5)

	s.Equal("", facts[0].ProductID())
	s.Equal(&jun1, facts[0].SegmentEnd())
	s.Equal(jul1, facts[1].SegmentStart())
	s.Nil(facts[1].SegmentEnd())

	s.Equal("prod_core", facts[2].ProductID())
	s.Equal(&apr1, facts[2].SegmentEnd())
	s.True(facts[2].GrossAmount().Equal(decimal.NewFromInt(2400)))
	s.True(facts[2].Discount().Equal(decimal.NewFromInt(240)))

	s.Equal(apr1, facts[3].SegmentStart())
	s.Equal(&jun1, facts[3].SegmentEnd())
	s.True(facts[3].Discount().IsZero())

	s.Equal(jul1, facts[4].SegmentStart())
	s.Nil(facts[4].SegmentEnd())
}

func (s *ARRServiceSuite) TestComputeSubscription_CancelAndArchiveDeletesStale() {
	ctx := s.GetContext()
	p := s.mustCreateFixedPrice("price_c", "prod_c", 100)
	start, cancelDay := arrDate(2026, 1, 1), arrDate(2026, 3, 1)

	sub := activeMonthlySub("sub_cancel", "cus_c", "plan_c", start)
	s.mustCreateSub(sub, []*subscription.SubscriptionLineItem{fixedLine("li_c", p.ID, 1, start)})

	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(facts, 1)
	s.Nil(facts[0].SegmentEnd())

	sub.SubscriptionStatus = types.SubscriptionStatusCancelled
	sub.CancelledAt = &cancelDay
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err = s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Equal(&cancelDay, facts[0].SegmentEnd())

	s.Require().NoError(s.GetStores().SubscriptionRepo.Delete(ctx, sub.ID))
	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err = s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Empty(facts)
}

func (s *ARRServiceSuite) TestComputeSubscription_TimezoneAndTrialAndFutureStart() {
	ctx := s.GetContext()
	p := s.mustCreateFixedPrice("price_tz", "prod_tz", 100)

	subStart := time.Date(2026, 1, 31, 19, 0, 0, 0, time.UTC)
	trialEnd := time.Date(2026, 2, 14, 20, 0, 0, 0, time.UTC)
	sub := activeMonthlySub("sub_tz_trial", "cus_tz", "plan_tz", subStart)
	sub.TrialEnd = &trialEnd
	sub.Timezone = "Asia/Kolkata"
	s.mustCreateSub(sub, []*subscription.SubscriptionLineItem{fixedLine("li_tz", p.ID, 1, subStart)})

	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(facts, 1)
	s.Equal(arrDate(2026, 2, 15), facts[0].SegmentStart())
	s.Nil(facts[0].SegmentEnd())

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
	p := s.mustCreateFixedPrice("price_inc", "prod_inc", 100)
	start, futureCancel, feb10 := arrDate(2026, 1, 1), arrDate(2026, 5, 1), arrDate(2026, 2, 10)

	sub := activeMonthlySub("sub_sched", "cus_sched", "plan_sched", start)
	sub.CancelAtPeriodEnd = true
	sub.CancelAt = &futureCancel
	sub.CurrentPeriodEnd = futureCancel
	s.mustCreateSub(sub, []*subscription.SubscriptionLineItem{fixedLine("li_sched", p.ID, 1, start)})

	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Nil(facts[0].SegmentEnd())

	sub.SubscriptionStatus = types.SubscriptionStatusIncomplete
	sub.UpdatedAt = feb10
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err = s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(facts, 1)
	s.Nil(facts[0].SegmentEnd())

	origID := facts[0].ID()
	sub.SubscriptionStatus = types.SubscriptionStatusActive
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err = s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Equal(origID, facts[0].ID())
	s.Nil(facts[0].SegmentEnd())
}

func (s *ARRServiceSuite) TestComputeSubscription_UnpaidFirstPaymentCountsOnlyOnceActive() {
	ctx := s.GetContext()
	p := s.mustCreateFixedPrice("price_unpaid", "prod_unpaid", 100)
	start, trialEnd, cancelDay := arrDate(2026, 1, 1), arrDate(2026, 1, 15), arrDate(2026, 5, 1)

	sub := activeMonthlySub("sub_unpaid", "cus_unpaid", "plan_unpaid", start)
	sub.SubscriptionStatus = types.SubscriptionStatusIncomplete
	sub.TrialEnd = &trialEnd
	s.mustCreateSub(sub, []*subscription.SubscriptionLineItem{fixedLine("li_unpaid", p.ID, 1, start)})

	steps := []struct {
		status  types.SubscriptionStatus
		wantLen int
		wantEnd *time.Time
	}{
		{types.SubscriptionStatusIncomplete, 0, nil},
		{types.SubscriptionStatusActive, 1, nil},
		{types.SubscriptionStatusIncomplete, 1, nil},
		{types.SubscriptionStatusCancelled, 1, &cancelDay},
	}
	for _, step := range steps {
		sub.SubscriptionStatus = step.status
		if step.status == types.SubscriptionStatusCancelled {
			sub.CancelledAt = &cancelDay
		}
		if step.status == types.SubscriptionStatusActive {
			sub.ActivatedAt = &trialEnd
		}
		s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
		s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))

		facts, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
		s.Require().NoError(err)
		s.Require().Len(facts, step.wantLen)
		if step.wantLen > 0 {
			s.Equal(trialEnd, facts[0].SegmentStart())
			s.Equal(step.wantEnd, facts[0].SegmentEnd())
		}
	}
}

func (s *ARRServiceSuite) TestComputeSubscription_UndatedFallsBackToInvoices() {
	const incomplete, cancelled = types.SubscriptionStatusIncomplete, types.SubscriptionStatusCancelled
	const gated, notGated = types.PaymentBehaviorAllowIncomplete, types.PaymentBehaviorDefaultActive
	const created, trialStarted = types.InvoiceBillingReasonSubscriptionCreate, types.InvoiceBillingReasonSubscriptionTrialStart
	const trialEnded, renewed = types.InvoiceBillingReasonSubscriptionTrialEnd, types.InvoiceBillingReasonSubscriptionCycle
	const paid, pending, failed = types.PaymentStatusSucceeded, types.PaymentStatusPending, types.PaymentStatusFailed
	const finalized, skipped, draft = types.InvoiceStatusFinalized, types.InvoiceStatusSkipped, types.InvoiceStatusDraft
	const standalone, inherited, grouped = types.SubscriptionTypeStandalone, types.SubscriptionTypeInherited, types.SubscriptionTypeGroupedInvoicing
	type bill struct {
		reason  types.InvoiceBillingReason
		status  types.InvoiceStatus
		payment types.PaymentStatus
		paidAt  *time.Time
	}
	start, cancelDay := arrDate(2026, 1, 1), arrDate(2026, 3, 1)
	before, after := arrDate(2026, 1, 2), arrDate(2026, 3, 5)
	trialEnd := arrDate(2026, 1, 15)

	tests := []struct {
		name     string
		status   types.SubscriptionStatus
		behavior types.PaymentBehavior
		trialEnd *time.Time
		linkedAs types.SubscriptionType
		bills    []bill
		wantARR  bool
	}{
		{"first payment failed", incomplete, gated, nil, "", []bill{{created, finalized, failed, nil}}, false},
		{"zero trial start paid, trial end unpaid", incomplete, gated, &trialEnd, "",
			[]bill{{trialStarted, finalized, paid, &before}, {trialEnded, finalized, failed, nil}}, false},
		{"renewal failed", incomplete, gated, nil, "", []bill{{created, finalized, paid, &before}, {renewed, finalized, failed, nil}}, true},
		{"renewal failed after a skipped zero opening", incomplete, gated, nil, "",
			[]bill{{created, skipped, pending, nil}, {renewed, finalized, failed, nil}}, true},
		{"child renewal failed, billed on parent", incomplete, gated, nil, inherited, []bill{{created, finalized, paid, &before}}, true},
		{"grouped child renewal failed, billed on parent", incomplete, gated, nil, grouped, []bill{{created, finalized, paid, &before}}, true},
		{"standalone linked to a paying parent", incomplete, gated, nil, standalone, []bill{{created, finalized, paid, &before}}, false},
		{"trial end paid, then renewal failed", incomplete, gated, &trialEnd, "", []bill{{trialEnded, finalized, paid, &trialEnd}, {renewed, finalized, failed, nil}}, true},
		{"trial end paid on an unfinished checkout", incomplete, gated, &trialEnd, "", []bill{{trialEnded, draft, paid, &trialEnd}}, false},
		{"cancelled unpaid", cancelled, gated, nil, "", []bill{{created, finalized, failed, nil}}, false},
		{"cancelled, then first invoice paid", cancelled, gated, nil, "", []bill{{created, finalized, paid, &after}}, false},
		{"cancelled after paying", cancelled, gated, nil, "", []bill{{created, finalized, paid, &before}}, true},
		{"cancelled with no opening invoice", cancelled, gated, nil, "", nil, true},
		{"cancelled, not payment-gated, trial end unpaid", cancelled, notGated, &trialEnd, "",
			[]bill{{trialEnded, finalized, pending, nil}}, true},
	}
	p := s.mustCreateFixedPrice("price_undated", "prod_undated", 100)
	for i, tt := range tests {
		s.Run(tt.name, func() {
			ctx := s.GetContext()
			sub := activeMonthlySub(fmt.Sprintf("sub_undated_%d", i), "cus_undated", "plan_undated", start)
			sub.SubscriptionStatus, sub.PaymentBehavior, sub.TrialEnd = tt.status, string(tt.behavior), tt.trialEnd
			if tt.status == cancelled {
				sub.CancelledAt = &cancelDay
			}
			billedID := sub.ID
			if tt.linkedAs != "" {
				billedID = sub.ID + "_parent"
				sub.SubscriptionType, sub.ParentSubscriptionID = tt.linkedAs, &billedID
			}
			s.mustCreateSub(sub, []*subscription.SubscriptionLineItem{fixedLine("li_"+sub.ID, p.ID, 1, start)})
			for j, b := range tt.bills {
				s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, &invoice.Invoice{
					ID: fmt.Sprintf("inv_%s_%d", sub.ID, j), CustomerID: sub.CustomerID, SubscriptionID: &billedID, Currency: "usd",
					InvoiceType: types.InvoiceTypeSubscription, BillingReason: string(b.reason), InvoiceStatus: b.status,
					PaymentStatus: b.payment, PaidAt: b.paidAt,
					EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
				}))
			}
			s.Require().Nil(sub.ActivatedAt)

			s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
			facts, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
			s.Require().NoError(err)
			s.Equal(tt.wantARR, len(facts) == 1)
		})
	}
}

func (s *ARRServiceSuite) TestComputeSubscription_SubCouponRespreadsWhenSecondLineStarts() {
	ctx := s.GetContext()
	pA := s.mustCreateFixedPrice("price_a", "prod_a", 100)
	pB := s.mustCreateFixedPrice("price_b", "prod_b", 100)
	jan1, mar1 := arrDate(2026, 1, 1), arrDate(2026, 3, 1)

	sub := activeMonthlySub("sub_spread", "cus_spread", "plan_spread", jan1)
	s.mustCreateSub(sub, []*subscription.SubscriptionLineItem{
		fixedLine("li_a", pA.ID, 1, jan1),
		fixedLine("li_b", pB.ID, 1, mar1),
	})

	s.mustCreateCouponAssoc(
		&coupon.Coupon{ID: "cpn_sub50", Name: "$50/mo off", Type: types.CouponTypeFixed, Cadence: types.CouponCadenceForever, AmountOff: lo.ToPtr(decimal.NewFromInt(50))},
		&coupon_association.CouponAssociation{ID: "ca_sub50", SubscriptionID: sub.ID, StartDate: jan1},
	)
	s.mustCreateCouponAssoc(
		&coupon.Coupon{ID: "cpn_once", Name: "50% once", Type: types.CouponTypePercentage, Cadence: types.CouponCadenceOnce, PercentageOff: lo.ToPtr(decimal.NewFromInt(50))},
		&coupon_association.CouponAssociation{ID: "ca_once", SubscriptionID: sub.ID, StartDate: jan1},
	)

	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(facts, 3)

	s.Equal("prod_a", facts[0].ProductID())
	s.Equal(&mar1, facts[0].SegmentEnd())
	s.True(facts[0].Discount().Equal(decimal.NewFromInt(600)))

	s.Equal("prod_a", facts[1].ProductID())
	s.Nil(facts[1].SegmentEnd())
	s.True(facts[1].Discount().Equal(decimal.NewFromInt(300)))

	s.Equal("prod_b", facts[2].ProductID())
	s.Nil(facts[2].SegmentEnd())
	s.True(facts[2].Discount().Equal(decimal.NewFromInt(300)))
}

func (s *ARRServiceSuite) TestComputeSubscription_CommitmentsWindowTerminatedLegacyAndSkipped() {
	ctx := s.GetContext()
	mtr := &meter.Meter{
		ID: "mtr_gpu", Name: "GPU Hours", EventName: "gpu_usage",
		Aggregation:   meter.Aggregation{Type: types.AggregationMax, BucketSize: types.WindowSizeHour},
		EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, mtr))

	usagePrice := s.mustCreatePrice(&price.Price{ID: "price_gpu", ProductID: "prod_gpu", Type: types.PRICE_TYPE_USAGE, MeterID: mtr.ID, BillingModel: types.BILLING_MODEL_FLAT_FEE, BillingPeriod: types.BILLING_PERIOD_MONTHLY, Amount: decimal.NewFromInt(2), Currency: "usd"})
	oneTimePrice := s.mustCreatePrice(&price.Price{ID: "price_setup", ProductID: "prod_setup", Type: types.PRICE_TYPE_FIXED, BillingModel: types.BILLING_MODEL_FLAT_FEE, BillingPeriod: types.BILLING_PERIOD_ONETIME, Amount: decimal.NewFromInt(5000), Currency: "usd"})
	costSheetPrice := s.mustCreatePrice(&price.Price{ID: "price_cs", ProductID: "prod_cs", Type: types.PRICE_TYPE_FIXED, EntityType: types.PRICE_ENTITY_TYPE_COSTSHEET, BillingModel: types.BILLING_MODEL_FLAT_FEE, BillingPeriod: types.BILLING_PERIOD_MONTHLY, Amount: decimal.NewFromInt(100), Currency: "usd"})

	jan1, apr1, dec1 := arrDate(2026, 1, 1), arrDate(2026, 4, 1), arrDate(2026, 12, 1)
	sub := activeMonthlySub("sub_cmt", "cus_cmt", "plan_cmt", jan1)
	s.mustCreateSub(sub, []*subscription.SubscriptionLineItem{
		{ID: "li_gpu", PriceID: usagePrice.ID, PriceType: types.PRICE_TYPE_USAGE, MeterID: mtr.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY, StartDate: jan1, CommitmentType: types.COMMITMENT_TYPE_AMOUNT, CommitmentAmount: lo.ToPtr(decimal.NewFromInt(100)), CommitmentTrueUpEnabled: true},
		{ID: "li_onetime", PriceID: oneTimePrice.ID, PriceType: types.PRICE_TYPE_FIXED, BillingPeriod: types.BILLING_PERIOD_ONETIME, Quantity: decimal.NewFromInt(1), StartDate: jan1},
		fixedLine("li_cs", costSheetPrice.ID, 1, jan1),
	})

	s.mustCreateCommitment(&commitment.Commitment{
		ID: "cmt_win", SubscriptionID: sub.ID, CustomerID: sub.CustomerID, ProductID: lo.ToPtr("prod_gpu"), Currency: "usd",
		ScopeEntityType: types.CommitmentScopeMeter, ScopeEntityID: mtr.ID, Type: types.COMMITMENT_TYPE_AMOUNT, Value: decimal.NewFromInt(10),
		Measurement: types.CommitmentMeasurementWindow, ActiveWindows: types.ActiveWindows{{Start: types.Bucket{Hour: 9}, End: types.Bucket{Hour: 17}}},
		Binding: true, StartDate: jan1, EndDate: &dec1, TerminatedAt: &apr1, CommitmentStatus: types.CommitmentStatusTerminated,
	})
	s.mustCreateCommitment(&commitment.Commitment{
		ID: "cmt_nonbind", SubscriptionID: sub.ID, CustomerID: sub.CustomerID, ProductID: lo.ToPtr("prod_gpu"), Currency: "usd",
		ScopeEntityType: types.CommitmentScopeSubscription, ScopeEntityID: sub.ID, Type: types.COMMITMENT_TYPE_AMOUNT, Value: decimal.NewFromInt(9999),
		Measurement: types.CommitmentMeasurementBillingPeriod, Binding: false, StartDate: jan1, CommitmentStatus: types.CommitmentStatusActive,
	})

	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(facts, 2)
	s.Equal(&apr1, facts[0].SegmentEnd())
	s.True(facts[0].GrossAmount().Equal(decimal.NewFromInt(30400)))
	s.Equal(apr1, facts[1].SegmentStart())
	s.True(facts[1].GrossAmount().Equal(decimal.NewFromInt(1200)))
}

func (s *ARRServiceSuite) TestComputeSubscription_LoadsCommittedUsageLine() {
	ctx := s.GetContext()
	mtr := &meter.Meter{
		ID: "mtr_api", Name: "API Calls", EventName: "api_call",
		Aggregation:   meter.Aggregation{Type: types.AggregationSum},
		EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, mtr))
	usagePrice := s.mustCreatePrice(&price.Price{ID: "price_api", ProductID: "prod_api", Type: types.PRICE_TYPE_USAGE, MeterID: mtr.ID, BillingModel: types.BILLING_MODEL_FLAT_FEE, BillingPeriod: types.BILLING_PERIOD_MONTHLY, Amount: decimal.NewFromInt(1), Currency: "usd"})

	jan1 := arrDate(2026, 1, 1)
	sub := activeMonthlySub("sub_api", "cus_api", "plan_api", jan1)
	s.mustCreateSub(sub, []*subscription.SubscriptionLineItem{
		{ID: "li_api", PriceID: usagePrice.ID, PriceType: types.PRICE_TYPE_USAGE, MeterID: mtr.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY, StartDate: jan1, CommitmentType: types.COMMITMENT_TYPE_AMOUNT, CommitmentAmount: lo.ToPtr(decimal.NewFromInt(100)), CommitmentTrueUpEnabled: true},
	})

	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(facts, 1)
	s.True(facts[0].GrossAmount().Equal(decimal.NewFromInt(1200)), facts[0].GrossAmount().String())
}

func (s *ARRServiceSuite) TestComputeSubscription_LoadsLineWithoutPriceType() {
	ctx := s.GetContext()
	p := s.mustCreateFixedPrice("price_untyped", "prod_untyped", 100)
	jan1 := arrDate(2026, 1, 1)
	sub := activeMonthlySub("sub_untyped", "cus_untyped", "plan_untyped", jan1)
	li := fixedLine("li_untyped", p.ID, 1, jan1)
	li.PriceType = ""
	s.mustCreateSub(sub, []*subscription.SubscriptionLineItem{li})

	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(facts, 1)
	s.True(facts[0].GrossAmount().Equal(decimal.NewFromInt(1200)), facts[0].GrossAmount().String())
}

func (s *ARRServiceSuite) TestComputeSubscription_AddonKeepsPlanIDAcrossUsageOnlyPlanChange() {
	ctx := s.GetContext()
	usagePrice := s.mustCreatePrice(&price.Price{ID: "price_hist_usage", ProductID: "prod_hist_usage", Type: types.PRICE_TYPE_USAGE, BillingModel: types.BILLING_MODEL_FLAT_FEE, BillingPeriod: types.BILLING_PERIOD_MONTHLY, Amount: decimal.NewFromInt(1), Currency: "usd"})
	addonPrice := s.mustCreateFixedPrice("price_hist_addon", "prod_hist_addon", 100)

	jan1, mar1 := arrDate(2026, 1, 1), arrDate(2026, 3, 1)
	sub := activeMonthlySub("sub_hist", "cus_hist", "plan_hist_b", jan1)
	addon := fixedLine("li_hist_addon", addonPrice.ID, 1, jan1)
	addon.EntityType = types.SubscriptionLineItemEntityTypeAddon
	addon.EntityID = "addon_hist"
	s.mustCreateSub(sub, []*subscription.SubscriptionLineItem{
		{ID: "li_hist_a", PriceID: usagePrice.ID, PriceType: types.PRICE_TYPE_USAGE, EntityType: types.SubscriptionLineItemEntityTypePlan, EntityID: "plan_hist_a", BillingPeriod: types.BILLING_PERIOD_MONTHLY, StartDate: jan1, EndDate: mar1},
		{ID: "li_hist_b", PriceID: usagePrice.ID, PriceType: types.PRICE_TYPE_USAGE, EntityType: types.SubscriptionLineItemEntityTypePlan, EntityID: "plan_hist_b", BillingPeriod: types.BILLING_PERIOD_MONTHLY, StartDate: mar1},
		addon,
	})

	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(facts, 2)
	s.Equal(jan1, facts[0].SegmentStart())
	s.Equal("plan_hist_a", lo.FromPtr(facts[0].PlanID()))
	s.Equal(mar1, facts[1].SegmentStart())
	s.Equal("plan_hist_b", lo.FromPtr(facts[1].PlanID()))
}

func (s *ARRServiceSuite) TestComputeSubscription_WindowCommitmentKeepsPlainUsageLines() {
	ctx := s.GetContext()
	mtr := &meter.Meter{
		ID: "mtr_win", Name: "Seats", EventName: "seat_usage",
		Aggregation:   meter.Aggregation{Type: types.AggregationMax, BucketSize: types.WindowSizeHour},
		EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, mtr))
	usagePrice := s.mustCreatePrice(&price.Price{ID: "price_win", ProductID: "prod_win", Type: types.PRICE_TYPE_USAGE, MeterID: mtr.ID, BillingModel: types.BILLING_MODEL_FLAT_FEE, BillingPeriod: types.BILLING_PERIOD_MONTHLY, Amount: decimal.NewFromInt(1), Currency: "usd"})
	fixedPrice := s.mustCreateFixedPrice("price_win_base", "prod_win", 100)

	jan1, mar1 := arrDate(2026, 1, 1), arrDate(2026, 3, 1)
	sub := activeMonthlySub("sub_win", "cus_win", "plan_win", jan1)
	s.mustCreateSub(sub, []*subscription.SubscriptionLineItem{
		fixedLine("li_win_base", fixedPrice.ID, 1, jan1),
		{ID: "li_win_usage", PriceID: usagePrice.ID, PriceType: types.PRICE_TYPE_USAGE, MeterID: mtr.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY, StartDate: jan1},
		{ID: "li_win_late", PriceID: usagePrice.ID, PriceType: types.PRICE_TYPE_USAGE, MeterID: mtr.ID, BillingPeriod: types.BILLING_PERIOD_MONTHLY, StartDate: mar1},
	})

	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(facts, 1)
	s.True(facts[0].GrossAmount().Equal(decimal.NewFromInt(1200)), facts[0].GrossAmount().String())

	s.mustCreateCommitment(&commitment.Commitment{
		ID: "cmt_win_only", SubscriptionID: sub.ID, CustomerID: sub.CustomerID, ProductID: lo.ToPtr("prod_win"), Currency: "usd",
		ScopeEntityType: types.CommitmentScopeMeter, ScopeEntityID: mtr.ID, Type: types.COMMITMENT_TYPE_AMOUNT, Value: decimal.NewFromInt(10),
		Measurement: types.CommitmentMeasurementWindow, ActiveWindows: types.ActiveWindows{{Start: types.Bucket{Hour: 9}, End: types.Bucket{Hour: 17}}},
		Binding: true, StartDate: jan1, CommitmentStatus: types.CommitmentStatusActive,
	})

	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err = s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(facts, 1)
	s.True(facts[0].GrossAmount().Equal(decimal.NewFromInt(30400)), facts[0].GrossAmount().String())
}

func (s *ARRServiceSuite) TestComputeSubscription_TenantIsolationAndCalcVersion() {
	ctxA := s.GetContext()
	ctxB := context.WithValue(ctxA, types.CtxTenantID, "tenant_other")

	mustCalcVersion := func(ctx context.Context) int {
		v, err := s.arrService.CalcVersion(ctx)
		s.Require().NoError(err)
		return v
	}

	s.Equal(1, mustCalcVersion(ctxA))
	s.GetConfig().ARR.CalcVersion = 3
	s.Equal(3, mustCalcVersion(ctxA))
	s.Equal(3, mustCalcVersion(ctxB))

	s.Require().NoError(s.GetStores().SettingsRepo.Create(ctxA, &settings.Setting{
		ID: "set_arr_a", Key: types.SettingKeyARRConfig,
		Value:         map[string]interface{}{"enabled": true, "calc_version": 7},
		EnvironmentID: types.GetEnvironmentID(ctxA), BaseModel: types.GetDefaultBaseModel(ctxA),
	}))
	s.Equal(7, mustCalcVersion(ctxA))
	s.Equal(3, mustCalcVersion(ctxB))

	s.Error(types.ValidateSettingValue(types.SettingKeyARRConfig, map[string]interface{}{"enabled": true, "calc_version": 0}))
	s.NoError(types.ValidateSettingValue(types.SettingKeyARRConfig, map[string]interface{}{"enabled": true, "calc_version": 2}))

	p := s.mustCreateFixedPrice("price_iso", "prod_iso", 100)
	start := arrDate(2026, 1, 1)
	s.mustCreateSub(activeMonthlySub("sub_iso", "cus_iso", "plan_iso", start), []*subscription.SubscriptionLineItem{fixedLine("li_iso", p.ID, 1, start)})

	s.Require().NoError(s.arrService.ComputeSubscription(ctxA, "sub_iso"))
	factsA, err := s.GetStores().ARRFactRepo.ListBySubscription(ctxA, "sub_iso")
	s.Require().NoError(err)
	s.Require().Len(factsA, 1)

	factsB, err := s.GetStores().ARRFactRepo.ListBySubscription(ctxB, "sub_iso")
	s.Require().NoError(err)
	s.Empty(factsB)
}

func (s *ARRServiceSuite) TestComputeSubscription_RepeatingDecimalNormalizedToStorageScale() {
	ctx := s.GetContext()
	p := s.mustCreatePrice(&price.Price{
		ID:                 "price_7m",
		ProductID:          "prod_7m",
		Type:               types.PRICE_TYPE_FIXED,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 7,
		Amount:             decimal.NewFromInt(1),
		Currency:           "usd",
	})
	start := arrDate(2026, 1, 1)
	sub := activeMonthlySub("sub_7m", "cus_7m", "plan_7m", start)
	sub.BillingPeriodCount = 7
	li := fixedLine("li_7m", p.ID, 1, start)
	li.BillingPeriodCount = 7
	s.mustCreateSub(sub, []*subscription.SubscriptionLineItem{li})

	s.Require().NoError(s.arrService.ComputeSubscription(ctx, sub.ID))
	facts, err := s.GetStores().ARRFactRepo.ListBySubscription(ctx, sub.ID)
	s.Require().NoError(err)
	s.Require().Len(facts, 1)
	s.Equal("1.714285714", facts[0].GrossAmount().String())
}
