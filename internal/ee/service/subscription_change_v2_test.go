package service

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/addon"
	"github.com/flexprice/flexprice/internal/domain/addonassociation"
	"github.com/flexprice/flexprice/internal/domain/creditgrant"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/entitlement"
	"github.com/flexprice/flexprice/internal/domain/entitlementgrant"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/interfaces"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

type SubscriptionChangeV2Suite struct {
	testutil.BaseServiceTestSuite
	svc interfaces.SubscriptionService
	td  changeV2TestData
}

type changeV2TestData struct {
	customer    *customer.Customer
	starter     *plan.Plan
	pro         *plan.Plan
	starterBase *price.Price
	proBase     *price.Price
	sub         *subscription.Subscription
	baseLine    *subscription.SubscriptionLineItem
	periodStart time.Time
	periodEnd   time.Time
}

func TestSubscriptionChangeV2(t *testing.T) {
	suite.Run(t, new(SubscriptionChangeV2Suite))
}

func (s *SubscriptionChangeV2Suite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.svc = NewSubscriptionService(s.serviceParams())
	s.setupTestData()
}

func (s *SubscriptionChangeV2Suite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
}

func (s *SubscriptionChangeV2Suite) serviceParams() ServiceParams {
	st := s.GetStores()
	return ServiceParams{
		Logger:                     s.GetLogger(),
		Config:                     s.GetConfig(),
		DB:                         s.GetDB(),
		CheckoutSessionRepo:        st.CheckoutSessionRepo,
		SubRepo:                    st.SubscriptionRepo,
		CommitmentRepo:             st.CommitmentRepo,
		BillingTermRepo:            st.BillingTermRepo,
		BillingInstalmentRepo:      st.BillingInstalmentRepo,
		SubscriptionLineItemRepo:   st.SubscriptionLineItemRepo,
		SubscriptionPhaseRepo:      st.SubscriptionPhaseRepo,
		SubScheduleRepo:            st.SubscriptionScheduleRepo,
		PlanRepo:                   st.PlanRepo,
		PriceRepo:                  st.PriceRepo,
		PriceUnitRepo:              st.PriceUnitRepo,
		EventRepo:                  st.EventRepo,
		MeterRepo:                  st.MeterRepo,
		MeterUsageRepo:             st.MeterUsageRepo,
		MeterUsageCheckpointRepo:   st.MeterUsageCheckpointRepo,
		CustomerRepo:               st.CustomerRepo,
		InvoiceRepo:                st.InvoiceRepo,
		EmailThreadRepo:            st.EmailThreadRepo,
		HostedInvoiceTokenRepo:     st.HostedInvoiceTokenRepo,
		InvoiceLineItemRepo:        st.InvoiceLineItemRepo,
		EntitlementRepo:            st.EntitlementRepo,
		EntitlementGrantRepo:       st.EntitlementGrantRepo,
		EnvironmentRepo:            st.EnvironmentRepo,
		FeatureRepo:                st.FeatureRepo,
		TenantRepo:                 st.TenantRepo,
		UserRepo:                   st.UserRepo,
		AuthRepo:                   st.AuthRepo,
		WalletRepo:                 st.WalletRepo,
		PaymentRepo:                st.PaymentRepo,
		CreditGrantRepo:            st.CreditGrantRepo,
		CreditGrantApplicationRepo: st.CreditGrantApplicationRepo,
		CouponRepo:                 st.CouponRepo,
		CouponAssociationRepo:      st.CouponAssociationRepo,
		CouponApplicationRepo:      st.CouponApplicationRepo,
		AddonRepo:                  st.AddonRepo,
		AddonAssociationRepo:       st.AddonAssociationRepo,
		ConnectionRepo:             st.ConnectionRepo,
		SettingsRepo:               st.SettingsRepo,
		TaxAssociationRepo:         st.TaxAssociationRepo,
		TaxRateRepo:                st.TaxRateRepo,
		TaxAppliedRepo:             st.TaxAppliedRepo,
		AlertLogsRepo:              st.AlertLogsRepo,
		PlanPriceSyncRepo:          st.PlanPriceSyncRepo,
		AddonPriceSyncRepo:         st.AddonPriceSyncRepo,
		EventPublisher:             s.GetPublisher(),
		WebhookPublisher:           s.GetWebhookPublisher(),
		ProrationCalculator:        s.GetCalculator(),
		IntegrationFactory:         s.GetIntegrationFactory(),
	}
}

func (s *SubscriptionChangeV2Suite) setupTestData() {
	ctx := s.GetContext()

	// Period must contain time.Now() (change effective date).
	s.td.periodStart = time.Now().UTC().Truncate(time.Hour).AddDate(0, 0, -10)
	s.td.periodEnd = s.td.periodStart.AddDate(0, 0, 30)

	s.td.customer = &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: "cust_change_v2",
		Name:       "Change V2 Co",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, s.td.customer))

	s.td.starter = s.createPlan("Starter", "starter")
	s.td.pro = s.createPlan("Pro", "pro")

	s.td.starterBase = s.createFixedPrice(s.td.starter.ID, "base_fee", 20)
	s.td.proBase = s.createFixedPrice(s.td.pro.ID, "base_fee", 50)

	s.td.sub = s.createSubscription(s.td.starter.ID)
	s.td.baseLine = s.createLineItem(s.td.sub, s.td.starterBase, s.td.starter)
}

func (s *SubscriptionChangeV2Suite) createPlan(name, lookupKey string) *plan.Plan {
	ctx := s.GetContext()
	p := &plan.Plan{
		ID:        types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PLAN),
		Name:      name,
		LookupKey: lookupKey,
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PlanRepo.Create(ctx, p))
	return p
}

func (s *SubscriptionChangeV2Suite) createFixedPrice(planID, lookupKey string, amount int64) *price.Price {
	ctx := s.GetContext()
	p := &price.Price{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		Amount:             decimal.NewFromInt(amount),
		Currency:           "usd",
		Type:               types.PRICE_TYPE_FIXED,
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           planID,
		LookupKey:          lookupKey,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, p))
	return p
}

func (s *SubscriptionChangeV2Suite) createSubscription(planID string) *subscription.Subscription {
	ctx := s.GetContext()
	sub := &subscription.Subscription{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
		CustomerID:         s.td.customer.ID,
		PlanID:             planID,
		SubscriptionStatus: types.SubscriptionStatusActive,
		SubscriptionType:   types.SubscriptionTypeStandalone,
		Currency:           "usd",
		BillingAnchor:      s.td.periodStart,
		StartDate:          s.td.periodStart,
		CurrentPeriodStart: s.td.periodStart,
		CurrentPeriodEnd:   s.td.periodEnd,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		BillingCycle:       types.BillingCycleAnniversary,
		Timezone:           "UTC",
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, sub))
	return sub
}

func (s *SubscriptionChangeV2Suite) createLineItem(
	sub *subscription.Subscription,
	p *price.Price,
	pl *plan.Plan,
) *subscription.SubscriptionLineItem {
	ctx := s.GetContext()
	item := &subscription.SubscriptionLineItem{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
		SubscriptionID:     sub.ID,
		CustomerID:         sub.CustomerID,
		EntityID:           pl.ID,
		EntityType:         types.SubscriptionLineItemEntityTypePlan,
		PlanDisplayName:    pl.Name,
		PriceID:            p.ID,
		PriceType:          p.Type,
		Quantity:           decimal.NewFromInt(1),
		Currency:           sub.Currency,
		BillingPeriod:      p.BillingPeriod,
		BillingPeriodCount: p.BillingPeriodCount,
		InvoiceCadence:     p.InvoiceCadence,
		StartDate:          sub.CurrentPeriodStart,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, item))
	return item
}

func (s *SubscriptionChangeV2Suite) recordBilled(lineItemID string, amount decimal.Decimal) {
	ctx := s.GetContext()
	periodStart := s.td.periodStart
	periodEnd := s.td.periodEnd

	s.NoError(s.GetStores().InvoiceLineItemRepo.Create(ctx, &invoice.InvoiceLineItem{
		ID:                     types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE_LINE_ITEM),
		InvoiceID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE),
		CustomerID:             s.td.customer.ID,
		SubscriptionID:         &s.td.sub.ID,
		SubscriptionLineItemID: &lineItemID,
		Amount:                 amount,
		Quantity:               decimal.NewFromInt(1),
		Currency:               "usd",
		PeriodStart:            &periodStart,
		PeriodEnd:              &periodEnd,
		BaseModel:              types.GetDefaultBaseModel(ctx),
	}))
}

func (s *SubscriptionChangeV2Suite) changeRequest(targetPlanID string, behavior types.ProrationBehavior) dto.SubscriptionChangeV2Request {
	return dto.SubscriptionChangeV2Request{
		TargetPlanID:      targetPlanID,
		ProrationBehavior: behavior,
	}
}

func (s *SubscriptionChangeV2Suite) liveLineItems() []*subscription.SubscriptionLineItem {
	ctx := s.GetContext()
	sub, err := s.GetStores().SubscriptionRepo.Get(ctx, s.td.sub.ID)
	s.Require().NoError(err)
	items, err := s.GetStores().SubscriptionLineItemRepo.ListBySubscription(ctx, sub)
	s.Require().NoError(err)

	live := make([]*subscription.SubscriptionLineItem, 0, len(items))
	for _, item := range items {
		if item.EndDate.IsZero() {
			live = append(live, item)
		}
	}
	return live
}

func (s *SubscriptionChangeV2Suite) TestExecute_UpgradeSwapsInPlace() {
	ctx := s.GetContext()
	effectiveFrom := time.Now().UTC()

	resp, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID, s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations), effectiveFrom)
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	s.Equal(types.SubscriptionChangeTypeUpgrade, resp.ChangeType, "$20 → $50 is an upgrade")
	s.Equal(s.td.starter.ID, resp.FromPlan.ID)
	s.Equal(s.td.pro.ID, resp.ToPlan.ID)

	reloaded, err := s.GetStores().SubscriptionRepo.Get(ctx, s.td.sub.ID)
	s.Require().NoError(err)
	s.Equal(s.td.sub.ID, reloaded.ID, "the subscription row survives a plan change")
	s.Equal(s.td.pro.ID, reloaded.PlanID)
	s.True(reloaded.BillingAnchor.Equal(s.td.sub.BillingAnchor), "the anchor is the metronome; it must not move")
	s.True(reloaded.CurrentPeriodStart.Equal(s.td.sub.CurrentPeriodStart))
	s.True(reloaded.CurrentPeriodEnd.Equal(s.td.sub.CurrentPeriodEnd))

	live := s.liveLineItems()
	s.Require().Len(live, 1, "exactly one live base-fee line after the swap")
	s.Equal(s.td.proBase.ID, live[0].PriceID)

	closed, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, s.td.baseLine.ID)
	s.Require().NoError(err)
	s.False(closed.EndDate.IsZero(), "the old line is closed, not deleted")
	s.True(closed.EndDate.Equal(effectiveFrom), "closed exactly at the effective date")
	s.True(live[0].StartDate.Equal(closed.EndDate), "line items must tile with no gap or overlap")
}

func (s *SubscriptionChangeV2Suite) TestExecute_LateralIdenticalPrice_CarriesLineToTargetPlan() {
	ctx := s.GetContext()

	lateral := s.createPlan("Lateral", "lateral")
	lateralBase := s.createFixedPrice(lateral.ID, "base_fee", 20)

	invoicesBefore := s.countInvoices()

	resp, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID, s.changeRequest(lateral.ID, types.ProrationBehaviorCreateProrations), time.Now().UTC())
	s.Require().NoError(err)
	s.Equal(types.SubscriptionChangeTypeLateral, resp.ChangeType)

	reloaded, err := s.GetStores().SubscriptionRepo.Get(ctx, s.td.sub.ID)
	s.Require().NoError(err)
	s.Equal(lateral.ID, reloaded.PlanID, "the plan still swaps")

	live := s.liveLineItems()
	s.Require().Len(live, 1)
	s.Equal(s.td.baseLine.ID, live[0].ID, "the line item keeps its id — the service was never interrupted")
	s.Equal(s.td.baseLine.StartDate, live[0].StartDate, "and its usage window")
	// Billing does not change, but ownership does: a line still pointing at the old
	// plan's price would bill off a plan the subscription has left, and plan-price
	// sync — re-anchored to the target here — would never see it.
	s.Equal(lateralBase.ID, live[0].PriceID, "the carried line bills off the target plan's price")
	s.Equal(lateral.ID, live[0].EntityID, "and is owned by the target plan")

	s.Require().Len(resp.ChangedResources.LineItems, 1, "repointing a carried line is a change the caller must see")
	s.Equal(dto.ChangedLineItemActionUpdated, resp.ChangedResources.LineItems[0].ChangeAction)
	s.Equal(lateralBase.ID, resp.ChangedResources.LineItems[0].PriceID)

	s.Equal(invoicesBefore, s.countInvoices(), "net zero on an unchanged service must raise no invoice")
}

func (s *SubscriptionChangeV2Suite) TestExecute_ProrationNone_SwapsWithoutMoney() {
	ctx := s.GetContext()
	invoicesBefore := s.countInvoices()

	_, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID, s.changeRequest(s.td.pro.ID, types.ProrationBehaviorNone), time.Now().UTC())
	s.Require().NoError(err)

	reloaded, err := s.GetStores().SubscriptionRepo.Get(ctx, s.td.sub.ID)
	s.Require().NoError(err)
	s.Equal(s.td.pro.ID, reloaded.PlanID, "the service still swaps")

	live := s.liveLineItems()
	s.Require().Len(live, 1)
	s.Equal(s.td.proBase.ID, live[0].PriceID, "billed at the new price from here on")

	s.Equal(invoicesBefore, s.countInvoices(), "proration_behavior=none must not settle anything")
}

func (s *SubscriptionChangeV2Suite) TestExecute_DowngradeCreditsWallet() {
	ctx := s.GetContext()

	s.NoError(s.GetStores().SubscriptionLineItemRepo.Delete(ctx, s.td.baseLine.ID))
	s.Require().NoError(s.GetStores().SubscriptionRepo.UpdatePlan(ctx, s.td.sub.ID, s.td.pro.ID))
	sub, err := s.GetStores().SubscriptionRepo.Get(ctx, s.td.sub.ID)
	s.Require().NoError(err)
	s.td.baseLine = s.createLineItem(sub, s.td.proBase, s.td.pro)

	// Need a billed charge so the removal credit has a basis.
	s.recordBilled(s.td.baseLine.ID, s.td.proBase.Amount)

	resp, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID, s.changeRequest(s.td.starter.ID, types.ProrationBehaviorCreateProrations), time.Now().UTC())
	s.Require().NoError(err)
	s.Equal(types.SubscriptionChangeTypeDowngrade, resp.ChangeType)

	wallets, err := s.GetStores().WalletRepo.GetWalletsByFilter(ctx, &types.WalletFilter{
		QueryFilter: types.NewDefaultQueryFilter(),
	})
	s.Require().NoError(err)
	s.Require().NotEmpty(wallets, "the residual credit must reach the customer, not be discarded")
	s.True(wallets[0].Balance.GreaterThan(decimal.Zero))
}

func (s *SubscriptionChangeV2Suite) TestPreviewWritesNothing() {
	ctx := s.GetContext()
	invoicesBefore := s.countInvoices()

	resp, err := s.svc.PreviewPlanChange(ctx, s.td.sub.ID, s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations))
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	reloaded, err := s.GetStores().SubscriptionRepo.Get(ctx, s.td.sub.ID)
	s.Require().NoError(err)
	s.Equal(s.td.starter.ID, reloaded.PlanID, "preview must not swap the plan")

	live := s.liveLineItems()
	s.Require().Len(live, 1)
	s.Equal(s.td.baseLine.ID, live[0].ID, "preview must not touch line items")
	s.Equal(invoicesBefore, s.countInvoices(), "preview must not raise an invoice")
}

func (s *SubscriptionChangeV2Suite) TestPreviewMatchesExecute() {
	ctx := s.GetContext()
	req := s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations)

	preview, err := s.svc.PreviewPlanChange(ctx, s.td.sub.ID, req)
	s.Require().NoError(err)
	s.Require().Len(preview.ChangedResources.Invoices, 1)
	quoted := preview.ChangedResources.Invoices[0].Invoice.AmountDue

	executed, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID, req, time.Now().UTC())
	s.Require().NoError(err)
	s.Require().Len(executed.ChangedResources.Invoices, 1)
	charged := executed.ChangedResources.Invoices[0].Invoice.AmountDue

	s.True(quoted.Equal(charged), "quoted %s but charged %s", quoted, charged)
	s.Equal(preview.ChangeType, executed.ChangeType)
	s.Len(preview.ChangedResources.LineItems, len(executed.ChangedResources.LineItems))
}

// The swap re-anchors the subscription to the target plan's price sequence, so a preview
// that still reports the outgoing plan's is describing a subscription execute never leaves.
func (s *SubscriptionChangeV2Suite) TestPreviewMatchesExecute_OnTheTargetPriceSequence() {
	ctx := s.GetContext()

	s.createUsagePriceWithSequence(s.td.pro.ID, 7)
	s.Require().EqualValues(0, s.currentSub().SyncedPriceSequence)

	req := s.changeRequest(s.td.pro.ID, types.ProrationBehaviorNone)

	preview, err := s.svc.PreviewPlanChange(ctx, s.td.sub.ID, req)
	s.Require().NoError(err)
	s.EqualValues(7, preview.Subscription.SyncedPriceSequence)

	executed, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID, req, time.Now().UTC())
	s.Require().NoError(err)
	s.Equal(preview.Subscription.SyncedPriceSequence, executed.Subscription.SyncedPriceSequence)
	s.EqualValues(7, s.currentSub().SyncedPriceSequence, "and the stored row agrees")
}

// A subscription with a markup opens the target plan's usage charge on a marked-up price.
func (s *SubscriptionChangeV2Suite) TestExecute_MarkupCarriesToTargetPlan() {
	ctx := s.GetContext()
	target := s.createUsagePriceWithSequence(s.td.pro.ID, 7)
	sub := s.currentSub()
	sub.MarkupPercent = lo.ToPtr(decimal.NewFromInt(25))
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))

	_, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID, s.changeRequest(s.td.pro.ID, types.ProrationBehaviorNone), time.Now().UTC())
	s.Require().NoError(err)

	var usage *subscription.SubscriptionLineItem
	for _, item := range s.liveLineItems() {
		if item.PriceType == types.PRICE_TYPE_USAGE {
			usage = item
		}
	}
	s.Require().NotNil(usage)

	billed, err := s.GetStores().PriceRepo.Get(ctx, usage.PriceID)
	s.Require().NoError(err)
	s.Equal(types.PRICE_ENTITY_TYPE_SUBSCRIPTION, billed.EntityType)
	s.Equal(target.ID, billed.OverriddenPriceID)
	s.Equal("1.25", billed.Amount.String())
	s.Equal("25", s.currentSub().MarkupPercent.String())
}

func (s *SubscriptionChangeV2Suite) createUsagePriceWithSequence(planID string, sequence int64) *price.Price {
	ctx := s.GetContext()

	m := &meter.Meter{
		ID:          types.GenerateUUIDWithPrefix(types.UUID_PREFIX_METER),
		Name:        "seq_meter",
		EventName:   "seq_event",
		Aggregation: meter.Aggregation{Type: types.AggregationSum, Field: "units"},
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, m))

	p := &price.Price{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		Amount:             decimal.NewFromInt(1),
		Currency:           "usd",
		Type:               types.PRICE_TYPE_USAGE,
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           planID,
		MeterID:            m.ID,
		LookupKey:          "seq_calls",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		Sequence:           sequence,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, p))
	return p
}

// A net credit is paid to the wallet, never invoiced, so the quote has to say so:
// an invoice in the preview that execute does not raise is a lie to the caller,
// and its totals would have to be negative to boot.
func (s *SubscriptionChangeV2Suite) TestPreviewMatchesExecute_OnADowngradeCredit() {
	ctx := s.GetContext()

	s.NoError(s.GetStores().SubscriptionLineItemRepo.Delete(ctx, s.td.baseLine.ID))
	s.Require().NoError(s.GetStores().SubscriptionRepo.UpdatePlan(ctx, s.td.sub.ID, s.td.pro.ID))
	sub, err := s.GetStores().SubscriptionRepo.Get(ctx, s.td.sub.ID)
	s.Require().NoError(err)
	s.td.baseLine = s.createLineItem(sub, s.td.proBase, s.td.pro)
	s.recordBilled(s.td.baseLine.ID, s.td.proBase.Amount)

	req := s.changeRequest(s.td.starter.ID, types.ProrationBehaviorCreateProrations)

	preview, err := s.svc.PreviewPlanChange(ctx, s.td.sub.ID, req)
	s.Require().NoError(err)
	s.Require().Len(preview.ChangedResources.Invoices, 1)
	quoted := preview.ChangedResources.Invoices[0]
	s.Equal(dto.ChangedInvoiceActionWalletCredit, quoted.Action, "a downgrade credit is not an invoice")
	s.Equal(dto.ChangedInvoiceStatusPreview, quoted.Status)
	s.Nil(quoted.Invoice, "quoting an invoice execute never creates misleads the caller")
	s.Require().NotNil(quoted.WalletTransaction)
	s.True(quoted.WalletTransaction.Amount.IsPositive(), "the credit is quoted as an amount owed to the customer")

	invoicesBefore := s.countInvoices()
	executed, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID, req, time.Now().UTC())
	s.Require().NoError(err)
	s.Require().Len(executed.ChangedResources.Invoices, 1)
	settled := executed.ChangedResources.Invoices[0]

	s.Equal(quoted.Action, settled.Action)
	s.Equal(dto.ChangedInvoiceStatusWalletIssued, settled.Status)
	s.Require().NotNil(settled.WalletTransaction)
	s.True(quoted.WalletTransaction.Amount.Equal(settled.WalletTransaction.Amount),
		"quoted %s but credited %s", quoted.WalletTransaction.Amount, settled.WalletTransaction.Amount)
	s.Equal(invoicesBefore, s.countInvoices(), "a net credit raises no invoice")
}

// The plan lives on the subscription row, which is read through a cache, so any
// caller can be holding a copy from before a change. Only UpdatePlan may move it.
func (s *SubscriptionChangeV2Suite) TestExecute_PlanSurvivesAStaleConcurrentUpdate() {
	ctx := s.GetContext()

	stale, err := s.GetStores().SubscriptionRepo.Get(ctx, s.td.sub.ID)
	s.Require().NoError(err)
	staleCopy := *stale
	s.Require().Equal(s.td.starter.ID, staleCopy.PlanID)

	_, err = s.svc.ExecutePlanChange(ctx, s.td.sub.ID, s.changeRequest(s.td.pro.ID, types.ProrationBehaviorNone), time.Now().UTC())
	s.Require().NoError(err)

	// Whatever that caller was actually updating — status, period, metadata — it
	// must not carry the old plan back with it.
	staleCopy.SubscriptionStatus = types.SubscriptionStatusActive
	s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, &staleCopy))

	reloaded, err := s.GetStores().SubscriptionRepo.Get(ctx, s.td.sub.ID)
	s.Require().NoError(err)
	s.Equal(s.td.pro.ID, reloaded.PlanID, "a stale writer must not undo a completed plan change")
}

func (s *SubscriptionChangeV2Suite) TestPreconditionsRejectBeforeAnyWrite() {
	ctx := s.GetContext()

	tests := []struct {
		name    string
		mutate  func(*subscription.Subscription)
		target  string
		because string
	}{
		{
			name:    "already on the target plan",
			target:  s.td.starter.ID,
			because: "a no-op change is a caller mistake, not a silent success",
		},
		{
			name:    "cancelled subscription",
			mutate:  func(sub *subscription.Subscription) { sub.SubscriptionStatus = types.SubscriptionStatusCancelled },
			because: "only active or trialing subscriptions can change plan",
		},
		{
			name:    "paused subscription",
			mutate:  func(sub *subscription.Subscription) { sub.PauseStatus = types.PauseStatusActive },
			because: "a paused subscription has no live billing to prorate",
		},
		{
			name:    "hierarchy subscription",
			mutate:  func(sub *subscription.Subscription) { sub.SubscriptionType = types.SubscriptionTypeParent },
			because: "child subscriptions would need to move too",
		},
		{
			name:    "pending cancellation",
			mutate:  func(sub *subscription.Subscription) { sub.CancelAtPeriodEnd = true },
			because: "the change would race the cancellation",
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			sub, err := s.GetStores().SubscriptionRepo.Get(ctx, s.td.sub.ID)
			s.Require().NoError(err)
			if tt.mutate != nil {
				tt.mutate(sub)
				s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
			}

			target := tt.target
			if target == "" {
				target = s.td.pro.ID
			}

			req := s.changeRequest(target, types.ProrationBehaviorCreateProrations)
			_, err = s.svc.ExecutePlanChange(ctx, s.td.sub.ID, req, time.Now().UTC())
			s.Error(err, tt.because)

			after, getErr := s.GetStores().SubscriptionRepo.Get(ctx, s.td.sub.ID)
			s.Require().NoError(getErr)
			s.Equal(s.td.starter.ID, after.PlanID, "a rejected change must mutate nothing")

			// Restore for the next case.
			after.SubscriptionStatus = types.SubscriptionStatusActive
			after.PauseStatus = types.PauseStatusNone
			after.SubscriptionType = types.SubscriptionTypeStandalone
			after.CancelAtPeriodEnd = false
			s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, after))
		})
	}
}

// renewal_invoice_lead_days can bill the next period on the current plan before it starts, and renewal does not
// bill it again.
func (s *SubscriptionChangeV2Suite) TestPlanChangeAfterTheRenewalIsInvoiced() {
	const cycle, opening = types.InvoiceBillingReasonSubscriptionCycle, types.InvoiceBillingReasonSubscriptionCreate
	for _, tc := range []struct {
		name       string
		reason     types.InvoiceBillingReason
		status     types.InvoiceStatus
		periodsAgo int
		rejected   bool
	}{
		{"issued early", cycle, types.InvoiceStatusFinalized, 0, true},
		{"still a draft", cycle, types.InvoiceStatusDraft, 0, false},
		{"skipped with nothing to pay", cycle, types.InvoiceStatusSkipped, 0, false},
		{"voided", cycle, types.InvoiceStatusVoided, 0, false},
		{"renewal that opened this period", cycle, types.InvoiceStatusFinalized, 1, false},
		{"opening invoice of the same period", opening, types.InvoiceStatusFinalized, 0, false},
	} {
		s.Run(tc.name, func() {
			s.SetupTest()
			ctx := s.GetContext()
			s.Require().NoError(s.GetStores().InvoiceRepo.Create(ctx, &invoice.Invoice{
				ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE),
				CustomerID:     s.td.customer.ID,
				SubscriptionID: &s.td.sub.ID,
				InvoiceType:    types.InvoiceTypeSubscription,
				InvoiceStatus:  tc.status,
				BillingReason:  string(tc.reason),
				Currency:       "usd",
				PeriodStart:    lo.ToPtr(s.td.periodStart.AddDate(0, 0, -30*tc.periodsAgo)),
				PeriodEnd:      lo.ToPtr(s.td.periodEnd.AddDate(0, 0, -30*tc.periodsAgo)),
				BaseModel:      types.GetDefaultBaseModel(ctx),
			}))

			// The immediate request runs last, because it is the one that moves the plan when it is allowed.
			atPeriodEnd, immediate := s.deferredRequest(s.td.pro.ID), s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations)
			_, previewEndErr := s.svc.PreviewPlanChange(ctx, s.td.sub.ID, atPeriodEnd)
			_, previewNowErr := s.svc.PreviewPlanChange(ctx, s.td.sub.ID, immediate)
			_, scheduleErr := s.svc.ExecutePlanChange(ctx, s.td.sub.ID, atPeriodEnd, time.Now().UTC())
			scheduled := s.pendingPlanChange() != nil
			immediate.OnConflictPolicies = &dto.SubscriptionChangeConflictPolicies{OnPendingSchedule: types.OnPendingSchedulePolicySupersede}
			_, executeErr := s.svc.ExecutePlanChange(ctx, s.td.sub.ID, immediate, time.Now().UTC())

			for request, err := range map[string]error{
				"preview at period end": previewEndErr, "preview now": previewNowErr, "schedule": scheduleErr, "execute now": executeErr,
			} {
				if tc.rejected {
					s.True(ierr.IsValidation(err), "%s: %v", request, err)
					s.ErrorContains(err, "next period is already invoiced", request)
				} else {
					s.NoError(err, request)
				}
			}
			s.Equal(!tc.rejected, scheduled)
			s.Equal(lo.Ternary(tc.rejected, s.td.starter.ID, s.td.pro.ID), s.currentSub().PlanID)

			// A change already scheduled when the renewal was invoiced still applies once it is due.
			if tc.rejected {
				schedule, config := s.createV2Schedule(s.td.pro.ID, s.td.periodEnd)
				s.NoError(s.svc.ExecuteScheduledPlanChangeV2(ctx, schedule, config, s.currentSub()))
				s.Equal(s.td.pro.ID, s.currentSub().PlanID)
			}
		})
	}
}

func (s *SubscriptionChangeV2Suite) TestExecute_ReanchorsPriceSyncSequence() {
	ctx := s.GetContext()

	_, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID, s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations), time.Now().UTC())
	s.Require().NoError(err)

	expected, err := s.GetStores().PlanPriceSyncRepo.CurrentPlanSequence(ctx, s.td.pro.ID)
	s.Require().NoError(err)

	reloaded, err := s.GetStores().SubscriptionRepo.Get(ctx, s.td.sub.ID)
	s.Require().NoError(err)
	s.Equal(expected, reloaded.SyncedPriceSequence,
		"the watermark must be re-anchored to the new plan, or sync will never select this sub again")
}

func (s *SubscriptionChangeV2Suite) countInvoices() int {
	ctx := s.GetContext()
	invoices, err := s.GetStores().InvoiceRepo.List(ctx, &types.InvoiceFilter{
		QueryFilter: types.NewNoLimitQueryFilter(),
	})
	s.Require().NoError(err)
	return len(invoices)
}

func (s *SubscriptionChangeV2Suite) TestExecute_NettedInvoiceCarriesCreditLine() {
	ctx := s.GetContext()

	s.recordBilled(s.td.baseLine.ID, s.td.starterBase.Amount)

	resp, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID,
		s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations), time.Now().UTC())
	s.Require().NoError(err)
	s.Require().Len(resp.ChangedResources.Invoices, 1)

	inv := resp.ChangedResources.Invoices[0].Invoice
	s.Require().NotNil(inv)

	var sawCredit bool
	for _, li := range inv.LineItems {
		if li.Amount.IsNegative() {
			sawCredit = true
		}
	}
	s.True(sawCredit, "the unused-time credit must appear as a negative line on the netted invoice")
}

func (s *SubscriptionChangeV2Suite) attachAddon(name string, amount int64) (*addon.Addon, *addonassociation.AddonAssociation, *subscription.SubscriptionLineItem) {
	ctx := s.GetContext()

	a := &addon.Addon{
		ID:        types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ADDON),
		Name:      name,
		LookupKey: name,
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().AddonRepo.Create(ctx, a))

	p := &price.Price{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		Amount:             decimal.NewFromInt(amount),
		Currency:           "usd",
		Type:               types.PRICE_TYPE_FIXED,
		EntityType:         types.PRICE_ENTITY_TYPE_ADDON,
		EntityID:           a.ID,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, p))

	assoc := &addonassociation.AddonAssociation{
		ID:          types.GenerateUUIDWithPrefix(types.UUID_PREFIX_ADDON_ASSOCIATION),
		EntityID:    s.td.sub.ID,
		EntityType:  types.AddonAssociationEntityTypeSubscription,
		AddonID:     a.ID,
		AddonStatus: types.AddonStatusActive,
		StartDate:   &s.td.periodStart,
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().AddonAssociationRepo.Create(ctx, assoc))

	item := &subscription.SubscriptionLineItem{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
		SubscriptionID:     s.td.sub.ID,
		CustomerID:         s.td.sub.CustomerID,
		EntityID:           a.ID,
		EntityType:         types.SubscriptionLineItemEntityTypeAddon,
		PriceID:            p.ID,
		PriceType:          p.Type,
		Quantity:           decimal.NewFromInt(1),
		Currency:           "usd",
		BillingPeriod:      p.BillingPeriod,
		BillingPeriodCount: 1,
		InvoiceCadence:     p.InvoiceCadence,
		StartDate:          s.td.periodStart,
		AddonAssociationID: &assoc.ID,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, item))

	return a, assoc, item
}

func (s *SubscriptionChangeV2Suite) dropAddonRequest(targetPlanID, associationID string) dto.SubscriptionChangeV2Request {
	req := s.changeRequest(targetPlanID, types.ProrationBehaviorCreateProrations)
	req.EntityPolicies = &dto.SubscriptionChangeEntityPolicies{
		Addons: &dto.EntityChangePolicy{
			Overrides: map[string]types.EntityChangeBehaviour{
				associationID: types.EntityChangeBehaviourDrop,
			},
		},
	}
	return req
}

func (s *SubscriptionChangeV2Suite) TestExecute_AddonCarriesByDefault() {
	ctx := s.GetContext()
	_, assoc, addonLine := s.attachAddon("priority_support", 10)

	resp, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID,
		s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations), time.Now().UTC())
	s.Require().NoError(err)

	reloadedAssoc, err := s.GetStores().AddonAssociationRepo.GetByID(ctx, assoc.ID)
	s.Require().NoError(err)
	s.Equal(types.AddonStatusActive, reloadedAssoc.AddonStatus, "an unmentioned addon must be left alone")
	s.Nil(reloadedAssoc.EndDate)

	reloadedLine, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, addonLine.ID)
	s.Require().NoError(err)
	s.True(reloadedLine.EndDate.IsZero(), "the addon's line item must not be sliced by a plan change")

	s.Require().Len(resp.EntityChanges, 1)
	s.Equal(types.EntityChangeBehaviourCarry, resp.EntityChanges[0].Behaviour)
	s.Equal(assoc.ID, resp.EntityChanges[0].EntityID)
}

func (s *SubscriptionChangeV2Suite) TestExecute_AddonDropClosesAttachment() {
	ctx := s.GetContext()
	_, assoc, addonLine := s.attachAddon("priority_support", 10)

	resp, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID, s.dropAddonRequest(s.td.pro.ID, assoc.ID), time.Now().UTC())
	s.Require().NoError(err)

	reloadedAssoc, err := s.GetStores().AddonAssociationRepo.GetByID(ctx, assoc.ID)
	s.Require().NoError(err)
	s.Equal(types.AddonStatusCancelled, reloadedAssoc.AddonStatus)
	s.Require().NotNil(reloadedAssoc.EndDate)

	reloadedLine, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, addonLine.ID)
	s.Require().NoError(err)
	s.False(reloadedLine.EndDate.IsZero(), "the dropped addon's line item closes with it")
	s.True(reloadedLine.EndDate.Equal(*reloadedAssoc.EndDate), "line item and association close together")

	s.Require().Len(resp.EntityChanges, 1)
	s.Equal(types.EntityChangeBehaviourDrop, resp.EntityChanges[0].Behaviour)
}

func (s *SubscriptionChangeV2Suite) TestExecute_AddonDropSettlesOnTheChangeInvoice() {
	ctx := s.GetContext()
	_, assoc, addonLine := s.attachAddon("priority_support", 10)
	s.recordBilled(addonLine.ID, decimal.NewFromInt(10))

	invoicesBefore := s.countInvoices()

	resp, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID, s.dropAddonRequest(s.td.pro.ID, assoc.ID), time.Now().UTC())
	s.Require().NoError(err)

	s.Equal(invoicesBefore+1, s.countInvoices(), "one invoice for the whole change, not one per moving part")
	s.Require().Len(resp.ChangedResources.Invoices, 1)

	var sawAddonCredit bool
	for _, li := range resp.ChangedResources.Invoices[0].Invoice.LineItems {
		if li.Amount.IsNegative() && li.SubscriptionLineItemID != nil && *li.SubscriptionLineItemID == addonLine.ID {
			sawAddonCredit = true
		}
	}
	s.True(sawAddonCredit, "the dropped addon's credit must be a line on the change invoice")
}

func (s *SubscriptionChangeV2Suite) TestExecute_AddonDropWithProrationNone() {
	ctx := s.GetContext()
	_, assoc, addonLine := s.attachAddon("priority_support", 10)
	s.recordBilled(addonLine.ID, decimal.NewFromInt(10))

	invoicesBefore := s.countInvoices()

	req := s.dropAddonRequest(s.td.pro.ID, assoc.ID)
	req.ProrationBehavior = types.ProrationBehaviorNone

	_, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID, req, time.Now().UTC())
	s.Require().NoError(err)

	reloadedAssoc, err := s.GetStores().AddonAssociationRepo.GetByID(ctx, assoc.ID)
	s.Require().NoError(err)
	s.Equal(types.AddonStatusCancelled, reloadedAssoc.AddonStatus, "the addon still goes away")
	s.Equal(invoicesBefore, s.countInvoices(), "but no money moves")
}

func (s *SubscriptionChangeV2Suite) TestExecute_UnknownAddonOverrideWarnsRatherThanFails() {
	ctx := s.GetContext()

	resp, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID,
		s.dropAddonRequest(s.td.pro.ID, "addon_assoc_does_not_exist"), time.Now().UTC())
	s.Require().NoError(err, "a stale override key must not fail the change")
	s.Require().Len(resp.Warnings, 1)
	s.Contains(resp.Warnings[0], "addon_assoc_does_not_exist")

	reloaded, err := s.GetStores().SubscriptionRepo.Get(ctx, s.td.sub.ID)
	s.Require().NoError(err)
	s.Equal(s.td.pro.ID, reloaded.PlanID, "and the change still happens")
}

func (s *SubscriptionChangeV2Suite) TestPreview_AddonDropWritesNothing() {
	ctx := s.GetContext()
	_, assoc, addonLine := s.attachAddon("priority_support", 10)

	resp, err := s.svc.PreviewPlanChange(ctx, s.td.sub.ID, s.dropAddonRequest(s.td.pro.ID, assoc.ID))
	s.Require().NoError(err)
	s.Require().Len(resp.EntityChanges, 1)
	s.Equal(types.EntityChangeBehaviourDrop, resp.EntityChanges[0].Behaviour)

	reloadedAssoc, err := s.GetStores().AddonAssociationRepo.GetByID(ctx, assoc.ID)
	s.Require().NoError(err)
	s.Equal(types.AddonStatusActive, reloadedAssoc.AddonStatus, "preview must not close the attachment")

	reloadedLine, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, addonLine.ID)
	s.Require().NoError(err)
	s.True(reloadedLine.EndDate.IsZero())
}

func (s *SubscriptionChangeV2Suite) TestExecute_AddonDropDoesNotSkewChangeType() {
	ctx := s.GetContext()
	_, assoc, _ := s.attachAddon("priority_support", 10)

	resp, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID, s.dropAddonRequest(s.td.pro.ID, assoc.ID), time.Now().UTC())
	s.Require().NoError(err)

	s.Equal(types.SubscriptionChangeTypeUpgrade, resp.ChangeType,
		"the addon's value must not count towards the plan's change type")
}

func (s *SubscriptionChangeV2Suite) TestExecute_AddonDropIsReportedAsAChangedLineItem() {
	ctx := s.GetContext()
	_, assoc, addonLine := s.attachAddon("priority_support", 10)

	resp, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID, s.dropAddonRequest(s.td.pro.ID, assoc.ID), time.Now().UTC())
	s.Require().NoError(err)

	var sawAddonLine bool
	for _, item := range resp.ChangedResources.LineItems {
		if item.ID == addonLine.ID && item.ChangeAction == dto.ChangedLineItemActionEnded {
			sawAddonLine = true
		}
	}
	s.True(sawAddonLine, "a dropped addon's line item moved, so the response must say so")
}

func (s *SubscriptionChangeV2Suite) TestExecute_CarriedLineFollowsTheSubscriptionOntoTheNewPlan() {
	ctx := s.GetContext()

	lateral := s.createPlan("Lateral", "lateral")
	s.createFixedPrice(lateral.ID, "base_fee", 20)

	_, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID, s.changeRequest(lateral.ID, types.ProrationBehaviorCreateProrations), time.Now().UTC())
	s.Require().NoError(err)

	live := s.liveLineItems()
	s.Require().Len(live, 1)
	s.Equal(s.td.baseLine.ID, live[0].ID, "the line is carried, not replaced")
	s.Equal(lateral.ID, live[0].EntityID,
		"a carried line still belongs to the subscription, and the subscription moved")
	s.Equal(lateral.Name, live[0].PlanDisplayName,
		"plan_display_name is copied onto every future invoice line, so it must not name the old plan")
}

// =============================================================================
// Characterisation: today's plan change entity footprint
// =============================================================================

// Characterisation baseline for plan change v2 (plan Group A / PR A2).
//
// Same shape as the addon baseline: one change, then the whole entity footprint it leaves —
// line items, credit grants, entitlement grants, entitlement overrides, addon associations
// and the money. Plan change is the last caller to move onto the shared machinery and the
// riskiest, because several of its writes differ from addon detach's for the same removal.
// Where they differ, the test says so: those assertions are the ones the convergence PRs
// are expected to change, and nothing else here should move.

// -----------------------------------------------------------------------------
// fixtures
// -----------------------------------------------------------------------------

func (s *SubscriptionChangeV2Suite) allEntitlementGrants() []*entitlementgrant.EntitlementGrant {
	rows, err := s.GetStores().EntitlementGrantRepo.List(s.GetContext(), types.NewNoLimitEntitlementGrantFilter())
	s.Require().NoError(err)
	return rows
}

func (s *SubscriptionChangeV2Suite) storedEntitlement(id string) *entitlement.Entitlement {
	e, err := s.GetStores().EntitlementRepo.Get(s.GetContext(), id)
	s.Require().NoError(err)
	return e
}

func (s *SubscriptionChangeV2Suite) allLineItems() []*subscription.SubscriptionLineItem {
	ctx := s.GetContext()
	sub, err := s.GetStores().SubscriptionRepo.Get(ctx, s.td.sub.ID)
	s.Require().NoError(err)
	items, err := s.GetStores().SubscriptionLineItemRepo.ListBySubscription(ctx, sub)
	s.Require().NoError(err)
	return items
}

// -----------------------------------------------------------------------------
// the full footprint of a swap
// -----------------------------------------------------------------------------

// A mid-period upgrade, every entity it writes. The settlement half of this must be
// byte-identical after the settlement refactor; the grant half is what Stage 5 moves.
func (s *SubscriptionChangeV2Suite) TestCharacterisePlanChange_Upgrade_FullEntityFootprint() {
	ctx := s.GetContext()

	s.createPlanGrant(s.td.starter.ID, "starter credits", 100)
	s.createPlanGrant(s.td.pro.ID, "pro credits", 500)
	starterSubGrants := s.materialisePlanGrants(s.td.starter.ID)
	s.Require().Len(starterSubGrants, 1)

	f := s.createFeature("api_calls")
	starterEnt := s.createPlanEntitlement(s.td.starter.ID, f.ID, 1000)
	s.createPlanEntitlement(s.td.pro.ID, f.ID, 5000)
	override := s.createSubscriptionOverride(starterEnt, 2000)
	closingGrant := s.createEntitlementGrant(s.td.sub, override.ID, f.ID, s.td.periodStart, s.td.periodEnd)

	// The outgoing base fee was actually billed, so the swap has a credit to net.
	s.recordBilled(s.td.baseLine.ID, s.td.starterBase.Amount)
	invoicesBefore := s.countInvoices()

	resp, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID,
		s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations), time.Now().UTC())
	s.Require().NoError(err)
	at := resp.EffectiveAt

	s.Run("subscription_and_line_items", func() {
		reloaded, err := s.GetStores().SubscriptionRepo.Get(ctx, s.td.sub.ID)
		s.Require().NoError(err)
		s.Equal(s.td.pro.ID, reloaded.PlanID, "the swap re-points the subscription")

		live := s.liveLineItems()
		s.Require().Len(live, 1, "one fixed price in, one out")
		s.Equal(s.td.proBase.ID, live[0].PriceID)
		s.True(live[0].StartDate.Equal(at), "the incoming line starts at the change instant")

		closed := lo.Filter(s.allLineItems(), func(item *subscription.SubscriptionLineItem, _ int) bool {
			return item.ID == s.td.baseLine.ID
		})
		s.Require().Len(closed, 1)
		s.False(closed[0].EndDate.IsZero(), "the outgoing line is closed, not deleted")
		s.True(closed[0].EndDate.Equal(at), "and closed at the change instant")
	})

	s.Run("credit_grants", func() {
		s.Empty(s.liveGrantsForPlan(s.td.starter.ID, at), "the outgoing plan's grants stop at the change")

		pro := s.liveGrantsForPlan(s.td.pro.ID, at)
		s.Require().Len(pro, 1, "the target plan's grants are materialised onto the subscription")
		s.Equal(types.CreditGrantScopeSubscription, pro[0].Scope)
		s.Require().NotNil(pro[0].StartDate)
		s.True(pro[0].StartDate.Equal(at))

		// TODAY the target plan's first period is granted IN FULL, not prorated for the
		// part of the cycle the customer actually holds the new plan. Addon attach
		// prorates the same thing. Divergence 3 is the assertion that must flip here.
		s.True(pro[0].Credits.Equal(decimal.NewFromInt(500)),
			"TODAY: a mid-period swap grants the whole first period, unprorated")

		ended := lo.Filter(s.subscriptionGrants(), func(g *creditgrant.CreditGrant, _ int) bool {
			return lo.FromPtr(g.PlanID) == s.td.starter.ID
		})
		s.Require().Len(ended, 1)
		s.Require().NotNil(ended[0].EndDate)
		s.True(ended[0].EndDate.Equal(at))
		s.Equal(types.StatusPublished, ended[0].Status, "closed, not deleted — granted credits stand")
	})

	s.Run("entitlement_overrides", func() {
		closed := s.storedEntitlement(override.ID)
		s.Require().NotNil(closed.EndDate, "an override parented on the outgoing plan must close")
		s.True(closed.EndDate.Equal(at))
	})

	s.Run("entitlement_grants", func() {
		closed, err := s.GetStores().EntitlementGrantRepo.Get(ctx, closingGrant.ID)
		s.Require().NoError(err)
		s.True(closed.ValidTo.Equal(s.td.periodEnd), "without an incoming grant config, the existing window expires naturally")
		s.True(closed.ValidFrom.Equal(s.td.periodStart))

		// These fixtures use legacy entitlements, without grant configuration, so
		// the shared addon flow does not open a successor.
		s.Len(s.allEntitlementGrants(), 1)
	})

	s.Run("money", func() {
		s.Equal(invoicesBefore+1, s.countInvoices(), "one change, one document")
		s.Require().Len(resp.ChangedResources.Invoices, 1)

		inv := resp.ChangedResources.Invoices[0].Invoice
		s.Require().NotNil(inv)
		s.Equal(types.InvoiceTypeOneOff, inv.InvoiceType)

		// Plan change already nets: charge lines and credit lines ride the same document
		// and the total is their net. This is the shape the settlement refactor
		// generalises, so these assertions must survive it untouched.
		var charges, credits int
		for _, li := range inv.LineItems {
			if li.Amount.IsNegative() {
				credits++
			} else {
				charges++
			}
		}
		s.Positive(charges, "the incoming plan is charged")
		s.Positive(credits, "the outgoing plan's unused time is credited on the same invoice")
		s.True(inv.AmountDue.GreaterThan(decimal.Zero), "an upgrade nets to a charge")
	})
}

// A downgrade nets the other way: no invoice, one wallet credit for the residual.
func (s *SubscriptionChangeV2Suite) TestCharacterisePlanChange_Downgrade_SettlesToWallet() {
	ctx := s.GetContext()

	s.NoError(s.GetStores().SubscriptionLineItemRepo.Delete(ctx, s.td.baseLine.ID))
	s.Require().NoError(s.GetStores().SubscriptionRepo.UpdatePlan(ctx, s.td.sub.ID, s.td.pro.ID))
	sub, err := s.GetStores().SubscriptionRepo.Get(ctx, s.td.sub.ID)
	s.Require().NoError(err)
	s.td.baseLine = s.createLineItem(sub, s.td.proBase, s.td.pro)
	s.recordBilled(s.td.baseLine.ID, s.td.proBase.Amount)

	invoicesBefore := s.countInvoices()

	resp, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID,
		s.changeRequest(s.td.starter.ID, types.ProrationBehaviorCreateProrations), time.Now().UTC())
	s.Require().NoError(err)

	s.Equal(types.SubscriptionChangeTypeDowngrade, resp.ChangeType)
	s.Equal(invoicesBefore, s.countInvoices(), "a net credit raises no invoice")

	s.Require().Len(resp.ChangedResources.Invoices, 1, "one document, and it is the wallet credit")
	s.Equal(dto.ChangedInvoiceStatusWalletIssued, resp.ChangedResources.Invoices[0].Status)

	wallets, err := s.GetStores().WalletRepo.GetWalletsByFilter(ctx, &types.WalletFilter{
		QueryFilter: types.NewNoLimitQueryFilter(),
	})
	s.Require().NoError(err)
	s.Require().NotEmpty(wallets)
	s.True(wallets[0].Balance.GreaterThan(decimal.Zero))
}

// -----------------------------------------------------------------------------
// the dropped-addon removal, where plan change and addon detach disagree
// -----------------------------------------------------------------------------

// Dropping an addon during a plan change is the same economic event as detaching it, and
// this is the footprint the shared removal seam has to reproduce. Two of these assertions
// pin gaps rather than intent — they are the ones the convergence PRs flip.
func (s *SubscriptionChangeV2Suite) TestCharacterisePlanChange_DroppedAddon_FullEntityFootprint() {
	ctx := s.GetContext()

	addonEntity, assoc, addonLine := s.attachAddon("priority_support", 10)
	s.recordBilled(addonLine.ID, decimal.NewFromInt(10))

	// A live grant window keyed to the addon's own entitlement.
	f := s.createFeature("addon_feature")
	addonEnt := s.createPlanEntitlement(addonEntity.ID, f.ID, 1000)
	addonGrant := s.createEntitlementGrant(s.td.sub, addonEnt.ID, f.ID, s.td.periodStart, s.td.periodEnd)

	invoicesBefore := s.countInvoices()

	resp, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID,
		s.dropAddonRequest(s.td.pro.ID, assoc.ID), time.Now().UTC())
	s.Require().NoError(err)
	at := resp.EffectiveAt

	s.Run("association", func() {
		stored, err := s.GetStores().AddonAssociationRepo.GetByID(ctx, assoc.ID)
		s.Require().NoError(err)
		s.Equal(types.AddonStatusCancelled, stored.AddonStatus)
		s.Require().NotNil(stored.EndDate)
		s.True(stored.EndDate.Equal(at), "the association ends at the change instant")
	})

	s.Run("line_items", func() {
		stored, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, addonLine.ID)
		s.Require().NoError(err)
		s.False(stored.EndDate.IsZero(), "the dropped addon's line closes with it")
		s.True(stored.EndDate.Equal(at), "line item and association close together")
	})

	s.Run("entitlement_grants", func() {
		stored, err := s.GetStores().EntitlementGrantRepo.Get(ctx, addonGrant.ID)
		s.Require().NoError(err)

		// TODAY the dropped addon's own grant window is left wide open: the plan change
		// closes only windows keyed to the OUTGOING PLAN's entitlements, and an addon's
		// entitlement is not one of those. Addon detach closes it. Divergence 2 is the
		// assertion that must flip here — until it does, a dropped addon keeps granting
		// quota the customer no longer pays for.
		s.True(stored.ValidTo.Equal(s.td.periodEnd),
			"TODAY: the dropped addon's grant window survives the drop, got %s", stored.ValidTo)
	})

	s.Run("money", func() {
		s.Equal(invoicesBefore+1, s.countInvoices(), "one invoice for the whole change")
		s.Require().Len(resp.ChangedResources.Invoices, 1)

		var addonCredit bool
		for _, li := range resp.ChangedResources.Invoices[0].Invoice.LineItems {
			if li.Amount.IsNegative() && lo.FromPtr(li.SubscriptionLineItemID) == addonLine.ID {
				addonCredit = true
			}
		}
		s.True(addonCredit,
			"the dropped addon's credit nets onto the change invoice rather than the wallet")
	})

	s.Run("reported_changes", func() {
		s.Require().Len(resp.EntityChanges, 1)
		s.Equal(assoc.ID, resp.EntityChanges[0].EntityID)
		s.Equal(types.EntityChangeBehaviourDrop, resp.EntityChanges[0].Behaviour)
	})
}

// A carried addon is the control case: a plan change that mentions nothing about an addon
// must leave every one of its entities exactly as it found them.
func (s *SubscriptionChangeV2Suite) TestCharacterisePlanChange_CarriedAddon_IsUntouched() {
	ctx := s.GetContext()

	addonEntity, assoc, addonLine := s.attachAddon("priority_support", 10)

	f := s.createFeature("addon_feature")
	addonEnt := s.createPlanEntitlement(addonEntity.ID, f.ID, 1000)
	addonGrant := s.createEntitlementGrant(s.td.sub, addonEnt.ID, f.ID, s.td.periodStart, s.td.periodEnd)

	_, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID,
		s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations), time.Now().UTC())
	s.Require().NoError(err)

	storedAssoc, err := s.GetStores().AddonAssociationRepo.GetByID(ctx, assoc.ID)
	s.Require().NoError(err)
	s.Equal(types.AddonStatusActive, storedAssoc.AddonStatus)
	s.Nil(storedAssoc.EndDate)

	storedLine, err := s.GetStores().SubscriptionLineItemRepo.Get(ctx, addonLine.ID)
	s.Require().NoError(err)
	s.True(storedLine.EndDate.IsZero(), "a carried addon's line is not sliced by the swap")

	storedGrant, err := s.GetStores().EntitlementGrantRepo.Get(ctx, addonGrant.ID)
	s.Require().NoError(err)
	s.True(storedGrant.ValidTo.Equal(s.td.periodEnd), "nor is its grant window")
}

// Preview is the second implementation of everything above. It must describe the same
// change and write none of it.
func (s *SubscriptionChangeV2Suite) TestCharacterisePlanChange_PreviewWritesNothingAndMatchesExecute() {
	ctx := s.GetContext()

	s.createPlanGrant(s.td.starter.ID, "starter credits", 100)
	s.createPlanGrant(s.td.pro.ID, "pro credits", 500)
	s.materialisePlanGrants(s.td.starter.ID)

	f := s.createFeature("api_calls")
	starterEnt := s.createPlanEntitlement(s.td.starter.ID, f.ID, 1000)
	grant := s.createEntitlementGrant(s.td.sub, starterEnt.ID, f.ID, s.td.periodStart, s.td.periodEnd)

	s.recordBilled(s.td.baseLine.ID, s.td.starterBase.Amount)
	invoicesBefore := s.countInvoices()
	req := s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations)

	preview, err := s.svc.PreviewPlanChange(ctx, s.td.sub.ID, req)
	s.Require().NoError(err)
	s.Require().Len(preview.ChangedResources.Invoices, 1)
	quoted := preview.ChangedResources.Invoices[0].Invoice.AmountDue

	// Nothing moved.
	reloaded, err := s.GetStores().SubscriptionRepo.Get(ctx, s.td.sub.ID)
	s.Require().NoError(err)
	s.Equal(s.td.starter.ID, reloaded.PlanID)
	s.Equal(invoicesBefore, s.countInvoices())
	s.Require().Len(s.liveLineItems(), 1)
	s.Equal(s.td.baseLine.ID, s.liveLineItems()[0].ID)

	stillOpen, err := s.GetStores().EntitlementGrantRepo.Get(ctx, grant.ID)
	s.Require().NoError(err)
	s.True(stillOpen.ValidTo.Equal(s.td.periodEnd), "preview must not close a grant window")
	s.Require().Len(s.liveGrantsForPlan(s.td.starter.ID, time.Now().UTC()), 1,
		"preview must not migrate credit grants")

	executed, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID, req, time.Now().UTC())
	s.Require().NoError(err)
	s.Require().Len(executed.ChangedResources.Invoices, 1)

	s.True(quoted.Equal(executed.ChangedResources.Invoices[0].Invoice.AmountDue),
		"quoted %s but billed %s", quoted, executed.ChangedResources.Invoices[0].Invoice.AmountDue)
	s.Equal(preview.ChangeType, executed.ChangeType)
}

// A target plan price already scheduled to end ends the line item the change gives it, whether
// the line is carried onto that price or opened for it, so it does not stay live next to the
// price that replaces it.
func (s *SubscriptionChangeV2Suite) TestExecute_TargetPriceEndDateEndsTheLineItem() {
	ctx := s.GetContext()
	cutover := time.Now().UTC().AddDate(0, 0, 7).Truncate(time.Second)

	target := s.createPlan("Ending", "ending")
	// Bills identically to the starter base fee, so the current line is carried onto it
	carriedPrice := s.createFixedPrice(target.ID, "base_fee", 20)
	// New to the target plan, so a line is opened for it
	openedPrice := s.createFixedPrice(target.ID, "support_fee", 30)
	for _, p := range []*price.Price{carriedPrice, openedPrice} {
		p.EndDate = &cutover
		s.Require().NoError(s.GetStores().PriceRepo.Update(ctx, p, true))
	}

	_, err := s.svc.ExecutePlanChange(ctx, s.td.sub.ID, s.changeRequest(target.ID, types.ProrationBehaviorNone), time.Now().UTC())
	s.Require().NoError(err)

	items := lo.KeyBy(s.allLineItems(), func(li *subscription.SubscriptionLineItem) string { return li.PriceID })
	carried, opened := items[carriedPrice.ID], items[openedPrice.ID]
	s.Require().NotNil(carried)
	s.Require().NotNil(opened)
	s.Equal(s.td.baseLine.ID, carried.ID, "the starter base line is carried onto the target price, not reopened")
	s.True(carried.EndDate.Equal(cutover), "the carried line must end at the target price's end date")
	s.True(opened.EndDate.Equal(cutover), "the opened line must end at the target price's end date")
}

func (s *SubscriptionChangeV2Suite) payFirstParams() ServiceParams {
	params := s.serviceParams()
	params.EntityIntegrationMappingRepo = s.GetStores().EntityIntegrationMappingRepo
	return params
}

func (s *SubscriptionChangeV2Suite) payFirstService() *subscriptionService {
	return &subscriptionService{ServiceParams: s.payFirstParams()}
}

func (s *SubscriptionChangeV2Suite) enablePayFirstCheckout() {
	s.GetIntegrationFactory().SetCheckoutProvider(&fakeCheckoutProvider{})
	seedCheckoutConnections(&s.BaseServiceTestSuite)
}

func (s *SubscriptionChangeV2Suite) payFirstCheckout() *dto.CheckoutParams {
	return &dto.CheckoutParams{
		PaymentParams: dto.PaymentParams{PaymentProvider: types.CheckoutPaymentProviderRazorpay},
	}
}

func (s *SubscriptionChangeV2Suite) subPlanID() string {
	sub, err := s.GetStores().SubscriptionRepo.Get(s.GetContext(), s.td.sub.ID)
	s.Require().NoError(err)
	return sub.PlanID
}

func (s *SubscriptionChangeV2Suite) startUpgradeCheckout() (string, string) {
	return s.startUpgradeCheckoutWithKey(nil)
}

func (s *SubscriptionChangeV2Suite) startUpgradeCheckoutWithKey(idempotencyKey *string) (string, string) {
	s.enablePayFirstCheckout()
	req := s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations)
	req.IdempotencyKey = idempotencyKey
	result, err := s.payFirstService().executePlanChangePayFirst(s.GetContext(), s.td.sub.ID, req, s.payFirstCheckout())
	s.Require().NoError(err)
	s.Require().NotNil(result, "a prorated upgrade with a charge is paid first")
	return result.checkoutSession.ID, lo.FromPtr(result.checkoutSession.CheckoutInvoiceID)
}

func (s *SubscriptionChangeV2Suite) setCheckoutAction(sessionID string, action types.CheckoutAction) {
	session, err := s.GetStores().CheckoutSessionRepo.Get(s.GetContext(), sessionID)
	s.Require().NoError(err)
	session.Action = action
	s.Require().NoError(s.GetStores().CheckoutSessionRepo.Update(s.GetContext(), session))
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_ChargedUpgradeWaitsForPayment() {
	ctx := s.GetContext()
	invoicesBefore := s.countInvoices()

	sessionID, invoiceID := s.startUpgradeCheckout()

	s.Equal(s.td.starter.ID, s.subPlanID(), "an unpaid upgrade is never applied")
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
	s.Equal([]string{s.td.baseLine.ID}, params.ClosingLineItemIDs)

	_, err = s.payFirstService().executePlanChangePayFirst(
		s.GetContext(), s.td.sub.ID,
		s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations),
		s.payFirstCheckout(),
	)
	s.True(ierr.IsAlreadyExists(err), "a second payment-gated change waits for the open checkout: %v", err)
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_PaidUpgradeProratesTheNewAllowance() {
	ctx := s.GetContext()
	f, _, incoming := s.planAllowanceFixture(types.ResetUsageBillingPeriod)
	sessionID, _ := s.startUpgradeCheckout()
	checkoutSvc := &checkoutSessionService{ServiceParams: s.payFirstParams()}

	s.Require().NoError(checkoutSvc.CompleteCheckoutSession(ctx, sessionID, &types.CheckoutProviderResult{ProviderPaymentIntentID: "pi_allowance"}))

	grants, err := NewEntitlementGrantService(s.serviceParams()).LiveGrantsByFeature(ctx, s.reloadSub(), time.Now().UTC())
	s.Require().NoError(err)
	s.Require().Len(grants[f.ID], 1)
	grant := grants[f.ID][0]
	s.Equal(incoming.ID, grant.EntitlementConfigID)
	s.True(grant.Quota.IsPositive())
	s.True(grant.Quota.LessThan(decimal.NewFromInt(1000)), "a mid-cycle upgrade grants part of the new plan's 1000, got %s", grant.Quota)
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_PaidCheckoutAppliesTheChangeOnce() {
	ctx := s.GetContext()
	sessionID, invoiceID := s.startUpgradeCheckout()
	draft, err := s.GetStores().InvoiceRepo.Get(ctx, invoiceID)
	s.Require().NoError(err)
	invoicesBefore := s.countInvoices()
	s.GetWebhookPublisher().(interface{ Reset() }).Reset()
	checkoutSvc := &checkoutSessionService{ServiceParams: s.payFirstParams()}

	session, err := s.GetStores().CheckoutSessionRepo.Get(ctx, sessionID)
	s.Require().NoError(err)
	s.Require().NoError(s.payFirstService().applyChangePlanCheckoutParams(ctx, session.Configuration.ChangePlanParams), "an earlier delivery applied the change and stopped before finalizing")

	s.Require().NoError(checkoutSvc.CompleteCheckoutSession(ctx, sessionID, &types.CheckoutProviderResult{ProviderPaymentIntentID: "pi_plan_change"}),
		"the next delivery resumes at finalization instead of refusing its own change")
	err = checkoutSvc.CompleteCheckoutSession(ctx, sessionID, &types.CheckoutProviderResult{ProviderPaymentIntentID: "pi_plan_change"})
	s.True(ierr.IsAlreadyExists(err), "a replayed completion stops at the session layer: %v", err)

	s.Equal(s.td.pro.ID, s.subPlanID())
	live := s.liveLineItems()
	s.Require().Len(live, 1, "the second completion must not swap the plan again")
	s.Equal(s.td.proBase.ID, live[0].PriceID)
	s.Equal(map[string]string{s.td.proBase.ID: live[0].ID}, session.Configuration.ChangePlanParams.LineItemIDsByPriceID)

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

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_ReplacesAScheduledChangeOnlyOncePaid() {
	ctx := s.GetContext()
	s.enablePayFirstCheckout()
	scheduled, _ := s.createV2Schedule(s.td.pro.ID, s.td.periodEnd)
	req := s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations)
	req.OnConflictPolicies = &dto.SubscriptionChangeConflictPolicies{OnPendingSchedule: types.OnPendingSchedulePolicySupersede}

	result, err := s.payFirstService().executePlanChangePayFirst(ctx, s.td.sub.ID, req, s.payFirstCheckout())
	s.Require().NoError(err)
	s.Require().NotNil(s.pendingPlanChange(), "an unpaid checkout must not drop the scheduled change")
	s.Equal(scheduled.ID, s.pendingPlanChange().ID)

	checkoutSvc := &checkoutSessionService{ServiceParams: s.payFirstParams()}
	s.Require().NoError(checkoutSvc.CompleteCheckoutSession(ctx, result.checkoutSession.ID, &types.CheckoutProviderResult{ProviderPaymentIntentID: "pi_supersede"}))

	s.Equal(s.td.pro.ID, s.subPlanID())
	s.Nil(s.pendingPlanChange(), "the paid change replaces the scheduled one")
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_UnpaidCheckoutLeavesThePlan() {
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
			sessionID, invoiceID := s.startUpgradeCheckout()
			checkoutSvc := &checkoutSessionService{ServiceParams: s.payFirstParams()}
			session, err := s.GetStores().CheckoutSessionRepo.Get(ctx, sessionID)
			s.Require().NoError(err)

			s.Require().NoError(checkoutSvc.cleanupCheckoutSession(ctx, session, tt.reason, false))

			s.Equal(s.td.starter.ID, s.subPlanID())
			s.Equal(s.td.starterBase.ID, s.liveLineItems()[0].PriceID)
			draft, err := s.GetStores().InvoiceRepo.Get(ctx, invoiceID)
			s.Require().NoError(err)
			s.Equal(types.InvoiceStatusDraft, draft.InvoiceStatus, "the unpaid draft is never finalized")
			s.NotEqual(types.StatusPublished, draft.Status, "the unpaid draft is no longer collectable")
		})
	}
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_PauseRemainsRetriable() {
	ctx := s.GetContext()
	sessionID, _ := s.startUpgradeCheckout()
	subSvc := s.payFirstService()
	_, err := subSvc.PauseSubscription(ctx, s.td.sub.ID, &dto.PauseSubscriptionRequest{})
	s.Require().NoError(err)
	checkoutSvc := &checkoutSessionService{ServiceParams: s.payFirstParams()}
	result := &types.CheckoutProviderResult{ProviderPaymentIntentID: "pi_pause"}

	err = checkoutSvc.CompleteCheckoutSession(ctx, sessionID, result)

	s.True(ierr.IsValidation(err), "pause is recoverable: %v", err)
	session, err := s.GetStores().CheckoutSessionRepo.Get(ctx, sessionID)
	s.Require().NoError(err)
	s.False(session.CheckoutStatus.IsTerminal())
	s.Equal(s.td.starter.ID, s.subPlanID())
	_, err = subSvc.ResumeSubscription(ctx, s.td.sub.ID, &dto.ResumeSubscriptionRequest{})
	s.Require().NoError(err)
	s.Require().NoError(checkoutSvc.CompleteCheckoutSession(ctx, sessionID, result))
	s.Equal(s.td.pro.ID, s.subPlanID())
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_RejectsWhatOneInvoiceCannotCollect() {
	tests := []struct {
		name       string
		arrange    func(req *dto.SubscriptionChangeV2Request)
		noCheckout bool
		because    string
	}{
		{
			name:       "no checkout details",
			noCheckout: true,
			because:    "this plan change needs a payment",
		},
		{
			name: "billing period reset",
			arrange: func(req *dto.SubscriptionChangeV2Request) {
				req.BillingPeriodBehaviour = types.BillingPeriodBehaviourAnchorAtEffect
			},
			because: "does not support a billing period reset",
		},
		{
			name: "chosen target plan prices",
			arrange: func(req *dto.SubscriptionChangeV2Request) {
				req.IncludePriceIDs = &[]string{s.td.proBase.ID}
			},
			because: "does not support include_price_ids",
		},
		{
			name: "someone else pays the invoice",
			arrange: func(*dto.SubscriptionChangeV2Request) {
				payer := &customer.Customer{
					ID: types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER), ExternalID: "different_payer",
					BaseModel: types.GetDefaultBaseModel(s.GetContext()),
				}
				s.Require().NoError(s.GetStores().CustomerRepo.Create(s.GetContext(), payer))
				sub := s.currentSub()
				sub.InvoicingCustomerID = &payer.ID
				s.Require().NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), sub))
			},
			because: "does not support a different invoice payer",
		},
		{
			name: "target plan has a fixed charge billed at period end",
			arrange: func(*dto.SubscriptionChangeV2Request) {
				s.billAtPeriodEnd(s.createFixedPrice(s.td.pro.ID, "support_fee", 15))
			},
			because: "supports only fixed charges billed in advance",
		},
		{
			name: "current plan has a fixed charge billed at period end",
			arrange: func(*dto.SubscriptionChangeV2Request) {
				s.billAtPeriodEnd(s.td.starterBase)
			},
			because: "supports only fixed charges billed in advance",
		},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			s.enablePayFirstCheckout()
			req := s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations)
			if tt.arrange != nil {
				tt.arrange(&req)
			}
			checkout := s.payFirstCheckout()
			if tt.noCheckout {
				checkout = nil
			}

			_, err := s.payFirstService().executePlanChangePayFirst(s.GetContext(), s.td.sub.ID, req, checkout)

			s.Require().Error(err)
			s.True(ierr.IsValidation(err), "error: %v", err)
			s.Contains(err.Error(), tt.because)
			s.Equal(s.td.starter.ID, s.subPlanID())
			s.Equal(0, s.countInvoices())
		})
	}
}

func (s *SubscriptionChangeV2Suite) billAtPeriodEnd(p *price.Price) {
	p.InvoiceCadence = types.InvoiceCadenceArrear
	s.Require().NoError(s.GetStores().PriceRepo.Update(s.GetContext(), p, false))
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_UsageStaysOffTheCheckoutInvoice() {
	ctx := s.GetContext()
	usage := s.createUsagePriceWithSequence(s.td.pro.ID, 1)

	sessionID, invoiceID := s.startUpgradeCheckout()

	lines, err := s.GetStores().InvoiceLineItemRepo.ListByInvoiceID(ctx, invoiceID)
	s.Require().NoError(err)
	s.Require().NotEmpty(lines)
	for _, line := range lines {
		s.NotEqual(usage.ID, lo.FromPtr(line.PriceID), "usage is billed at period end")
	}

	checkoutSvc := &checkoutSessionService{ServiceParams: s.payFirstParams()}
	s.Require().NoError(checkoutSvc.CompleteCheckoutSession(ctx, sessionID, &types.CheckoutProviderResult{ProviderPaymentIntentID: "pi_usage"}))
	livePrices := lo.Map(s.liveLineItems(), func(item *subscription.SubscriptionLineItem, _ int) string { return item.PriceID })
	s.ElementsMatch([]string{s.td.proBase.ID, usage.ID}, livePrices)
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_NothingDueIsLeftToTheCaller() {
	for _, deferred := range []bool{false, true} {
		s.Run(fmt.Sprintf("deferred=%t", deferred), func() {
			s.SetupTest()
			req := s.changeRequest(s.td.pro.ID, types.ProrationBehaviorNone)
			if deferred {
				req = s.deferredRequest(s.td.pro.ID)
			}

			result, err := s.payFirstService().executePlanChangePayFirst(s.GetContext(), s.td.sub.ID, req, nil)

			s.Require().NoError(err)
			s.Nil(result)
			s.Equal(s.td.starter.ID, s.subPlanID())
			s.Nil(s.pendingPlanChange())
			s.Equal(0, s.countInvoices())
		})
	}
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_RepeatedRequestLeavesTheOpenCheckoutPayable() {
	ctx := s.GetContext()
	sessionID, invoiceID := s.startUpgradeCheckout()
	checkoutSvc := &checkoutSessionService{ServiceParams: s.payFirstParams()}

	s.setCheckoutAction(sessionID, types.CheckoutActionPayInvoice)
	_, err := s.payFirstService().executePlanChangePayFirst(ctx, s.td.sub.ID,
		s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations), s.payFirstCheckout())
	s.setCheckoutAction(sessionID, types.CheckoutActionChangePlan)
	s.Require().ErrorContains(err, "gated by an active checkout session", "the repeat finds the first request's draft")

	unchanged, err := s.GetStores().InvoiceRepo.Get(ctx, invoiceID)
	s.Require().NoError(err)
	s.Equal(types.StatusPublished, unchanged.Status, "the repeat must not archive the draft being paid")
	s.Equal(1, s.countInvoices())
	s.Require().NoError(checkoutSvc.CompleteCheckoutSession(ctx, sessionID, &types.CheckoutProviderResult{ProviderPaymentIntentID: "pi_first"}))
	s.Equal(s.td.pro.ID, s.subPlanID())
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_RetryAfterCancelOpensANewCheckout() {
	ctx := s.GetContext()
	for _, key := range []*string{nil, lo.ToPtr("client-key")} {
		s.Run(lo.FromPtr(key), func() {
			s.SetupTest()
			checkoutSvc := &checkoutSessionService{ServiceParams: s.payFirstParams()}
			firstSession, firstInvoice := s.startUpgradeCheckoutWithKey(key)
			_, err := checkoutSvc.Cancel(ctx, firstSession)
			s.Require().NoError(err)

			retrySession, retryInvoice := s.startUpgradeCheckoutWithKey(key)

			s.NotEqual(firstInvoice, retryInvoice, "the cancelled draft is not reused")
			s.Require().NoError(checkoutSvc.CompleteCheckoutSession(ctx, retrySession, &types.CheckoutProviderResult{ProviderPaymentIntentID: "pi_retry"}))
			s.Equal(s.td.pro.ID, s.subPlanID())
		})
	}
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_SecondPaidCheckoutIsRefused() {
	ctx := s.GetContext()
	firstSession, firstInvoice := s.startUpgradeCheckoutWithKey(lo.ToPtr("first"))
	s.setCheckoutAction(firstSession, types.CheckoutActionPayInvoice)
	secondSession, secondInvoice := s.startUpgradeCheckoutWithKey(lo.ToPtr("second"))
	s.setCheckoutAction(firstSession, types.CheckoutActionChangePlan)
	s.NotEqual(firstInvoice, secondInvoice, "different client keys are different requests")
	checkoutSvc := &checkoutSessionService{ServiceParams: s.payFirstParams()}

	s.Require().NoError(checkoutSvc.CompleteCheckoutSession(ctx, firstSession, &types.CheckoutProviderResult{ProviderPaymentIntentID: "pi_first"}))
	err := checkoutSvc.CompleteCheckoutSession(ctx, secondSession, &types.CheckoutProviderResult{ProviderPaymentIntentID: "pi_second"})

	s.True(ierr.IsInvalidOperation(err), "error: %v", err)
	second, err := s.GetStores().CheckoutSessionRepo.Get(ctx, secondSession)
	s.Require().NoError(err)
	s.Equal(types.CheckoutStatusFailed, second.CheckoutStatus, "a failed session lets the provider webhook refund the second payment")
	s.Equal(s.td.pro.ID, s.subPlanID())
	s.Len(s.liveLineItems(), 1)
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_RefusesPaymentThatNoLongerFits() {
	tests := []struct {
		name     string
		meantime func(ctx context.Context)
	}{
		{
			name: "scheduled plan change ran",
			meantime: func(ctx context.Context) {
				lateral := s.createPlan("Lateral", "lateral")
				s.createFixedPrice(lateral.ID, "base_fee", 20)
				_, err := s.payFirstService().executePlanChangeAt(ctx, s.td.sub.ID, s.changeRequest(lateral.ID, types.ProrationBehaviorNone), time.Now().UTC(), "sched_running")
				s.Require().NoError(err)
			},
		},
		{
			name: "credited charge removed",
			meantime: func(ctx context.Context) {
				_, err := s.payFirstService().DeleteSubscriptionLineItem(ctx, s.td.baseLine.ID, dto.DeleteSubscriptionLineItemRequest{
					ProrationBehavior: types.ProrationBehaviorCreateProrations,
				})
				s.Require().NoError(err)
			},
		},
		{
			name: "billing period renewed",
			meantime: func(ctx context.Context) {
				sub := s.currentSub()
				sub.CurrentPeriodStart = time.Now().UTC().Add(time.Hour)
				s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
			},
		},
		{
			name: "subscription cancelled",
			meantime: func(ctx context.Context) {
				sub := s.currentSub()
				sub.SubscriptionStatus = types.SubscriptionStatusCancelled
				s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
			},
		},
		{
			name: "cancellation scheduled",
			meantime: func(ctx context.Context) {
				sub := s.currentSub()
				sub.CancelAtPeriodEnd = true
				s.Require().NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))
			},
		},
		{
			name: "another plan change scheduled",
			meantime: func(context.Context) {
				s.createV2Schedule(s.td.pro.ID, s.td.periodEnd)
			},
		},
		{
			name: "price added to the target plan",
			meantime: func(context.Context) {
				s.createFixedPrice(s.td.pro.ID, "support_fee", 15)
			},
		},
		{
			name: "paid charge left the target plan",
			meantime: func(ctx context.Context) {
				s.createFixedPrice(s.td.pro.ID, "new_base_fee", 150)
				s.td.proBase.Status = types.StatusArchived
				s.Require().NoError(s.GetStores().PriceRepo.Update(ctx, s.td.proBase, false))
			},
		},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			ctx := s.GetContext()
			sessionID, _ := s.startUpgradeCheckout()
			tt.meantime(ctx)
			planBefore := s.subPlanID()
			s.GetWebhookPublisher().(interface{ Reset() }).Reset()
			checkoutSvc := &checkoutSessionService{ServiceParams: s.payFirstParams()}

			err := checkoutSvc.CompleteCheckoutSession(ctx, sessionID, &types.CheckoutProviderResult{ProviderPaymentIntentID: "pi_stale"})

			s.True(ierr.IsInvalidOperation(err), "error: %v", err)
			s.Equal(planBefore, s.subPlanID())
			session, getErr := s.GetStores().CheckoutSessionRepo.Get(ctx, sessionID)
			s.Require().NoError(getErr)
			s.Equal(types.CheckoutStatusFailed, session.CheckoutStatus)
			failed := lo.CountBy(s.GetPublishedWebhooks(), func(e *types.WebhookEvent) bool {
				return e.EventName == types.WebhookEventCheckoutSessionFailed
			})
			s.Equal(1, failed, "the merchant hears that the paid checkout failed")
		})
	}
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_RemovingAChargeKeepsTheOpenCheckoutCreditReserved() {
	ctx := s.GetContext()
	s.recordBilled(s.td.baseLine.ID, s.td.starterBase.Amount)
	_, invoiceID := s.startUpgradeCheckout()
	reserved := decimal.Zero
	lines, err := s.GetStores().InvoiceLineItemRepo.ListByInvoiceID(ctx, invoiceID)
	s.Require().NoError(err)
	for _, line := range lines {
		if line.Amount.IsNegative() {
			reserved = reserved.Add(line.Amount.Neg())
		}
	}
	s.Require().True(reserved.IsPositive())

	_, err = s.payFirstService().DeleteSubscriptionLineItem(ctx, s.td.baseLine.ID, dto.DeleteSubscriptionLineItemRequest{
		ProrationBehavior: types.ProrationBehaviorCreateProrations,
	})
	s.Require().NoError(err)

	wallets, err := s.GetStores().WalletRepo.GetWalletsByFilter(ctx, &types.WalletFilter{QueryFilter: types.NewNoLimitQueryFilter()})
	s.Require().NoError(err)
	s.Require().Len(wallets, 1)
	s.True(reserved.Add(wallets[0].Balance).LessThanOrEqual(s.td.starterBase.Amount),
		"%s reserved and %s credited exceed the %s billed", reserved, wallets[0].Balance, s.td.starterBase.Amount)
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_OpenCheckoutBlocksOtherChanges() {
	planChange := func(ctx context.Context, req dto.SubscriptionChangeV2Request) error {
		_, err := s.payFirstService().ExecutePlanChange(ctx, s.td.sub.ID, req, time.Now().UTC())
		return err
	}
	cancelWithProration := func(ctx context.Context) error {
		_, err := NewProrationService(s.payFirstParams()).CalculateSubscriptionCancellationProration(
			ctx, s.td.sub, []*subscription.SubscriptionLineItem{s.td.baseLine},
			types.CancellationTypeImmediate, time.Now().UTC(), "cancelled", types.ProrationBehaviorCreateProrations)
		return err
	}
	tests := []struct {
		name string
		run  func(ctx context.Context) error
	}{
		{"plan change", func(ctx context.Context) error {
			return planChange(ctx, s.changeRequest(s.td.pro.ID, types.ProrationBehaviorNone))
		}},
		{"scheduled plan change", func(ctx context.Context) error {
			return planChange(ctx, s.deferredRequest(s.td.pro.ID))
		}},
		{"plan change preview", func(ctx context.Context) error {
			_, err := s.payFirstService().PreviewPlanChange(ctx, s.td.sub.ID, s.changeRequest(s.td.pro.ID, types.ProrationBehaviorCreateProrations))
			return err
		}},
		{"cancellation with proration", cancelWithProration},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.SetupTest()
			ctx := s.GetContext()
			sessionID, _ := s.startUpgradeCheckout()

			err := tt.run(ctx)

			s.True(ierr.IsAlreadyExists(err), "error: %v", err)
			s.Equal(s.td.starter.ID, s.subPlanID())
			s.Nil(s.pendingPlanChange())

			_, err = (&checkoutSessionService{ServiceParams: s.payFirstParams()}).Cancel(ctx, sessionID)
			s.Require().NoError(err)
			s.NoError(tt.run(ctx), "cancelling the checkout frees the subscription")
		})
	}
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_CancelledCheckoutLeavesCancellationCreditWhole() {
	ctx := s.GetContext()
	s.recordBilled(s.td.baseLine.ID, s.td.starterBase.Amount)
	credit := func() decimal.Decimal {
		result, err := NewProrationService(s.payFirstParams()).CalculateSubscriptionCancellationProration(
			ctx, s.td.sub, []*subscription.SubscriptionLineItem{s.td.baseLine},
			types.CancellationTypeImmediate, time.Now().UTC(), "cancelled", types.ProrationBehaviorCreateProrations)
		s.Require().NoError(err)
		return result.TotalProrationAmount.Abs()
	}
	before := credit()
	s.Require().True(before.IsPositive())
	sessionID, _ := s.startUpgradeCheckout()

	_, err := (&checkoutSessionService{ServiceParams: s.payFirstParams()}).Cancel(ctx, sessionID)
	s.Require().NoError(err)

	s.InDelta(before.InexactFloat64(), credit().InexactFloat64(), 0.01, "the abandoned draft reduced the credit")
}

func (s *SubscriptionChangeV2Suite) TestPlanChangeCheckout_OpenCheckoutAllowsCancellationWithoutProration() {
	ctx := s.GetContext()
	s.startUpgradeCheckout()

	_, err := s.payFirstService().CancelSubscription(ctx, s.td.sub.ID, &dto.CancelSubscriptionRequest{
		CancellationType: types.CancellationTypeImmediate,
	})

	s.Require().NoError(err, "provider webhooks and overdue auto-cancellation must not be blocked")
	s.Equal(types.SubscriptionStatusCancelled, s.currentSub().SubscriptionStatus)
}
