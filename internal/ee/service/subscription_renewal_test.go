package service

import (
	"context"
	"fmt"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/domain/creditgrantapplication"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/settings"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

func (s *SubscriptionServiceSuite) createRenewalTestSubscription(ctx context.Context, renewsIn time.Duration, prices ...*price.Price) *subscription.Subscription {
	renewalDate := clock.Now().Add(renewsIn).Truncate(time.Second)
	periodStart := renewalDate.AddDate(0, -1, 0)
	sub := &subscription.Subscription{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		SubscriptionType:   types.SubscriptionTypeStandalone,
		SubscriptionStatus: types.SubscriptionStatusActive,
		Currency:           "usd",
		BillingAnchor:      periodStart,
		BillingCycle:       types.BillingCycleAnniversary,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		StartDate:          periodStart,
		CurrentPeriodStart: periodStart,
		CurrentPeriodEnd:   renewalDate,
		CollectionMethod:   string(types.CollectionMethodSendInvoice),
		PaymentBehavior:    string(types.PaymentBehaviorDefaultActive),
		PaymentTermsType:   lo.ToPtr(types.PaymentTermsTypeDays),
		PaymentTermsDays:   lo.ToPtr(7),
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, sub))

	for _, p := range prices {
		s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, &subscription.SubscriptionLineItem{
			ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID: sub.ID,
			CustomerID:     sub.CustomerID,
			EntityID:       sub.PlanID,
			EntityType:     types.SubscriptionLineItemEntityTypePlan,
			PriceID:        p.ID,
			PriceType:      p.Type,
			MeterID:        p.MeterID,
			InvoiceCadence: p.InvoiceCadence,
			BillingPeriod:  p.BillingPeriod,
			Quantity:       decimal.NewFromInt(1),
			Currency:       "usd",
			StartDate:      periodStart,
			BaseModel:      types.GetDefaultBaseModel(ctx),
		}))
	}
	return sub
}

func (s *SubscriptionServiceSuite) createRenewalLeadDaysSetting(ctx context.Context, leadDays int) {
	s.Require().NoError(s.GetStores().SettingsRepo.Create(ctx, &settings.Setting{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SETTING),
		Key:           types.SettingKeySubscriptionConfig,
		Value:         map[string]interface{}{"grace_period_days": 3, "renewal_invoice_lead_days": leadDays},
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}))
}

func (s *SubscriptionServiceSuite) createRenewalTestInvoice(ctx context.Context, sub *subscription.Subscription, status types.InvoiceStatus) {
	s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, &invoice.Invoice{
		ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE),
		CustomerID:      sub.CustomerID,
		SubscriptionID:  &sub.ID,
		InvoiceType:     types.InvoiceTypeSubscription,
		InvoiceStatus:   status,
		PaymentStatus:   types.PaymentStatusPending,
		Currency:        "usd",
		BillingPeriod:   lo.ToPtr(string(sub.BillingPeriod)),
		AmountDue:       decimal.NewFromInt(10),
		AmountRemaining: decimal.NewFromInt(10),
		BillingReason:   string(types.InvoiceBillingReasonSubscriptionRenewal),
		PeriodStart:     lo.ToPtr(sub.CurrentPeriodEnd),
		PeriodEnd:       lo.ToPtr(sub.CurrentPeriodEnd.AddDate(0, 1, 0)),
		BaseModel:       types.GetDefaultBaseModel(ctx),
	}))
}

func (s *SubscriptionServiceSuite) listRenewalInvoices(ctx context.Context, subscriptionID string) []*invoice.Invoice {
	filter := types.NewNoLimitInvoiceFilter()
	filter.SubscriptionID = subscriptionID
	filter.BillingReason = types.InvoiceBillingReasonSubscriptionRenewal
	filter.InvoiceStatus = []types.InvoiceStatus{
		types.InvoiceStatusDraft,
		types.InvoiceStatusFinalized,
		types.InvoiceStatusSkipped,
		types.InvoiceStatusVoided,
	}
	invoices, err := s.GetStores().InvoiceRepo.List(ctx, filter)
	s.Require().NoError(err)
	return invoices
}

func (s *SubscriptionServiceSuite) TestRaiseRenewalInvoice() {
	day := 24 * time.Hour
	fixed, usage := s.testData.prices.fixedMonthly, s.testData.prices.apiCalls

	tests := []struct {
		name            string
		leadDays        int
		renewsIn        time.Duration
		prices          []*price.Price
		existingInvoice types.InvoiceStatus
		wantRaised      bool
	}{
		{"eligible subscription gets its renewal invoice", 5, 3 * day, []*price.Price{fixed}, "", true},
		{"renewal is outside the lead window", 5, 6 * day, []*price.Price{fixed}, "", false},
		{"renewal boundary passed", 5, -day, []*price.Price{fixed}, "", false},
		{"unfinished draft at a closed renewal boundary is voided when computed", 5, -day, []*price.Price{fixed}, types.InvoiceStatusDraft, false},
		{"missing setting raises nothing", -1, 3 * day, []*price.Price{fixed}, "", false},
		{"no lead days raises nothing", 0, 3 * day, []*price.Price{fixed}, "", false},
		{"arrear charge raises nothing", 5, 3 * day, []*price.Price{fixed, usage}, "", false},
		{"unfinished draft is resumed", 5, 3 * day, []*price.Price{fixed}, types.InvoiceStatusDraft, true},
		{"existing renewal invoice is kept", 5, 3 * day, []*price.Price{fixed}, types.InvoiceStatusFinalized, false},
		{"voided renewal invoice is final", 5, 3 * day, []*price.Price{fixed}, types.InvoiceStatusVoided, false},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			ctx := s.GetContext()
			if tt.leadDays >= 0 {
				s.createRenewalLeadDaysSetting(ctx, tt.leadDays)
			}
			sub := s.createRenewalTestSubscription(ctx, tt.renewsIn, tt.prices...)
			if tt.existingInvoice != "" {
				s.createRenewalTestInvoice(ctx, sub, tt.existingInvoice)
			}
			before := len(s.listRenewalInvoices(ctx, sub.ID))
			raisedAt := clock.Now()

			s.Require().NoError(s.service.RaiseDueRenewalInvoices(ctx))
			s.Require().NoError(s.service.RaiseDueRenewalInvoices(ctx))

			invoices := s.listRenewalInvoices(ctx, sub.ID)
			if !tt.wantRaised {
				s.Len(invoices, before)
				if tt.existingInvoice == types.InvoiceStatusDraft {
					s.Require().Len(invoices, 1)
					invoiceService := NewInvoiceService(s.service.(*subscriptionService).ServiceParams)
					inv, skipped, err := invoiceService.ComputeInvoice(ctx, invoices[0].ID, nil)
					s.Require().NoError(err)
					s.True(skipped)
					s.Equal(types.InvoiceStatusVoided, inv.InvoiceStatus)
					s.Nil(inv.LastComputedAt)
					s.Error(invoiceService.FinalizeInvoice(ctx, inv.ID, dto.FinalizeInvoiceRequest{}))
				}
				return
			}

			s.Require().Len(invoices, 1)
			inv := invoices[0]
			renewalDate := sub.CurrentPeriodEnd
			s.Equal(types.InvoiceTypeSubscription, inv.InvoiceType)
			s.Equal(renewalDate, *inv.PeriodStart)
			s.Equal(renewalDate.AddDate(0, 1, 0), *inv.PeriodEnd)
			s.True(decimal.NewFromInt(10).Equal(inv.Total), "total %s", inv.Total)

			lineItems, err := s.GetStores().InvoiceLineItemRepo.ListByInvoiceID(ctx, inv.ID)
			s.Require().NoError(err)
			s.Require().Len(lineItems, 1)
			s.Equal(fixed.ID, lo.FromPtr(lineItems[0].PriceID))

			// Issued now, but payment terms count from the renewal date, so grace is unchanged.
			s.Require().NotNil(inv.IssueDate)
			s.False(inv.IssueDate.Before(raisedAt.Truncate(time.Second)))
			s.True(inv.IssueDate.Before(renewalDate))
			s.Require().NotNil(inv.DueDate)
			s.Equal(renewalDate.AddDate(0, 0, 7), *inv.DueDate)
		})
	}
}

func (s *SubscriptionServiceSuite) TestVoidingEmptyRenewalLeavesAdvanceChargesToCycle() {
	ctx := s.GetContext()
	s.createRenewalLeadDaysSetting(ctx, 5)
	sub := s.createRenewalTestSubscription(ctx, 3*24*time.Hour)
	s.Require().NoError(s.service.RaiseDueRenewalInvoices(ctx))
	invoices := s.listRenewalInvoices(ctx, sub.ID)
	s.Require().Len(invoices, 1)
	s.Equal(types.InvoiceStatusSkipped, invoices[0].InvoiceStatus)
	s.Nil(invoices[0].LastComputedAt)

	invoiceService := NewInvoiceService(s.service.(*subscriptionService).ServiceParams)
	voided, err := invoiceService.VoidInvoice(ctx, invoices[0].ID, dto.InvoiceVoidRequest{})
	s.Require().NoError(err)
	s.Equal(types.InvoiceStatusVoided, voided.InvoiceStatus)
	s.False(renewalCoversPeriod(voided))
}

func (s *SubscriptionServiceSuite) TestComputedRenewalDraftKeepsItsChargesAfterRollover() {
	ctx := s.GetContext()
	sub := s.createRenewalTestSubscription(ctx, -24*time.Hour, s.testData.prices.fixedMonthly)
	s.createRenewalTestInvoice(ctx, sub, types.InvoiceStatusDraft)
	inv := s.listRenewalInvoices(ctx, sub.ID)[0]
	computedAt := sub.CurrentPeriodEnd.Add(-time.Hour)
	inv.LastComputedAt = &computedAt
	s.Require().NoError(s.GetStores().InvoiceRepo.Update(ctx, inv))

	invoiceService := NewInvoiceService(s.service.(*subscriptionService).ServiceParams)
	recomputed, skipped, err := invoiceService.ComputeInvoice(ctx, inv.ID, nil)
	s.Require().NoError(err)
	s.False(skipped)
	s.Equal(types.InvoiceStatusDraft, recomputed.InvoiceStatus)
	s.Equal(computedAt, *recomputed.LastComputedAt)
	s.True(inv.AmountDue.Equal(recomputed.AmountDue))
	lines, err := s.GetStores().InvoiceLineItemRepo.ListByInvoiceID(ctx, inv.ID)
	s.Require().NoError(err)
	s.Empty(lines, "the renewal cannot pick up a charge it left to the cycle invoice")
}

func (s *SubscriptionServiceSuite) TestComputedRenewalDraftResumesFinalization() {
	for _, autoFinalize := range []bool{true, false} {
		name := "waits for manual finalization"
		if autoFinalize {
			name = "next tick finalizes the original draft"
		}
		s.Run(name, func() {
			s.SetupTest()
			ctx := s.GetContext()
			s.createRenewalLeadDaysSetting(ctx, 5)
			sub := s.createRenewalTestSubscription(ctx, 3*24*time.Hour, s.testData.prices.fixedMonthly)
			s.createRenewalTestInvoice(ctx, sub, types.InvoiceStatusDraft)
			draft := s.listRenewalInvoices(ctx, sub.ID)[0]
			sp := s.service.(*subscriptionService).ServiceParams
			invoiceService := NewInvoiceService(sp)
			computed, skipped, err := invoiceService.ComputeInvoice(ctx, draft.ID, nil)
			s.Require().NoError(err)
			s.Require().False(skipped)
			s.Require().NotNil(computed.LastComputedAt)
			computedAt := *computed.LastComputedAt

			settingsSvc := NewSettingsService(sp).(*settingsService)
			config, err := GetSetting[types.InvoiceConfig](settingsSvc, ctx, types.SettingKeyInvoiceConfig)
			s.Require().NoError(err)
			config.AutoFinalize = autoFinalize
			s.Require().NoError(UpdateSetting(settingsSvc, ctx, types.SettingKeyInvoiceConfig, config))

			wantStatus := types.InvoiceStatusDraft
			if autoFinalize {
				wantStatus = types.InvoiceStatusFinalized
			}
			s.Require().NoError(s.service.RaiseDueRenewalInvoices(ctx))
			s.Require().NoError(s.service.RaiseDueRenewalInvoices(ctx))
			invoices := s.listRenewalInvoices(ctx, sub.ID)
			s.Require().Len(invoices, 1)
			s.Equal(draft.ID, invoices[0].ID)
			s.Equal(wantStatus, invoices[0].InvoiceStatus)
			s.Equal(computedAt, *invoices[0].LastComputedAt)
			s.Require().NotNil(invoices[0].DueDate)
			s.Equal(sub.CurrentPeriodEnd.AddDate(0, 0, 7), *invoices[0].DueDate)
			if !autoFinalize {
				s.Require().NoError(invoiceService.FinalizeInvoice(ctx, draft.ID, dto.FinalizeInvoiceRequest{}))
				s.Equal(types.InvoiceStatusFinalized, s.listRenewalInvoices(ctx, sub.ID)[0].InvoiceStatus)
			}
		})
	}
}

type laggingRenewalInvoiceRepo struct {
	invoice.Repository
}

func (r laggingRenewalInvoiceRepo) List(ctx context.Context, filter *types.InvoiceFilter) ([]*invoice.Invoice, error) {
	if filter.BillingReason == types.InvoiceBillingReasonSubscriptionRenewal && !types.ShouldForceWriter(ctx) {
		return nil, nil
	}
	return r.Repository.List(ctx, filter)
}

func (s *SubscriptionServiceSuite) TestCycleAdvanceChargesAfterRenewalWindow() {
	for _, tt := range []struct {
		name       string
		status     types.InvoiceStatus
		computed   bool
		covers     bool
		precompute bool
	}{
		{name: "missed"},
		{name: "interrupted", status: types.InvoiceStatusDraft},
		{name: "empty", status: types.InvoiceStatusSkipped, computed: true},
		{name: "manual finalization pending", status: types.InvoiceStatusDraft, computed: true, covers: true},
		{name: "refresh a precomputed cycle draft before manual finalization", status: types.InvoiceStatusFinalized, computed: true, covers: true, precompute: true},
		{name: "finalized", status: types.InvoiceStatusFinalized, computed: true, covers: true},
		{name: "voided after computation", status: types.InvoiceStatusVoided, computed: true, covers: true},
		{name: "voided before computation", status: types.InvoiceStatusVoided},
	} {
		s.Run(tt.name, func() {
			ctx := s.GetContext()
			sub := s.createRenewalTestSubscription(ctx, -24*time.Hour, s.testData.prices.fixedMonthly)
			params := s.service.(*subscriptionService).ServiceParams
			params.InvoiceRepo = laggingRenewalInvoiceRepo{Repository: params.InvoiceRepo}
			svc := NewInvoiceService(params)
			cycle, err := svc.CreateDraftInvoiceForSubscription(ctx, dto.CreateSubscriptionDraftInvoiceRequest{
				SubscriptionID: sub.ID,
				PeriodStart:    sub.CurrentPeriodStart,
				PeriodEnd:      sub.CurrentPeriodEnd,
				ReferencePoint: types.ReferencePointPeriodEnd,
			})
			s.Require().NoError(err)
			if tt.precompute {
				initial, skipped, err := svc.ComputeInvoice(ctx, cycle.ID, nil)
				s.Require().NoError(err)
				s.False(skipped)
				s.True(initial.Subtotal.IsPositive())
				initial.LastComputedAt = lo.ToPtr(sub.CurrentPeriodEnd.Add(-2 * time.Hour))
				s.Require().NoError(params.InvoiceRepo.Update(ctx, initial))
			}

			if tt.status != "" {
				s.createRenewalTestInvoice(ctx, sub, tt.status)
				if tt.computed {
					inv := s.listRenewalInvoices(ctx, sub.ID)[0]
					inv.LastComputedAt = lo.ToPtr(sub.CurrentPeriodEnd.Add(-time.Hour))
					s.Require().NoError(s.GetStores().InvoiceRepo.Update(ctx, inv))
				}
			}

			if tt.precompute {
				s.Require().NoError(svc.FinalizeInvoice(ctx, cycle.ID, dto.FinalizeInvoiceRequest{}))
				inv, err := params.InvoiceRepo.Get(ctx, cycle.ID)
				s.Require().NoError(err)
				s.Equal(types.InvoiceStatusSkipped, inv.InvoiceStatus)
				s.True(inv.Subtotal.IsZero())
				return
			}
			inv, skipped, err := svc.ComputeInvoice(ctx, cycle.ID, nil)
			s.Require().NoError(err)
			s.Equal(tt.covers, skipped)
			s.Equal(tt.covers, inv.Subtotal.IsZero())
		})
	}
}

func (s *SubscriptionServiceSuite) TestRenewalIncludesSavedFutureLines() {
	ctx := s.GetContext()
	s.createRenewalLeadDaysSetting(ctx, 5)
	sub := s.createRenewalTestSubscription(ctx, 3*24*time.Hour, s.testData.prices.fixedMonthly)
	repo := s.GetStores().SubscriptionLineItemRepo
	items, err := repo.ListBySubscription(ctx, sub)
	s.Require().NoError(err)
	s.Require().Len(items, 1)
	x, y := sub.CurrentPeriodEnd, sub.CurrentPeriodEnd.AddDate(0, 1, 0)
	old := *items[0]
	old.EndDate = x
	s.Require().NoError(repo.Update(ctx, &old))

	for _, start := range []time.Time{x, x.AddDate(0, 0, 3), y} {
		next := old
		next.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM)
		next.StartDate = start
		next.EndDate = time.Time{}
		s.Require().NoError(repo.Create(ctx, &next))
	}
	s.Require().NoError(s.service.RaiseDueRenewalInvoices(ctx))
	renewals := s.listRenewalInvoices(ctx, sub.ID)
	s.Require().Len(renewals, 1)
	lines, err := s.GetStores().InvoiceLineItemRepo.ListByInvoiceID(ctx, renewals[0].ID)
	s.Require().NoError(err)
	s.Require().Len(lines, 2)
	s.ElementsMatch([]time.Time{x, x.AddDate(0, 0, 3)},
		[]time.Time{lo.FromPtr(lines[0].PeriodStart), lo.FromPtr(lines[1].PeriodStart)})
}

func (s *SubscriptionServiceSuite) TestParentRenewalIncludesContinuingGroupedChild() {
	ctx := s.GetContext()
	s.createRenewalLeadDaysSetting(ctx, 5)
	fixed := s.testData.prices.fixedMonthly
	parent := s.createRenewalTestSubscription(ctx, 3*24*time.Hour, fixed)
	parent.SubscriptionType = types.SubscriptionTypeParent
	repo := s.GetStores().SubscriptionRepo
	s.Require().NoError(repo.Update(ctx, parent))
	for _, endsAtBoundary := range []bool{false, true} {
		child := s.createRenewalTestSubscription(ctx, 3*24*time.Hour, fixed)
		child.SubscriptionType = types.SubscriptionTypeGroupedInvoicing
		child.ParentSubscriptionID = &parent.ID
		if endsAtBoundary {
			child.EndDate = &parent.CurrentPeriodEnd
		}
		s.Require().NoError(repo.Update(ctx, child))
	}
	s.Require().NoError(s.service.RaiseDueRenewalInvoices(ctx))

	filter := types.NewNoLimitInvoiceFilter()
	filter.BillingReason = types.InvoiceBillingReasonSubscriptionRenewal
	invoices, err := s.GetStores().InvoiceRepo.List(ctx, filter)
	s.Require().NoError(err)
	s.Require().Len(invoices, 1)
	s.Equal(parent.ID, lo.FromPtr(invoices[0].SubscriptionID))
	s.True(invoices[0].Subtotal.Equal(decimal.NewFromInt(20)), "subtotal %s", invoices[0].Subtotal)
}

func (s *SubscriptionServiceSuite) TestRenewalPaymentRespectsCurrentPeriodAndCycleBalance() {
	ctx := s.GetContext()
	sub := s.createRenewalTestSubscription(ctx, 3*24*time.Hour, s.testData.prices.fixedMonthly)
	sub.PaymentBehavior = string(types.PaymentBehaviorAllowIncomplete)
	sub.CollectionMethod = string(types.CollectionMethodChargeAutomatically)
	stores := s.GetStores()
	s.Require().NoError(stores.SubscriptionRepo.Update(ctx, sub))
	s.createRenewalTestInvoice(ctx, sub, types.InvoiceStatusFinalized)
	renewal := s.listRenewalInvoices(ctx, sub.ID)[0]
	state := func() types.SubscriptionStatus {
		latest, err := stores.SubscriptionRepo.Get(ctx, sub.ID)
		s.Require().NoError(err)
		return latest.SubscriptionStatus
	}

	s.Require().NoError(s.service.MarkSubscriptionIncomplete(ctx, renewal.ID))
	s.Equal(types.SubscriptionStatusActive, state())
	renewal.LastComputedAt = lo.ToPtr(clock.Now())
	renewal.AmountRemaining = decimal.Zero
	renewal.PaymentStatus = types.PaymentStatusSucceeded
	s.Require().NoError(stores.InvoiceRepo.Update(ctx, renewal))
	s.Require().NoError(s.service.HandleSubscriptionActivatingInvoicePaid(ctx, renewal))
	s.Equal(types.SubscriptionStatusActive, state())

	x := sub.CurrentPeriodEnd
	renewal.DueDate = &x
	cga := &creditgrantapplication.CreditGrantApplication{
		SubscriptionID:    sub.ID,
		PeriodStart:       x,
		ApplicationReason: types.ApplicationReasonRecurringCreditGrant,
	}
	grants := NewCreditGrantService(s.service.(*subscriptionService).ServiceParams)
	gated, err := grants.ShouldGateApplicationOnPayment(ctx, sub, cga)
	s.Require().NoError(err)
	s.True(gated, "early payment must wait for rollover")

	sub.CurrentPeriodStart = x
	sub.CurrentPeriodEnd = x.AddDate(0, 1, 0)
	s.Require().NoError(stores.SubscriptionRepo.Update(ctx, sub))
	renewal.AmountRemaining = decimal.NewFromInt(10)
	renewal.PaymentStatus = types.PaymentStatusFailed
	s.Require().NoError(stores.InvoiceRepo.Update(ctx, renewal))
	gated, err = grants.ShouldGateApplicationOnPayment(ctx, sub, cga)
	s.Require().NoError(err)
	s.True(gated, "failed renewal holds the upcoming period's grant")
	cga.PeriodStart = x.AddDate(0, 0, 7)
	gated, err = grants.ShouldGateApplicationOnPayment(ctx, sub, cga)
	s.Require().NoError(err)
	s.True(gated, "failed renewal also holds a weekly grant within the billing period")
	s.Require().NoError(s.service.MarkSubscriptionIncomplete(ctx, renewal.ID))
	s.Equal(types.SubscriptionStatusActive, state())
	ids, err := stores.SubscriptionRepo.MarkOverdueGatedSubscriptionsIncomplete(ctx, x.AddDate(0, 0, 11), 10)
	s.Require().NoError(err)
	s.Contains(ids, sub.ID)
	s.Equal(types.SubscriptionStatusIncomplete, state())

	cycle := &invoice.Invoice{
		ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE),
		CustomerID:      sub.CustomerID,
		SubscriptionID:  &sub.ID,
		InvoiceType:     types.InvoiceTypeSubscription,
		InvoiceStatus:   types.InvoiceStatusFinalized,
		PaymentStatus:   types.PaymentStatusPending,
		BillingReason:   string(types.InvoiceBillingReasonSubscriptionCycle),
		Currency:        "usd",
		PeriodStart:     lo.ToPtr(x.AddDate(0, -1, 0)),
		PeriodEnd:       &x,
		AmountRemaining: decimal.NewFromInt(10),
		BaseModel:       types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(stores.InvoiceRepo.Create(ctx, cycle))
	renewal.AmountRemaining = decimal.Zero
	renewal.PaymentStatus = types.PaymentStatusSucceeded
	s.Require().NoError(stores.InvoiceRepo.Update(ctx, renewal))
	s.Require().NoError(s.service.HandleSubscriptionActivatingInvoicePaid(ctx, renewal))
	s.Equal(types.SubscriptionStatusIncomplete, state())
	gated, err = grants.ShouldGateApplicationOnPayment(ctx, sub, cga)
	s.Require().NoError(err)
	s.True(gated, "the unpaid cycle still holds the grant")

	cycle.AmountRemaining = decimal.Zero
	cycle.PaymentStatus = types.PaymentStatusSucceeded
	s.Require().NoError(stores.InvoiceRepo.Update(ctx, cycle))
	s.Require().NoError(s.service.HandleSubscriptionActivatingInvoicePaid(ctx, cycle))
	s.Equal(types.SubscriptionStatusActive, state())
	gated, err = grants.ShouldGateApplicationOnPayment(ctx, sub, cga)
	s.Require().NoError(err)
	s.False(gated)
}

func (s *SubscriptionServiceSuite) TestPayingOlderRenewalChecksCurrentAndOverdueBalances() {
	for _, oldestFirst := range []bool{true, false} {
		name := "current first"
		if oldestFirst {
			name = "oldest first"
		}
		s.Run(name, func() {
			ctx := s.GetContext()
			sub := s.createRenewalTestSubscription(ctx, -30*24*time.Hour, s.testData.prices.fixedMonthly)
			sub.PaymentBehavior = string(types.PaymentBehaviorDefaultIncomplete)
			sub.CollectionMethod = string(types.CollectionMethodSendInvoice)
			stores := s.GetStores()
			s.createRenewalTestInvoice(ctx, sub, types.InvoiceStatusFinalized)
			old := s.listRenewalInvoices(ctx, sub.ID)[0]
			old.LastComputedAt = lo.ToPtr(sub.CurrentPeriodEnd.Add(-time.Hour))
			old.DueDate = lo.ToPtr(clock.Now().Add(-time.Hour))
			s.Require().NoError(stores.InvoiceRepo.Update(ctx, old))

			sub.CurrentPeriodStart = old.PeriodEnd.UTC()
			sub.CurrentPeriodEnd = sub.CurrentPeriodStart.AddDate(0, 1, 0)
			s.Require().NoError(stores.SubscriptionRepo.Update(ctx, sub))
			currentPeriod := *sub
			currentPeriod.CurrentPeriodEnd = sub.CurrentPeriodStart
			s.createRenewalTestInvoice(ctx, &currentPeriod, types.InvoiceStatusFinalized)
			current, err := findRenewalInvoice(ctx, stores.InvoiceRepo, sub.ID, sub.CurrentPeriodStart)
			s.Require().NoError(err)
			s.Require().NotNil(current)
			current.LastComputedAt = lo.ToPtr(sub.CurrentPeriodStart.Add(-time.Hour))
			s.Require().NoError(stores.InvoiceRepo.Update(ctx, current))
			ids, err := stores.SubscriptionRepo.MarkOverdueGatedSubscriptionsIncomplete(ctx, clock.Now(), 0)
			s.Require().NoError(err)
			s.Contains(ids, sub.ID)

			pay := func(inv *invoice.Invoice) types.SubscriptionStatus {
				inv.AmountRemaining = decimal.Zero
				inv.PaymentStatus = types.PaymentStatusSucceeded
				s.Require().NoError(stores.InvoiceRepo.Update(ctx, inv))
				s.Require().NoError(s.service.HandleSubscriptionActivatingInvoicePaid(ctx, inv))
				state, err := stores.SubscriptionRepo.Get(ctx, sub.ID)
				s.Require().NoError(err)
				return state.SubscriptionStatus
			}
			first, last := current, old
			if oldestFirst {
				first, last = old, current
			}
			s.Equal(types.SubscriptionStatusIncomplete, pay(first))
			s.Equal(types.SubscriptionStatusActive, pay(last))
		})
	}
}

func (s *SubscriptionServiceSuite) TestFailedEarlyRenewalKeepsSubscriptionActiveThroughGrace() {
	ctx := s.GetContext()
	stores := s.GetStores()
	for _, payDuringGrace := range []bool{false, true} {
		s.Run(fmt.Sprintf("paid_during_grace_%t", payDuringGrace), func() {
			sub := s.createRenewalTestSubscription(ctx, 5*24*time.Hour, s.testData.prices.fixedMonthly)
			sub.PaymentBehavior = string(types.PaymentBehaviorAllowIncomplete)
			sub.CollectionMethod = string(types.CollectionMethodChargeAutomatically)
			s.Require().NoError(stores.SubscriptionRepo.Update(ctx, sub))
			s.createRenewalTestInvoice(ctx, sub, types.InvoiceStatusFinalized)
			renewal := s.listRenewalInvoices(ctx, sub.ID)[0]
			due := *renewal.PeriodStart
			renewal.LastComputedAt = lo.ToPtr(clock.Now())
			renewal.DueDate = &due
			renewal.PaymentStatus = types.PaymentStatusFailed
			s.Require().NoError(stores.InvoiceRepo.Update(ctx, renewal))
			state := func() types.SubscriptionStatus {
				current, err := stores.SubscriptionRepo.Get(ctx, sub.ID)
				s.Require().NoError(err)
				return current.SubscriptionStatus
			}
			s.Require().NoError(s.service.MarkSubscriptionIncomplete(ctx, renewal.ID))
			s.Equal(types.SubscriptionStatusActive, state(), "first decline before renewal")

			sub.CurrentPeriodStart, sub.CurrentPeriodEnd = due, *renewal.PeriodEnd
			s.Require().NoError(stores.SubscriptionRepo.Update(ctx, sub))
			for _, day := range []int{0, 3, 10} {
				s.Require().NoError(s.service.MarkSubscriptionIncomplete(ctx, renewal.ID))
				ids, err := stores.SubscriptionRepo.MarkOverdueGatedSubscriptionsIncomplete(ctx, due.AddDate(0, 0, day), 10)
				s.Require().NoError(err)
				s.NotContains(ids, sub.ID)
				s.Equal(types.SubscriptionStatusActive, state(), "day %d", day)
			}
			if payDuringGrace {
				invoices := NewInvoiceService(s.service.(*subscriptionService).ServiceParams)
				s.Require().NoError(invoices.UpdatePaymentStatus(ctx, renewal.ID, types.PaymentStatusSucceeded, nil))
			}
			ids, err := stores.SubscriptionRepo.MarkOverdueGatedSubscriptionsIncomplete(ctx, due.AddDate(0, 0, 10).Add(time.Second), 10)
			s.Require().NoError(err)
			if payDuringGrace {
				s.NotContains(ids, sub.ID)
				s.Equal(types.SubscriptionStatusActive, state())
			} else {
				s.Contains(ids, sub.ID)
				s.Equal(types.SubscriptionStatusIncomplete, state())
			}
		})
	}
}

func (s *SubscriptionChangeV2Suite) TestAdvanceRenewalAndScheduledPlanChanges() {
	ctx := s.GetContext()
	x := s.openRenewalWindow()
	sched, config := s.createV2Schedule(s.td.pro.ID, x)
	s.Require().NoError(s.svc.RaiseDueRenewalInvoices(ctx))

	repo := s.GetStores().InvoiceRepo
	early, err := findRenewalInvoice(ctx, repo, s.td.sub.ID, x)
	s.Require().NoError(err)
	s.Require().NotNil(early)
	s.Equal(types.InvoiceStatusFinalized, early.InvoiceStatus)
	s.True(early.Subtotal.Equal(s.td.starterBase.Amount), "subtotal %s", early.Subtotal)

	s.rollPeriodTo(x, *early.PeriodEnd)
	s.Require().NoError(s.svc.ExecuteScheduledPlanChangeV2(ctx, sched, config, s.currentSub()))
	s.Equal(s.td.pro.ID, s.currentSub().PlanID)
	same, err := repo.Get(ctx, early.ID)
	s.Require().NoError(err)
	s.Equal(early.Subtotal, same.Subtotal)

	filter := types.NewNoLimitInvoiceFilter()
	filter.SubscriptionID = s.td.sub.ID
	filter.SkipLineItems = true
	invoices, err := repo.List(ctx, filter)
	s.Require().NoError(err)
	s.Require().Len(invoices, 1)
}

func (s *SubscriptionChangeV2Suite) TestAdvanceRenewalAndImmediatePlanChanges() {
	ctx := s.GetContext()
	x := s.openRenewalWindow()
	upgrade, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID,
		s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations), clock.Now())
	s.Require().NoError(err)
	s.Equal(types.SubscriptionChangeTypeUpgrade, upgrade.ChangeType)
	s.Require().NoError(s.svc.RaiseDueRenewalInvoices(ctx))
	repo := s.GetStores().InvoiceRepo
	early, err := findRenewalInvoice(ctx, repo, s.td.sub.ID, x)
	s.Require().NoError(err)
	s.Require().NotNil(early)
	s.True(early.Subtotal.Equal(s.td.proBase.Amount), "subtotal %s", early.Subtotal)

	downgrade, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID,
		s.changeRequest(s.td.starter.ID, types.ProrationBehaviorCreateProrations), clock.Now())
	s.Require().NoError(err)
	s.Equal(types.SubscriptionChangeTypeDowngrade, downgrade.ChangeType)
	s.Require().NoError(s.svc.RaiseDueRenewalInvoices(ctx))
	same, err := repo.Get(ctx, early.ID)
	s.Require().NoError(err)
	s.Equal(early.Subtotal, same.Subtotal)
}

func (s *SubscriptionChangeV2Suite) openRenewalWindow() time.Time {
	ctx := s.GetContext()
	x := clock.Now().AddDate(0, 0, 3).Truncate(time.Second)
	sub := s.currentSub()
	sub.CurrentPeriodStart, sub.CurrentPeriodEnd = x.AddDate(0, -1, 0), x
	sub.BillingAnchor = sub.CurrentPeriodStart
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
	settings := NewSettingsService(s.serviceParams()).(*settingsService)
	s.Require().NoError(UpdateSetting(settings, ctx, types.SettingKeySubscriptionConfig,
		types.SubscriptionConfig{GracePeriodDays: 3, RenewalInvoiceLeadDays: 5}))
	return x
}
