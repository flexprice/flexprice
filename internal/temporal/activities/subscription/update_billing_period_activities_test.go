package subscription

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/addon"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/entitlement"
	"github.com/flexprice/flexprice/internal/domain/entitlementgrant"
	"github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/feature"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/meter"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/ee/service"
	"github.com/flexprice/flexprice/internal/temporal/models"
	subscriptionModels "github.com/flexprice/flexprice/internal/temporal/models/subscription"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

type BillingActivitiesSuite struct {
	testutil.BaseServiceTestSuite
	activities *BillingActivities
	testData   struct {
		customer *customer.Customer
		plan     *plan.Plan
		meter    *meter.Meter
		now      time.Time
	}
}

func TestBillingActivities(t *testing.T) {
	suite.Run(t, new(BillingActivitiesSuite))
}

func (s *BillingActivitiesSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.ClearStores()
	s.setupTestData()
}

func (s *BillingActivitiesSuite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
	s.ClearStores()
}

func (s *BillingActivitiesSuite) setupTestData() {
	ctx := s.GetContext()
	s.testData.now = time.Now().UTC()

	s.testData.customer = &customer.Customer{
		ID:         types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER),
		ExternalID: "ext_billing_activities_test",
		Name:       "Billing Activities Test Customer",
		Email:      "billing-activities-test@example.com",
		BaseModel:  types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, s.testData.customer))

	s.testData.plan = &plan.Plan{
		ID:          types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PLAN),
		Name:        "Billing Activities Test Plan",
		Description: "Test plan",
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PlanRepo.Create(ctx, s.testData.plan))

	s.testData.meter = &meter.Meter{
		ID:        types.GenerateUUIDWithPrefix(types.UUID_PREFIX_METER),
		Name:      "API Calls",
		EventName: "api_call_billing_activities",
		Aggregation: meter.Aggregation{
			Type: types.AggregationCount,
		},
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().MeterRepo.CreateMeter(ctx, s.testData.meter))

	serviceParams := s.newServiceParams()
	subscriptionService := service.NewSubscriptionService(serviceParams)
	s.activities = NewBillingActivities(subscriptionService, serviceParams, s.GetLogger())
}

// newServiceParams builds a service.ServiceParams wired to this suite's test stores,
// mirroring the setupService() pattern used by internal/ee/service's test suites.
func (s *BillingActivitiesSuite) newServiceParams() service.ServiceParams {
	return service.ServiceParams{
		Logger:                       s.GetLogger(),
		Config:                       s.GetConfig(),
		DB:                           s.GetDB(),
		TaxAssociationRepo:           s.GetStores().TaxAssociationRepo,
		TaxRateRepo:                  s.GetStores().TaxRateRepo,
		SubRepo:                      s.GetStores().SubscriptionRepo,
		SubscriptionLineItemRepo:     s.GetStores().SubscriptionLineItemRepo,
		SubscriptionPhaseRepo:        s.GetStores().SubscriptionPhaseRepo,
		SubScheduleRepo:              s.GetStores().SubscriptionScheduleRepo,
		PlanRepo:                     s.GetStores().PlanRepo,
		PriceRepo:                    s.GetStores().PriceRepo,
		PriceUnitRepo:                s.GetStores().PriceUnitRepo,
		EventRepo:                    s.GetStores().EventRepo,
		MeterRepo:                    s.GetStores().MeterRepo,
		CustomerRepo:                 s.GetStores().CustomerRepo,
		InvoiceRepo:                  s.GetStores().InvoiceRepo,
		InvoiceLineItemRepo:          s.GetStores().InvoiceLineItemRepo,
		EntitlementRepo:              s.GetStores().EntitlementRepo,
		EntitlementGrantRepo:         s.GetStores().EntitlementGrantRepo,
		MeterUsageCheckpointRepo:     s.GetStores().MeterUsageCheckpointRepo,
		AlertRepo:                    s.GetStores().AlertRepo,
		EnvironmentRepo:              s.GetStores().EnvironmentRepo,
		FeatureRepo:                  s.GetStores().FeatureRepo,
		TenantRepo:                   s.GetStores().TenantRepo,
		UserRepo:                     s.GetStores().UserRepo,
		AuthRepo:                     s.GetStores().AuthRepo,
		WalletRepo:                   s.GetStores().WalletRepo,
		PaymentRepo:                  s.GetStores().PaymentRepo,
		CreditGrantRepo:              s.GetStores().CreditGrantRepo,
		CreditGrantApplicationRepo:   s.GetStores().CreditGrantApplicationRepo,
		CouponRepo:                   s.GetStores().CouponRepo,
		CouponAssociationRepo:        s.GetStores().CouponAssociationRepo,
		CouponApplicationRepo:        s.GetStores().CouponApplicationRepo,
		AddonRepo:                    s.GetStores().AddonRepo,
		AddonAssociationRepo:         s.GetStores().AddonAssociationRepo,
		ConnectionRepo:               s.GetStores().ConnectionRepo,
		EntityIntegrationMappingRepo: s.GetStores().EntityIntegrationMappingRepo,
		SettingsRepo:                 s.GetStores().SettingsRepo,
		AlertLogsRepo:                s.GetStores().AlertLogsRepo,
		EventPublisher:               s.GetPublisher(),
		WebhookPublisher:             s.GetWebhookPublisher(),
		ProrationCalculator:          s.GetCalculator(),
		MeterUsageRepo:               s.GetStores().MeterUsageRepo,
		IntegrationFactory:           s.GetIntegrationFactory(),
		PlanPriceSyncRepo:            s.GetStores().PlanPriceSyncRepo,
		AddonPriceSyncRepo:           s.GetStores().AddonPriceSyncRepo,
		CommitmentRepo:               s.GetStores().CommitmentRepo,
		BillingTermRepo:              s.GetStores().BillingTermRepo,
		BillingInstalmentRepo:        s.GetStores().BillingInstalmentRepo,
	}
}

func (s *BillingActivitiesSuite) TestCheckCancellationActivity_TerminatesResourcesWhenCancellationFires() {
	ctx := types.SetEnvironmentID(s.GetContext(), "env_billing_activities_test")

	sub := &subscription.Subscription{
		ID:                 "sub_check_cancellation_activity",
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		SubscriptionStatus: types.SubscriptionStatusActive,
		StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
		CurrentPeriodStart: s.testData.now.Add(-24 * time.Hour),
		CurrentPeriodEnd:   s.testData.now.Add(24 * time.Hour),
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		Currency:           "usd",
		BaseModel:          types.GetDefaultBaseModel(ctx),
		LineItems:          []*subscription.SubscriptionLineItem{},
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, sub.LineItems))

	// Attach an addon so we can verify it gets terminated when the activity fires the cancellation.
	addonID := "addon_check_cancellation_activity"
	priceID := "price_addon_check_cancellation_activity"
	a := &addon.Addon{ID: addonID, LookupKey: addonID, Name: "Addon", BaseModel: types.GetDefaultBaseModel(ctx)}
	s.NoError(s.GetStores().AddonRepo.Create(ctx, a))
	p := &price.Price{
		ID:                 priceID,
		Amount:             decimal.Zero,
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_ADDON,
		EntityID:           addonID,
		Type:               types.PRICE_TYPE_USAGE,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		MeterID:            s.testData.meter.ID,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, p))
	addAddonNow := time.Now().UTC()
	subscriptionService := service.NewSubscriptionService(s.newServiceParams())
	_, err := subscriptionService.AddAddonToSubscription(ctx, &dto.AddAddonRequest{
		SubscriptionID: sub.ID,
		AddAddonToSubscriptionRequest: dto.AddAddonToSubscriptionRequest{
			AddonID:   addonID,
			StartDate: &addAddonNow,
		},
	})
	s.NoError(err)

	// Schedule an end-of-period cancellation via the real service (creates the schedule row
	// and sets CancelAtPeriodEnd/CancelAt, but must NOT terminate anything yet — earlier fix).
	_, err = subscriptionService.CancelSubscription(ctx, sub.ID, &dto.CancelSubscriptionRequest{
		CancellationType:  types.CancellationTypeEndOfPeriod,
		ProrationBehavior: types.ProrationBehaviorNone,
		Reason:            "test_check_cancellation_activity",
	})
	s.NoError(err)

	scheduledSub, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
	s.NoError(err)
	s.Require().NotNil(scheduledSub.CancelAt)

	// Sanity check: still untouched immediately after scheduling.
	aaFilterBefore := types.NewNoLimitAddonAssociationFilter()
	aaFilterBefore.EntityIDs = []string{sub.ID}
	aaFilterBefore.EntityType = lo.ToPtr(types.AddonAssociationEntityTypeSubscription)
	associationsBefore, err := s.GetStores().AddonAssociationRepo.List(ctx, aaFilterBefore)
	s.NoError(err)
	s.Require().NotEmpty(associationsBefore)
	s.Equal(types.AddonStatusActive, associationsBefore[0].AddonStatus)

	// The period ends and its scheduled cancellation time passes before the workflow runs.
	scheduledSub.CancelAt = lo.ToPtr(s.testData.now.Add(-time.Minute))
	s.NoError(s.GetStores().SubscriptionRepo.Update(ctx, scheduledSub))

	// Drive the Temporal activity directly, as ProcessSubscriptionBillingWorkflow would,
	// with a period whose End is at/after CancelAt so it decides to cancel.
	input := subscriptionModels.CheckSubscriptionCancellationActivityInput{
		SubscriptionID: sub.ID,
		TenantID:       types.GetTenantID(ctx),
		EnvironmentID:  types.GetEnvironmentID(ctx),
		UserID:         types.GetUserID(ctx),
		Period: dto.Period{
			Start: scheduledSub.CurrentPeriodStart,
			End:   *scheduledSub.CancelAt,
		},
	}
	output, err := s.activities.CheckCancellationActivity(ctx, input)
	s.NoError(err)
	s.Require().NotNil(output)
	s.True(output.IsCancelled)

	firedSub, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
	s.NoError(err)
	s.Equal(types.SubscriptionStatusCancelled, firedSub.SubscriptionStatus)

	// Addon association must now be terminated — this is the assertion that fails without the fix.
	aaFilter := types.NewNoLimitAddonAssociationFilter()
	aaFilter.EntityIDs = []string{sub.ID}
	aaFilter.EntityType = lo.ToPtr(types.AddonAssociationEntityTypeSubscription)
	associations, err := s.GetStores().AddonAssociationRepo.List(ctx, aaFilter)
	s.NoError(err)
	s.Require().NotEmpty(associations)
	s.Equal(types.AddonStatusCancelled, associations[0].AddonStatus, "addon association must be terminated when CheckCancellationActivity fires the cancellation")
	s.NotNil(associations[0].EndDate)

	// Line items must now be terminated too.
	liFilter := types.NewNoLimitSubscriptionLineItemFilter()
	liFilter.SubscriptionIDs = []string{sub.ID}
	lineItems, err := s.GetStores().SubscriptionLineItemRepo.List(ctx, liFilter)
	s.NoError(err)
	for _, li := range lineItems {
		s.False(li.EndDate.IsZero(), "line item %s must be terminated when CheckCancellationActivity fires the cancellation", li.ID)
	}
}

// TestCreateDraftInvoicesActivity_SkipsPeriodWithFinalizedInvoice guards the retry-storm
// root cause: when a period already has a finalized (non-draft) invoice, the underlying
// service returns ErrAlreadyExists. The activity must treat that as an idempotent no-op
// and continue with the remaining periods, otherwise Temporal retries the activity forever
// because the state can never become "no invoice for this period" again.
func (s *BillingActivitiesSuite) TestCreateDraftInvoicesActivity_SkipsPeriodWithFinalizedInvoice() {
	ctx := types.SetEnvironmentID(s.GetContext(), "env_create_draft_invoices_skip")

	// Minute-aligned so the service's Truncate(time.Minute) doesn't cause a mismatch
	// when it later calls InvoiceRepo.GetForPeriod.
	p1Start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	p1End := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	p2Start := p1End
	p2End := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)

	sub := &subscription.Subscription{
		ID:                 "sub_create_draft_invoices_skip",
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		SubscriptionStatus: types.SubscriptionStatusActive,
		StartDate:          p1Start,
		CurrentPeriodStart: p2Start,
		CurrentPeriodEnd:   p2End,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		Currency:           "usd",
		BaseModel:          types.GetDefaultBaseModel(ctx),
		LineItems:          []*subscription.SubscriptionLineItem{},
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, sub.LineItems))

	// Pre-existing finalized invoice for P1 — this is the state that causes
	// CreateDraftInvoiceForSubscription to return ErrAlreadyExists.
	existing := &invoice.Invoice{
		ID:              "inv_finalized_p1",
		CustomerID:      s.testData.customer.ID,
		SubscriptionID:  lo.ToPtr(sub.ID),
		InvoiceType:     types.InvoiceTypeSubscription,
		InvoiceStatus:   types.InvoiceStatusFinalized,
		PaymentStatus:   types.PaymentStatusSucceeded,
		Currency:        "usd",
		AmountDue:       decimal.Zero,
		AmountPaid:      decimal.Zero,
		AmountRemaining: decimal.Zero,
		Subtotal:        decimal.Zero,
		Total:           decimal.Zero,
		PeriodStart:     &p1Start,
		PeriodEnd:       &p1End,
		BillingReason:   string(types.InvoiceBillingReasonSubscriptionCycle),
		BaseModel:       types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().InvoiceRepo.Create(ctx, existing))

	input := subscriptionModels.CreateInvoicesActivityInput{
		SubscriptionID: sub.ID,
		TenantID:       types.GetTenantID(ctx),
		EnvironmentID:  types.GetEnvironmentID(ctx),
		UserID:         types.GetUserID(ctx),
		Periods: []dto.Period{
			{Start: p1Start, End: p1End},
			{Start: p2Start, End: p2End},
		},
	}

	output, err := s.activities.CreateDraftInvoicesActivity(ctx, input)
	s.NoError(err, "activity must not fail when a period is already invoiced — Temporal would retry the permanent failure forever")
	s.Require().NotNil(output)
	s.Len(output.InvoiceIDs, 1, "P1 must be skipped (already invoiced), only P2 gets a new draft")
	s.NotContains(output.InvoiceIDs, existing.ID, "output must contain newly-created draft IDs, not the pre-existing finalized invoice")
}

func (s *BillingActivitiesSuite) TestUpdateCurrentPeriodActivity_AdvancesGroupedInvoicingChildren() {
	ctx := types.SetEnvironmentID(s.GetContext(), "env_update_period_grouped")

	oldStart := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	oldEnd := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	newStart := oldEnd
	newEnd := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	parent := &subscription.Subscription{
		ID:                 "sub_update_period_parent",
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		SubscriptionStatus: types.SubscriptionStatusActive,
		SubscriptionType:   types.SubscriptionTypeParent,
		StartDate:          oldStart,
		CurrentPeriodStart: oldStart,
		CurrentPeriodEnd:   oldEnd,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		Currency:           "usd",
		BaseModel:          types.GetDefaultBaseModel(ctx),
		LineItems:          []*subscription.SubscriptionLineItem{},
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, parent, parent.LineItems))

	child := &subscription.Subscription{
		ID:                   "sub_update_period_grouped_child",
		CustomerID:           s.testData.customer.ID,
		PlanID:               s.testData.plan.ID,
		SubscriptionStatus:   types.SubscriptionStatusActive,
		SubscriptionType:     types.SubscriptionTypeGroupedInvoicing,
		ParentSubscriptionID: lo.ToPtr(parent.ID),
		StartDate:            oldStart,
		CurrentPeriodStart:   oldStart,
		CurrentPeriodEnd:     oldEnd,
		BillingPeriod:        types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount:   1,
		Currency:             "usd",
		BaseModel:            types.GetDefaultBaseModel(ctx),
		LineItems:            []*subscription.SubscriptionLineItem{},
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, child, child.LineItems))

	inherited := &subscription.Subscription{
		ID:                   "sub_update_period_inherited_child",
		CustomerID:           s.testData.customer.ID,
		PlanID:               s.testData.plan.ID,
		SubscriptionStatus:   types.SubscriptionStatusActive,
		SubscriptionType:     types.SubscriptionTypeInherited,
		ParentSubscriptionID: lo.ToPtr(parent.ID),
		StartDate:            oldStart,
		CurrentPeriodStart:   oldStart,
		CurrentPeriodEnd:     oldEnd,
		BillingPeriod:        types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount:   1,
		Currency:             "usd",
		BaseModel:            types.GetDefaultBaseModel(ctx),
		LineItems:            []*subscription.SubscriptionLineItem{},
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, inherited, inherited.LineItems))

	output, err := s.activities.UpdateCurrentPeriodActivity(ctx, subscriptionModels.UpdateSubscriptionPeriodActivityInput{
		SubscriptionID: parent.ID,
		TenantID:       types.GetTenantID(ctx),
		EnvironmentID:  types.GetEnvironmentID(ctx),
		UserID:         types.GetUserID(ctx),
		PeriodStart:    newStart,
		PeriodEnd:      newEnd,
	})
	s.NoError(err)
	s.Require().NotNil(output)
	s.True(output.Success)

	updatedParent, err := s.GetStores().SubscriptionRepo.Get(ctx, parent.ID)
	s.NoError(err)
	s.True(updatedParent.CurrentPeriodStart.Equal(newStart))
	s.True(updatedParent.CurrentPeriodEnd.Equal(newEnd))

	updatedChild, err := s.GetStores().SubscriptionRepo.Get(ctx, child.ID)
	s.NoError(err)
	s.True(updatedChild.CurrentPeriodStart.Equal(newStart), "grouped_invoicing child period must roll with the parent")
	s.True(updatedChild.CurrentPeriodEnd.Equal(newEnd), "grouped_invoicing child period must roll with the parent")

	updatedInherited, err := s.GetStores().SubscriptionRepo.Get(ctx, inherited.ID)
	s.NoError(err)
	s.True(updatedInherited.CurrentPeriodStart.Equal(oldStart), "inherited children are not cascaded by this activity")
	s.True(updatedInherited.CurrentPeriodEnd.Equal(oldEnd), "inherited children are not cascaded by this activity")
}

func (s *BillingActivitiesSuite) TestDeclinedRenewalDoesNotInterruptScheduledPlanChange() {
	ctx := types.SetEnvironmentID(s.GetContext(), "env_renewal_plan_change")
	x := s.testData.now.Add(-time.Hour)
	y := x.AddDate(0, 1, 0)
	sub := &subscription.Subscription{
		ID:                 "sub_plan_change_with_declined_renewal",
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		SubscriptionStatus: types.SubscriptionStatusActive,
		SubscriptionType:   types.SubscriptionTypeStandalone,
		StartDate:          x.AddDate(0, -1, 0),
		CurrentPeriodStart: x.AddDate(0, -1, 0),
		CurrentPeriodEnd:   x,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		Currency:           "usd",
		CollectionMethod:   string(types.CollectionMethodChargeAutomatically),
		PaymentBehavior:    string(types.PaymentBehaviorAllowIncomplete),
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	stores := s.GetStores()
	s.Require().NoError(stores.SubscriptionRepo.CreateWithLineItems(ctx, sub, nil))
	target := &plan.Plan{ID: "plan_after_declined_renewal", Name: "New plan", BaseModel: types.GetDefaultBaseModel(ctx)}
	s.Require().NoError(stores.PlanRepo.Create(ctx, target))
	s.Require().NoError(stores.PriceRepo.Create(ctx, &price.Price{
		ID:                 "price_after_declined_renewal",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           target.ID,
		Type:               types.PRICE_TYPE_FIXED,
		Amount:             decimal.NewFromInt(20),
		Currency:           sub.Currency,
		BillingPeriod:      sub.BillingPeriod,
		BillingPeriodCount: 1,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}))
	schedule := &subscription.SubscriptionSchedule{
		ID:             "schedule_plan_change_with_declined_renewal",
		SubscriptionID: sub.ID,
		ScheduleType:   types.SubscriptionScheduleChangeTypePlanChange,
		ScheduledAt:    x,
		Status:         types.ScheduleStatusPending,
		TenantID:       types.GetTenantID(ctx),
		EnvironmentID:  types.GetEnvironmentID(ctx),
		StatusColumn:   types.StatusPublished,
	}
	s.Require().NoError(schedule.SetPlanChangeV2Config(&subscription.PlanChangeV2Configuration{TargetPlanID: target.ID}))
	s.Require().NoError(stores.SubscriptionScheduleRepo.Create(ctx, schedule))
	s.Require().NoError(stores.InvoiceRepo.Create(ctx, &invoice.Invoice{
		ID:              "inv_declined_renewal",
		SubscriptionID:  &sub.ID,
		CustomerID:      sub.CustomerID,
		BillingReason:   string(types.InvoiceBillingReasonSubscriptionRenewal),
		InvoiceType:     types.InvoiceTypeSubscription,
		InvoiceStatus:   types.InvoiceStatusFinalized,
		PaymentStatus:   types.PaymentStatusFailed,
		PeriodStart:     &x,
		PeriodEnd:       &y,
		AmountRemaining: decimal.NewFromInt(10),
		BaseModel:       types.GetDefaultBaseModel(ctx),
	}))

	_, err := s.activities.UpdateCurrentPeriodActivity(ctx, subscriptionModels.UpdateSubscriptionPeriodActivityInput{
		SubscriptionID: sub.ID,
		TenantID:       types.GetTenantID(ctx),
		EnvironmentID:  types.GetEnvironmentID(ctx),
		UserID:         types.GetUserID(ctx),
		PeriodStart:    x,
		PeriodEnd:      y,
	})
	s.Require().NoError(err)
	result, err := s.activities.ProcessPendingPlanChangesActivity(ctx, subscriptionModels.ProcessPendingPlanChangesActivityInput{
		SubscriptionID: sub.ID,
		TenantID:       types.GetTenantID(ctx),
		EnvironmentID:  types.GetEnvironmentID(ctx),
		UserID:         types.GetUserID(ctx),
	})
	s.Require().NoError(err)
	s.True(result.WasChanged)
	updated, err := stores.SubscriptionRepo.Get(ctx, sub.ID)
	s.Require().NoError(err)
	s.Equal(target.ID, updated.PlanID)
	s.Equal(types.SubscriptionStatusActive, updated.SubscriptionStatus)

}

func (s *BillingActivitiesSuite) TestUpdateCurrentPeriodActivity_GroupedMarkupCatchUpAndRetry() {
	ctx := types.SetEnvironmentID(s.GetContext(), "env_markup_rollover")
	boundary := s.testData.now.AddDate(0, -2, 0)
	parent := &subscription.Subscription{
		ID: "sub_markup_parent", CustomerID: s.testData.customer.ID, PlanID: s.testData.plan.ID,
		SubscriptionStatus: types.SubscriptionStatusActive, SubscriptionType: types.SubscriptionTypeParent,
		EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx),
		CurrentPeriodStart: boundary.AddDate(0, -1, 0), CurrentPeriodEnd: boundary,
	}
	child := *parent
	child.ID, child.SubscriptionType, child.ParentSubscriptionID = "sub_markup_child", types.SubscriptionTypeGroupedInvoicing, &parent.ID
	s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, parent))
	s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, &child))

	scheduleMarkup := func(at time.Time, percent int64) string {
		schedule := subscription.NewPendingScheduleBuilder(ctx, &child, types.SubscriptionScheduleChangeTypeMarkupChange, at).Build()
		config, err := json.Marshal(dto.SubModifyMarkupParams{
			Action: dto.SubModifyMarkupActionSet, MarkupPercent: lo.ToPtr(decimal.NewFromInt(percent)), ChangeAt: lo.ToPtr(types.ScheduleTypePeriodEnd),
		})
		s.Require().NoError(err)
		schedule.Configuration = config
		s.Require().NoError(s.GetStores().SubscriptionScheduleRepo.Create(ctx, schedule))
		return schedule.ID
	}
	dueID := scheduleMarkup(boundary, 15)
	input := subscriptionModels.UpdateSubscriptionPeriodActivityInput{
		SubscriptionID: parent.ID, TenantID: types.GetTenantID(ctx), EnvironmentID: types.GetEnvironmentID(ctx), UserID: types.GetUserID(ctx),
		PeriodStart: boundary.AddDate(0, 1, 0), PeriodEnd: boundary.AddDate(0, 2, 0),
	}
	_, err := s.activities.UpdateCurrentPeriodActivity(ctx, input)
	s.Require().NoError(err)
	nextID := scheduleMarkup(input.PeriodEnd, 25)
	_, err = s.activities.UpdateCurrentPeriodActivity(ctx, input)
	s.Require().NoError(err)
	for id, want := range map[string]types.ScheduleStatus{dueID: types.ScheduleStatusExecuted, nextID: types.ScheduleStatusPending} {
		got, err := s.GetStores().SubscriptionScheduleRepo.Get(ctx, id)
		s.Require().NoError(err)
		s.Equal(want, got.Status)
	}
	updated, err := s.GetStores().SubscriptionRepo.Get(ctx, child.ID)
	s.Require().NoError(err)
	s.Require().NotNil(updated.MarkupPercent)
	s.Equal("15", updated.MarkupPercent.String())
	updated, err = s.GetStores().SubscriptionRepo.Get(ctx, parent.ID)
	s.Require().NoError(err)
	s.Nil(updated.MarkupPercent)
}

// pausedSubscription stores a subscription paused since its current period started, with its pause row.
func (s *BillingActivitiesSuite) pausedSubscription(ctx context.Context, id string, periodStart, periodEnd time.Time) (*subscription.Subscription, *subscription.SubscriptionPause) {
	pause := &subscription.SubscriptionPause{
		ID:                  "pause_" + id,
		SubscriptionID:      id,
		PauseStatus:         types.PauseStatusActive,
		PauseMode:           types.PauseModeImmediate,
		PauseStart:          periodStart,
		OriginalPeriodStart: periodStart,
		OriginalPeriodEnd:   periodEnd,
		EnvironmentID:       types.GetEnvironmentID(ctx),
		BaseModel:           types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreatePause(ctx, pause))

	sub := &subscription.Subscription{
		ID:                 id,
		CustomerID:         s.testData.customer.ID,
		PlanID:             s.testData.plan.ID,
		SubscriptionStatus: types.SubscriptionStatusPaused,
		SubscriptionType:   types.SubscriptionTypeStandalone,
		PauseStatus:        types.PauseStatusActive,
		ActivePauseID:      lo.ToPtr(pause.ID),
		StartDate:          periodStart,
		BillingAnchor:      periodStart,
		CurrentPeriodStart: periodStart,
		CurrentPeriodEnd:   periodEnd,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		Currency:           "usd",
		Timezone:           "UTC",
		BaseModel:          types.GetDefaultBaseModel(ctx),
		LineItems:          []*subscription.SubscriptionLineItem{},
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(ctx, sub, sub.LineItems))
	return sub, pause
}

// A paused subscription's period gets its ordinary cycle draft, which is handed to the invoice workflow.
func (s *BillingActivitiesSuite) TestCreateDraftInvoicesActivity_PausedPeriodGetsTheCycleDraft() {
	ctx := types.SetEnvironmentID(s.GetContext(), "env_create_draft_invoices_paused")
	p1Start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	p1End := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	sub, _ := s.pausedSubscription(ctx, "sub_create_draft_invoices_paused", p1Start, p1End)

	input := subscriptionModels.CreateInvoicesActivityInput{
		SubscriptionID: sub.ID,
		TenantID:       types.GetTenantID(ctx),
		EnvironmentID:  types.GetEnvironmentID(ctx),
		UserID:         types.GetUserID(ctx),
		Periods:        []dto.Period{{Start: p1Start, End: p1End}},
	}

	output, err := s.activities.CreateDraftInvoicesActivity(ctx, input)
	s.Require().NoError(err)
	s.Require().Len(output.InvoiceIDs, 1, "the period's draft is sent to the invoice workflow")

	draft, err := s.GetStores().InvoiceRepo.Get(ctx, output.InvoiceIDs[0])
	s.Require().NoError(err)
	s.Equal(string(types.InvoiceBillingReasonSubscriptionCycle), draft.BillingReason)
	s.Equal(types.InvoiceStatusDraft, draft.InvoiceStatus)
	s.True(draft.PeriodStart.Equal(p1Start))
	s.True(draft.PeriodEnd.Equal(p1End))
}

// A paused subscription that reaches its cancel time is cancelled and its pause completed: at its end
// date, or at the pause's auto-cancel, whose schedule is then executed. A paused parent's inherited
// children are cancelled with it.
func (s *BillingActivitiesSuite) TestCheckCancellationActivity_WhilePausedCompletesThePause() {
	tests := []struct {
		name       string
		autoCancel bool
		parent     bool
	}{
		{name: "end date"},
		{name: "pause auto-cancel", autoCancel: true},
		{name: "parent pause auto-cancel", autoCancel: true, parent: true},
	}

	for i, tt := range tests {
		s.Run(tt.name, func() {
			ctx := types.SetEnvironmentID(s.GetContext(), "env_check_cancellation_paused")
			periodStart := s.testData.now.Add(-20 * 24 * time.Hour)
			periodEnd := s.testData.now.Add(-24 * time.Hour)
			sub, pause := s.pausedSubscription(ctx, "sub_check_cancellation_paused_"+string(rune('a'+i)), periodStart, periodEnd)
			sub.EndDate = lo.ToPtr(periodEnd)
			var schedule *subscription.SubscriptionSchedule
			if tt.autoCancel {
				sub.CancelAt = lo.ToPtr(periodEnd)
				sub.CancelAtPeriodEnd = true
				schedule = &subscription.SubscriptionSchedule{
					ID:             "schedule_" + sub.ID,
					SubscriptionID: sub.ID,
					ScheduleType:   types.SubscriptionScheduleChangeTypeCancellation,
					ScheduledAt:    periodEnd,
					Status:         types.ScheduleStatusPending,
					TenantID:       types.GetTenantID(ctx),
					EnvironmentID:  types.GetEnvironmentID(ctx),
				}
				s.NoError(s.GetStores().SubscriptionScheduleRepo.Create(ctx, schedule))
			}
			var child *subscription.Subscription
			if tt.parent {
				sub.SubscriptionType = types.SubscriptionTypeParent
				child = &subscription.Subscription{
					ID:                   sub.ID + "_child",
					CustomerID:           s.testData.customer.ID,
					PlanID:               s.testData.plan.ID,
					ParentSubscriptionID: lo.ToPtr(sub.ID),
					SubscriptionType:     types.SubscriptionTypeInherited,
					SubscriptionStatus:   types.SubscriptionStatusPaused,
					PauseStatus:          types.PauseStatusActive,
					CancelAt:             sub.CancelAt,
					CancelAtPeriodEnd:    true,
					EndDate:              sub.EndDate,
					StartDate:            periodStart,
					BillingAnchor:        periodStart,
					CurrentPeriodStart:   periodStart,
					CurrentPeriodEnd:     periodEnd,
					BillingPeriod:        types.BILLING_PERIOD_MONTHLY,
					BillingPeriodCount:   1,
					Currency:             "usd",
					Timezone:             "UTC",
					BaseModel:            types.GetDefaultBaseModel(ctx),
				}
				s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, child))
			}
			s.NoError(s.GetStores().SubscriptionRepo.Update(ctx, sub))

			output, err := s.activities.CheckCancellationActivity(ctx, subscriptionModels.CheckSubscriptionCancellationActivityInput{
				SubscriptionID: sub.ID,
				TenantID:       types.GetTenantID(ctx),
				EnvironmentID:  types.GetEnvironmentID(ctx),
				UserID:         types.GetUserID(ctx),
				Period:         dto.Period{Start: periodStart, End: periodEnd},
			})
			s.Require().NoError(err)
			s.True(output.IsCancelled)

			cancelled, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
			s.Require().NoError(err)
			s.Equal(types.SubscriptionStatusCancelled, cancelled.SubscriptionStatus)
			s.Equal(types.PauseStatusNone, cancelled.PauseStatus)
			s.Nil(cancelled.ActivePauseID)

			completed, err := s.GetStores().SubscriptionRepo.GetPause(ctx, pause.ID)
			s.Require().NoError(err)
			s.Equal(types.PauseStatusCompleted, completed.PauseStatus)

			if schedule != nil {
				executed, err := s.GetStores().SubscriptionScheduleRepo.Get(ctx, schedule.ID)
				s.Require().NoError(err)
				s.Equal(types.ScheduleStatusExecuted, executed.Status)
			}
			if child != nil {
				cancelledChild, err := s.GetStores().SubscriptionRepo.Get(ctx, child.ID)
				s.Require().NoError(err)
				s.Equal(types.SubscriptionStatusCancelled, cancelledChild.SubscriptionStatus, "the inherited child is cancelled with its parent")
				s.Equal(types.PauseStatusNone, cancelledChild.PauseStatus)
			}
		})
	}
}

// A subscription in its last period stays active until the end date passes, then the next run cancels it.
func (s *BillingActivitiesSuite) TestCheckCancellationActivity_CancelsOnlyAfterEndDate() {
	tests := []struct {
		name          string
		endOffset     time.Duration
		wantCancelled bool
	}{
		{name: "future_end", endOffset: 7 * 24 * time.Hour, wantCancelled: false},
		{name: "past_end", endOffset: -time.Minute, wantCancelled: true},
	}
	for _, tt := range tests {
		ctx := types.SetEnvironmentID(s.GetContext(), "env_check_cancellation_"+tt.name)
		endDate := s.testData.now.Add(tt.endOffset)
		periodStart := endDate.Add(-90 * 24 * time.Hour)
		sub := &subscription.Subscription{
			ID:                 "sub_check_cancellation_" + tt.name,
			CustomerID:         s.testData.customer.ID,
			PlanID:             s.testData.plan.ID,
			SubscriptionStatus: types.SubscriptionStatusActive,
			Currency:           "usd",
			BillingAnchor:      periodStart,
			BillingCycle:       types.BillingCycleAnniversary,
			StartDate:          periodStart.Add(-270 * 24 * time.Hour),
			EndDate:            lo.ToPtr(endDate),
			CurrentPeriodStart: periodStart,
			CurrentPeriodEnd:   endDate,
			BillingPeriod:      types.BILLING_PERIOD_QUARTER,
			BillingPeriodCount: 1,
			BaseModel:          types.GetDefaultBaseModel(ctx),
			EnvironmentID:      types.GetEnvironmentID(ctx),
		}
		s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, sub))

		output, err := s.activities.CheckCancellationActivity(ctx, subscriptionModels.CheckSubscriptionCancellationActivityInput{
			SubscriptionID: sub.ID,
			TenantID:       types.GetTenantID(ctx),
			EnvironmentID:  types.GetEnvironmentID(ctx),
			UserID:         types.GetUserID(ctx),
			Period:         dto.Period{Start: periodStart, End: endDate},
		})
		s.Require().NoError(err, tt.name)
		s.Equal(tt.wantCancelled, output.IsCancelled, tt.name)

		stored, err := s.GetStores().SubscriptionRepo.Get(ctx, sub.ID)
		s.Require().NoError(err, tt.name)
		if tt.wantCancelled {
			s.Equal(types.SubscriptionStatusCancelled, stored.SubscriptionStatus, tt.name)
		} else {
			s.Equal(types.SubscriptionStatusActive, stored.SubscriptionStatus, tt.name)
			s.Nil(stored.CancelledAt, tt.name)
		}
	}
}

// A scheduled cancellation ends a marketplace subscription just as an immediate one does, so it must
// start the flush that reports the last usage window, ending at the instant the subscription ended.
func (s *BillingActivitiesSuite) TestCheckCancellationActivity_StartsMarketplaceFlush() {
	tests := []struct {
		name              string
		cancelAtPeriodEnd bool
		linkedToProvider  string
		mappingStatus     types.Status
		wantFlush         bool
	}{
		{name: "scheduled_cancel_on_marketplace", cancelAtPeriodEnd: true, linkedToProvider: string(types.SecretProviderGCPMarketplace), mappingStatus: types.StatusPublished, wantFlush: true},
		{name: "end_date_on_marketplace", cancelAtPeriodEnd: false, linkedToProvider: string(types.SecretProviderAWSMarketplace), mappingStatus: types.StatusPublished, wantFlush: true},
		{name: "scheduled_cancel_without_marketplace", cancelAtPeriodEnd: true, linkedToProvider: string(types.SecretProviderStripe), mappingStatus: types.StatusPublished, wantFlush: false},
		{name: "scheduled_cancel_with_archived_marketplace_mapping", cancelAtPeriodEnd: true, linkedToProvider: string(types.SecretProviderGCPMarketplace), mappingStatus: types.StatusArchived, wantFlush: false},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			useStartErr(s.T(), nil)
			ctx := types.SetEnvironmentID(s.GetContext(), "env_marketplace_flush_"+tt.name)
			endedAt := s.testData.now.Add(-time.Minute).Truncate(time.Second)
			periodStart := endedAt.Add(-30 * 24 * time.Hour)
			sub := &subscription.Subscription{
				ID:                 "sub_marketplace_flush_" + tt.name,
				CustomerID:         s.testData.customer.ID,
				PlanID:             s.testData.plan.ID,
				SubscriptionStatus: types.SubscriptionStatusActive,
				Currency:           "usd",
				BillingAnchor:      periodStart,
				BillingCycle:       types.BillingCycleAnniversary,
				StartDate:          periodStart,
				EndDate:            lo.ToPtr(endedAt),
				CurrentPeriodStart: periodStart,
				CurrentPeriodEnd:   endedAt,
				BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
				BillingPeriodCount: 1,
				BaseModel:          types.GetDefaultBaseModel(ctx),
				EnvironmentID:      types.GetEnvironmentID(ctx),
			}
			if tt.cancelAtPeriodEnd {
				sub.CancelAtPeriodEnd = true
				sub.CancelAt = lo.ToPtr(endedAt)
			}
			s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, sub))
			mappingBaseModel := types.GetDefaultBaseModel(ctx)
			mappingBaseModel.Status = tt.mappingStatus
			s.Require().NoError(s.GetStores().EntityIntegrationMappingRepo.Create(ctx, &entityintegrationmapping.EntityIntegrationMapping{
				ID:               "map_marketplace_flush_" + tt.name,
				EntityID:         sub.ID,
				EntityType:       types.IntegrationEntityTypeSubscription,
				ProviderType:     tt.linkedToProvider,
				ProviderEntityID: "agreement_" + tt.name,
				EnvironmentID:    types.GetEnvironmentID(ctx),
				BaseModel:        mappingBaseModel,
			}))

			output, err := s.activities.CheckCancellationActivity(ctx, subscriptionModels.CheckSubscriptionCancellationActivityInput{
				SubscriptionID: sub.ID,
				TenantID:       types.GetTenantID(ctx),
				EnvironmentID:  types.GetEnvironmentID(ctx),
				UserID:         types.GetUserID(ctx),
				Period:         dto.Period{Start: periodStart, End: endedAt},
			})
			s.Require().NoError(err)
			s.Require().True(output.IsCancelled)

			if !tt.wantFlush {
				s.Empty(startedWorkflowArgs)
				return
			}
			s.Require().Len(startedWorkflowArgs, 1)
			flushInput, ok := startedWorkflowArgs[0].(models.MarketplaceSubscriptionFinalUsageFlushWorkflowInput)
			s.Require().True(ok, "the started workflow must be the marketplace flush")
			s.Equal(sub.ID, flushInput.SubscriptionID)
			s.True(endedAt.Equal(flushInput.CancelAt), "the flush window ends when the subscription ended")
		})
	}
}

func (s *BillingActivitiesSuite) TestStartMarketplaceFlushOnCancellation_WaitsForCommit() {
	tests := []struct {
		name          string
		inTransaction bool
		commits       bool
		wantFlush     bool
	}{
		{name: "no_transaction_starts_now", wantFlush: true},
		{name: "committed_transaction_starts_after_commit", inTransaction: true, commits: true, wantFlush: true},
		{name: "rolled_back_transaction_never_starts", inTransaction: true, commits: false, wantFlush: false},
	}
	for _, tt := range tests {
		s.Run(tt.name, func() {
			useStartErr(s.T(), nil)
			ctx := types.SetEnvironmentID(s.GetContext(), "env_flush_commit_"+tt.name)
			cancelAt := s.testData.now.Add(-time.Minute).Truncate(time.Second)
			sub := &subscription.Subscription{
				ID:                 "sub_flush_commit_" + tt.name,
				CustomerID:         s.testData.customer.ID,
				PlanID:             s.testData.plan.ID,
				SubscriptionStatus: types.SubscriptionStatusCancelled,
				CancelAt:           lo.ToPtr(cancelAt),
				BaseModel:          types.GetDefaultBaseModel(ctx),
				EnvironmentID:      types.GetEnvironmentID(ctx),
			}
			s.Require().NoError(s.GetStores().EntityIntegrationMappingRepo.Create(ctx, &entityintegrationmapping.EntityIntegrationMapping{
				ID:               "map_flush_commit_" + tt.name,
				EntityID:         sub.ID,
				EntityType:       types.IntegrationEntityTypeSubscription,
				ProviderType:     string(types.SecretProviderGCPMarketplace),
				ProviderEntityID: "agreement_" + tt.name,
				EnvironmentID:    types.GetEnvironmentID(ctx),
				BaseModel:        types.GetDefaultBaseModel(ctx),
			}))
			if tt.inTransaction {
				ctx = types.WithPostCommitHooks(ctx)
			}

			subscriptionService := service.NewSubscriptionService(s.newServiceParams())
			subscriptionService.StartMarketplaceFlushOnCancellation(ctx, sub)

			if tt.inTransaction {
				s.Empty(startedWorkflowArgs, "nothing starts before the transaction ends")
				if tt.commits {
					types.RunPostCommitHooks(ctx)
				} else {
					types.DiscardPostCommitHooks(ctx)
				}
			}

			if !tt.wantFlush {
				s.Empty(startedWorkflowArgs)
				return
			}
			s.Require().Len(startedWorkflowArgs, 1)
			flushInput, ok := startedWorkflowArgs[0].(models.MarketplaceSubscriptionFinalUsageFlushWorkflowInput)
			s.Require().True(ok, "the started workflow must be the marketplace flush")
			s.Equal(sub.ID, flushInput.SubscriptionID)
		})
	}
}

func (s *BillingActivitiesSuite) TestUpdateCurrentPeriodActivity_QuietNeverCycleOpensAndEvaluatesOnce() {
	s.WithEnvironment("env_rollover_grants")
	ctx := s.GetContext()
	envID := types.GetEnvironmentID(ctx)
	now := time.Now().UTC()
	currentStart := now.Add(-time.Minute)
	cust := &customer.Customer{ID: "customer-rollover", ExternalID: "external-rollover", EnvironmentID: envID, BaseModel: types.GetDefaultBaseModel(ctx)}
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, cust))
	p := &plan.Plan{ID: "plan-rollover", Name: "Storage", EnvironmentID: envID, BaseModel: types.GetDefaultBaseModel(ctx)}
	s.Require().NoError(s.GetStores().PlanRepo.Create(ctx, p))
	m := &meter.Meter{ID: "meter-rollover", EventName: "storage", ResetUsage: types.ResetUsageNever,
		Aggregation: meter.Aggregation{Type: types.AggregationSum}, EnvironmentID: envID, BaseModel: types.GetDefaultBaseModel(ctx)}
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, m))
	f := &feature.Feature{ID: "feature-rollover", Type: types.FeatureTypeMetered, MeterID: m.ID, EnvironmentID: envID, BaseModel: types.GetDefaultBaseModel(ctx)}
	s.Require().NoError(s.GetStores().FeatureRepo.Create(ctx, f))
	ec := &entitlement.Entitlement{ID: "ec-rollover", EntityType: types.ENTITLEMENT_ENTITY_TYPE_PLAN, EntityID: p.ID,
		FeatureID: f.ID, FeatureType: types.FeatureTypeMetered, IsEnabled: true, GrantMeasure: types.EntitlementGrantMeasureQuantity,
		GrantDurationUnit: types.EntitlementGrantDurationUnitSubscriptionPeriod, GrantQuota: lo.ToPtr(decimal.NewFromInt(100)),
		EnvironmentID: envID, BaseModel: types.GetDefaultBaseModel(ctx)}
	_, err := s.GetStores().EntitlementRepo.Create(ctx, ec)
	s.Require().NoError(err)
	sub := &subscription.Subscription{ID: "sub-rollover", CustomerID: cust.ID, PlanID: p.ID,
		SubscriptionStatus: types.SubscriptionStatusActive, SubscriptionType: types.SubscriptionTypeStandalone,
		Currency: "usd", BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1,
		StartDate: currentStart.AddDate(0, -1, 0), CurrentPeriodStart: currentStart.AddDate(0, -1, 0), CurrentPeriodEnd: currentStart,
		EnvironmentID: envID, BaseModel: types.GetDefaultBaseModel(ctx)}
	s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, sub))
	previous := entitlementgrant.NewEntitlementGrantBuilder(nil).
		WithID("grant-rollover-previous").WithEntitlementConfigID(ec.ID).WithCustomerID(cust.ID).
		WithSubscriptionID(sub.ID).WithScope(types.EntitlementGrantScopeFeature, f.ID).
		WithMeasure(types.EntitlementGrantMeasureQuantity).WithQuota(decimal.NewFromInt(100)).
		WithUsage(decimal.NewFromInt(120)).WithWindow(sub.StartDate, currentStart).
		WithGrantStatus(types.EntitlementGrantStatusExhausted).WithLastComputedAt(&currentStart).
		WithEnvironmentID(envID).WithBaseModel(types.GetDefaultBaseModel(ctx)).Build()
	_, err = s.GetStores().EntitlementGrantRepo.Create(ctx, previous)
	s.Require().NoError(err)
	s.Require().NoError(s.GetStores().MeterUsageRepo.BulkInsertMeterUsage(ctx, []*events.MeterUsage{{
		Event: events.Event{ID: "event-previous-period", TenantID: types.GetTenantID(ctx), EnvironmentID: envID,
			ExternalCustomerID: cust.ExternalID, Timestamp: currentStart.Add(-time.Hour)},
		MeterID: m.ID, QtyTotal: decimal.NewFromInt(120),
	}}))
	params := s.newServiceParams()
	_, err = service.NewMeterUsageService(params).SaveUsageCheckpoint(ctx, service.CheckpointedUsageRequest{
		CustomerID: cust.ID, ExternalCustomerIDs: []string{cust.ExternalID}, MeterID: m.ID,
		AggregationType: types.AggregationSum, Until: currentStart,
	}, nil)
	s.Require().NoError(err)
	activities := NewBillingActivities(service.NewSubscriptionService(params), params, s.GetLogger())
	input := subscriptionModels.UpdateSubscriptionPeriodActivityInput{SubscriptionID: sub.ID,
		PeriodStart: currentStart, PeriodEnd: currentStart.AddDate(0, 1, 0),
		TenantID: types.GetTenantID(ctx), EnvironmentID: envID, UserID: types.GetUserID(ctx)}
	var firstID string
	for retry := 0; retry < 2; retry++ {
		_, err := activities.UpdateCurrentPeriodActivity(context.Background(), input)
		s.Require().NoError(err)
		rows, err := s.GetStores().EntitlementGrantRepo.List(ctx, types.NewNoLimitEntitlementGrantFilter().
			WithSubscriptionIDs(sub.ID).WithCycleOverlap(input.PeriodStart, input.PeriodEnd))
		s.Require().NoError(err)
		s.Require().Len(rows, 1)
		g := rows[0]
		if retry == 0 {
			firstID = g.ID
		}
		s.Equal(firstID, g.ID)
		s.True(g.ValidFrom.Equal(currentStart))
		s.True(g.ValidTo.Equal(input.PeriodEnd))
		s.Equal("100", g.Quota.String())
		s.Equal("120", g.Usage.String())
		s.Equal(types.EntitlementGrantStatusExhausted, g.GrantStatus)
		s.NotNil(g.LastComputedAt)
	}
}

// A grouped child on the parent's customer still opens its NEVER allowance when the parent has none.
func (s *BillingActivitiesSuite) TestUpdateCurrentPeriodActivity_RefreshesSameCustomerGroupedChild() {
	s.WithEnvironment("env_rollover_grouped")
	ctx := s.GetContext()
	envID := types.GetEnvironmentID(ctx)
	currentStart := time.Now().UTC().Add(-time.Minute)
	cust := &customer.Customer{ID: "customer-grouped", ExternalID: "external-grouped", EnvironmentID: envID, BaseModel: types.GetDefaultBaseModel(ctx)}
	s.Require().NoError(s.GetStores().CustomerRepo.Create(ctx, cust))
	plainPlan := &plan.Plan{ID: "plan-grouped-parent", Name: "Base", EnvironmentID: envID, BaseModel: types.GetDefaultBaseModel(ctx)}
	s.Require().NoError(s.GetStores().PlanRepo.Create(ctx, plainPlan))
	neverPlan := &plan.Plan{ID: "plan-grouped-child", Name: "Storage", EnvironmentID: envID, BaseModel: types.GetDefaultBaseModel(ctx)}
	s.Require().NoError(s.GetStores().PlanRepo.Create(ctx, neverPlan))
	m := &meter.Meter{ID: "meter-grouped", EventName: "storage", ResetUsage: types.ResetUsageNever,
		Aggregation: meter.Aggregation{Type: types.AggregationSum}, EnvironmentID: envID, BaseModel: types.GetDefaultBaseModel(ctx)}
	s.Require().NoError(s.GetStores().MeterRepo.CreateMeter(ctx, m))
	f := &feature.Feature{ID: "feature-grouped", Type: types.FeatureTypeMetered, MeterID: m.ID, EnvironmentID: envID, BaseModel: types.GetDefaultBaseModel(ctx)}
	s.Require().NoError(s.GetStores().FeatureRepo.Create(ctx, f))
	_, err := s.GetStores().EntitlementRepo.Create(ctx, &entitlement.Entitlement{ID: "ec-grouped", EntityType: types.ENTITLEMENT_ENTITY_TYPE_PLAN,
		EntityID: neverPlan.ID, FeatureID: f.ID, FeatureType: types.FeatureTypeMetered, IsEnabled: true,
		GrantMeasure: types.EntitlementGrantMeasureQuantity, GrantDurationUnit: types.EntitlementGrantDurationUnitSubscriptionPeriod,
		GrantQuota: lo.ToPtr(decimal.NewFromInt(100)), EnvironmentID: envID, BaseModel: types.GetDefaultBaseModel(ctx)})
	s.Require().NoError(err)
	newSub := func(id, planID string, subType types.SubscriptionType, parentID *string) *subscription.Subscription {
		sub := &subscription.Subscription{ID: id, CustomerID: cust.ID, PlanID: planID, ParentSubscriptionID: parentID,
			SubscriptionStatus: types.SubscriptionStatusActive, SubscriptionType: subType,
			Currency: "usd", BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1,
			StartDate: currentStart.AddDate(0, -1, 0), CurrentPeriodStart: currentStart.AddDate(0, -1, 0), CurrentPeriodEnd: currentStart,
			EnvironmentID: envID, BaseModel: types.GetDefaultBaseModel(ctx)}
		s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, sub))
		return sub
	}
	parent := newSub("sub-grouped-parent", plainPlan.ID, types.SubscriptionTypeParent, nil)
	child := newSub("sub-grouped-child", neverPlan.ID, types.SubscriptionTypeGroupedInvoicing, lo.ToPtr(parent.ID))

	params := s.newServiceParams()
	activities := NewBillingActivities(service.NewSubscriptionService(params), params, s.GetLogger())
	periodEnd := currentStart.AddDate(0, 1, 0)
	_, err = activities.UpdateCurrentPeriodActivity(context.Background(), subscriptionModels.UpdateSubscriptionPeriodActivityInput{
		SubscriptionID: parent.ID, PeriodStart: currentStart, PeriodEnd: periodEnd,
		TenantID: types.GetTenantID(ctx), EnvironmentID: envID, UserID: types.GetUserID(ctx)})
	s.Require().NoError(err)
	rows, err := s.GetStores().EntitlementGrantRepo.List(ctx, types.NewNoLimitEntitlementGrantFilter().
		WithSubscriptionIDs(child.ID).WithCycleOverlap(currentStart, periodEnd))
	s.Require().NoError(err)
	s.Require().Len(rows, 1)
	s.Equal("100", rows[0].Quota.String())
	s.NotNil(rows[0].LastComputedAt)
}

func (s *BillingActivitiesSuite) TestRolloverSkipsSubscriptionsWithoutNeverMeterGrants() {
	ctx := s.GetContext()
	f := &feature.Feature{ID: "feature-normal-rollover", Type: types.FeatureTypeMetered,
		MeterID: s.testData.meter.ID, BaseModel: types.GetDefaultBaseModel(ctx)}
	s.Require().NoError(s.GetStores().FeatureRepo.Create(ctx, f))
	ec := &entitlement.Entitlement{ID: "ec-normal-rollover", EntityType: types.ENTITLEMENT_ENTITY_TYPE_PLAN,
		EntityID: s.testData.plan.ID, FeatureID: f.ID, FeatureType: types.FeatureTypeMetered, IsEnabled: true,
		GrantMeasure:      types.EntitlementGrantMeasureQuantity,
		GrantDurationUnit: types.EntitlementGrantDurationUnitSubscriptionPeriod,
		GrantQuota:        lo.ToPtr(decimal.NewFromInt(100)), BaseModel: types.GetDefaultBaseModel(ctx)}
	_, err := s.GetStores().EntitlementRepo.Create(ctx, ec)
	s.Require().NoError(err)
	now := time.Now().UTC()
	sub := &subscription.Subscription{ID: "sub-normal-rollover", CustomerID: s.testData.customer.ID,
		PlanID: s.testData.plan.ID, SubscriptionStatus: types.SubscriptionStatusActive,
		SubscriptionType: types.SubscriptionTypeStandalone, StartDate: now.Add(-time.Minute),
		CurrentPeriodStart: now.Add(-time.Minute), CurrentPeriodEnd: now.AddDate(0, 1, 0),
		BillingPeriod: types.BILLING_PERIOD_MONTHLY, BillingPeriodCount: 1,
		BaseModel: types.GetDefaultBaseModel(ctx)}
	s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, sub))
	params := s.newServiceParams()
	activities := NewBillingActivities(service.NewSubscriptionService(params), params, s.GetLogger())
	activities.refreshEntitlementGrantsAfterRollover(ctx, sub)
	grants, err := s.GetStores().EntitlementGrantRepo.List(ctx,
		types.NewNoLimitEntitlementGrantFilter().WithSubscriptionIDs(sub.ID))
	s.Require().NoError(err)
	s.Empty(grants)
}

func (s *BillingActivitiesSuite) TestUpdateCurrentPeriodActivity_DoesNotRefreshCancelledSubscription() {
	ctx := s.GetContext()
	s.WithEnvironment("env_cancelled_rollover")
	ctx = s.GetContext()
	sub := &subscription.Subscription{ID: "sub-cancelled-rollover", CustomerID: "no-customer",
		SubscriptionStatus: types.SubscriptionStatusCancelled, EnvironmentID: types.GetEnvironmentID(ctx), BaseModel: types.GetDefaultBaseModel(ctx)}
	s.Require().NoError(s.GetStores().SubscriptionRepo.Create(ctx, sub))
	activities := NewBillingActivities(nil, s.newServiceParams(), s.GetLogger())
	_, err := activities.UpdateCurrentPeriodActivity(context.Background(), subscriptionModels.UpdateSubscriptionPeriodActivityInput{
		SubscriptionID: sub.ID, TenantID: types.GetTenantID(ctx), EnvironmentID: types.GetEnvironmentID(ctx),
		PeriodStart: time.Now().UTC(), PeriodEnd: time.Now().UTC().AddDate(0, 1, 0),
	})
	s.NoError(err)
}

func TestInvoiceStartDelay(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name      string
		periodEnd *time.Time
		want      time.Duration
	}{
		{name: "no period end waits the full hour", periodEnd: nil, want: time.Hour},
		{name: "a period that ended months ago starts at once", periodEnd: lo.ToPtr(time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC)), want: 0},
		{name: "a period that just ended waits out the rest of the hour", periodEnd: lo.ToPtr(now.Add(-20 * time.Minute)), want: 40 * time.Minute},
		{name: "a period ending later waits an hour past its end", periodEnd: lo.ToPtr(now.Add(time.Hour)), want: 2 * time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, invoiceStartDelay(tt.periodEnd, now))
		})
	}
}
