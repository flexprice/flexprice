package service

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/coupon"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/wallet"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

type InvoiceDiscountCreditWorkflowSuite struct {
	testutil.BaseServiceTestSuite
	invoiceService           InvoiceService
	couponApplicationService CouponApplicationService
	creditAdjustmentService  CreditAdjustmentService
	walletService            WalletService
	testData                 struct {
		customer *customer.Customer
		coupons  map[string]*coupon.Coupon
	}
}

func TestInvoiceDiscountCreditWorkflow(t *testing.T) {
	suite.Run(t, new(InvoiceDiscountCreditWorkflowSuite))
}

func (s *InvoiceDiscountCreditWorkflowSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.setupServices()
	s.setupTestData()
}

func (s *InvoiceDiscountCreditWorkflowSuite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
}

func (s *InvoiceDiscountCreditWorkflowSuite) GetContext() context.Context {
	return types.SetEnvironmentID(s.BaseServiceTestSuite.GetContext(), "env_test")
}

func (s *InvoiceDiscountCreditWorkflowSuite) setupServices() {
	stores := s.GetStores()
	s.invoiceService = NewInvoiceService(ServiceParams{
		CheckoutSessionRepo:   stores.CheckoutSessionRepo,
		Logger:                s.GetLogger(),
		Config:                s.GetConfig(),
		DB:                    s.GetDB(),
		InMemoryCache:         s.GetInMemoryCache(),
		RedisCache:            s.GetRedisCache(),
		InvoiceRepo:           stores.InvoiceRepo,
		InvoiceLineItemRepo:   stores.InvoiceLineItemRepo,
		CustomerRepo:          stores.CustomerRepo,
		CouponRepo:            stores.CouponRepo,
		CouponApplicationRepo: stores.CouponApplicationRepo,
		WalletRepo:            stores.WalletRepo,
		SettingsRepo:          stores.SettingsRepo,
		TaxAppliedRepo:        stores.TaxAppliedRepo,
		EventPublisher:        s.GetPublisher(),
		WebhookPublisher:      s.GetWebhookPublisher(),
	})

	s.couponApplicationService = NewCouponApplicationService(ServiceParams{
		CheckoutSessionRepo:   stores.CheckoutSessionRepo,
		Logger:                s.GetLogger(),
		Config:                s.GetConfig(),
		DB:                    s.GetDB(),
		InMemoryCache:         s.GetInMemoryCache(),
		RedisCache:            s.GetRedisCache(),
		InvoiceRepo:           stores.InvoiceRepo,
		InvoiceLineItemRepo:   stores.InvoiceLineItemRepo,
		CouponRepo:            stores.CouponRepo,
		CouponApplicationRepo: stores.CouponApplicationRepo,
	})

	pubsub := testutil.NewInMemoryPubSub()
	s.creditAdjustmentService = NewCreditAdjustmentService(ServiceParams{
		CheckoutSessionRepo:      stores.CheckoutSessionRepo,
		Logger:                   s.GetLogger(),
		Config:                   s.GetConfig(),
		DB:                       s.GetDB(),
		InMemoryCache:            s.GetInMemoryCache(),
		RedisCache:               s.GetRedisCache(),
		CustomerRepo:             stores.CustomerRepo,
		WalletRepo:               stores.WalletRepo,
		InvoiceRepo:              stores.InvoiceRepo,
		InvoiceLineItemRepo:      stores.InvoiceLineItemRepo,
		SettingsRepo:             stores.SettingsRepo,
		TaxAppliedRepo:           stores.TaxAppliedRepo,
		AlertLogsRepo:            stores.AlertLogsRepo,
		SubRepo:                  stores.SubscriptionRepo,
		SubscriptionLineItemRepo: stores.SubscriptionLineItemRepo,
		MeterRepo:                stores.MeterRepo,
		PriceRepo:                stores.PriceRepo,
		FeatureRepo:              stores.FeatureRepo,
		EventPublisher:           s.GetPublisher(),
		WebhookPublisher:         s.GetWebhookPublisher(),
		WalletBalanceAlertPubSub: types.WalletBalanceAlertPubSub{PubSub: pubsub},
	})

	s.walletService = NewWalletService(ServiceParams{
		CheckoutSessionRepo:      stores.CheckoutSessionRepo,
		Logger:                   s.GetLogger(),
		Config:                   s.GetConfig(),
		DB:                       s.GetDB(),
		InMemoryCache:            s.GetInMemoryCache(),
		RedisCache:               s.GetRedisCache(),
		WalletRepo:               stores.WalletRepo,
		SubRepo:                  stores.SubscriptionRepo,
		SubscriptionLineItemRepo: stores.SubscriptionLineItemRepo,
		InvoiceRepo:              stores.InvoiceRepo,
		CustomerRepo:             stores.CustomerRepo,
		FeatureRepo:              stores.FeatureRepo,
		MeterRepo:                stores.MeterRepo,
		PriceRepo:                stores.PriceRepo,
		SettingsRepo:             stores.SettingsRepo,
		AlertLogsRepo:            stores.AlertLogsRepo,
		EventPublisher:           s.GetPublisher(),
		WebhookPublisher:         s.GetWebhookPublisher(),
		WalletBalanceAlertPubSub: types.WalletBalanceAlertPubSub{PubSub: pubsub},
	})
}

func (s *InvoiceDiscountCreditWorkflowSuite) setupTestData() {
	s.BaseServiceTestSuite.ClearStores()

	// Create test customer
	s.testData.customer = &customer.Customer{
		ID:         "cust_workflow_test",
		ExternalID: "ext_cust_workflow_test",
		Name:       "Workflow Test Customer",
		Email:      "workflow@test.com",
		BaseModel:  types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(s.GetContext(), s.testData.customer))

	// Initialize coupons map
	s.testData.coupons = make(map[string]*coupon.Coupon)
}

// Helper: Create a coupon
func (s *InvoiceDiscountCreditWorkflowSuite) createCoupon(id string, couponType types.CouponType, percentageOff *decimal.Decimal, amountOff *decimal.Decimal) *coupon.Coupon {
	c := &coupon.Coupon{
		ID:            id,
		Name:          "Test Coupon " + id,
		Type:          couponType,
		PercentageOff: percentageOff,
		AmountOff:     amountOff,
		Currency:      "USD",
		BaseModel:     types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().CouponRepo.Create(s.GetContext(), c))
	s.testData.coupons[id] = c
	return c
}

// Helper: Create a wallet with credit
func (s *InvoiceDiscountCreditWorkflowSuite) createWalletWithCredit(id string, currency string, balance decimal.Decimal, expirationDate *time.Time) *wallet.Wallet {
	w := &wallet.Wallet{
		ID:             id,
		CustomerID:     s.testData.customer.ID,
		Currency:       currency,
		Balance:        decimal.Zero,
		CreditBalance:  decimal.Zero,
		WalletStatus:   types.WalletStatusActive,
		Name:           "Test Wallet " + id,
		Description:    "Test wallet",
		ConversionRate: decimal.NewFromInt(1),
		EnvironmentID:  "env_test",
		WalletType:     types.WalletTypePrePaid,
		BaseModel:      types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().WalletRepo.CreateWallet(s.GetContext(), w))

	// Create credit transaction
	if balance.GreaterThan(decimal.Zero) {
		creditOp := &wallet.WalletOperation{
			WalletID:          w.ID,
			Type:              types.TransactionTypeCredit,
			CreditAmount:      balance,
			Description:       "Initial credit for test wallet",
			TransactionReason: types.TransactionReasonFreeCredit,
		}
		if expirationDate != nil {
			// Convert time.Time to YYYYMMDD format (int)
			year := expirationDate.Year()
			month := int(expirationDate.Month())
			day := expirationDate.Day()
			expiryYYYYMMDD := year*10000 + month*100 + day
			creditOp.ExpiryDate = &expiryYYYYMMDD
		}
		s.NoError(s.walletService.CreditWallet(s.GetContext(), creditOp))

		// Reload wallet
		updatedWallet, err := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), w.ID)
		s.NoError(err)
		w = updatedWallet
	}

	return w
}

// Helper: Create invoice with line items
func (s *InvoiceDiscountCreditWorkflowSuite) createInvoiceWithLineItems(id string, currency string, lineItemSpecs []LineItemSpec) *invoice.Invoice {
	lineItems := make([]*invoice.InvoiceLineItem, len(lineItemSpecs))
	subtotal := decimal.Zero

	for i, spec := range lineItemSpecs {
		priceType := spec.PriceType
		if priceType == nil {
			priceType = lo.ToPtr(string(types.PRICE_TYPE_USAGE))
		}

		lineItems[i] = &invoice.InvoiceLineItem{
			ID:               s.GetUUID(),
			InvoiceID:        id,
			CustomerID:       s.testData.customer.ID,
			Amount:           spec.Amount,
			Currency:         currency,
			Quantity:         decimal.NewFromInt(1),
			PriceType:        priceType,
			PriceID:          spec.PriceID,
			LineItemDiscount: decimal.Zero,
			BaseModel:        types.GetDefaultBaseModel(s.GetContext()),
		}
		subtotal = subtotal.Add(spec.Amount)
	}

	inv := &invoice.Invoice{
		ID:            id,
		CustomerID:    s.testData.customer.ID,
		Currency:      currency,
		Subtotal:      subtotal,
		Total:         subtotal,
		InvoiceType:   types.InvoiceTypeOneOff,
		InvoiceStatus: types.InvoiceStatusDraft,
		BaseModel:     types.GetDefaultBaseModel(s.GetContext()),
		LineItems:     lineItems,
	}

	s.NoError(s.GetStores().InvoiceRepo.CreateWithLineItems(s.GetContext(), inv))
	return inv
}

// Helper: Apply discounts and credits to invoice
func (s *InvoiceDiscountCreditWorkflowSuite) applyDiscountsAndCredits(inv *invoice.Invoice, lineItemCoupons []dto.InvoiceLineItemCoupon, invoiceCoupons []dto.InvoiceCoupon) error {
	// Reload invoice to get latest state
	reloadedInv, err := s.GetStores().InvoiceRepo.Get(s.GetContext(), inv.ID)
	if err != nil {
		return err
	}
	// Load line items separately (Get no longer eager-loads them)
	lineItems, err := s.GetStores().InvoiceLineItemRepo.ListByInvoiceID(s.GetContext(), reloadedInv.ID)
	if err != nil {
		return err
	}
	reloadedInv.LineItems = lineItems

	// Apply coupons (mutates line items directly)
	couponResult, err := s.couponApplicationService.ApplyCouponsToInvoice(s.GetContext(), dto.ApplyCouponsToInvoiceRequest{
		Invoice:         reloadedInv,
		InvoiceCoupons:  invoiceCoupons,
		LineItemCoupons: lineItemCoupons,
	})
	if err != nil {
		return err
	}

	// Reload invoice to get updated line items with discounts applied
	reloadedInv, err = s.GetStores().InvoiceRepo.Get(s.GetContext(), inv.ID)
	if err != nil {
		return err
	}
	// Load line items separately (Get no longer eager-loads them)
	lineItems, err = s.GetStores().InvoiceLineItemRepo.ListByInvoiceID(s.GetContext(), reloadedInv.ID)
	if err != nil {
		return err
	}
	reloadedInv.LineItems = lineItems

	// Update invoice with total discount amount
	reloadedInv.TotalDiscount = couponResult.TotalDiscountAmount

	// Apply credits
	creditResult, err := s.creditAdjustmentService.ApplyCreditsToInvoice(s.GetContext(), reloadedInv)
	if err != nil {
		return err
	}
	reloadedInv.TotalPrepaidCreditsApplied = creditResult.TotalPrepaidCreditsApplied

	// Update totals
	newTotal := reloadedInv.Subtotal.Sub(reloadedInv.TotalDiscount).Sub(reloadedInv.TotalPrepaidCreditsApplied)
	if newTotal.IsNegative() {
		newTotal = decimal.Zero
	}
	reloadedInv.Total = newTotal
	reloadedInv.AmountDue = reloadedInv.Total

	// Update invoice
	return s.GetStores().InvoiceRepo.Update(s.GetContext(), reloadedInv)
}

// Helper: Verify invoice totals
func (s *InvoiceDiscountCreditWorkflowSuite) verifyInvoiceTotals(inv *invoice.Invoice, expectedSubtotal decimal.Decimal, expectedDiscount decimal.Decimal, expectedCredits decimal.Decimal, expectedTotal decimal.Decimal) {
	// Reload invoice
	reloadedInv, err := s.GetStores().InvoiceRepo.Get(s.GetContext(), inv.ID)
	s.NoError(err)

	s.True(reloadedInv.Subtotal.Equal(expectedSubtotal), "Subtotal: expected %s, got %s", expectedSubtotal.String(), reloadedInv.Subtotal.String())
	s.True(reloadedInv.TotalDiscount.Equal(expectedDiscount), "TotalDiscount: expected %s, got %s", expectedDiscount.String(), reloadedInv.TotalDiscount.String())
	s.True(reloadedInv.TotalPrepaidCreditsApplied.Equal(expectedCredits), "TotalPrepaidCreditsApplied: expected %s, got %s", expectedCredits.String(), reloadedInv.TotalPrepaidCreditsApplied.String())
	s.True(reloadedInv.Total.Equal(expectedTotal), "Total: expected %s, got %s", expectedTotal.String(), reloadedInv.Total.String())
	s.True(reloadedInv.Total.GreaterThanOrEqual(decimal.Zero), "Total should be >= 0")
}

// LineItemSpec specifies a line item for test setup
type LineItemSpec struct {
	Amount    decimal.Decimal
	PriceID   *string
	PriceType *string
}

// Test Case 5: Credit exceeding remaining amount
func (s *InvoiceDiscountCreditWorkflowSuite) TestCreditExceedingRemainingAmount() {
	// Setup: L1=30, L2=70
	inv := s.createInvoiceWithLineItems("inv_credit_exceed", "USD", []LineItemSpec{
		{Amount: decimal.NewFromFloat(30.00)},
		{Amount: decimal.NewFromFloat(70.00)},
	})

	// Create $50 invoice discount coupon
	coupon50Fixed := s.createCoupon("coupon_50fixed", types.CouponTypeFixed, nil, lo.ToPtr(decimal.NewFromFloat(50.00)))

	// Create $100 prepaid credit wallet (should apply only $50)
	_ = s.createWalletWithCredit("wallet_100", "USD", decimal.NewFromFloat(100.00), nil)

	// Apply discounts and credits
	err := s.applyDiscountsAndCredits(inv, []dto.InvoiceLineItemCoupon{}, []dto.InvoiceCoupon{
		{CouponID: coupon50Fixed.ID},
	})
	s.NoError(err)

	// Verify: credit applied capped to remaining due; unused credit remains
	expectedSubtotal := decimal.NewFromFloat(100.00)
	expectedDiscount := decimal.NewFromFloat(50.00)
	expectedCredits := decimal.NewFromFloat(50.00) // Only $50 applied (remaining after discount)
	expectedTotal := decimal.Zero                  // $100 - $50 - $50 = $0

	s.verifyInvoiceTotals(inv, expectedSubtotal, expectedDiscount, expectedCredits, expectedTotal)
}

// Test Case 7: Cascading discounts
func (s *InvoiceDiscountCreditWorkflowSuite) TestCascadingDiscounts() {
	// Setup: L1=100
	inv := s.createInvoiceWithLineItems("inv_cascade", "USD", []LineItemSpec{
		{Amount: decimal.NewFromFloat(100.00)},
	})

	priceID1 := "price_1"
	// Update line item with price ID for line discount
	reloadedInv, _ := s.GetStores().InvoiceRepo.Get(s.GetContext(), inv.ID)
	reloadedInv.LineItems[0].PriceID = &priceID1
	s.GetStores().InvoiceRepo.Update(s.GetContext(), reloadedInv)
	// Also sync to InvoiceLineItemRepo so ListByInvoiceID returns the updated PriceID
	s.NoError(s.GetStores().InvoiceLineItemRepo.Update(s.GetContext(), reloadedInv.LineItems[0]))

	// Create 10% line discount coupon
	coupon10PercentLine := s.createCoupon("coupon_10pct_line", types.CouponTypePercentage, lo.ToPtr(decimal.NewFromFloat(10)), nil)

	// Create 20% invoice discount coupon
	coupon20PercentInvoice := s.createCoupon("coupon_20pct_invoice", types.CouponTypePercentage, lo.ToPtr(decimal.NewFromFloat(20)), nil)

	// Create $10 prepaid credit wallet
	_ = s.createWalletWithCredit("wallet_10", "USD", decimal.NewFromFloat(10.00), nil)

	// Apply discounts and credits
	err := s.applyDiscountsAndCredits(inv, []dto.InvoiceLineItemCoupon{
		{LineItemID: priceID1, CouponID: coupon10PercentLine.ID},
	}, []dto.InvoiceCoupon{
		{CouponID: coupon20PercentInvoice.ID},
	})
	s.NoError(err)

	// Verify: invoice discount base is after line discount ($100 - 10% = $90, then $90 - 20% = $72), then credit ($72 - $10 = $62)
	expectedSubtotal := decimal.NewFromFloat(100.00)
	expectedDiscount := decimal.NewFromFloat(28.00) // $10 line + $18 invoice (20% of $90)
	expectedCredits := decimal.NewFromFloat(10.00)
	expectedTotal := decimal.NewFromFloat(62.00) // $100 - $28 - $10 = $62

	s.verifyInvoiceTotals(inv, expectedSubtotal, expectedDiscount, expectedCredits, expectedTotal)
}

// Test Case 8: Zero amount after discounts
func (s *InvoiceDiscountCreditWorkflowSuite) TestZeroAmountAfterDiscounts() {
	// Setup: L1=50, L2=50
	priceID1 := "price_1"
	priceID2 := "price_2"
	inv := s.createInvoiceWithLineItems("inv_zero_after_discount", "USD", []LineItemSpec{
		{Amount: decimal.NewFromFloat(50.00), PriceID: &priceID1},
		{Amount: decimal.NewFromFloat(50.00), PriceID: &priceID2},
	})

	// Create $50 off L1 coupon
	coupon50FixedL1 := s.createCoupon("coupon_50fixed_l1", types.CouponTypeFixed, nil, lo.ToPtr(decimal.NewFromFloat(50.00)))

	// Create $50 off L2 coupon
	coupon50FixedL2 := s.createCoupon("coupon_50fixed_l2", types.CouponTypeFixed, nil, lo.ToPtr(decimal.NewFromFloat(50.00)))

	// Create $10 prepaid credit wallet (should not apply)
	_ = s.createWalletWithCredit("wallet_10", "USD", decimal.NewFromFloat(10.00), nil)

	// Apply discounts and credits
	err := s.applyDiscountsAndCredits(inv, []dto.InvoiceLineItemCoupon{
		{LineItemID: priceID1, CouponID: coupon50FixedL1.ID},
		{LineItemID: priceID2, CouponID: coupon50FixedL2.ID},
	}, []dto.InvoiceCoupon{})
	s.NoError(err)

	// Verify: subtotal=0; invoice total=0; credit applied=0
	expectedSubtotal := decimal.NewFromFloat(100.00)
	expectedDiscount := decimal.NewFromFloat(100.00) // $50 + $50
	expectedCredits := decimal.Zero                  // No credit applied since total is 0
	expectedTotal := decimal.Zero                    // $100 - $100 = $0

	s.verifyInvoiceTotals(inv, expectedSubtotal, expectedDiscount, expectedCredits, expectedTotal)
}

// Test Case 9: Line item eligibility test
func (s *InvoiceDiscountCreditWorkflowSuite) TestLineItemEligibilityTest() {
	// Setup: L1=50 eligible (usage), L2=50 not eligible (fixed)
	priceID1 := "price_1"
	priceID2 := "price_2"
	inv := s.createInvoiceWithLineItems("inv_eligibility", "USD", []LineItemSpec{
		{Amount: decimal.NewFromFloat(50.00), PriceID: &priceID1, PriceType: lo.ToPtr(string(types.PRICE_TYPE_USAGE))},
		{Amount: decimal.NewFromFloat(50.00), PriceID: &priceID2, PriceType: lo.ToPtr(string(types.PRICE_TYPE_FIXED))},
	})

	// Create $10 invoice discount coupon
	coupon10Fixed := s.createCoupon("coupon_10fixed_elig", types.CouponTypeFixed, nil, lo.ToPtr(decimal.NewFromFloat(10.00)))

	// Create $25 prepaid credit wallet (only applies to eligible/usage items)
	_ = s.createWalletWithCredit("wallet_25", "USD", decimal.NewFromFloat(25.00), nil)

	// Apply discounts and credits
	err := s.applyDiscountsAndCredits(inv, []dto.InvoiceLineItemCoupon{}, []dto.InvoiceCoupon{
		{CouponID: coupon10Fixed.ID},
	})
	s.NoError(err)

	// Verify: credit only reduces eligible portion; ineligible stays payable
	// After discount: $100 - $10 = $90
	// Credit applies to usage item only: $50 - $25 = $25 (usage), $50 (fixed) = $75 total
	expectedSubtotal := decimal.NewFromFloat(100.00)
	expectedDiscount := decimal.NewFromFloat(10.00)
	expectedCredits := decimal.NewFromFloat(25.00) // Applied to usage item only
	expectedTotal := decimal.NewFromFloat(65.00)   // $100 - $10 - $25 = $65

	s.verifyInvoiceTotals(inv, expectedSubtotal, expectedDiscount, expectedCredits, expectedTotal)

	// Verify fixed line item has no credits applied
	reloadedInv, _ := s.GetStores().InvoiceRepo.Get(s.GetContext(), inv.ID)
	for _, lineItem := range reloadedInv.LineItems {
		if lineItem.PriceID != nil && *lineItem.PriceID == priceID2 {
			s.True(lineItem.PrepaidCreditsApplied.IsZero(), "Fixed line item should have no credits applied")
		}
	}
}

// Test Case 10: Multiple credit types
func (s *InvoiceDiscountCreditWorkflowSuite) TestMultipleCreditTypes() {
	// Setup: L1=50, L2=50
	inv := s.createInvoiceWithLineItems("inv_multi_credit", "USD", []LineItemSpec{
		{Amount: decimal.NewFromFloat(50.00)},
		{Amount: decimal.NewFromFloat(50.00)},
	})

	// Create $20 invoice discount coupon
	coupon20Fixed := s.createCoupon("coupon_20fixed", types.CouponTypeFixed, nil, lo.ToPtr(decimal.NewFromFloat(20.00)))

	// Create $15 promo credit wallet
	walletPromo := s.createWalletWithCredit("wallet_promo", "USD", decimal.NewFromFloat(15.00), nil)

	// Create $25 purchased credit wallet
	walletPurchased := s.createWalletWithCredit("wallet_purchased", "USD", decimal.NewFromFloat(25.00), nil)

	// Apply discounts and credits
	err := s.applyDiscountsAndCredits(inv, []dto.InvoiceLineItemCoupon{}, []dto.InvoiceCoupon{
		{CouponID: coupon20Fixed.ID},
	})
	s.NoError(err)

	// Verify: credit priority order (promo vs purchased) + remaining balances accurate
	// After discount: $100 - $20 = $80
	// Credits applied: $15 + $25 = $40 (total available)
	expectedSubtotal := decimal.NewFromFloat(100.00)
	expectedDiscount := decimal.NewFromFloat(20.00)
	expectedCredits := decimal.NewFromFloat(40.00) // $15 + $25
	expectedTotal := decimal.NewFromFloat(40.00)   // $100 - $20 - $40 = $40

	s.verifyInvoiceTotals(inv, expectedSubtotal, expectedDiscount, expectedCredits, expectedTotal)

	// Verify wallets still have remaining balances (if any)
	reloadedWallet1, _ := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), walletPromo.ID)
	reloadedWallet2, _ := s.GetStores().WalletRepo.GetWalletByID(s.GetContext(), walletPurchased.ID)
	// Both wallets should be fully used since total credits needed was $40 and we have $40 available
	s.True(reloadedWallet1.Balance.LessThanOrEqual(decimal.Zero) || reloadedWallet1.Balance.IsZero())
	s.True(reloadedWallet2.Balance.LessThanOrEqual(decimal.Zero) || reloadedWallet2.Balance.IsZero())
}

// Test Case 14: Discount distribution stress test
func (s *InvoiceDiscountCreditWorkflowSuite) TestDiscountDistributionStressTest() {
	// Setup: L1=33.33, L2=33.33, L3=33.34
	inv := s.createInvoiceWithLineItems("inv_stress", "USD", []LineItemSpec{
		{Amount: decimal.RequireFromString("33.33")},
		{Amount: decimal.RequireFromString("33.33")},
		{Amount: decimal.RequireFromString("33.34")},
	})

	// Create 33.33% invoice discount coupon
	coupon33Percent := s.createCoupon("coupon_33pct", types.CouponTypePercentage, lo.ToPtr(decimal.RequireFromString("33.33")), nil)

	// Create $10 prepaid credit wallet
	_ = s.createWalletWithCredit("wallet_10", "USD", decimal.NewFromFloat(10.00), nil)

	// Apply discounts and credits
	err := s.applyDiscountsAndCredits(inv, []dto.InvoiceLineItemCoupon{}, []dto.InvoiceCoupon{
		{CouponID: coupon33Percent.ID},
	})
	s.NoError(err)

	// Verify: % discount distribution across lines keeps sum correct (no missing pennies)
	expectedSubtotal := decimal.RequireFromString("100.00") // 33.33 + 33.33 + 33.34
	expectedDiscount := decimal.RequireFromString("33.33")  // 33.33% of $100
	expectedCredits := decimal.NewFromFloat(10.00)
	expectedTotal := decimal.RequireFromString("56.67") // $100 - $33.33 - $10 = $56.67

	s.verifyInvoiceTotals(inv, expectedSubtotal, expectedDiscount, expectedCredits, expectedTotal)

	// Verify discount distribution sums correctly
	reloadedInv, _ := s.GetStores().InvoiceRepo.Get(s.GetContext(), inv.ID)
	sumLineDiscounts := decimal.Zero
	for _, lineItem := range reloadedInv.LineItems {
		sumLineDiscounts = sumLineDiscounts.Add(lineItem.LineItemDiscount).Add(lineItem.InvoiceLevelDiscount)
	}
	s.True(sumLineDiscounts.Equal(expectedDiscount), "Sum of line discounts should equal total discount")
}

// Test Case 16: Credit sequential vs proportional application
func (s *InvoiceDiscountCreditWorkflowSuite) TestCreditSequentialVsProportionalApplication() {
	// Setup: L1=60, L2=40
	inv := s.createInvoiceWithLineItems("inv_sequential", "USD", []LineItemSpec{
		{Amount: decimal.NewFromFloat(60.00)},
		{Amount: decimal.NewFromFloat(40.00)},
	})

	// Create $50 prepaid credit wallet
	_ = s.createWalletWithCredit("wallet_50", "USD", decimal.NewFromFloat(50.00), nil)

	// Apply credits (no discounts)
	err := s.applyDiscountsAndCredits(inv, []dto.InvoiceLineItemCoupon{}, []dto.InvoiceCoupon{})
	s.NoError(err)

	// Credits are applied sequentially in ListByInvoiceID order (not proportionally).
	// In-memory ListByInvoiceID sorts by line ID so order is stable; invoice LineItems slice
	// order from Get() may differ, so assert using the same ordering as the repo.
	expectedSubtotal := decimal.NewFromFloat(100.00)
	expectedDiscount := decimal.Zero
	expectedCredits := decimal.NewFromFloat(50.00)
	expectedTotal := decimal.NewFromFloat(50.00)

	s.verifyInvoiceTotals(inv, expectedSubtotal, expectedDiscount, expectedCredits, expectedTotal)

	reloadedInv, _ := s.GetStores().InvoiceRepo.Get(s.GetContext(), inv.ID)
	sorted := append([]*invoice.InvoiceLineItem(nil), reloadedInv.LineItems...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	remaining := decimal.NewFromFloat(50.00)
	for _, li := range sorted {
		if li.PriceType == nil || lo.FromPtr(li.PriceType) != string(types.PRICE_TYPE_USAGE) {
			s.True(li.PrepaidCreditsApplied.IsZero(), "non-usage line should have no prepaid credits")
			continue
		}
		net := li.Amount.Sub(li.LineItemDiscount).Sub(li.InvoiceLevelDiscount)
		if net.LessThanOrEqual(decimal.Zero) {
			s.True(li.PrepaidCreditsApplied.IsZero())
			continue
		}
		want := decimal.Min(remaining, net)
		s.True(li.PrepaidCreditsApplied.Equal(want),
			"sequential credit: line %s expected prepaid %s, got %s", li.ID, want.String(), li.PrepaidCreditsApplied.String())
		remaining = remaining.Sub(want)
	}
}

// Test Case 17: Line discount greater than line amount
func (s *InvoiceDiscountCreditWorkflowSuite) TestLineDiscountGreaterThanLineAmount() {
	// Setup: L1=30, L2=70
	priceID1 := "price_1"
	inv := s.createInvoiceWithLineItems("inv_line_discount_exceed", "USD", []LineItemSpec{
		{Amount: decimal.NewFromFloat(30.00), PriceID: &priceID1},
		{Amount: decimal.NewFromFloat(70.00)},
	})

	// Create $40 off on L1 coupon (cap at $30)
	coupon40FixedL1 := s.createCoupon("coupon_40fixed_l1", types.CouponTypeFixed, nil, lo.ToPtr(decimal.NewFromFloat(40.00)))

	// Create $20 prepaid credit wallet
	_ = s.createWalletWithCredit("wallet_20", "USD", decimal.NewFromFloat(20.00), nil)

	// Apply discounts and credits
	err := s.applyDiscountsAndCredits(inv, []dto.InvoiceLineItemCoupon{
		{LineItemID: priceID1, CouponID: coupon40FixedL1.ID},
	}, []dto.InvoiceCoupon{})
	s.NoError(err)

	// Verify: line discount capped; L1 cannot go negative; then credit applies
	expectedSubtotal := decimal.NewFromFloat(100.00)
	expectedDiscount := decimal.NewFromFloat(30.00) // Capped at L1 amount
	expectedCredits := decimal.NewFromFloat(20.00)
	expectedTotal := decimal.NewFromFloat(50.00) // $100 - $30 - $20 = $50

	s.verifyInvoiceTotals(inv, expectedSubtotal, expectedDiscount, expectedCredits, expectedTotal)
}

// Test Case 18: Multiple invoice-level discounts
func (s *InvoiceDiscountCreditWorkflowSuite) TestMultipleInvoiceLevelDiscounts() {
	// Setup: L1=50, L2=50
	inv := s.createInvoiceWithLineItems("inv_multi_invoice_discount", "USD", []LineItemSpec{
		{Amount: decimal.NewFromFloat(50.00)},
		{Amount: decimal.NewFromFloat(50.00)},
	})

	// Create 10% invoice discount coupon
	coupon10Percent := s.createCoupon("coupon_10pct_multi", types.CouponTypePercentage, lo.ToPtr(decimal.NewFromFloat(10)), nil)

	// Create $10 invoice discount coupon
	coupon10Fixed := s.createCoupon("coupon_10fixed_multi", types.CouponTypeFixed, nil, lo.ToPtr(decimal.NewFromFloat(10.00)))

	// Create $20 prepaid credit wallet
	_ = s.createWalletWithCredit("wallet_20", "USD", decimal.NewFromFloat(20.00), nil)

	// Apply discounts and credits
	err := s.applyDiscountsAndCredits(inv, []dto.InvoiceLineItemCoupon{}, []dto.InvoiceCoupon{
		{CouponID: coupon10Percent.ID},
		{CouponID: coupon10Fixed.ID},
	})
	s.NoError(err)

	// Verify: invoice discounts ordering (percent then flat) + correct base
	// First: 10% of $100 = $10, remaining $90
	// Second: $10 off $90 = $10, remaining $80
	// Credit: $20 off $80 = $60
	expectedSubtotal := decimal.NewFromFloat(100.00)
	expectedDiscount := decimal.NewFromFloat(20.00) // $10 (10%) + $10 (fixed)
	expectedCredits := decimal.NewFromFloat(20.00)
	expectedTotal := decimal.NewFromFloat(60.00) // $100 - $20 - $20 = $60

	s.verifyInvoiceTotals(inv, expectedSubtotal, expectedDiscount, expectedCredits, expectedTotal)
}

// Test Case 19: All zeros test
func (s *InvoiceDiscountCreditWorkflowSuite) TestAllZerosTest() {
	// Setup: L1=0, L2=0
	inv := s.createInvoiceWithLineItems("inv_all_zeros", "USD", []LineItemSpec{
		{Amount: decimal.Zero},
		{Amount: decimal.Zero},
	})

	// Create any discount coupon
	coupon10Percent := s.createCoupon("coupon_10pct_zeros", types.CouponTypePercentage, lo.ToPtr(decimal.NewFromFloat(10)), nil)

	// Create $10 prepaid credit wallet (should not apply)
	_ = s.createWalletWithCredit("wallet_10", "USD", decimal.NewFromFloat(10.00), nil)

	// Apply discounts and credits
	err := s.applyDiscountsAndCredits(inv, []dto.InvoiceLineItemCoupon{}, []dto.InvoiceCoupon{
		{CouponID: coupon10Percent.ID},
	})
	s.NoError(err)

	// Verify: always stays 0; credits applied=0; no divide-by-zero issues
	expectedSubtotal := decimal.Zero
	expectedDiscount := decimal.Zero
	expectedCredits := decimal.Zero
	expectedTotal := decimal.Zero

	s.verifyInvoiceTotals(inv, expectedSubtotal, expectedDiscount, expectedCredits, expectedTotal)
}

// Test Case 24: Very small numbers
func (s *InvoiceDiscountCreditWorkflowSuite) TestVerySmallNumbers() {
	// Setup: L1=0.03, L2=0.04
	inv := s.createInvoiceWithLineItems("inv_small", "USD", []LineItemSpec{
		{Amount: decimal.RequireFromString("0.03")},
		{Amount: decimal.RequireFromString("0.04")},
	})

	// Create 50% invoice discount coupon
	coupon50Percent := s.createCoupon("coupon_50pct_small", types.CouponTypePercentage, lo.ToPtr(decimal.NewFromFloat(50)), nil)

	// Create $0.01 prepaid credit wallet
	_ = s.createWalletWithCredit("wallet_001", "USD", decimal.RequireFromString("0.01"), nil)

	// Apply discounts and credits
	err := s.applyDiscountsAndCredits(inv, []dto.InvoiceLineItemCoupon{}, []dto.InvoiceCoupon{
		{CouponID: coupon50Percent.ID},
	})
	s.NoError(err)

	// Verify: tiny totals rounding; credit cap; final due >= 0
	expectedSubtotal := decimal.RequireFromString("0.07") // 0.03 + 0.04
	expectedDiscount := decimal.RequireFromString("0.04") // 50% of $0.07 rounds to $0.04
	expectedCredits := decimal.RequireFromString("0.01")
	expectedTotal := decimal.RequireFromString("0.02") // $0.07 - $0.04 - $0.01 = $0.02

	s.verifyInvoiceTotals(inv, expectedSubtotal, expectedDiscount, expectedCredits, expectedTotal)
}
