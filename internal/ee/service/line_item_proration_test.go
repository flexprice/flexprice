package service

import (
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

type LineItemProrationServiceSuite struct {
	testutil.BaseServiceTestSuite
	svc    LineItemProrationService
	params ServiceParams
	td     lineItemProrationTestData
}

type lineItemProrationTestData struct {
	sub         *subscription.Subscription
	fixedPrice  *price.Price
	usagePrice  *price.Price
	lineItem    *subscription.SubscriptionLineItem
	periodStart time.Time // Apr 1 00:00:00 UTC
	periodEnd   time.Time // May 1 00:00:00 UTC (exclusive)
}

func TestLineItemProrationService(t *testing.T) {
	suite.Run(t, new(LineItemProrationServiceSuite))
}

func (s *LineItemProrationServiceSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.setupService()
	s.setupTestData()
}

func (s *LineItemProrationServiceSuite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
}

func (s *LineItemProrationServiceSuite) setupService() {
	s.params = ServiceParams{
		CheckoutSessionRepo:        s.GetStores().CheckoutSessionRepo,
		Logger:                     s.GetLogger(),
		Config:                     s.GetConfig(),
		DB:                         s.GetDB(),
		SubRepo:                    s.GetStores().SubscriptionRepo,
		SubscriptionLineItemRepo:   s.GetStores().SubscriptionLineItemRepo,
		SubscriptionPhaseRepo:      s.GetStores().SubscriptionPhaseRepo,
		SubScheduleRepo:            s.GetStores().SubscriptionScheduleRepo,
		PlanRepo:                   s.GetStores().PlanRepo,
		PriceRepo:                  s.GetStores().PriceRepo,
		PriceUnitRepo:              s.GetStores().PriceUnitRepo,
		EventRepo:                  s.GetStores().EventRepo,
		MeterRepo:                  s.GetStores().MeterRepo,
		CustomerRepo:               s.GetStores().CustomerRepo,
		InvoiceRepo:                s.GetStores().InvoiceRepo,
		HostedInvoiceTokenRepo:     s.GetStores().HostedInvoiceTokenRepo,
		InvoiceLineItemRepo:        s.GetStores().InvoiceLineItemRepo,
		EntitlementRepo:            s.GetStores().EntitlementRepo,
		EnvironmentRepo:            s.GetStores().EnvironmentRepo,
		FeatureRepo:                s.GetStores().FeatureRepo,
		TenantRepo:                 s.GetStores().TenantRepo,
		UserRepo:                   s.GetStores().UserRepo,
		AuthRepo:                   s.GetStores().AuthRepo,
		WalletRepo:                 s.GetStores().WalletRepo,
		PaymentRepo:                s.GetStores().PaymentRepo,
		CreditGrantRepo:            s.GetStores().CreditGrantRepo,
		CreditGrantApplicationRepo: s.GetStores().CreditGrantApplicationRepo,
		CouponRepo:                 s.GetStores().CouponRepo,
		CouponAssociationRepo:      s.GetStores().CouponAssociationRepo,
		CouponApplicationRepo:      s.GetStores().CouponApplicationRepo,
		AddonRepo:                  s.GetStores().AddonRepo,
		AddonAssociationRepo:       s.GetStores().AddonAssociationRepo,
		ConnectionRepo:             s.GetStores().ConnectionRepo,
		SettingsRepo:               s.GetStores().SettingsRepo,
		TaxAssociationRepo:         s.GetStores().TaxAssociationRepo,
		TaxRateRepo:                s.GetStores().TaxRateRepo,
		TaxAppliedRepo:             s.GetStores().TaxAppliedRepo,
		AlertLogsRepo:              s.GetStores().AlertLogsRepo,
		EventPublisher:             s.GetPublisher(),
		WebhookPublisher:           s.GetWebhookPublisher(),
		ProrationCalculator:        s.GetCalculator(),
		IntegrationFactory:         s.GetIntegrationFactory(),
	}
	s.svc = NewLineItemProrationService(s.params)
}

func (s *LineItemProrationServiceSuite) setupTestData() {
	ctx := s.GetContext()

	s.td.periodStart = time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	s.td.periodEnd = time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)

	s.td.fixedPrice = &price.Price{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		Amount:             decimal.NewFromInt(20),
		Currency:           "usd",
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, s.td.fixedPrice))

	s.td.usagePrice = &price.Price{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		Amount:             decimal.Zero,
		Currency:           "usd",
		Type:               types.PRICE_TYPE_USAGE,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceArrear,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, s.td.usagePrice))

	customerID := types.GenerateUUIDWithPrefix(types.UUID_PREFIX_CUSTOMER)
	cust := &customer.Customer{
		ID:        customerID,
		Name:      "Test Customer",
		Email:     "test@example.com",
		BaseModel: types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(ctx, cust))

	s.td.sub = &subscription.Subscription{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION),
		CustomerID:         customerID,
		StartDate:          s.td.periodStart,
		CurrentPeriodStart: s.td.periodStart,
		CurrentPeriodEnd:   s.td.periodEnd,
		BillingAnchor:      s.td.periodStart,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		SubscriptionStatus: types.SubscriptionStatusActive,
		Timezone:           "UTC",
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionRepo.Create(ctx, s.td.sub))

	s.td.lineItem = &subscription.SubscriptionLineItem{
		ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
		SubscriptionID: s.td.sub.ID,
		CustomerID:     s.td.sub.CustomerID,
		PriceID:        s.td.fixedPrice.ID,
		PriceType:      types.PRICE_TYPE_FIXED,
		Quantity:       decimal.NewFromInt(1),
		Currency:       "usd",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceAdvance,
		StartDate:      s.td.periodStart,
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, s.td.lineItem))
}

func (s *LineItemProrationServiceSuite) subCopyWithPeriod(start, end time.Time) *subscription.Subscription {
	cp := *s.td.sub
	cp.CurrentPeriodStart = start
	cp.CurrentPeriodEnd = end
	return &cp
}

func (s *LineItemProrationServiceSuite) recordBilled(lineItemID string, amount decimal.Decimal) {
	ctx := s.GetContext()
	periodStart := s.td.periodStart
	periodEnd := s.td.periodEnd

	s.NoError(s.GetStores().InvoiceLineItemRepo.Create(ctx, &invoice.InvoiceLineItem{
		ID:                     types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE_LINE_ITEM),
		InvoiceID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE),
		CustomerID:             s.td.sub.CustomerID,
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

func (s *LineItemProrationServiceSuite) TestCompute_AddItem_FullPeriod() {
	ctx := s.GetContext()
	effectiveDate := s.td.periodStart // Apr 1 – entire period remaining

	req := LineItemProrationRequest{
		Subscription:   s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd),
		EffectiveDate:  effectiveDate,
		Behavior:       types.ProrationBehaviorCreateProrations,
		IdempotencyKey: "test_add_full",
		Entries: []LineItemProrationEntry{{
			LineItem:    s.td.lineItem,
			NewPrice:    s.td.fixedPrice,
			Action:      types.ProrationActionAddItem,
			NewQuantity: s.td.lineItem.Quantity,
		}},
	}

	summary, err := s.svc.Compute(ctx, req)
	s.NoError(err)
	s.NotNil(summary)

	// Coefficient = [Apr1, May1) / [Apr1, May1) = 1.0 → $20.00
	s.True(summary.TotalChargeAmount.Equal(decimal.NewFromInt(20)),
		"full-period add should charge the full price; got %s", summary.TotalChargeAmount)
	s.True(summary.TotalCreditAmount.IsZero(), "no credit expected for AddItem")
	s.Len(summary.ChargeLineItems, 1)
	s.False(summary.IsPreview)
}

// A volume-tiered price is prorated on what it bills (12 × $8 = $96), not on Amount × quantity.
func (s *LineItemProrationServiceSuite) TestCompute_TieredPrice_ProratesCalculatedCost() {
	ctx := s.GetContext()
	tiered := &price.Price{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		Currency:           "usd",
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_TIERED,
		TierMode:           types.BILLING_TIER_VOLUME,
		Tiers: []price.PriceTier{
			{UpTo: lo.ToPtr(uint64(10)), UnitAmount: decimal.NewFromInt(10)},
			{UnitAmount: decimal.NewFromInt(8)},
		},
		InvoiceCadence: types.InvoiceCadenceAdvance,
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, tiered))
	item := *s.td.lineItem
	item.PriceID = tiered.ID
	item.Quantity = decimal.NewFromInt(12)
	sub := s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd)
	effectiveDate := time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC) // 20 of 30 days left

	added, err := s.svc.Compute(ctx, LineItemProrationRequest{
		Subscription:  sub,
		EffectiveDate: effectiveDate,
		Behavior:      types.ProrationBehaviorCreateProrations,
		Entries: []LineItemProrationEntry{{
			LineItem: &item, NewPrice: tiered, NewQuantity: item.Quantity, Action: types.ProrationActionAddItem,
		}},
	})
	s.NoError(err)
	s.True(added.TotalChargeAmount.Equal(decimal.NewFromInt(64)), "attach: got %s", added.TotalChargeAmount)

	removed, err := s.svc.Compute(ctx, LineItemProrationRequest{
		Subscription:  sub,
		EffectiveDate: effectiveDate,
		Behavior:      types.ProrationBehaviorCreateProrations,
		Entries: []LineItemProrationEntry{{
			LineItem: &item, CurrentPrice: tiered, CurrentQuantity: item.Quantity, Action: types.ProrationActionRemoveItem,
		}},
	})
	s.NoError(err)
	s.True(removed.TotalCreditAmount.Equal(decimal.NewFromInt(64)), "remove: got %s", removed.TotalCreditAmount)
}

func (s *LineItemProrationServiceSuite) TestCompute_AddItem_MidPeriod() {
	ctx := s.GetContext()
	effectiveDate := time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC) // Apr 11

	req := LineItemProrationRequest{
		Subscription:   s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd),
		EffectiveDate:  effectiveDate,
		Behavior:       types.ProrationBehaviorCreateProrations,
		IdempotencyKey: "test_add_mid",
		Entries: []LineItemProrationEntry{{
			LineItem:    s.td.lineItem,
			NewPrice:    s.td.fixedPrice,
			Action:      types.ProrationActionAddItem,
			NewQuantity: s.td.lineItem.Quantity,
		}},
	}

	summary, err := s.svc.Compute(ctx, req)
	s.NoError(err)
	s.NotNil(summary)

	// Expected: $20 × (1,727,999 / 2,591,999) = $13.33
	expected, _ := decimal.NewFromString("13.33")
	s.True(summary.TotalChargeAmount.Equal(expected),
		"mid-period add charge mismatch: want %s, got %s", expected, summary.TotalChargeAmount)
	s.True(summary.TotalCreditAmount.IsZero())
	s.Len(summary.ChargeLineItems, 1)
}

func (s *LineItemProrationServiceSuite) TestCompute_AddItem_LastSecond() {
	ctx := s.GetContext()
	effectiveDate := s.td.periodEnd.Add(-time.Second)

	req := LineItemProrationRequest{
		Subscription:   s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd),
		EffectiveDate:  effectiveDate,
		Behavior:       types.ProrationBehaviorCreateProrations,
		IdempotencyKey: "test_add_last",
		Entries: []LineItemProrationEntry{{
			LineItem:    s.td.lineItem,
			NewPrice:    s.td.fixedPrice,
			Action:      types.ProrationActionAddItem,
			NewQuantity: s.td.lineItem.Quantity,
		}},
	}

	summary, err := s.svc.Compute(ctx, req)
	s.NoError(err)
	s.NotNil(summary)
	// 1 second remaining out of 2,591,999 → $0.00 after rounding
	s.True(summary.TotalChargeAmount.IsZero(),
		"last-second add should round to $0, got %s", summary.TotalChargeAmount)
}

func (s *LineItemProrationServiceSuite) TestCompute_RemoveItem_MidPeriod() {
	ctx := s.GetContext()
	effectiveDate := time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC)

	s.recordBilled(s.td.lineItem.ID, decimal.NewFromInt(20))

	req := LineItemProrationRequest{
		Subscription:   s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd),
		EffectiveDate:  effectiveDate,
		Behavior:       types.ProrationBehaviorCreateProrations,
		IdempotencyKey: "test_rem_mid",
		Entries: []LineItemProrationEntry{{
			LineItem:     s.td.lineItem,
			CurrentPrice: s.td.fixedPrice, CurrentQuantity: s.td.lineItem.Quantity,
			Action: types.ProrationActionRemoveItem,
		}},
	}

	summary, err := s.svc.Compute(ctx, req)
	s.NoError(err)
	s.NotNil(summary)

	expected, _ := decimal.NewFromString("13.33")
	s.True(summary.TotalCreditAmount.Equal(expected),
		"mid-period remove credit mismatch: want %s, got %s", expected, summary.TotalCreditAmount)
	s.True(summary.TotalChargeAmount.IsZero())
}

func (s *LineItemProrationServiceSuite) TestCompute_RemoveItem_CreditCappedAtBilledAmount() {
	ctx := s.GetContext()
	effectiveDate := time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC)

	s.recordBilled(s.td.lineItem.ID, decimal.NewFromInt(5))

	req := LineItemProrationRequest{
		Subscription:   s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd),
		EffectiveDate:  effectiveDate,
		Behavior:       types.ProrationBehaviorCreateProrations,
		IdempotencyKey: "test_rem_capped",
		Entries: []LineItemProrationEntry{{
			LineItem:     s.td.lineItem,
			CurrentPrice: s.td.fixedPrice, CurrentQuantity: s.td.lineItem.Quantity,
			Action: types.ProrationActionRemoveItem,
		}},
	}

	summary, err := s.svc.Compute(ctx, req)
	s.NoError(err)
	s.Require().NotNil(summary)

	s.True(summary.TotalCreditAmount.Equal(decimal.NewFromInt(5)),
		"credit must be capped at the $5 actually billed, not the $13.33 of unused list price; got %s",
		summary.TotalCreditAmount)
}

func (s *LineItemProrationServiceSuite) TestCompute_RemoveItem_CreditNetsPreviousCredits() {
	ctx := s.GetContext()
	effectiveDate := time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC)

	s.recordBilled(s.td.lineItem.ID, decimal.NewFromInt(20))
	s.recordBilled(s.td.lineItem.ID, decimal.NewFromInt(-8))

	req := LineItemProrationRequest{
		Subscription:   s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd),
		EffectiveDate:  effectiveDate,
		Behavior:       types.ProrationBehaviorCreateProrations,
		IdempotencyKey: "test_rem_netted",
		Entries: []LineItemProrationEntry{{
			LineItem:     s.td.lineItem,
			CurrentPrice: s.td.fixedPrice, CurrentQuantity: s.td.lineItem.Quantity,
			Action: types.ProrationActionRemoveItem,
		}},
	}

	summary, err := s.svc.Compute(ctx, req)
	s.NoError(err)
	s.Require().NotNil(summary)

	s.True(summary.TotalCreditAmount.Equal(decimal.NewFromInt(12)),
		"credit must net the $8 already returned against the $20 billed; got %s",
		summary.TotalCreditAmount)
}

// No invoice row is absence of evidence, not evidence of a zero charge: advance
// charges are stamped with the period they fund, so the charge behind a line item
// is not always findable at the proration date. The cap falls back to list price
// rather than silently withholding the credit.
func (s *LineItemProrationServiceSuite) TestCompute_RemoveItem_NoBilledRow_FallsBackToListPrice() {
	ctx := s.GetContext()
	effectiveDate := time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC)

	req := LineItemProrationRequest{
		Subscription:   s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd),
		EffectiveDate:  effectiveDate,
		Behavior:       types.ProrationBehaviorCreateProrations,
		IdempotencyKey: "test_rem_unbilled",
		Entries: []LineItemProrationEntry{{
			LineItem:     s.td.lineItem,
			CurrentPrice: s.td.fixedPrice, CurrentQuantity: s.td.lineItem.Quantity,
			Action: types.ProrationActionRemoveItem,
		}},
	}

	summary, err := s.svc.Compute(ctx, req)
	s.NoError(err)
	s.Require().NotNil(summary)

	expected, _ := decimal.NewFromString("13.33")
	s.True(summary.TotalCreditAmount.Equal(expected),
		"a line item with no billed row must credit the unused list price; got %s",
		summary.TotalCreditAmount)
}

func (s *LineItemProrationServiceSuite) TestCompute_RemoveItem_IgnoresOtherPeriodBilling() {
	ctx := s.GetContext()
	effectiveDate := time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC)

	marchStart := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	lineItemID := s.td.lineItem.ID
	s.NoError(s.GetStores().InvoiceLineItemRepo.Create(ctx, &invoice.InvoiceLineItem{
		ID:                     types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE_LINE_ITEM),
		InvoiceID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE),
		CustomerID:             s.td.sub.CustomerID,
		SubscriptionID:         &s.td.sub.ID,
		SubscriptionLineItemID: &lineItemID,
		// Deliberately tiny: if March were counted it would cap the credit at $1.
		Amount:      decimal.NewFromInt(1),
		Quantity:    decimal.NewFromInt(1),
		Currency:    "usd",
		PeriodStart: &marchStart,
		PeriodEnd:   &s.td.periodStart,
		BaseModel:   types.GetDefaultBaseModel(ctx),
	}))

	req := LineItemProrationRequest{
		Subscription:   s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd),
		EffectiveDate:  effectiveDate,
		Behavior:       types.ProrationBehaviorCreateProrations,
		IdempotencyKey: "test_rem_other_period",
		Entries: []LineItemProrationEntry{{
			LineItem:     s.td.lineItem,
			CurrentPrice: s.td.fixedPrice, CurrentQuantity: s.td.lineItem.Quantity,
			Action: types.ProrationActionRemoveItem,
		}},
	}

	summary, err := s.svc.Compute(ctx, req)
	s.NoError(err)
	s.Require().NotNil(summary)

	expected, _ := decimal.NewFromString("13.33")
	s.True(summary.TotalCreditAmount.Equal(expected),
		"a previous period's charge must not cap this period's credit; got %s",
		summary.TotalCreditAmount)
}

func (s *LineItemProrationServiceSuite) TestCompute_RemoveItem_LongerCadenceCharge() {
	ctx := s.GetContext()
	effectiveDate := time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC)

	quarterStart := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	quarterEnd := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	lineItemID := s.td.lineItem.ID
	s.NoError(s.GetStores().InvoiceLineItemRepo.Create(ctx, &invoice.InvoiceLineItem{
		ID:                     types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE_LINE_ITEM),
		InvoiceID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE),
		CustomerID:             s.td.sub.CustomerID,
		SubscriptionID:         &s.td.sub.ID,
		SubscriptionLineItemID: &lineItemID,
		Amount:                 decimal.NewFromInt(60),
		Quantity:               decimal.NewFromInt(1),
		Currency:               "usd",
		PeriodStart:            &quarterStart,
		PeriodEnd:              &quarterEnd,
		BaseModel:              types.GetDefaultBaseModel(ctx),
	}))

	req := LineItemProrationRequest{
		Subscription:   s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd),
		EffectiveDate:  effectiveDate,
		Behavior:       types.ProrationBehaviorCreateProrations,
		IdempotencyKey: "test_rem_quarterly",
		Entries: []LineItemProrationEntry{{
			LineItem:     s.td.lineItem,
			CurrentPrice: s.td.fixedPrice, CurrentQuantity: s.td.lineItem.Quantity,
			Action: types.ProrationActionRemoveItem,
		}},
	}

	summary, err := s.svc.Compute(ctx, req)
	s.NoError(err)
	s.Require().NotNil(summary)

	expected, _ := decimal.NewFromString("13.33")
	s.True(summary.TotalCreditAmount.Equal(expected),
		"a charge covering this date must fund the credit whatever its cadence; got %s",
		summary.TotalCreditAmount)
}

// A monthly item on a quarterly sub is credited on each remaining month, capped by that month's billing.
func (s *LineItemProrationServiceSuite) TestCompute_ShorterCadence_CreditsEveryWindow() {
	ctx := s.GetContext()
	sub := s.subCopyWithPeriod(s.td.periodStart, time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
	sub.BillingPeriod = types.BILLING_PERIOD_QUARTER
	effectiveDate := time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC)

	lineItemID := s.td.lineItem.ID
	for m := 4; m <= 6; m++ {
		start := time.Date(2026, time.Month(m), 1, 0, 0, 0, 0, time.UTC)
		end := start.AddDate(0, 1, 0)
		s.NoError(s.GetStores().InvoiceLineItemRepo.Create(ctx, &invoice.InvoiceLineItem{
			ID:                     types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE_LINE_ITEM),
			InvoiceID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE),
			CustomerID:             sub.CustomerID,
			SubscriptionID:         &sub.ID,
			SubscriptionLineItemID: &lineItemID,
			Amount:                 decimal.NewFromInt(20),
			Quantity:               decimal.NewFromInt(1),
			Currency:               "usd",
			PeriodStart:            &start,
			PeriodEnd:              &end,
			BaseModel:              types.GetDefaultBaseModel(ctx),
		}))
	}
	expected, _ := decimal.NewFromString("53.33")

	removed, err := s.svc.Compute(ctx, LineItemProrationRequest{
		Subscription:  sub,
		EffectiveDate: effectiveDate,
		Behavior:      types.ProrationBehaviorCreateProrations,
		Entries: []LineItemProrationEntry{{
			LineItem: s.td.lineItem, CurrentPrice: s.td.fixedPrice, CurrentQuantity: s.td.lineItem.Quantity,
			Action: types.ProrationActionRemoveItem,
		}},
	})
	s.NoError(err)
	s.True(removed.TotalCreditAmount.Equal(expected), "remove: got %s", removed.TotalCreditAmount)
	s.Len(removed.CreditLineItems, 3)

	cancelled, err := NewProrationService(s.params).CalculateSubscriptionCancellationProration(
		ctx, sub, []*subscription.SubscriptionLineItem{s.td.lineItem},
		types.CancellationTypeImmediate, effectiveDate, "test", types.ProrationBehaviorCreateProrations,
	)
	s.NoError(err)
	s.True(cancelled.TotalProrationAmount.Equal(expected.Neg()), "cancel: got %s", cancelled.TotalProrationAmount)
	s.Len(cancelled.LineItemResults[lineItemID].CreditItems, 1)
}

// A longer-cadence item is charged and credited against its own period on its own grid.
func (s *LineItemProrationServiceSuite) TestCompute_LongerCadence_ProratesOwnPeriod() {
	date := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	effectiveDate := date(2026, 4, 11)

	tests := []struct {
		name                   string
		cycle                  types.BillingCycle
		action                 types.ProrationAction
		billedThrough          time.Time // end of the billed item period; zero means nothing billed
		effective              time.Time // default Apr 11
		periodStart, periodEnd time.Time // sub period; default [Apr 1, May 1)
		want                   int64
	}{
		{name: "anniversary add", cycle: types.BillingCycleAnniversary, action: types.ProrationActionAddItem, want: 355},
		{name: "anniversary remove", cycle: types.BillingCycleAnniversary, action: types.ProrationActionRemoveItem, billedThrough: date(2027, 4, 1), want: 355},
		{name: "anniversary cancel", cycle: types.BillingCycleAnniversary, action: types.ProrationActionCancellation, billedThrough: date(2027, 4, 1), want: 355},
		{name: "calendar remove ends on Jan 1", cycle: types.BillingCycleCalendar, action: types.ProrationActionRemoveItem, billedThrough: date(2027, 1, 1), want: 265},
		// Period-end removal (no change_at) credits the item year after the sub period: [May 1, Jan 1) = 245 days.
		{name: "calendar remove at period end", cycle: types.BillingCycleCalendar, action: types.ProrationActionRemoveItem, billedThrough: date(2027, 1, 1), effective: date(2026, 5, 1), want: 245},
		{name: "anniversary remove at period end", cycle: types.BillingCycleAnniversary, action: types.ProrationActionRemoveItem, billedThrough: date(2027, 4, 1), effective: date(2026, 5, 1), want: 335},
		// The sub period ends with the item year, so nothing of the billed year is left to credit.
		{name: "calendar remove at period end on the item boundary", cycle: types.BillingCycleCalendar, action: types.ProrationActionRemoveItem,
			billedThrough: date(2027, 1, 1), periodStart: date(2026, 12, 1), periodEnd: date(2027, 1, 1), effective: date(2027, 1, 1), want: 0},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			ctx := s.GetContext()
			effectiveDate := effectiveDate
			if !tt.effective.IsZero() {
				effectiveDate = tt.effective
			}
			periodStart, periodEnd := s.td.periodStart, s.td.periodEnd
			if !tt.periodStart.IsZero() {
				periodStart, periodEnd = tt.periodStart, tt.periodEnd
			}
			annual := *s.td.fixedPrice
			annual.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE)
			annual.Amount = decimal.NewFromInt(365)
			annual.BillingPeriod = types.BILLING_PERIOD_ANNUAL
			s.NoError(s.GetStores().PriceRepo.Create(ctx, &annual))

			item := *s.td.lineItem
			item.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM)
			item.PriceID = annual.ID
			item.BillingPeriod = types.BILLING_PERIOD_ANNUAL
			if tt.action == types.ProrationActionAddItem {
				item.StartDate = effectiveDate
			}

			sub := s.subCopyWithPeriod(periodStart, periodEnd)
			sub.BillingCycle = tt.cycle

			if !tt.billedThrough.IsZero() {
				periodStart := s.td.periodStart
				s.NoError(s.GetStores().InvoiceLineItemRepo.Create(ctx, &invoice.InvoiceLineItem{
					ID:                     types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE_LINE_ITEM),
					InvoiceID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE),
					CustomerID:             sub.CustomerID,
					SubscriptionID:         &sub.ID,
					SubscriptionLineItemID: &item.ID,
					Amount:                 decimal.NewFromInt(365),
					Quantity:               decimal.NewFromInt(1),
					Currency:               "usd",
					PeriodStart:            &periodStart,
					PeriodEnd:              &tt.billedThrough,
					BaseModel:              types.GetDefaultBaseModel(ctx),
				}))
			}

			if tt.action == types.ProrationActionCancellation {
				result, err := NewProrationService(s.params).CalculateSubscriptionCancellationProration(
					ctx, sub, []*subscription.SubscriptionLineItem{&item},
					types.CancellationTypeImmediate, effectiveDate, "test", types.ProrationBehaviorCreateProrations,
				)
				s.NoError(err)
				s.True(result.TotalProrationAmount.Equal(decimal.NewFromInt(-tt.want)), "got %s", result.TotalProrationAmount)
				return
			}

			entry := LineItemProrationEntry{LineItem: &item, Action: tt.action}
			if tt.action == types.ProrationActionAddItem {
				entry.NewPrice, entry.NewQuantity = &annual, item.Quantity
			} else {
				entry.CurrentPrice, entry.CurrentQuantity = &annual, item.Quantity
			}

			summary, err := s.svc.Compute(ctx, LineItemProrationRequest{
				Subscription:  sub,
				EffectiveDate: effectiveDate,
				Behavior:      types.ProrationBehaviorCreateProrations,
				Entries:       []LineItemProrationEntry{entry},
			})
			s.NoError(err)
			s.True(summary.NetAmount().Abs().Equal(decimal.NewFromInt(tt.want)), "got %s", summary.NetAmount())
		})
	}
}

// With merged invoice lines one row spans every window, so all windows share its cap.
func (s *LineItemProrationServiceSuite) TestCompute_ShorterCadence_MergedRowCapsAllWindows() {
	ctx := s.GetContext()
	sub := s.subCopyWithPeriod(s.td.periodStart, time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
	sub.BillingPeriod = types.BILLING_PERIOD_QUARTER
	sub.LineItemGrouping = types.LineItemGroupingPerBillingPeriod

	lineItemID := s.td.lineItem.ID
	s.NoError(s.GetStores().InvoiceLineItemRepo.Create(ctx, &invoice.InvoiceLineItem{
		ID:                     types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE_LINE_ITEM),
		InvoiceID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE),
		CustomerID:             sub.CustomerID,
		SubscriptionID:         &sub.ID,
		SubscriptionLineItemID: &lineItemID,
		Amount:                 decimal.NewFromInt(30),
		Quantity:               decimal.NewFromInt(3),
		Currency:               "usd",
		PeriodStart:            &sub.CurrentPeriodStart,
		PeriodEnd:              &sub.CurrentPeriodEnd,
		BaseModel:              types.GetDefaultBaseModel(ctx),
	}))

	removed, err := s.svc.Compute(ctx, LineItemProrationRequest{
		Subscription:  sub,
		EffectiveDate: time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC),
		Behavior:      types.ProrationBehaviorCreateProrations,
		Entries: []LineItemProrationEntry{{
			LineItem: s.td.lineItem, CurrentPrice: s.td.fixedPrice, CurrentQuantity: s.td.lineItem.Quantity,
			Action: types.ProrationActionRemoveItem,
		}},
	})
	s.NoError(err)
	s.True(removed.TotalCreditAmount.Equal(decimal.NewFromInt(30)), "got %s", removed.TotalCreditAmount)
}

func (s *LineItemProrationServiceSuite) TestCompute_ProrationChargeLinksToLineItem() {
	ctx := s.GetContext()

	req := LineItemProrationRequest{
		Subscription:   s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd),
		EffectiveDate:  s.td.periodStart,
		Behavior:       types.ProrationBehaviorCreateProrations,
		IdempotencyKey: "test_add_fk",
		Entries: []LineItemProrationEntry{{
			LineItem:    s.td.lineItem,
			NewPrice:    s.td.fixedPrice,
			Action:      types.ProrationActionAddItem,
			NewQuantity: s.td.lineItem.Quantity,
		}},
	}

	summary, err := s.svc.Compute(ctx, req)
	s.NoError(err)
	s.Require().Len(summary.ChargeLineItems, 1)

	s.Require().NotNil(summary.ChargeLineItems[0].SubscriptionLineItemID)
	s.Equal(s.td.lineItem.ID, *summary.ChargeLineItems[0].SubscriptionLineItemID)
}

func (s *LineItemProrationServiceSuite) TestCompute_RemoveItem_OnetimeAddon() {
	ctx := s.GetContext()
	effectiveDate := time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC)

	onetimeItem := *s.td.lineItem
	onetimeItem.EndDate = s.td.periodEnd

	req := LineItemProrationRequest{
		Subscription:   s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd),
		EffectiveDate:  effectiveDate,
		Behavior:       types.ProrationBehaviorCreateProrations,
		IdempotencyKey: "test_rem_onetime",
		Entries: []LineItemProrationEntry{{
			LineItem:     &onetimeItem,
			CurrentPrice: s.td.fixedPrice,
			Action:       types.ProrationActionRemoveItem,
		}},
	}

	summary, err := s.svc.Compute(ctx, req)
	s.NoError(err)
	s.NotNil(summary)

	s.True(summary.TotalCreditAmount.IsZero(), "onetime addon remove must not produce a credit")
	s.True(summary.TotalChargeAmount.IsZero())
	s.Empty(summary.CreditLineItems, "no proration line expected for onetime remove")
}

func (s *LineItemProrationServiceSuite) TestCompute_SkipsUsagePrice() {
	ctx := s.GetContext()
	effectiveDate := time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC)

	usageItem := *s.td.lineItem
	usageItem.PriceType = types.PRICE_TYPE_USAGE
	usageItem.PriceID = s.td.usagePrice.ID

	req := LineItemProrationRequest{
		Subscription:  s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd),
		EffectiveDate: effectiveDate,
		Behavior:      types.ProrationBehaviorCreateProrations,
		Entries: []LineItemProrationEntry{{
			LineItem:    &usageItem,
			NewPrice:    s.td.usagePrice,
			Action:      types.ProrationActionAddItem,
			NewQuantity: decimal.NewFromInt(1),
		}},
	}

	summary, err := s.svc.Compute(ctx, req)
	s.NoError(err)
	s.NotNil(summary)
	s.True(summary.TotalChargeAmount.IsZero(), "usage price must be skipped")
	s.Empty(summary.ChargeLineItems)
}

func (s *LineItemProrationServiceSuite) TestCompute_NoneProrationBehavior() {
	ctx := s.GetContext()
	effectiveDate := time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC)

	req := LineItemProrationRequest{
		Subscription:  s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd),
		EffectiveDate: effectiveDate,
		Behavior:      types.ProrationBehaviorNone,
		Entries: []LineItemProrationEntry{{
			LineItem:    s.td.lineItem,
			NewPrice:    s.td.fixedPrice,
			Action:      types.ProrationActionAddItem,
			NewQuantity: s.td.lineItem.Quantity,
		}},
	}

	summary, err := s.svc.Compute(ctx, req)
	s.NoError(err)
	s.NotNil(summary)
	s.True(summary.IsPreview, "behavior=none should produce a preview summary")
	s.True(summary.TotalChargeAmount.IsZero())
	s.True(summary.TotalCreditAmount.IsZero())
}

func (s *LineItemProrationServiceSuite) TestCompute_MultipleEntries_AddAndRemove() {
	ctx := s.GetContext()
	effectiveDate := time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC)

	addItem := *s.td.lineItem
	addItem.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM)

	s.recordBilled(s.td.lineItem.ID, decimal.NewFromInt(20))

	req := LineItemProrationRequest{
		Subscription:  s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd),
		EffectiveDate: effectiveDate,
		Behavior:      types.ProrationBehaviorCreateProrations,
		Entries: []LineItemProrationEntry{
			{
				LineItem:        s.td.lineItem,
				Action:          types.ProrationActionRemoveItem,
				CurrentPrice:    s.td.fixedPrice,
				CurrentQuantity: s.td.lineItem.Quantity,
			},
			{
				LineItem:    &addItem,
				NewPrice:    s.td.fixedPrice,
				Action:      types.ProrationActionAddItem,
				NewQuantity: addItem.Quantity,
			},
		},
	}

	summary, err := s.svc.Compute(ctx, req)
	s.NoError(err)
	s.Len(summary.ChargeLineItems, 1)
	s.Len(summary.CreditLineItems, 1)

	expected, _ := decimal.NewFromString("13.33")
	s.True(summary.TotalCreditAmount.Equal(expected), "remove credit mismatch: %s", summary.TotalCreditAmount)
	s.True(summary.TotalChargeAmount.Equal(expected), "add charge mismatch: %s", summary.TotalChargeAmount)
}

func (s *LineItemProrationServiceSuite) TestApply_AddItem_CreatesOneOffInvoice() {
	ctx := s.GetContext()
	effectiveDate := time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC)

	req := LineItemProrationRequest{
		Subscription:   s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd),
		EffectiveDate:  effectiveDate,
		Behavior:       types.ProrationBehaviorCreateProrations,
		IdempotencyKey: "test_apply_add",
		Entries: []LineItemProrationEntry{{
			LineItem:    s.td.lineItem,
			NewPrice:    s.td.fixedPrice,
			Action:      types.ProrationActionAddItem,
			NewQuantity: s.td.lineItem.Quantity,
		}},
	}

	_, err := s.applyViaSettle(req)
	s.NoError(err)

	invoices, listErr := s.GetStores().InvoiceRepo.List(ctx, &types.InvoiceFilter{
		QueryFilter: types.NewDefaultQueryFilter(),
	})
	s.NoError(listErr)
	s.Require().NotEmpty(invoices, "expected one proration invoice to be created")

	inv := invoices[0]
	s.Equal(types.InvoiceTypeOneOff, inv.InvoiceType)
	s.True(inv.AmountDue.GreaterThan(decimal.Zero),
		"invoice amount must be positive, got %s", inv.AmountDue)
}

func (s *LineItemProrationServiceSuite) TestApply_TwoChangesSameEffectiveDate_BillSeparately() {
	ctx := s.GetContext()
	effectiveDate := time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC)

	secondPrice := &price.Price{
		ID:                 types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE),
		Amount:             decimal.NewFromInt(35),
		Currency:           "usd",
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().PriceRepo.Create(ctx, secondPrice))

	secondLineItem := &subscription.SubscriptionLineItem{
		ID:             types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
		SubscriptionID: s.td.sub.ID,
		CustomerID:     s.td.sub.CustomerID,
		PriceID:        secondPrice.ID,
		PriceType:      types.PRICE_TYPE_FIXED,
		Quantity:       decimal.NewFromInt(1),
		Currency:       "usd",
		BillingPeriod:  types.BILLING_PERIOD_MONTHLY,
		InvoiceCadence: types.InvoiceCadenceAdvance,
		StartDate:      effectiveDate,
		BaseModel:      types.GetDefaultBaseModel(ctx),
	}
	s.NoError(s.GetStores().SubscriptionLineItemRepo.Create(ctx, secondLineItem))

	applyAdd := func(lineItem *subscription.SubscriptionLineItem, p *price.Price, key string) error {
		_, applyErr := s.applyViaSettle(LineItemProrationRequest{
			Subscription:   s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd),
			EffectiveDate:  effectiveDate,
			Behavior:       types.ProrationBehaviorCreateProrations,
			IdempotencyKey: key,
			Entries: []LineItemProrationEntry{{
				LineItem:    lineItem,
				NewPrice:    p,
				Action:      types.ProrationActionAddItem,
				NewQuantity: lineItem.Quantity,
			}},
		})
		return applyErr
	}

	s.NoError(applyAdd(s.td.lineItem, s.td.fixedPrice, "addon_add_assoc_one"))
	s.NoError(applyAdd(secondLineItem, secondPrice, "addon_add_assoc_two"),
		"a second change with the same effective date must still be billed")

	invoices, err := s.GetStores().InvoiceRepo.List(ctx, &types.InvoiceFilter{
		QueryFilter: types.NewDefaultQueryFilter(),
	})
	s.NoError(err)
	s.Require().Len(invoices, 2, "each change must produce its own proration invoice")

	keys := make(map[string]struct{}, len(invoices))
	total := decimal.Zero
	for _, inv := range invoices {
		s.Require().NotNil(inv.IdempotencyKey, "proration invoice must carry an idempotency key")
		keys[*inv.IdempotencyKey] = struct{}{}
		s.True(inv.AmountDue.GreaterThan(decimal.Zero))
		total = total.Add(inv.AmountDue)
	}
	s.Len(keys, 2, "proration invoices must have distinct idempotency keys")

	// $20 and $35 prorated over the same remaining window (2/3 of the period).
	expected, _ := decimal.NewFromString("36.66")
	s.True(total.Equal(expected), "expected %s billed across both invoices, got %s", expected, total)
}

func (s *LineItemProrationServiceSuite) TestApply_SameChangeTwice_IsIdempotent() {
	ctx := s.GetContext()
	effectiveDate := time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC)

	req := LineItemProrationRequest{
		Subscription:   s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd),
		EffectiveDate:  effectiveDate,
		Behavior:       types.ProrationBehaviorCreateProrations,
		IdempotencyKey: "addon_add_assoc_replayed",
		Entries: []LineItemProrationEntry{{
			LineItem:    s.td.lineItem,
			NewPrice:    s.td.fixedPrice,
			Action:      types.ProrationActionAddItem,
			NewQuantity: s.td.lineItem.Quantity,
		}},
	}

	_, applyErr := s.applyViaSettle(req)
	s.NoError(applyErr)
	_, _ = s.applyViaSettle(req)

	invoices, err := s.GetStores().InvoiceRepo.List(ctx, &types.InvoiceFilter{
		QueryFilter: types.NewDefaultQueryFilter(),
	})
	s.NoError(err)
	s.Len(invoices, 1, "replaying the same change must not double-bill")
}

func (s *LineItemProrationServiceSuite) TestApply_RemoveItem_CreatesWalletCredit() {
	ctx := s.GetContext()
	effectiveDate := time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC)

	s.recordBilled(s.td.lineItem.ID, decimal.NewFromInt(20))

	req := LineItemProrationRequest{
		Subscription:   s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd),
		EffectiveDate:  effectiveDate,
		Behavior:       types.ProrationBehaviorCreateProrations,
		IdempotencyKey: "test_apply_remove",
		Entries: []LineItemProrationEntry{{
			LineItem:     s.td.lineItem,
			CurrentPrice: s.td.fixedPrice, CurrentQuantity: s.td.lineItem.Quantity,
			Action: types.ProrationActionRemoveItem,
		}},
	}

	_, err := s.applyViaSettle(req)
	s.NoError(err)

	wallets, listErr := s.GetStores().WalletRepo.GetWalletsByFilter(ctx, &types.WalletFilter{
		QueryFilter: types.NewDefaultQueryFilter(),
	})
	s.NoError(listErr)
	s.Require().NotEmpty(wallets, "expected a wallet to be created for the proration credit")

	w := wallets[0]
	expectedCredit, _ := decimal.NewFromString("13.33")
	s.True(w.Balance.GreaterThanOrEqual(expectedCredit),
		"wallet balance %s should be >= expected credit %s", w.Balance, expectedCredit)
}

func (s *LineItemProrationServiceSuite) TestApply_NoneProrationBehavior_IsNoOp() {
	ctx := s.GetContext()
	effectiveDate := time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC)

	req := LineItemProrationRequest{
		Subscription:  s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd),
		EffectiveDate: effectiveDate,
		Behavior:      types.ProrationBehaviorNone,
		Entries: []LineItemProrationEntry{{
			LineItem:    s.td.lineItem,
			NewPrice:    s.td.fixedPrice,
			Action:      types.ProrationActionAddItem,
			NewQuantity: s.td.lineItem.Quantity,
		}},
	}

	_, err := s.applyViaSettle(req)
	s.NoError(err)

	invoices, _ := s.GetStores().InvoiceRepo.List(ctx, &types.InvoiceFilter{
		QueryFilter: types.NewDefaultQueryFilter(),
	})
	s.Empty(invoices, "no invoice expected for behavior=none")

	wallets, _ := s.GetStores().WalletRepo.GetWalletsByFilter(ctx, &types.WalletFilter{
		QueryFilter: types.NewDefaultQueryFilter(),
	})
	s.Empty(wallets, "no wallet expected for behavior=none")
}

func (s *LineItemProrationServiceSuite) TestApply_OnetimeRemove_IsNoOp() {
	ctx := s.GetContext()
	effectiveDate := time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC)

	onetimeItem := *s.td.lineItem
	onetimeItem.EndDate = s.td.periodEnd

	req := LineItemProrationRequest{
		Subscription:   s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd),
		EffectiveDate:  effectiveDate,
		Behavior:       types.ProrationBehaviorCreateProrations,
		IdempotencyKey: "test_apply_onetime",
		Entries: []LineItemProrationEntry{{
			LineItem:     &onetimeItem,
			CurrentPrice: s.td.fixedPrice,
			Action:       types.ProrationActionRemoveItem,
		}},
	}

	_, err := s.applyViaSettle(req)
	s.NoError(err)

	wallets, _ := s.GetStores().WalletRepo.GetWalletsByFilter(ctx, &types.WalletFilter{
		QueryFilter: types.NewDefaultQueryFilter(),
	})
	s.Empty(wallets, "onetime remove must not create a wallet credit")
}

func (s *LineItemProrationServiceSuite) TestApply_RemoveItem_IdempotencyKeyUsed() {
	effectiveDate := time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC)

	s.recordBilled(s.td.lineItem.ID, decimal.NewFromInt(20))

	req := LineItemProrationRequest{
		Subscription:   s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd),
		EffectiveDate:  effectiveDate,
		Behavior:       types.ProrationBehaviorCreateProrations,
		IdempotencyKey: "idempotency_test_key",
		Entries: []LineItemProrationEntry{{
			LineItem:     s.td.lineItem,
			CurrentPrice: s.td.fixedPrice, CurrentQuantity: s.td.lineItem.Quantity,
			Action: types.ProrationActionRemoveItem,
		}},
	}

	_, err := s.applyViaSettle(req)
	s.NoError(err)

	_, err = s.applyViaSettle(req)
	s.NoError(err, "duplicate Apply call with same idempotency key must not error")
}

func (s *LineItemProrationServiceSuite) TestCompute_AddItem_TableDriven() {
	ctx := s.GetContext()

	// All expected amounts are pre-calculated for Apr 1–May 1 (30-day month)
	// using SecondBased strategy: charge = $20 × (remainingSeconds / totalSeconds)
	// totalSeconds = 2,591,999  (Apr 1 00:00:00 → Apr 30 23:59:59)
	tests := []struct {
		name          string
		effectiveDate time.Time
		wantCharge    string // decimal string, rounded to 2dp
	}{
		{
			name:          "period_start_full_charge",
			effectiveDate: time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
			wantCharge:    "20.00",
		},
		{
			name: "ten_days_in",
			// Apr 11: remaining 1,727,999 / 2,591,999 → $13.33
			effectiveDate: time.Date(2026, 4, 11, 0, 0, 0, 0, time.UTC),
			wantCharge:    "13.33",
		},
		{
			name: "twenty_days_in",
			// Apr 21: remaining 863,999 / 2,591,999 → $6.67
			effectiveDate: time.Date(2026, 4, 21, 0, 0, 0, 0, time.UTC),
			wantCharge:    "6.67",
		},
		{
			name: "last_day",
			// Apr 30: remaining 86,399 / 2,591,999 → $0.67
			effectiveDate: time.Date(2026, 4, 30, 0, 0, 0, 0, time.UTC),
			wantCharge:    "0.67",
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			req := LineItemProrationRequest{
				Subscription:  s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd),
				EffectiveDate: tt.effectiveDate,
				Behavior:      types.ProrationBehaviorCreateProrations,
				Entries: []LineItemProrationEntry{{
					LineItem:    s.td.lineItem,
					NewPrice:    s.td.fixedPrice,
					Action:      types.ProrationActionAddItem,
					NewQuantity: s.td.lineItem.Quantity,
				}},
			}

			summary, err := s.svc.Compute(ctx, req)
			s.NoError(err)
			s.NotNil(summary)

			want, _ := decimal.NewFromString(tt.wantCharge)
			s.True(summary.TotalChargeAmount.Equal(want),
				"[%s] charge: want %s, got %s", tt.name, want, summary.TotalChargeAmount)
		})
	}
}

func (s *LineItemProrationServiceSuite) recordBilledPeriod(lineItemID string, amount decimal.Decimal, start, end time.Time) {
	ctx := s.GetContext()
	s.NoError(s.GetStores().InvoiceLineItemRepo.Create(ctx, &invoice.InvoiceLineItem{
		ID:                     types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE_LINE_ITEM),
		InvoiceID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_INVOICE),
		CustomerID:             s.td.sub.CustomerID,
		SubscriptionID:         &s.td.sub.ID,
		SubscriptionLineItemID: &lineItemID,
		Amount:                 amount,
		Quantity:               decimal.NewFromInt(1),
		Currency:               "usd",
		PeriodStart:            &start,
		PeriodEnd:              &end,
		BaseModel:              types.GetDefaultBaseModel(ctx),
	}))
}

// $20 monthly item on a quarterly sub [Apr 1, Jul 1): only windows ending after the change are credited.
func (s *LineItemProrationServiceSuite) TestCompute_ShorterCadence_RemovalTiming() {
	date := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, time.UTC) }

	tests := []struct {
		name      string
		action    types.ProrationAction
		effective time.Time
		grouping  types.LineItemGrouping
		want      string
		wantRows  int
	}{
		{name: "remove at period end credits nothing", action: types.ProrationActionRemoveItem, effective: date(7, 1), want: "0", wantRows: 0},
		{name: "remove on a window boundary credits May and June", action: types.ProrationActionRemoveItem, effective: date(5, 1), want: "40", wantRows: 2},
		// Windows owe 13.33 + 20 + 20, but one merged $30 row caps them all together.
		{name: "cancel with a merged row is capped by it", action: types.ProrationActionCancellation, effective: date(4, 11),
			grouping: types.LineItemGroupingPerBillingPeriod, want: "30", wantRows: 1},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			ctx := s.GetContext()
			item := *s.td.lineItem
			item.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM)
			sub := s.subCopyWithPeriod(date(4, 1), date(7, 1))
			sub.BillingPeriod = types.BILLING_PERIOD_QUARTER
			sub.LineItemGrouping = tt.grouping
			if tt.grouping == types.LineItemGroupingPerBillingPeriod {
				s.recordBilledPeriod(item.ID, decimal.NewFromInt(30), date(4, 1), date(7, 1))
			} else {
				for m := time.April; m <= time.June; m++ {
					s.recordBilledPeriod(item.ID, decimal.NewFromInt(20), date(m, 1), date(m+1, 1))
				}
			}
			want := decimal.RequireFromString(tt.want)

			if tt.action == types.ProrationActionCancellation {
				res, err := NewProrationService(s.params).CalculateSubscriptionCancellationProration(ctx, sub,
					[]*subscription.SubscriptionLineItem{&item}, types.CancellationTypeImmediate, tt.effective, "test",
					types.ProrationBehaviorCreateProrations)
				s.Require().NoError(err)
				s.True(res.TotalProrationAmount.Equal(want.Neg()), "cancel credit: got %s", res.TotalProrationAmount)
				s.Len(res.LineItemResults, tt.wantRows, "one proration row per line item")
				return
			}

			summary, err := s.svc.Compute(ctx, LineItemProrationRequest{
				Subscription:  sub,
				EffectiveDate: tt.effective,
				Behavior:      types.ProrationBehaviorCreateProrations,
				Entries: []LineItemProrationEntry{{
					LineItem: &item, CurrentPrice: s.td.fixedPrice, CurrentQuantity: item.Quantity,
					Action: tt.action,
				}},
			})
			s.Require().NoError(err)
			s.True(summary.TotalCreditAmount.Equal(want), "remove credit: got %s", summary.TotalCreditAmount)
			s.Len(summary.CreditLineItems, tt.wantRows)
		})
	}
}

// Only an immediate cancel with create_prorations credits: $20 item in a full period [Apr 1, May 1)
// cancelled Apr 21 → 10/30 x 20; scheduled and end-of-period cancels bill to their date instead.
func (s *LineItemProrationServiceSuite) TestCancel_OnlyImmediateCredits() {
	tests := []struct {
		name     string
		cancel   types.CancellationType
		behavior types.ProrationBehavior
		want     string
	}{
		{name: "immediate", cancel: types.CancellationTypeImmediate, behavior: types.ProrationBehaviorCreateProrations, want: "6.67"},
		{name: "immediate with none", cancel: types.CancellationTypeImmediate, behavior: types.ProrationBehaviorNone, want: "0"},
		{name: "end of period", cancel: types.CancellationTypeEndOfPeriod, behavior: types.ProrationBehaviorCreateProrations, want: "0"},
		{name: "scheduled date", cancel: types.CancellationTypeScheduledDate, behavior: types.ProrationBehaviorCreateProrations, want: "0"},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			item := *s.td.lineItem
			item.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM)
			s.recordBilledPeriod(item.ID, decimal.NewFromInt(20), s.td.periodStart, s.td.periodEnd)

			res, err := NewProrationService(s.params).CalculateSubscriptionCancellationProration(s.GetContext(),
				s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd), []*subscription.SubscriptionLineItem{&item},
				tt.cancel, time.Date(2026, 4, 21, 0, 0, 0, 0, time.UTC), "test", tt.behavior)
			s.Require().NoError(err)
			s.True(res.TotalProrationAmount.Equal(decimal.RequireFromString(tt.want).Neg()), "got %s", res.TotalProrationAmount)
		})
	}
}

// Cancel credits an item only for the time it would still have run. CancelSubscription passes every
// item with end_date >= current_period_start, so items already ended or scheduled to end reach it.
func (s *LineItemProrationServiceSuite) TestCancel_CreditStopsAtLineItemEndDate() {
	date := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	cancelAt := date(2026, 4, 21)

	tests := []struct {
		name          string
		annual        bool
		itemEnd       time.Time
		billedThrough time.Time
		want          string
	}{
		{name: "monthly item ending at period end is credited to it", itemEnd: date(2026, 5, 1), billedThrough: date(2026, 5, 1), want: "6.67"},
		// Removed Apr 11 with 13.33 paid to the wallet then; cancelling Apr 21 owes nothing more.
		{name: "monthly item removed earlier in the period", itemEnd: date(2026, 4, 11), billedThrough: date(2026, 5, 1), want: "0"},
		// Removed at period end: [May 1, Jan 1) was credited then, so cancel owes only [Apr 21, May 1) = 10/365.
		{name: "annual item removed at period end", annual: true, itemEnd: date(2026, 5, 1), billedThrough: date(2027, 1, 1), want: "10"},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			ctx := s.GetContext()
			item := *s.td.lineItem
			item.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM)
			item.EndDate = tt.itemEnd
			sub := s.subCopyWithPeriod(s.td.periodStart, s.td.periodEnd)
			billed := decimal.NewFromInt(20)
			if tt.annual {
				annual := *s.td.fixedPrice
				annual.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE)
				annual.Amount = decimal.NewFromInt(365)
				annual.BillingPeriod = types.BILLING_PERIOD_ANNUAL
				s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, &annual))
				billed = annual.Amount
				item.PriceID, item.BillingPeriod = annual.ID, types.BILLING_PERIOD_ANNUAL
				sub.BillingCycle = types.BillingCycleCalendar
			}
			s.recordBilledPeriod(item.ID, billed, s.td.periodStart, tt.billedThrough)

			res, err := NewProrationService(s.params).CalculateSubscriptionCancellationProration(ctx, sub,
				[]*subscription.SubscriptionLineItem{&item}, types.CancellationTypeImmediate, cancelAt, "test",
				types.ProrationBehaviorCreateProrations)
			s.Require().NoError(err)
			s.True(res.TotalProrationAmount.Equal(decimal.RequireFromString(tt.want).Neg()), "cancel credit: got %s", res.TotalProrationAmount)
		})
	}
}

func TestLineItemProrationSummary_NetAmountSubtractsDiscountBeforeCredit(t *testing.T) {
	d := decimal.NewFromInt
	cases := []struct {
		name                     string
		charge, discount, credit decimal.Decimal
		want                     decimal.Decimal
	}{
		{name: "no_discount", charge: d(100), discount: d(0), credit: d(80), want: d(20)},
		{name: "discount_flips_to_credit", charge: d(100), discount: d(50), credit: d(80), want: d(-30)},
		{name: "discount_only", charge: d(100), discount: d(50), credit: d(0), want: d(50)},
		{name: "credit_only", charge: d(0), discount: d(0), credit: d(40), want: d(-40)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			summary := &LineItemProrationSummary{
				TotalChargeAmount:   tc.charge,
				TotalDiscountAmount: tc.discount,
				TotalCreditAmount:   tc.credit,
			}
			if !summary.NetAmount().Equal(tc.want) {
				t.Fatalf("net = %s, want %s", summary.NetAmount(), tc.want)
			}
		})
	}

	var nilSummary *LineItemProrationSummary
	if !nilSummary.NetAmount().IsZero() {
		t.Fatalf("nil summary nets to zero")
	}
}

func TestLineItemProrationSummary_MergeCarriesDiscounts(t *testing.T) {
	d := decimal.NewFromInt
	a := &LineItemProrationSummary{TotalChargeAmount: d(100), TotalDiscountAmount: d(50), TotalCreditAmount: d(0),
		LineItemCoupons: []dto.InvoiceLineItemCoupon{{CouponID: "c1"}}}
	b := &LineItemProrationSummary{TotalChargeAmount: d(0), TotalDiscountAmount: d(0), TotalCreditAmount: d(80)}

	merged := a.Merge(b)
	if !merged.TotalDiscountAmount.Equal(d(50)) || len(merged.LineItemCoupons) != 1 {
		t.Fatalf("merge dropped the discount: %s, %d coupons", merged.TotalDiscountAmount, len(merged.LineItemCoupons))
	}
	if !merged.NetAmount().Equal(d(-30)) {
		t.Fatalf("merged net = %s, want -30", merged.NetAmount())
	}
}

func (s *LineItemProrationServiceSuite) TestLatestCancellationAfterPlanRateReplacement() {
	ctx := s.GetContext()
	start, end := s.td.periodStart, s.td.periodEnd
	mid := start.AddDate(0, 0, 15)
	sub := s.subCopyWithPeriod(start, end)
	sub.PricingMode = types.SubscriptionPricingLatest
	sub.PlanID = "plan_annual_fee"
	a := *s.td.fixedPrice
	a.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE)
	a.EntityType, a.EntityID = types.PRICE_ENTITY_TYPE_PLAN, sub.PlanID
	a.Amount = decimal.NewFromInt(100)
	a.EndDate = &mid
	b := a
	b.ID, b.ParentPriceID, b.StartDate, b.EndDate = types.GenerateUUIDWithPrefix("price"), a.ID, &mid, nil
	b.Amount = decimal.NewFromInt(160)
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, &a))
	s.Require().NoError(s.GetStores().PriceRepo.Create(ctx, &b))
	lines, err := sub.LineItemsFromPlanPrices([]*price.Price{&a, &b}, "Growth", nil)
	s.Require().NoError(err)
	s.Require().Len(lines, 2)
	s.recordBilledPeriod(lines[0].ID, a.Amount, start, end)
	result, err := NewProrationService(s.params).CalculateSubscriptionCancellationProration(ctx, sub, lines, types.CancellationTypeImmediate, start.AddDate(0, 0, 24), "cancel", types.ProrationBehaviorCreateProrations)
	s.Require().NoError(err)
	s.True(result.TotalProrationAmount.Equal(decimal.NewFromInt(-20)), "got %s", result.TotalProrationAmount)
}

func (s *LineItemProrationServiceSuite) TestLatestCancellationCreditsPrepaidRenewal() {
	ctx := s.GetContext()
	start, end := s.td.periodStart, s.td.periodEnd
	sub := s.subCopyWithPeriod(start, end)
	sub.PricingMode = types.SubscriptionPricingLatest
	sub.PlanID = "plan_renewal"
	sub.StartDate = start.AddDate(0, -1, 0)
	sub.BillingAnchor = sub.StartDate

	paid := s.td.fixedPrice.CopyWith(ctx, nil)
	paid.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE)
	paid.EntityType, paid.EntityID = types.PRICE_ENTITY_TYPE_PLAN, sub.PlanID
	paid.Amount = decimal.NewFromInt(100)
	paid.EndDate = &start
	next := paid.CopyWith(ctx, nil)
	next.ID = types.GenerateUUIDWithPrefix(types.UUID_PREFIX_PRICE)
	next.ParentPriceID, next.StartDate, next.EndDate = paid.ID, &start, nil
	next.Amount = decimal.NewFromInt(160)
	s.Require().NoError(s.GetStores().PriceRepo.CreateBulk(ctx, []*price.Price{paid, next}))
	lines, err := sub.LineItemsFromPlanPrices([]*price.Price{paid, next}, "Growth", nil)
	s.Require().NoError(err)
	s.Require().Len(lines, 2)
	s.recordBilledPeriod(lines[0].ID, paid.Amount, sub.StartDate, start)
	cancel := func(want int64) {
		result, err := NewProrationService(s.params).CalculateSubscriptionCancellationProration(
			ctx, sub, lines[1:], types.CancellationTypeImmediate, start.AddDate(0, 0, 24), "cancel", types.ProrationBehaviorCreateProrations)
		s.Require().NoError(err)
		s.True(result.TotalProrationAmount.Equal(decimal.NewFromInt(want)), "want %d, got %s", want, result.TotalProrationAmount)
		if want != 0 {
			s.Require().Contains(result.LineItemResults, lines[0].ID)
			s.Equal(paid.ID, result.LineItemResults[lines[0].ID].CreditItems[0].PriceID)
		}
	}
	cancel(0)
	s.recordBilledPeriod(lines[0].ID, paid.Amount, start, end)
	cancel(-20)
	s.recordBilledPeriod(lines[0].ID, decimal.NewFromInt(-80), start, end)
	s.recordBilledPeriod(lines[1].ID, decimal.NewFromInt(-10), start, end)
	cancel(-10)

	s.recordBilledPeriod(lines[1].ID, next.Amount, start, end)
	_, err = NewProrationService(s.params).CalculateSubscriptionCancellationProration(
		ctx, sub, lines[1:], types.CancellationTypeImmediate, start.AddDate(0, 0, 24), "cancel", types.ProrationBehaviorCreateProrations)
	s.True(ierr.IsValidation(err), "conflicting prepaid versions need reconciliation, got %v", err)
}
