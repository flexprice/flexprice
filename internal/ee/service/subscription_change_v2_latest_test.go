package service

import (
	"fmt"
	"slices"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// addPlanPrice publishes a price on the plan: a monthly prepaid fee unless modify says otherwise.
func (s *SubscriptionChangeV2Suite) addPlanPrice(p *plan.Plan, amount int64, modify func(*price.Price)) *price.Price {
	ctx := s.GetContext()
	rate := s.createFixedPrice(p.ID, types.GenerateUUID(), amount).CopyWith(ctx, nil)
	if modify != nil {
		modify(rate)
	}
	s.Require().NoError(s.GetStores().PriceRepo.Update(ctx, rate, false))
	return rate
}

func meteredBy(meterID string) func(*price.Price) {
	return func(p *price.Price) {
		p.Type, p.MeterID, p.InvoiceCadence = types.PRICE_TYPE_USAGE, meterID, types.InvoiceCadenceArrear
	}
}

func (s *SubscriptionChangeV2Suite) createCallsMeter() string {
	ctx := s.GetContext()
	m := &meter.Meter{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_METER), Name: "Calls", EventName: "call",
		Aggregation: meter.Aggregation{Type: types.AggregationSum, Field: "units"},
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, m))
	return m.ID
}

// subscribe signs a new customer up and bills the opening, so both pricing modes start from real invoices.
func (s *SubscriptionChangeV2Suite) subscribe(mode types.SubscriptionPricingMode, planID string, start time.Time) *subscription.Subscription {
	ctx := s.GetContext()
	cust := &customer.Customer{
		ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER), ExternalID: types.GenerateUUID(),
		Name: "Parity Co", BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, cust))
	resp, err := s.svc.CreateSubscription(ctx, dto.CreateSubscriptionRequest{
		CustomerID: cust.ID, PlanID: planID, Currency: "usd", StartDate: &start, PricingMode: mode,
		BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingCycle: types.BillingCycleAnniversary,
	})
	s.Require().NoError(err)
	return s.reload(resp.ID)
}

func (s *SubscriptionChangeV2Suite) reload(id string) *subscription.Subscription {
	sub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), id)
	s.Require().NoError(err)
	return sub
}

func (s *SubscriptionChangeV2Suite) use(sub *subscription.Subscription, meterID string, at time.Time, units int64) {
	ctx := s.GetContext()
	cust, err := s.GetStores().CustomerRepo.Get(ctx, sub.CustomerID)
	s.Require().NoError(err)
	s.Require().NoError(s.GetStores().MeterUsageRepo.BulkInsertMeterUsage(ctx, []*events.MeterUsage{{
		Event: events.Event{
			ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_EVENT), EventName: "call", Timestamp: at,
			TenantID: types.GetTenantID(ctx), EnvironmentID: types.GetEnvironmentID(ctx),
			ExternalCustomerID: cust.ExternalID, CustomerID: cust.ID,
		},
		MeterID: meterID, QtyTotal: decimal.NewFromInt(units),
	}}))
}

// ledger is every charge and credit the subscription has been billed, in a form two subscriptions can
// compare, with the total invoiced.
func (s *SubscriptionChangeV2Suite) ledger(sub *subscription.Subscription) ([]string, string) {
	ctx := s.GetContext()
	filter := types.NewNoLimitInvoiceFilter()
	filter.SubscriptionID = sub.ID
	invoices, err := s.GetStores().InvoiceRepo.List(ctx, filter)
	s.Require().NoError(err)

	var rows []string
	total := decimal.Zero
	for _, inv := range invoices {
		for _, li := range inv.LineItems {
			total = total.Add(li.Amount)
			rows = append(rows, fmt.Sprintf("%s %s qty=%s %s %s..%s", inv.BillingReason, lo.FromPtr(li.PriceID),
				li.Quantity, li.Amount.Round(6), lo.FromPtr(li.PeriodStart).Format(time.RFC3339), lo.FromPtr(li.PeriodEnd).Format(time.RFC3339)))
		}
	}
	wallets, err := s.GetStores().WalletRepo.GetWalletsByCustomerID(ctx, sub.CustomerID)
	s.Require().NoError(err)
	for _, w := range wallets {
		rows = append(rows, "wallet "+w.Balance.Round(6).String())
	}
	slices.Sort(rows)
	return rows, total.Round(6).String()
}

// planHistory lists every plan charge the subscription has had. Each one must stay readable by its own ID,
// because invoices refer to it.
func (s *SubscriptionChangeV2Suite) planHistory(sub *subscription.Subscription) []*subscription.SubscriptionLineItem {
	ctx := s.GetContext()
	filter := types.NewNoLimitSubscriptionLineItemFilter()
	filter.SubscriptionIDs = []string{sub.ID}
	items, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, filter)
	s.Require().NoError(err)

	s.Len(lo.UniqBy(items, func(li *subscription.SubscriptionLineItem) string { return li.ID }), len(items))
	for _, item := range items {
		found, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, item.ID)
		s.Require().NoError(err)
		s.Equal(item.PriceID, found.PriceID)
		s.True(item.EndDate.Equal(found.EndDate))
	}
	return items
}

func quoted(resp *dto.SubscriptionChangeV2Response) []string {
	rows := []string{string(resp.ChangeType)}
	for _, changed := range resp.ChangedResources.Invoices {
		amount := decimal.Zero
		if changed.Invoice != nil {
			amount = changed.Invoice.AmountDue
		} else if changed.WalletTransaction != nil && changed.WalletTransaction.Transaction != nil {
			amount = changed.WalletTransaction.Amount
		}
		rows = append(rows, fmt.Sprintf("%s %s", changed.Action, amount.Round(6)))
	}
	return rows
}

// A plan change must bill a Latest subscription exactly as it bills a Manual one: the quote, the
// settlement and the invoice that closes the period.
func (s *SubscriptionChangeV2Suite) TestLatestPlanChangeBillsLikeManual() {
	usageOnly := func(from, to *plan.Plan, meterID string) {
		s.addPlanPrice(from, 1, meteredBy(meterID))
		s.addPlanPrice(to, 2, meteredBy(meterID))
	}
	withFees := func(from, to *plan.Plan, meterID string) {
		usageOnly(from, to, meterID)
		s.addPlanPrice(from, 30, nil)
		s.addPlanPrice(to, 90, nil)
	}
	withSetupFee := func(from, to *plan.Plan, meterID string) {
		withFees(from, to, meterID)
		s.addPlanPrice(to, 25, func(p *price.Price) { p.BillingPeriod = types.BILLING_PERIOD_ONETIME })
	}
	inArrears := func(from, to *plan.Plan, meterID string) {
		arrear := func(p *price.Price) { p.InvoiceCadence = types.InvoiceCadenceArrear }
		usageOnly(from, to, meterID)
		s.addPlanPrice(from, 30, arrear)
		s.addPlanPrice(to, 90, arrear)
	}
	reset := func(r *dto.SubscriptionChangeV2Request) {
		r.BillingPeriodBehaviour = types.BillingPeriodBehaviourAnchorAtEffect
	}
	atPeriodEnd := func(r *dto.SubscriptionChangeV2Request) { r.ChangeAt = lo.ToPtr(types.ScheduleTypePeriodEnd) }

	changeBack := func(sub *subscription.Subscription, from *plan.Plan, meterID string, at time.Time) {
		s.use(sub, meterID, at.Add(time.Hour), 7)
		_, err := s.svc.ExecutePlanChange(s.GetContext(), sub.ID, s.changeRequest(from.ID, types.ProrationBehaviorCreateProrations), at)
		s.Require().NoError(err)
	}
	moveToManual := func(sub *subscription.Subscription, _ *plan.Plan, _ string, _ time.Time) {
		sub = s.reload(sub.ID)
		sub.PricingMode = types.SubscriptionPricingManual
		s.Require().NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), sub))
	}

	// June has 30 days, so a change on day 10 leaves two thirds of the period.
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name     string
		behavior types.ProrationBehavior
		plans    func(from, to *plan.Plan, meterID string)
		modify   func(*dto.SubscriptionChangeV2Request)
		// prorates turns proration on for the subscription itself, which decides how arrears are split.
		prorates bool
		// then runs after the change, ten days before the period closes.
		then   func(sub *subscription.Subscription, from *plan.Plan, meterID string, at time.Time)
		billed string
	}{
		{name: "usage only", behavior: types.ProrationBehaviorCreateProrations, plans: usageOnly, billed: "13"},
		{name: "upgrade with proration", behavior: types.ProrationBehaviorCreateProrations, plans: withFees, billed: "173"},
		{name: "upgrade without proration", behavior: types.ProrationBehaviorNone, plans: withFees, billed: "133"},
		{name: "downgrade credits the wallet", behavior: types.ProrationBehaviorCreateProrations, billed: "131",
			plans: func(from, to *plan.Plan, meterID string) { withFees(to, from, meterID) }},
		{name: "billing period reset", behavior: types.ProrationBehaviorCreateProrations, plans: withFees, modify: reset, billed: "203"},
		{name: "billing period reset without proration", behavior: types.ProrationBehaviorNone, plans: withFees, modify: reset, billed: "223"},
		{name: "setup fee with proration", behavior: types.ProrationBehaviorCreateProrations, plans: withSetupFee, billed: "198"},
		{name: "setup fee without proration", behavior: types.ProrationBehaviorNone, plans: withSetupFee, billed: "133"},
		{name: "fixed fee in arrears", behavior: types.ProrationBehaviorCreateProrations, plans: inArrears, billed: "43"},
		{name: "fixed fee in arrears, prorated", behavior: types.ProrationBehaviorCreateProrations, plans: inArrears, prorates: true, billed: "83"},
		{name: "at period end", behavior: types.ProrationBehaviorNone, plans: withFees, modify: atPeriodEnd, billed: "128"},
		{name: "and back again", behavior: types.ProrationBehaviorCreateProrations, plans: withFees, then: changeBack, billed: "120"},
		{name: "then moved to Manual by hand", behavior: types.ProrationBehaviorCreateProrations, plans: withFees, then: moveToManual, billed: "173"},
		{name: "and back again, then moved to Manual by hand", behavior: types.ProrationBehaviorCreateProrations, plans: withFees, billed: "120",
			then: func(sub *subscription.Subscription, from *plan.Plan, meterID string, at time.Time) {
				changeBack(sub, from, meterID, at)
				moveToManual(sub, from, meterID, at)
			}},
		{name: "then the old plan's prices are withdrawn", behavior: types.ProrationBehaviorCreateProrations, plans: withFees, billed: "173",
			then: func(_ *subscription.Subscription, from *plan.Plan, _ string, _ time.Time) {
				filter := types.NewNoLimitPriceFilter().WithEntityIDs([]string{from.ID}).WithEntityType(types.PRICE_ENTITY_TYPE_PLAN)
				rates, err := s.GetStores().PriceRepo.List(s.GetContext(), filter)
				s.Require().NoError(err)
				for _, rate := range rates {
					ended := rate.CopyWith(s.GetContext(), nil)
					ended.EndDate, ended.Status = lo.ToPtr(start.AddDate(0, 0, 1)), types.StatusArchived
					s.Require().NoError(s.GetStores().PriceRepo.Update(s.GetContext(), ended, true))
				}
			}},
	} {
		s.Run(tc.name, func() {
			s.SetupTest()
			ctx := s.GetContext()
			from, to := s.createPlan("From", "from"), s.createPlan("To", "to")
			meterID := s.createCallsMeter()
			tc.plans(from, to, meterID)
			at := start.AddDate(0, 0, 10)
			req := s.changeRequest(to.ID, tc.behavior)
			if tc.modify != nil {
				tc.modify(&req)
			}

			modes := []types.SubscriptionPricingMode{types.SubscriptionPricingManual, types.SubscriptionPricingLatest}
			subs := map[types.SubscriptionPricingMode]*subscription.Subscription{}
			quotes, ledgers := map[types.SubscriptionPricingMode][]string{}, map[types.SubscriptionPricingMode][]string{}
			for _, mode := range modes {
				sub := s.subscribe(mode, from.ID, start)
				if tc.prorates {
					sub.ProrationBehavior = types.ProrationBehaviorCreateProrations
					s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
				}
				s.use(sub, meterID, at.AddDate(0, 0, -1), 3)
				s.use(sub, meterID, at.AddDate(0, 0, 1), 5)
				resp, err := s.svc.ExecutePlanChange(ctx, sub.ID, req, at)
				s.Require().NoError(err, mode)
				subs[mode], quotes[mode] = sub, quoted(resp)
			}
			for _, mode := range modes {
				sub := subs[mode]
				if tc.then != nil {
					tc.then(sub, from, meterID, at.AddDate(0, 0, 10))
				}
				s.Require().NoError(s.svc.(*subscriptionService).processSubscriptionPeriod(ctx, s.reload(sub.ID), start.AddDate(0, 0, 41)), mode)

				var billed string
				ledgers[mode], billed = s.ledger(sub)
				s.Equal(tc.billed, billed, mode)
				s.planHistory(sub)
			}
			s.Equal(quotes[types.SubscriptionPricingManual], quotes[types.SubscriptionPricingLatest])
			s.Equal(ledgers[types.SubscriptionPricingManual], ledgers[types.SubscriptionPricingLatest])
		})
	}
}

func (s *SubscriptionChangeV2Suite) TestLatestPlanChangePreviewWritesNothing() {
	ctx := s.GetContext()
	from, to := s.createPlan("From", "from"), s.createPlan("To", "to")
	meterID := s.createCallsMeter()
	s.addPlanPrice(from, 30, nil)
	s.addPlanPrice(from, 1, meteredBy(meterID))
	s.addPlanPrice(to, 90, nil)
	s.addPlanPrice(to, 2, meteredBy(meterID))
	sub := s.subscribe(types.SubscriptionPricingLatest, from.ID, clock.Now().Truncate(time.Hour).AddDate(0, 0, -10))
	s.use(sub, meterID, clock.Now().Add(-time.Hour), 3)

	// Reset the period, so the preview has to quote the outgoing period as well as the settlement.
	req := s.changeRequest(to.ID, types.ProrationBehaviorCreateProrations)
	req.BillingPeriodBehaviour = types.BillingPeriodBehaviourAnchorAtEffect
	history := s.planHistory(sub)
	billed, _ := s.ledger(sub)

	preview, err := s.svc.PreviewPlanChange(ctx, sub.ID, req)
	s.Require().NoError(err)
	s.Equal(sub, s.reload(sub.ID))
	s.Equal(history, s.planHistory(sub))
	unchanged, _ := s.ledger(sub)
	s.Equal(billed, unchanged)

	executed, err := s.svc.ExecutePlanChange(ctx, sub.ID, req, clock.Now())
	s.Require().NoError(err)
	s.Len(quoted(preview), 3)
	s.Equal(quoted(preview), quoted(executed))
	moves := func(resp *dto.SubscriptionChangeV2Response) []string {
		return lo.Map(resp.ChangedResources.LineItems, func(li dto.ChangedLineItem, _ int) string {
			return fmt.Sprintf("%s %s x%s", li.ChangeAction, li.PriceID, li.Quantity)
		})
	}
	s.Len(moves(preview), 4)
	s.ElementsMatch(moves(preview), moves(executed))
}

// The paid fee has a replacement waiting for the next period. That gives it an end date, but it was
// still paid for and has to be refunded.
func (s *SubscriptionChangeV2Suite) TestLatestPlanChangeRefundsAFeeBeingReplaced() {
	from, to := s.createPlan("From", "from"), s.createPlan("To", "to")
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	replacedAt := start.AddDate(0, 0, 5)
	paid := s.addPlanPrice(from, 30, func(p *price.Price) { p.EndDate = &replacedAt })
	s.addPlanPrice(from, 45, func(p *price.Price) { p.ParentPriceID, p.StartDate = paid.ID, &replacedAt })
	s.addPlanPrice(to, 90, nil)
	sub := s.subscribe(types.SubscriptionPricingLatest, from.ID, start)

	req := s.changeRequest(to.ID, types.ProrationBehaviorCreateProrations)
	resp, err := s.svc.ExecutePlanChange(s.GetContext(), sub.ID, req, start.AddDate(0, 0, 10))
	s.Require().NoError(err)

	s.Equal([]string{"upgrade", "created 40"}, quoted(resp), "a third of June used: 60 for the new plan less 20 for the old")
	s.Equal([]string{paid.ID}, lo.FilterMap(s.planHistory(sub), func(li *subscription.SubscriptionLineItem, _ int) (string, bool) {
		return li.PriceID, li.EntityID == from.ID
	}), "the replacement never took effect")
}

func (s *SubscriptionChangeV2Suite) TestLatestPlanChangeRejections() {
	for _, tc := range []struct {
		name   string
		price  func(*price.Price)
		modify func(*dto.SubscriptionChangeV2Request)
	}{
		{"chosen prices", nil, func(r *dto.SubscriptionChangeV2Request) { r.IncludePriceIDs = &[]string{} }},
		{"no price in the subscription's currency", func(p *price.Price) { p.Currency = "eur" }, nil},
		{"a target price Latest cannot bill", func(p *price.Price) { p.TrialPeriodDays = 7 }, nil},
		{"every target price starts later", func(p *price.Price) { p.StartDate = lo.ToPtr(clock.Now().AddDate(0, 0, 3)) }, nil},
	} {
		s.Run(tc.name, func() {
			s.SetupTest()
			ctx := s.GetContext()
			from, to := s.createPlan("From", "from"), s.createPlan("To", "to")
			s.addPlanPrice(from, 30, nil)
			s.addPlanPrice(to, 90, tc.price)
			sub := s.subscribe(types.SubscriptionPricingLatest, from.ID, clock.Now().Truncate(time.Hour).AddDate(0, 0, -10))
			req := s.changeRequest(to.ID, types.ProrationBehaviorCreateProrations)
			if tc.modify != nil {
				tc.modify(&req)
			}

			_, err := s.svc.PreviewPlanChange(ctx, sub.ID, req)
			s.True(ierr.IsValidation(err), "%v", err)
			_, err = s.svc.ExecutePlanChange(ctx, sub.ID, req, clock.Now())
			s.True(ierr.IsValidation(err), "%v", err)
			s.Equal(sub, s.reload(sub.ID))
		})
	}
}

// Requests are timed before they lock the subscription, and a late renewal leaves the period end in the
// past. Neither may put a new plan ahead of the one it replaces.
func (s *SubscriptionChangeV2Suite) TestLatestPlanChangeCannotPrecedeTheCurrentPlan() {
	startedAt := clock.Now().Truncate(time.Hour)
	for _, tc := range []struct {
		name        string
		start       time.Time
		changedAt   time.Time
		effectiveAt time.Time
		changeAt    *types.ScheduleType
	}{
		{"timed before a change that committed first", startedAt.AddDate(0, 0, -10), startedAt, startedAt.Add(-time.Second), nil},
		{"timed with a change that committed first", startedAt.AddDate(0, 0, -10), startedAt, startedAt, nil},
		{"at a period end that already passed", startedAt.AddDate(0, 0, -40), startedAt, clock.Now(), lo.ToPtr(types.ScheduleTypePeriodEnd)},
		{"before the subscription starts", startedAt.AddDate(0, 0, 10), time.Time{}, clock.Now(), nil},
		{"as the subscription starts", startedAt.AddDate(0, 0, -10), time.Time{}, startedAt.AddDate(0, 0, -10), nil},
	} {
		s.Run(tc.name, func() {
			s.SetupTest()
			ctx := s.GetContext()
			from, current, to := s.createPlan("From", "from"), s.createPlan("Current", "current"), s.createPlan("To", "to")
			// Latest cannot be paid in advance before it starts.
			s.addPlanPrice(from, 30, func(p *price.Price) { p.InvoiceCadence = types.InvoiceCadenceArrear })
			s.addPlanPrice(current, 60, nil)
			s.addPlanPrice(to, 90, nil)
			sub := s.subscribe(types.SubscriptionPricingLatest, from.ID, tc.start)
			if !tc.changedAt.IsZero() {
				_, err := s.svc.ExecutePlanChange(ctx, sub.ID, s.changeRequest(current.ID, types.ProrationBehaviorNone), tc.changedAt)
				s.Require().NoError(err)
			}
			sub, history := s.reload(sub.ID), s.planHistory(sub)

			req := s.changeRequest(to.ID, types.ProrationBehaviorNone)
			req.ChangeAt = tc.changeAt
			_, err := s.svc.ExecutePlanChange(ctx, sub.ID, req, tc.effectiveAt)
			s.True(ierr.IsValidation(err), "%v", err)
			s.Equal(sub, s.reload(sub.ID))
			s.Equal(history, s.planHistory(sub))
		})
	}
}
