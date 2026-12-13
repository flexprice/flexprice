package service

import (
	"context"
	"errors"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/coupon"
	"github.com/flexprice/flexprice/internal/domain/coupon_application"
	"github.com/flexprice/flexprice/internal/domain/coupon_association"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/taxapplied"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// failingSubRepo turns the locking read into a database error, the shape a
// transient failure takes at execution time.
type failingSubRepo struct {
	subscription.Repository
}

func (r *failingSubRepo) GetForUpdate(ctx context.Context, id string) (*subscription.Subscription, error) {
	return nil, ierr.NewError("database unavailable").Mark(ierr.ErrDatabase)
}

func (s *SubscriptionChangeV2Suite) createV2Schedule(
	targetPlanID string,
	scheduledAt time.Time,
) (*subscription.SubscriptionSchedule, *subscription.PlanChangeV2Configuration) {
	ctx := s.GetContext()

	sched := &subscription.SubscriptionSchedule{
		ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_SCHEDULE),
		SubscriptionID: s.td.sub.ID,
		ScheduleType:   types.SubscriptionScheduleChangeTypePlanChange,
		ScheduledAt:    scheduledAt,
		Status:         types.ScheduleStatusPending,
		TenantID:       types.GetTenantID(ctx),
		EnvironmentID:  types.GetEnvironmentID(ctx),
		StatusColumn:   types.StatusPublished,
		CreatedAt:      time.Now().UTC(),
		UpdatedAt:      time.Now().UTC(),
	}
	s.Require().NoError(sched.SetPlanChangeV2Config(&subscription.PlanChangeV2Configuration{
		TargetPlanID: targetPlanID,
	}))
	s.Require().NoError(s.GetStores().SubscriptionScheduleRepo.Create(ctx, sched))

	config, err := sched.GetPlanChangeV2Config()
	s.Require().NoError(err)
	s.Require().True(config.IsV2())

	return sched, config
}

// The period roll advances CurrentPeriodStart to the boundary before the plan change
// runs, so an on-time schedule sits exactly on it, not behind it.
func (s *SubscriptionChangeV2Suite) rollPeriodTo(periodStart, periodEnd time.Time) {
	ctx := s.GetContext()
	sub, err := s.GetStores().SubscriptionRepo.Get(ctx, s.td.sub.ID)
	s.Require().NoError(err)
	sub.CurrentPeriodStart = periodStart
	sub.CurrentPeriodEnd = periodEnd
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
}

// The boundary arithmetic in CalculateFixedCharges only skips the old plan's advance
// charge when the closing item ends exactly at the period end, so the executor must
// use schedule.ScheduledAt rather than time.Now().
func (s *SubscriptionChangeV2Suite) TestExecuteScheduledV2_UsesScheduledAtNotNow() {
	ctx := s.GetContext()
	boundary := s.td.periodEnd

	sched, config := s.createV2Schedule(s.td.pro.ID, boundary)
	s.rollPeriodTo(boundary, boundary.AddDate(0, 0, 30))

	s.Require().NoError(s.svc.ExecuteScheduledPlanChangeV2(ctx, sched, config, s.currentSub()))

	closed, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, s.td.baseLine.ID)
	s.Require().NoError(err)
	s.True(closed.EndDate.Equal(boundary),
		"closing item must end exactly at the boundary, got %v want %v", closed.EndDate, boundary)

	live := s.liveLineItems()
	s.Require().Len(live, 1)
	s.Equal(s.td.proBase.ID, live[0].PriceID)
	s.True(live[0].StartDate.Equal(boundary),
		"opening item must start exactly at the boundary, got %v want %v", live[0].StartDate, boundary)

	s.True(boundary.After(time.Now().UTC()),
		"the boundary must be in the future, otherwise this test cannot distinguish ScheduledAt from now")
}

func (s *SubscriptionChangeV2Suite) currentSub() *subscription.Subscription {
	sub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), s.td.sub.ID)
	s.Require().NoError(err)
	return sub
}

func (s *SubscriptionChangeV2Suite) TestExecuteScheduledV2_MarksExecutedAndRecordsResult() {
	ctx := s.GetContext()
	boundary := s.td.periodEnd

	sched, config := s.createV2Schedule(s.td.pro.ID, boundary)
	s.rollPeriodTo(boundary, boundary.AddDate(0, 0, 30))

	s.Require().NoError(s.svc.ExecuteScheduledPlanChangeV2(ctx, sched, config, s.currentSub()))

	stored, err := s.GetStores().SubscriptionScheduleRepo.Get(ctx, sched.ID)
	s.Require().NoError(err)
	s.Equal(types.ScheduleStatusExecuted, stored.Status)
	s.Require().NotNil(stored.ExecutedAt)
	s.Nil(stored.ErrorMessage)

	result, err := stored.GetPlanChangeV2Result()
	s.Require().NoError(err)
	s.Require().NotNil(result)
	s.Equal(s.td.sub.ID, result.SubscriptionID)
	s.Equal(s.td.starter.ID, result.FromPlanID)
	s.Equal(s.td.pro.ID, result.ToPlanID)
	s.Equal(string(types.SubscriptionChangeTypeUpgrade), result.ChangeType)
	s.True(result.EffectiveDate.Equal(boundary),
		"the recorded effective date is the boundary, not the execution time")
}

// A schedule whose boundary is already invoiced must not execute into that closed
// period; it fails loudly instead of end-dating line items behind existing drafts.
func (s *SubscriptionChangeV2Suite) TestExecuteScheduledV2_StaleScheduleFailsWithoutExecuting() {
	ctx := s.GetContext()
	missedBoundary := s.td.periodEnd

	sched, config := s.createV2Schedule(s.td.pro.ID, missedBoundary)

	// A catch-up roll jumped a whole period past the boundary this schedule targets.
	s.rollPeriodTo(missedBoundary.AddDate(0, 0, 30), missedBoundary.AddDate(0, 0, 60))

	err := s.svc.ExecuteScheduledPlanChangeV2(ctx, sched, config, s.currentSub())
	s.Require().Error(err)
	s.Contains(err.Error(), "missed its billing period boundary")

	stored, err := s.GetStores().SubscriptionScheduleRepo.Get(ctx, sched.ID)
	s.Require().NoError(err)
	s.Equal(types.ScheduleStatusFailed, stored.Status)
	s.Require().NotNil(stored.ErrorMessage)

	s.Equal(s.td.starter.ID, s.currentSub().PlanID, "a stale schedule must not swap the plan")
	live := s.liveLineItems()
	s.Require().Len(live, 1)
	s.Equal(s.td.starterBase.ID, live[0].PriceID, "line items must be untouched")
}

// An on-time schedule sits exactly on CurrentPeriodStart, so the staleness guard
// must not fire on the healthy path.
func (s *SubscriptionChangeV2Suite) TestExecuteScheduledV2_OnTimeScheduleIsNotStale() {
	boundary := s.td.periodEnd
	sched, _ := s.createV2Schedule(s.td.pro.ID, boundary)
	s.rollPeriodTo(boundary, boundary.AddDate(0, 0, 30))

	s.False(sched.IsStaleFor(s.currentSub()),
		"scheduled_at == current_period_start is on time, not stale")
}

// A request that can never succeed is terminal; the row must not be retried forever.
func (s *SubscriptionChangeV2Suite) TestExecuteScheduledV2_ValidationFailureMarksFailed() {
	ctx := s.GetContext()

	// Target plan == current plan fails checkPlanChangePreconditions.
	sched, config := s.createV2Schedule(s.td.starter.ID, s.td.periodEnd)
	s.rollPeriodTo(s.td.periodEnd, s.td.periodEnd.AddDate(0, 0, 30))

	err := s.svc.ExecuteScheduledPlanChangeV2(ctx, sched, config, s.currentSub())
	s.Require().Error(err)
	s.True(IsTerminalPlanChangeError(err))

	stored, err := s.GetStores().SubscriptionScheduleRepo.Get(ctx, sched.ID)
	s.Require().NoError(err)
	s.Equal(types.ScheduleStatusFailed, stored.Status)
	s.Require().NotNil(stored.ErrorMessage)
	s.Contains(*stored.ErrorMessage, "already on the target plan")
	s.Equal(s.td.starter.ID, s.currentSub().PlanID)
}

// A target plan that no longer exists cannot succeed on a retry, so it is terminal
// even though it is not a validation error.
func (s *SubscriptionChangeV2Suite) TestExecuteScheduledV2_MissingTargetPlanMarksFailed() {
	ctx := s.GetContext()

	sched, config := s.createV2Schedule("plan_does_not_exist", s.td.periodEnd)
	s.rollPeriodTo(s.td.periodEnd, s.td.periodEnd.AddDate(0, 0, 30))

	err := s.svc.ExecuteScheduledPlanChangeV2(ctx, sched, config, s.currentSub())
	s.Require().Error(err)
	s.True(IsTerminalPlanChangeError(err))

	stored, err := s.GetStores().SubscriptionScheduleRepo.Get(ctx, sched.ID)
	s.Require().NoError(err)
	s.Equal(types.ScheduleStatusFailed, stored.Status)
	s.Require().NotNil(stored.ErrorMessage)
}

// A transient failure must leave the row pending: nothing resurrects a failed schedule,
// so marking it failed on a blip would strand the change permanently.
func (s *SubscriptionChangeV2Suite) TestExecuteScheduledV2_TransientFailureLeavesPending() {
	ctx := s.GetContext()

	sched, config := s.createV2Schedule(s.td.pro.ID, s.td.periodEnd)
	s.rollPeriodTo(s.td.periodEnd, s.td.periodEnd.AddDate(0, 0, 30))
	sub := s.currentSub()

	params := s.serviceParams()
	params.SubRepo = &failingSubRepo{Repository: params.SubRepo}
	failingSvc := NewSubscriptionService(params)

	err := failingSvc.ExecuteScheduledPlanChangeV2(ctx, sched, config, sub)
	s.Require().Error(err)
	s.False(IsTerminalPlanChangeError(err))

	stored, err := s.GetStores().SubscriptionScheduleRepo.Get(ctx, sched.ID)
	s.Require().NoError(err)
	s.Equal(types.ScheduleStatusPending, stored.Status,
		"a transient failure must stay pending so another attempt can run")
	s.Nil(stored.ExecutedAt)
	s.Nil(stored.ErrorMessage)
	s.Equal(s.td.starter.ID, s.currentSub().PlanID)
}

// The dispatch guard rests on this: a v1 blob must never take the v2 path.
func (s *SubscriptionChangeV2Suite) TestScheduleDispatch_V1ConfigIsNotV2() {
	ctx := s.GetContext()

	sched := &subscription.SubscriptionSchedule{
		ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_SCHEDULE),
		SubscriptionID: s.td.sub.ID,
		ScheduleType:   types.SubscriptionScheduleChangeTypePlanChange,
		ScheduledAt:    s.td.periodEnd,
		Status:         types.ScheduleStatusPending,
		TenantID:       types.GetTenantID(ctx),
		EnvironmentID:  types.GetEnvironmentID(ctx),
		StatusColumn:   types.StatusPublished,
		CreatedAt:      time.Now().UTC(),
		UpdatedAt:      time.Now().UTC(),
	}
	s.Require().NoError(sched.SetPlanChangeConfig(&subscription.PlanChangeConfiguration{
		TargetPlanID:       s.td.pro.ID,
		ProrationBehavior:  types.ProrationBehaviorCreateProrations,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
	}))
	s.Require().NoError(s.GetStores().SubscriptionScheduleRepo.Create(ctx, sched))

	config, err := sched.GetPlanChangeV2Config()
	s.Require().NoError(err, "a v1 blob still decodes into the v2 struct")
	s.False(config.IsV2(), "a v1 blob must dispatch to the v1 executor")
}

// A carried line is repointed to the new plan's price in place and never end-dated,
// so the boundary invoice prices the closed period with the new PriceID. That is
// harmless only because carrying requires BillsIdenticallyTo, which pins the money.
func (s *SubscriptionChangeV2Suite) TestExecuteScheduledV2_CarriedLineBillsIdentically() {
	ctx := s.GetContext()

	lateral := s.createPlan("Lateral", "lateral")
	lateralBase := s.createFixedPrice(lateral.ID, "base_fee", 20)

	boundary := s.td.periodEnd
	sched, config := s.createV2Schedule(lateral.ID, boundary)
	s.rollPeriodTo(boundary, boundary.AddDate(0, 0, 30))

	s.Require().NoError(s.svc.ExecuteScheduledPlanChangeV2(ctx, sched, config, s.currentSub()))

	live := s.liveLineItems()
	s.Require().Len(live, 1)
	s.Equal(s.td.baseLine.ID, live[0].ID, "the line is carried, not replaced")
	s.Equal(lateralBase.ID, live[0].PriceID, "the carried line now points at the new plan's price")
	s.True(live[0].EndDate.IsZero(), "a carried line is never end-dated at the boundary")

	s.True(s.td.starterBase.BillsIdenticallyTo(lateralBase),
		"carrying is only permitted when the two prices bill identically, so the arrear "+
			"amount for the closed period is unchanged by the swap")
}

// elapsePeriodAndSchedule puts the subscription in the state the period scanner finds
// it in — a period that closed in the past — with a v2 change due at that boundary.
func (s *SubscriptionChangeV2Suite) elapsePeriodAndSchedule(
	targetPlanID string,
) (*subscription.Subscription, *subscription.SubscriptionSchedule) {
	ctx := s.GetContext()

	elapsedStart := time.Now().UTC().Truncate(time.Hour).AddDate(0, 0, -40)
	elapsedEnd := elapsedStart.AddDate(0, 0, 30)

	sub := s.currentSub()
	sub.CurrentPeriodStart = elapsedStart
	sub.CurrentPeriodEnd = elapsedEnd
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))

	sched := &subscription.SubscriptionSchedule{
		ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_SCHEDULE),
		SubscriptionID: sub.ID,
		ScheduleType:   types.SubscriptionScheduleChangeTypePlanChange,
		ScheduledAt:    elapsedEnd,
		Status:         types.ScheduleStatusPending,
		TenantID:       types.GetTenantID(ctx),
		EnvironmentID:  types.GetEnvironmentID(ctx),
		StatusColumn:   types.StatusPublished,
		CreatedAt:      time.Now().UTC(),
		UpdatedAt:      time.Now().UTC(),
	}
	s.Require().NoError(sched.SetPlanChangeV2Config(&subscription.PlanChangeV2Configuration{
		TargetPlanID: targetPlanID,
	}))
	s.Require().NoError(s.GetStores().SubscriptionScheduleRepo.Create(ctx, sched))

	return sub, sched
}

// processSubscriptionPeriod's invoice loop computes AND finalizes inline, and a
// finalized invoice makes a later recompute a no-op. So the v2 swap has to land
// before the loop: with the v1 hook's position the plan still ends up swapped, but
// the renewal was already billed on the old plan and cannot be corrected.
func (s *SubscriptionChangeV2Suite) TestProcessSubscriptionPeriod_V2RunsBeforeInvoicing() {
	ctx := s.GetContext()
	sub, sched := s.elapsePeriodAndSchedule(s.td.pro.ID)

	svc, ok := s.svc.(*subscriptionService)
	s.Require().True(ok)
	s.Require().NoError(svc.processSubscriptionPeriod(ctx, sub, time.Now().UTC()))

	s.Equal(s.td.pro.ID, s.currentSub().PlanID)

	stored, err := s.GetStores().SubscriptionScheduleRepo.Get(ctx, sched.ID)
	s.Require().NoError(err)
	s.Equal(types.ScheduleStatusExecuted, stored.Status)

	filter := types.NewInvoiceFilter()
	filter.SubscriptionID = sub.ID
	invoices, err := s.GetStores().InvoiceRepo.List(ctx, filter)
	s.Require().NoError(err)
	s.Require().Len(invoices, 1, "one boundary invoice for the closed period")

	boundary := invoices[0]
	s.Require().Len(boundary.LineItems, 1)
	advance := boundary.LineItems[0]

	s.Equal(s.td.proBase.ID, lo.FromPtr(advance.PriceID),
		"the advance charge for the next period must be priced on the new plan; "+
			"the old plan's price here means the swap landed after the invoice was finalized")
	s.True(advance.Amount.Equal(decimal.NewFromInt(50)))
	s.True(advance.PeriodStart.Equal(sched.ScheduledAt),
		"the advance window opens exactly at the boundary the schedule targeted")
}

// v1 keeps its original position; only v2 moved ahead of the invoice loop.
func (s *SubscriptionChangeV2Suite) TestProcessSubscriptionPeriod_V1SchedulePositionUnchanged() {
	ctx := s.GetContext()
	sub, sched := s.elapsePeriodAndSchedule(s.td.pro.ID)

	// Overwrite with a v1 configuration, leaving everything else identical.
	s.Require().NoError(sched.SetPlanChangeConfig(&subscription.PlanChangeConfiguration{
		TargetPlanID:       s.td.pro.ID,
		ProrationBehavior:  types.ProrationBehaviorNone,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
	}))
	s.Require().NoError(s.GetStores().SubscriptionScheduleRepo.Update(ctx, sched))

	config, err := sched.GetPlanChangeV2Config()
	s.Require().NoError(err)
	s.Require().False(config.IsV2(), "this row must not be picked up by the v2 pass")

	svc, ok := s.svc.(*subscriptionService)
	s.Require().True(ok)
	s.Require().NoError(svc.processPendingPlanChangeV2(ctx, sub),
		"the v2 pass is a no-op for a v1 row, leaving it to the original hook")

	s.Equal(s.td.starter.ID, s.currentSub().PlanID, "the v2 pass must not swap a v1 schedule")

	stored, err := s.GetStores().SubscriptionScheduleRepo.Get(ctx, sched.ID)
	s.Require().NoError(err)
	s.Equal(types.ScheduleStatusPending, stored.Status, "still pending for the v1 hook")
}

// createAdvanceRenewalInvoice records the renewal invoice raised ahead of [periodStart, periodEnd), billing the
// starter plan's base fee.
func (s *SubscriptionChangeV2Suite) createAdvanceRenewalInvoice(
	periodStart time.Time,
	periodEnd time.Time,
	invoiceStatus types.InvoiceStatus,
	paymentStatus types.PaymentStatus,
) *invoice.Invoice {
	ctx := s.GetContext()
	amount := s.td.starterBase.Amount
	amountPaid := decimal.Zero
	if paymentStatus == types.PaymentStatusSucceeded {
		amountPaid = amount
	}

	inv := &invoice.Invoice{
		ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE),
		CustomerID:      s.td.customer.ID,
		SubscriptionID:  &s.td.sub.ID,
		InvoiceType:     types.InvoiceTypeSubscription,
		InvoiceStatus:   invoiceStatus,
		PaymentStatus:   paymentStatus,
		Currency:        "usd",
		Subtotal:        amount,
		Total:           amount,
		AmountDue:       amount,
		AmountPaid:      amountPaid,
		AmountRemaining: amount.Sub(amountPaid),
		BillingReason:   string(types.InvoiceBillingReasonSubscriptionRenewal),
		PeriodStart:     &periodStart,
		PeriodEnd:       &periodEnd,
		BaseModel:       types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, inv))

	s.Require().NoError(s.GetStores().InvoiceLineItemRepo.Create(ctx, &invoice.InvoiceLineItem{
		ID:                     types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE_LINE_ITEM),
		InvoiceID:              inv.ID,
		CustomerID:             s.td.customer.ID,
		SubscriptionID:         &s.td.sub.ID,
		SubscriptionLineItemID: &s.td.baseLine.ID,
		PriceID:                &s.td.starterBase.ID,
		PriceType:              lo.ToPtr(string(types.PRICE_TYPE_FIXED)),
		DisplayName:            lo.ToPtr("Starter base fee"),
		Amount:                 amount,
		Quantity:               decimal.NewFromInt(1),
		Currency:               "usd",
		PeriodStart:            &periodStart,
		PeriodEnd:              &periodEnd,
		BaseModel:              types.GetDefaultBaseModel(ctx),
	}))
	return inv
}

type renewalTaxConnectionRepo struct {
	connection.Repository
	stopAfterLookup error
}

func (r *renewalTaxConnectionRepo) GetByProvider(ctx context.Context, provider types.SecretProvider) (*connection.Connection, error) {
	if _, err := r.Repository.GetByProvider(ctx, provider); err != nil {
		return nil, err
	}
	return nil, r.stopAfterLookup
}

func (s *SubscriptionChangeV2Suite) TestExecuteScheduledV2_RenewalDowngradeScopesTaxToInvoiceEntity() {
	ctx := s.GetContext()
	params := s.serviceParams()
	entityService := NewBillingEntityService(params).(*billingEntityService)
	s.Require().NoError(entityService.setMode(ctx, types.BillingEntityModeEnabled))

	boundary := s.td.periodEnd
	nextEnd := boundary.AddDate(0, 1, 0)
	s.rollPeriodTo(boundary, nextEnd)
	lite := s.createPlan("Lite", "lite")
	s.createFixedPrice(lite.ID, "base_fee", 5)
	schedule, config := s.createV2Schedule(lite.ID, boundary)

	renewal := s.createAdvanceRenewalInvoice(boundary, nextEnd, types.InvoiceStatusFinalized, types.PaymentStatusSucceeded)
	renewal.BillingEntityID = lo.ToPtr("be_renewal")
	s.Require().NoError(params.InvoiceRepo.Update(ctx, renewal))
	s.Require().NoError(params.TaxAppliedRepo.Create(ctx, &taxapplied.TaxApplied{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_TAX_APPLIED),
		EntityType:    types.TaxRateEntityTypeInvoice,
		EntityID:      renewal.ID,
		Currency:      renewal.Currency,
		Provider:      types.TaxProviderStripe,
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}))
	s.Require().NoError(params.ConnectionRepo.Create(ctx, &connection.Connection{
		ID:              "conn_stripe_renewal",
		ProviderType:    types.SecretProviderStripe,
		EnvironmentID:   types.GetEnvironmentID(ctx),
		BillingEntityID: renewal.BillingEntityID,
		BaseModel:       types.GetDefaultBaseModel(ctx),
	}))

	// Prove the provider lookup found the renewal's owned connection before any Stripe call.
	stopAfterLookup := errors.New("stop after owned connection lookup")
	params.ConnectionRepo = &renewalTaxConnectionRepo{Repository: params.ConnectionRepo, stopAfterLookup: stopAfterLookup}
	err := NewSubscriptionService(params).ExecuteScheduledPlanChangeV2(ctx, schedule, config, s.currentSub())
	s.Require().ErrorIs(err, stopAfterLookup)
}

// A scheduled change at the renewal date settles against the renewal invoice that already billed the outgoing plan:
// an invoice for the difference when the new plan costs more, a credit note on the renewal invoice when it costs less.
func (s *SubscriptionChangeV2Suite) TestExecuteScheduledV2_SettlesAgainstAdvanceRenewalInvoice() {
	tests := []struct {
		name               string
		targetPlan         string
		invoiceStatus      types.InvoiceStatus
		paymentStatus      types.PaymentStatus
		wantDifference     decimal.Decimal
		wantCredit         decimal.Decimal
		wantCreditNoteType types.CreditNoteType
		nativeTax          bool
	}{
		{"upgrade bills the difference", "pro", types.InvoiceStatusFinalized, types.PaymentStatusSucceeded, decimal.NewFromInt(30), decimal.Zero, "", false},
		{"upgrade on an unpaid renewal invoice bills the difference", "pro", types.InvoiceStatusFinalized, types.PaymentStatusPending, decimal.NewFromInt(30), decimal.Zero, "", false},
		{"downgrade refunds the overcharge", "lite", types.InvoiceStatusFinalized, types.PaymentStatusSucceeded, decimal.Zero, decimal.NewFromInt(15), types.CreditNoteTypeRefund, false},
		{"downgrade refunds the overcharge and its native tax", "lite", types.InvoiceStatusFinalized, types.PaymentStatusSucceeded, decimal.Zero, decimal.RequireFromString("16.50"), types.CreditNoteTypeRefund, true},
		{"downgrade on an unpaid renewal invoice adjusts it", "lite", types.InvoiceStatusFinalized, types.PaymentStatusPending, decimal.Zero, decimal.NewFromInt(15), types.CreditNoteTypeAdjustment, false},
		{"same price settles nothing", "lateral", types.InvoiceStatusFinalized, types.PaymentStatusSucceeded, decimal.Zero, decimal.Zero, "", false},
		{"voided renewal invoice is final", "pro", types.InvoiceStatusVoided, types.PaymentStatusPending, decimal.Zero, decimal.Zero, "", false},
		{"no renewal invoice keeps the existing flow", "pro", "", "", decimal.Zero, decimal.Zero, "", false},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			ctx := s.GetContext()
			boundary := s.td.periodEnd
			nextEnd := boundary.AddDate(0, 1, 0)

			// The renewal invoice bills one whole billing period, so anchor the subscription at the renewal date.
			sub := s.currentSub()
			sub.BillingAnchor = boundary
			s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))

			lite := s.createPlan("Lite", "lite")
			s.createFixedPrice(lite.ID, "base_fee", 5)
			lateral := s.createPlan("Lateral", "lateral")
			s.createFixedPrice(lateral.ID, "base_fee", 20)
			targetPlanID := map[string]string{"pro": s.td.pro.ID, "lite": lite.ID, "lateral": lateral.ID}[tt.targetPlan]

			sched, config := s.createV2Schedule(targetPlanID, boundary)
			s.rollPeriodTo(boundary, nextEnd)

			var renewalInvoice *invoice.Invoice
			if tt.invoiceStatus != "" {
				renewalInvoice = s.createAdvanceRenewalInvoice(boundary, nextEnd, tt.invoiceStatus, tt.paymentStatus)
			}
			if tt.nativeTax {
				tax := decimal.NewFromInt(2)
				renewalInvoice.TotalTax = tax
				renewalInvoice.Total = renewalInvoice.Subtotal.Add(tax)
				renewalInvoice.AmountDue = renewalInvoice.Total
				renewalInvoice.AmountPaid = renewalInvoice.Total
				s.Require().NoError(s.GetStores().InvoiceRepo.Update(ctx, renewalInvoice))
				s.Require().NoError(s.GetStores().TaxAppliedRepo.Create(ctx, &taxapplied.TaxApplied{
					ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_TAX_APPLIED),
					EntityID:      renewalInvoice.ID,
					EntityType:    types.TaxRateEntityTypeInvoice,
					Currency:      renewalInvoice.Currency,
					TaxBehavior:   types.TaxBehaviorExclusive,
					TaxAmount:     tax,
					TaxableAmount: renewalInvoice.Subtotal,
					EnvironmentID: types.GetEnvironmentID(ctx),
					BaseModel:     types.GetDefaultBaseModel(ctx),
				}))
			}

			s.Require().NoError(s.svc.ExecuteScheduledPlanChangeV2(ctx, sched, config, s.currentSub()))
			s.Equal(targetPlanID, s.currentSub().PlanID)

			filter := types.NewNoLimitInvoiceFilter()
			filter.SubscriptionID = s.td.sub.ID
			filter.InvoiceType = types.InvoiceTypeOneOff
			differenceInvoices, err := s.GetStores().InvoiceRepo.List(ctx, filter)
			s.Require().NoError(err)
			if tt.wantDifference.IsZero() {
				s.Empty(differenceInvoices)
			} else {
				s.Require().Len(differenceInvoices, 1)
				difference := differenceInvoices[0]
				s.True(tt.wantDifference.Equal(difference.Subtotal), "difference subtotal %s", difference.Subtotal)
				s.Equal(boundary, *difference.PeriodStart)
				s.Equal(nextEnd, *difference.PeriodEnd)
			}

			if renewalInvoice == nil {
				return
			}
			creditNotes, err := s.GetStores().CreditNoteRepo.List(ctx, &types.CreditNoteFilter{
				QueryFilter: types.NewNoLimitQueryFilter(),
				InvoiceID:   renewalInvoice.ID,
			})
			s.Require().NoError(err)
			if tt.wantCredit.IsZero() {
				s.Empty(creditNotes)
				return
			}
			s.Require().Len(creditNotes, 1)
			s.True(tt.wantCredit.Equal(creditNotes[0].TotalAmount), "credit %s", creditNotes[0].TotalAmount)
			s.Equal(tt.wantCreditNoteType, creditNotes[0].CreditNoteType)
			s.Equal(types.CreditNoteReasonOrderChange, creditNotes[0].Reason)

			credited, err := s.GetStores().InvoiceRepo.Get(ctx, renewalInvoice.ID)
			s.Require().NoError(err)
			if tt.wantCreditNoteType == types.CreditNoteTypeRefund {
				s.True(tt.wantCredit.Equal(credited.RefundedAmount), "refunded %s", credited.RefundedAmount)
				s.Equal(types.PaymentStatusPartiallyRefunded, credited.PaymentStatus)
				return
			}
			s.True(tt.wantCredit.Equal(credited.AdjustmentAmount), "adjusted %s", credited.AdjustmentAmount)
			s.True(decimal.NewFromInt(5).Equal(credited.AmountRemaining), "remaining %s", credited.AmountRemaining)
		})
	}
}

func (s *SubscriptionChangeV2Suite) TestExecuteScheduledV2_RefundsPrepaidRenewalDowngrade() {
	ctx := s.GetContext()
	boundary := s.td.periodEnd
	nextEnd := boundary.AddDate(0, 1, 0)
	sub := s.currentSub()
	sub.BillingAnchor = boundary
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))

	lite := s.createPlan("Lite", "lite")
	s.createFixedPrice(lite.ID, "base_fee", 5)
	sched, config := s.createV2Schedule(lite.ID, boundary)
	s.rollPeriodTo(boundary, nextEnd)
	renewal := s.createAdvanceRenewalInvoice(boundary, nextEnd, types.InvoiceStatusFinalized, types.PaymentStatusSucceeded)
	renewal.TotalPrepaidCreditsApplied = renewal.AmountPaid
	renewal.AmountPaid, renewal.Total, renewal.AmountDue = decimal.Zero, decimal.Zero, decimal.Zero
	s.Require().NoError(s.GetStores().InvoiceRepo.Update(ctx, renewal))

	s.Require().NoError(s.svc.ExecuteScheduledPlanChangeV2(ctx, sched, config, s.currentSub()))
	s.Equal(lite.ID, s.currentSub().PlanID)

	notes, err := s.GetStores().CreditNoteRepo.List(ctx, &types.CreditNoteFilter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		InvoiceID:   renewal.ID,
	})
	s.Require().NoError(err)
	s.Require().Len(notes, 1)
	s.Equal(types.CreditNoteTypeRefund, notes[0].CreditNoteType)
	s.Equal(types.CreditNoteStatusFinalized, notes[0].CreditNoteStatus)
	s.True(decimal.NewFromInt(15).Equal(notes[0].TotalAmount))
	credited, err := s.GetStores().InvoiceRepo.Get(ctx, renewal.ID)
	s.Require().NoError(err)
	s.Equal(types.PaymentStatusPartiallyRefunded, credited.PaymentStatus)
	s.True(decimal.NewFromInt(15).Equal(credited.RefundedAmount))
	s.True(credited.AmountRemaining.IsZero())

	wallets, err := s.GetStores().WalletRepo.GetWalletsByCustomerID(ctx, renewal.CustomerID)
	s.Require().NoError(err)
	s.Require().Len(wallets, 1)
	s.True(decimal.NewFromInt(15).Equal(wallets[0].Balance), "wallet balance %s", wallets[0].Balance)

	voided, err := NewInvoiceService(s.serviceParams()).VoidInvoice(ctx, renewal.ID, dto.InvoiceVoidRequest{})
	s.Require().NoError(err)
	s.Equal(types.PaymentStatusRefunded, voided.PaymentStatus)
	s.True(decimal.NewFromInt(20).Equal(voided.RefundedAmount), "refunded %s", voided.RefundedAmount)
	wallet, err := s.GetStores().WalletRepo.GetWalletByID(ctx, wallets[0].ID)
	s.Require().NoError(err)
	s.True(decimal.NewFromInt(20).Equal(wallet.Balance), "wallet balance %s", wallet.Balance)
}

func (s *SubscriptionChangeV2Suite) TestExecuteScheduledV2_RenewalDifferenceUsesDiscountAndBilledCurrency() {
	ctx := s.GetContext()
	boundary := s.td.periodEnd
	nextEnd := boundary.AddDate(0, 1, 0)
	sub := s.currentSub()
	sub.BillingAnchor = boundary
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))

	discount := &coupon.Coupon{
		ID:                types.GenerateUUIDWithPrefix(types.UUID_PREFIX_COUPON),
		Name:              "Half off",
		Type:              types.CouponTypePercentage,
		Cadence:           types.CouponCadenceRepeated,
		DurationInPeriods: lo.ToPtr(1),
		PercentageOff:     lo.ToPtr(decimal.NewFromInt(50)),
		EnvironmentID:     types.GetEnvironmentID(ctx),
		BaseModel:         types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CouponRepo.Create(ctx, discount))
	association := &coupon_association.CouponAssociation{
		ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_COUPON_ASSOCIATION),
		CouponID:       discount.ID,
		Coupon:         discount,
		SubscriptionID: sub.ID,
		StartDate:      sub.StartDate,
		EnvironmentID:  types.GetEnvironmentID(ctx),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CouponAssociationRepo.Create(ctx, association))

	billedCurrency := "eur"
	customer := s.td.customer
	customer.BillingCurrency = &billedCurrency
	s.Require().NoError(s.GetStores().CustomerRepo.Update(ctx, customer))

	renewal := s.createAdvanceRenewalInvoice(boundary, nextEnd, types.InvoiceStatusFinalized, types.PaymentStatusSucceeded)
	renewal.Currency = billedCurrency
	renewal.FxConversion = &types.FxConversion{ChargeCurrency: "usd", BillingCurrency: billedCurrency, Rate: decimal.NewFromInt(2)}
	s.Require().NoError(s.GetStores().InvoiceRepo.Update(ctx, renewal))
	s.Require().NoError(s.GetStores().CouponApplicationRepo.Create(ctx, &coupon_application.CouponApplication{
		ID:                  types.GenerateUUIDWithPrefix(types.UUID_PREFIX_COUPON_APPLICATION),
		CouponID:            discount.ID,
		CouponAssociationID: association.ID,
		InvoiceID:           renewal.ID,
		SubscriptionID:      &sub.ID,
		EnvironmentID:       types.GetEnvironmentID(ctx),
		BaseModel:           types.GetDefaultBaseModel(ctx),
	}))

	lineRepo := s.GetStores().InvoiceLineItemRepo
	lines, err := lineRepo.ListByInvoiceID(ctx, renewal.ID)
	s.Require().NoError(err)
	s.Require().Len(lines, 1)
	line := lines[0]
	line.Currency = billedCurrency
	line.Amount = decimal.NewFromInt(40)
	line.InvoiceLevelDiscount = decimal.NewFromInt(20)
	s.Require().NoError(lineRepo.Update(ctx, line))
	instalment := *line
	instalment.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE_LINE_ITEM)
	instalment.SubscriptionLineItemID = nil
	instalment.PriceID = nil
	instalment.BillingInstalmentID = lo.ToPtr("already_billed_instalment")
	instalment.Amount = decimal.NewFromInt(200)
	instalment.InvoiceLevelDiscount = decimal.Zero
	s.Require().NoError(lineRepo.Create(ctx, &instalment))

	sched, config := s.createV2Schedule(s.td.pro.ID, boundary)
	// The billing workflow runs pending v2 changes before computing the boundary cycle invoice.
	s.Require().NoError(s.svc.ExecuteScheduledPlanChangeV2(ctx, sched, config, s.currentSub()))

	filter := types.NewNoLimitInvoiceFilter()
	filter.SubscriptionID = sub.ID
	filter.InvoiceType = types.InvoiceTypeOneOff
	differences, err := s.GetStores().InvoiceRepo.List(ctx, filter)
	s.Require().NoError(err)
	s.Require().Len(differences, 1)
	s.Equal(billedCurrency, differences[0].Currency)
	s.True(decimal.NewFromInt(30).Equal(differences[0].Subtotal), "difference subtotal %s", differences[0].Subtotal)

	stored, err := s.GetStores().SubscriptionScheduleRepo.Get(ctx, sched.ID)
	s.Require().NoError(err)
	result, err := stored.GetPlanChangeV2Result()
	s.Require().NoError(err)
	s.Require().Len(result.RenewalCoveredLineItemIDs, 1)
	s.Equal(s.liveLineItems()[0].ID, result.RenewalCoveredLineItemIDs[0])

	applications, err := s.GetStores().CouponApplicationRepo.List(ctx, types.NewNoLimitCouponApplicationFilter())
	s.Require().NoError(err)
	s.Require().Len(applications, 1)
	s.Equal(renewal.ID, applications[0].InvoiceID)
}

func (s *SubscriptionChangeV2Suite) TestExecuteScheduledV2_RenewalFixedCouponWithRetainedAddon() {
	s.testExecuteScheduledV2RenewalFixedCoupon(false)
}

func (s *SubscriptionChangeV2Suite) TestExecuteScheduledV2_RenewalFixedCouponWithBilledInstalment() {
	s.testExecuteScheduledV2RenewalFixedCoupon(true)
}

func (s *SubscriptionChangeV2Suite) testExecuteScheduledV2RenewalFixedCoupon(withInstalment bool) {
	ctx := s.GetContext()
	boundary := s.td.periodEnd
	nextEnd := boundary.AddDate(0, 1, 0)
	sub := s.currentSub()
	sub.BillingAnchor = boundary
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))

	_, _, addonLine := s.attachAddon("retained", 20)
	discount := &coupon.Coupon{
		ID:            types.GenerateUUIDWithPrefix(types.UUID_PREFIX_COUPON),
		Name:          "20 off",
		Type:          types.CouponTypeFixed,
		Currency:      "usd",
		AmountOff:     lo.ToPtr(decimal.NewFromInt(20)),
		Cadence:       types.CouponCadenceOnce,
		RedeemBefore:  lo.ToPtr(time.Now().Add(-time.Hour)),
		EnvironmentID: types.GetEnvironmentID(ctx),
		BaseModel:     types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CouponRepo.Create(ctx, discount))
	association := &coupon_association.CouponAssociation{
		ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_COUPON_ASSOCIATION),
		CouponID:       discount.ID,
		Coupon:         discount,
		SubscriptionID: sub.ID,
		StartDate:      sub.StartDate,
		EnvironmentID:  types.GetEnvironmentID(ctx),
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().CouponAssociationRepo.Create(ctx, association))

	renewal := s.createAdvanceRenewalInvoice(boundary, nextEnd, types.InvoiceStatusFinalized, types.PaymentStatusSucceeded)
	lineRepo := s.GetStores().InvoiceLineItemRepo
	lines, err := lineRepo.ListByInvoiceID(ctx, renewal.ID)
	s.Require().NoError(err)
	s.Require().Len(lines, 1)
	base := lines[0]
	base.InvoiceLevelDiscount = decimal.NewFromInt(10)
	if withInstalment {
		base.InvoiceLevelDiscount = decimal.NewFromInt(667).Shift(-2)
		instalment := *base
		instalment.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE_LINE_ITEM)
		instalment.SubscriptionLineItemID = nil
		instalment.PriceID = nil
		instalment.BillingInstalmentID = lo.ToPtr("already_billed_instalment")
		instalment.InvoiceLevelDiscount = decimal.NewFromInt(666).Shift(-2)
		s.Require().NoError(lineRepo.Create(ctx, &instalment))
	}
	s.Require().NoError(lineRepo.Update(ctx, base))
	addon := *base
	addon.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE_LINE_ITEM)
	addon.SubscriptionLineItemID = &addonLine.ID
	addon.PriceID = &addonLine.PriceID
	s.Require().NoError(lineRepo.Create(ctx, &addon))
	s.Require().NoError(s.GetStores().CouponApplicationRepo.Create(ctx, &coupon_application.CouponApplication{
		ID:                  types.GenerateUUIDWithPrefix(types.UUID_PREFIX_COUPON_APPLICATION),
		CouponID:            discount.ID,
		CouponAssociationID: association.ID,
		InvoiceID:           renewal.ID,
		SubscriptionID:      &sub.ID,
		EnvironmentID:       types.GetEnvironmentID(ctx),
		BaseModel:           types.GetDefaultBaseModel(ctx),
	}))

	sched, config := s.createV2Schedule(s.td.pro.ID, boundary)
	s.rollPeriodTo(boundary, nextEnd)
	s.Require().NoError(s.svc.ExecuteScheduledPlanChangeV2(ctx, sched, config, s.currentSub()))

	filter := types.NewNoLimitInvoiceFilter()
	filter.SubscriptionID = sub.ID
	filter.InvoiceType = types.InvoiceTypeOneOff
	differences, err := s.GetStores().InvoiceRepo.List(ctx, filter)
	s.Require().NoError(err)
	s.Require().Len(differences, 1)
	// A fixed coupon and any billed instalment remain unchanged. Only the $30 plan difference is due.
	s.True(decimal.NewFromInt(30).Equal(differences[0].Subtotal), "difference subtotal %s", differences[0].Subtotal)
}
