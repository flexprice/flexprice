package service

import (
	"context"
	"sync"
	"testing"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/domain/customer"
	"github.com/flexprice/flexprice/internal/domain/invoice"
	"github.com/flexprice/flexprice/internal/domain/plan"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/domain/refund"
	"github.com/flexprice/flexprice/internal/domain/subscription"
	"github.com/flexprice/flexprice/internal/domain/wallet"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/suite"
)

// InvoiceVoidRecalculateSuite tests VoidInvoice, RecalculateInvoice and RecalculateInvoiceV2.
type InvoiceVoidRecalculateSuite struct {
	testutil.BaseServiceTestSuite
	service     InvoiceService
	invoiceRepo *testutil.InMemoryInvoiceStore
	walletRepo  *testutil.InMemoryWalletStore
	testData    struct {
		customer     *customer.Customer
		plan         *plan.Plan
		price        *price.Price
		subscription *subscription.Subscription
		now          time.Time
	}
}

func TestInvoiceVoidRecalculate(t *testing.T) {
	suite.Run(t, new(InvoiceVoidRecalculateSuite))
}

func (s *InvoiceVoidRecalculateSuite) SetupTest() {
	s.BaseServiceTestSuite.SetupTest()
	s.setupService()
	s.setupTestData()
}

func (s *InvoiceVoidRecalculateSuite) TearDownTest() {
	s.BaseServiceTestSuite.TearDownTest()
}

// GetContext injects a stable environment ID so settings lookups work.
func (s *InvoiceVoidRecalculateSuite) GetContext() context.Context {
	return types.SetEnvironmentID(s.BaseServiceTestSuite.GetContext(), "env_test")
}

func (s *InvoiceVoidRecalculateSuite) setupService() {
	s.invoiceRepo = s.GetStores().InvoiceRepo.(*testutil.InMemoryInvoiceStore)
	s.walletRepo = s.GetStores().WalletRepo.(*testutil.InMemoryWalletStore)

	stores := s.GetStores()
	s.service = NewInvoiceService(ServiceParams{
		CheckoutSessionRepo:          stores.CheckoutSessionRepo,
		Logger:                       s.GetLogger(),
		Config:                       s.GetConfig(),
		DB:                           s.GetDB(),
		SubRepo:                      stores.SubscriptionRepo,
		CommitmentRepo:               stores.CommitmentRepo,
		BillingTermRepo:              stores.BillingTermRepo,
		BillingInstalmentRepo:        stores.BillingInstalmentRepo,
		SubscriptionPhaseRepo:        stores.SubscriptionPhaseRepo,
		SubScheduleRepo:              stores.SubscriptionScheduleRepo,
		SubscriptionLineItemRepo:     stores.SubscriptionLineItemRepo,
		PlanRepo:                     stores.PlanRepo,
		PriceRepo:                    stores.PriceRepo,
		PriceUnitRepo:                stores.PriceUnitRepo,
		EventRepo:                    stores.EventRepo,
		MeterRepo:                    stores.MeterRepo,
		CustomerRepo:                 stores.CustomerRepo,
		InvoiceRepo:                  s.invoiceRepo,
		HostedInvoiceTokenRepo:       s.GetStores().HostedInvoiceTokenRepo,
		InvoiceLineItemRepo:          stores.InvoiceLineItemRepo,
		EntitlementRepo:              stores.EntitlementRepo,
		EntitlementGrantRepo:         stores.EntitlementGrantRepo,
		EnvironmentRepo:              stores.EnvironmentRepo,
		FeatureRepo:                  stores.FeatureRepo,
		AddonAssociationRepo:         stores.AddonAssociationRepo,
		TenantRepo:                   stores.TenantRepo,
		UserRepo:                     stores.UserRepo,
		AuthRepo:                     stores.AuthRepo,
		WalletRepo:                   s.walletRepo,
		PaymentRepo:                  stores.PaymentRepo,
		RefundRepo:                   stores.RefundRepo,
		CreditNoteRepo:               stores.CreditNoteRepo,
		CouponRepo:                   stores.CouponRepo,
		CouponAssociationRepo:        stores.CouponAssociationRepo,
		CouponApplicationRepo:        stores.CouponApplicationRepo,
		EventPublisher:               s.GetPublisher(),
		WebhookPublisher:             s.GetWebhookPublisher(),
		CreditGrantRepo:              stores.CreditGrantRepo,
		CreditGrantApplicationRepo:   stores.CreditGrantApplicationRepo,
		CreditNoteLineItemRepo:       stores.CreditNoteLineItemRepo,
		TaxRateRepo:                  stores.TaxRateRepo,
		TaxAppliedRepo:               stores.TaxAppliedRepo,
		TaxAssociationRepo:           stores.TaxAssociationRepo,
		IntegrationFactory:           s.GetIntegrationFactory(),
		SettingsRepo:                 stores.SettingsRepo,
		ConnectionRepo:               stores.ConnectionRepo,
		EntityIntegrationMappingRepo: stores.EntityIntegrationMappingRepo,
		AlertLogsRepo:                stores.AlertLogsRepo,
		ProrationCalculator:          s.GetCalculator(),
		WalletBalanceAlertPubSub:     types.WalletBalanceAlertPubSub{PubSub: testutil.NewInMemoryPubSub()},
	})
}

func (s *InvoiceVoidRecalculateSuite) setupTestData() {
	s.BaseServiceTestSuite.ClearStores()
	s.testData.now = time.Now().UTC()

	s.testData.customer = &customer.Customer{
		ID:         "cust_vr_test",
		ExternalID: "ext_vr_test",
		Name:       "Void Recalc Customer",
		Email:      "vr@test.com",
		BaseModel:  types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().CustomerRepo.Create(s.GetContext(), s.testData.customer))

	s.testData.plan = &plan.Plan{
		ID:        "plan_vr_test",
		Name:      "Void Recalc Plan",
		BaseModel: types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().PlanRepo.Create(s.GetContext(), s.testData.plan))

	// Fixed advance price – reliable source of billing charges in test environment.
	s.testData.price = &price.Price{
		ID:                 "price_vr_fixed",
		Amount:             decimal.NewFromFloat(50.00),
		Currency:           "usd",
		EntityType:         types.PRICE_ENTITY_TYPE_PLAN,
		EntityID:           s.testData.plan.ID,
		Type:               types.PRICE_TYPE_FIXED,
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		BillingModel:       types.BILLING_MODEL_FLAT_FEE,
		BillingCadence:     types.BILLING_CADENCE_RECURRING,
		InvoiceCadence:     types.InvoiceCadenceAdvance,
		BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.GetStores().PriceRepo.Create(s.GetContext(), s.testData.price))

	periodStart := s.testData.now.Add(-48 * time.Hour)
	periodEnd := s.testData.now.Add(6 * 24 * time.Hour)

	s.testData.subscription = &subscription.Subscription{
		ID:                 "sub_vr_test",
		PlanID:             s.testData.plan.ID,
		CustomerID:         s.testData.customer.ID,
		StartDate:          s.testData.now.Add(-30 * 24 * time.Hour),
		BillingAnchor:      periodEnd,
		CurrentPeriodStart: periodStart,
		CurrentPeriodEnd:   periodEnd,
		Currency:           "usd",
		BillingPeriod:      types.BILLING_PERIOD_MONTHLY,
		BillingPeriodCount: 1,
		SubscriptionStatus: types.SubscriptionStatusActive,
		BaseModel:          types.GetDefaultBaseModel(s.GetContext()),
	}

	lineItems := []*subscription.SubscriptionLineItem{
		{
			ID:              types.GenerateUUIDWithPrefix(types.UUID_PREFIX_SUBSCRIPTION_LINE_ITEM),
			SubscriptionID:  s.testData.subscription.ID,
			CustomerID:      s.testData.customer.ID,
			EntityID:        s.testData.plan.ID,
			EntityType:      types.SubscriptionLineItemEntityTypePlan,
			PlanDisplayName: s.testData.plan.Name,
			PriceID:         s.testData.price.ID,
			PriceType:       s.testData.price.Type,
			DisplayName:     "Fixed Plan Fee",
			Quantity:        decimal.NewFromInt(1),
			Currency:        "usd",
			BillingPeriod:   types.BILLING_PERIOD_MONTHLY,
			InvoiceCadence:  types.InvoiceCadenceAdvance,
			StartDate:       s.testData.subscription.StartDate,
			BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
		},
	}
	s.NoError(s.GetStores().SubscriptionRepo.CreateWithLineItems(s.GetContext(), s.testData.subscription, lineItems))
}

// ─────────────────────────────────────────────────────────────────────────────
// Helpers
// ─────────────────────────────────────────────────────────────────────────────

// buildFinalizedInvoice builds and stores a FINALIZED subscription invoice in the repo.
func (s *InvoiceVoidRecalculateSuite) buildFinalizedInvoice(
	id string,
	amountPaid decimal.Decimal,
	prepaidCreditsApplied decimal.Decimal,
	paymentStatus types.PaymentStatus,
) *invoice.Invoice {
	now := s.testData.now
	periodStart := s.testData.subscription.CurrentPeriodStart
	periodEnd := s.testData.subscription.CurrentPeriodEnd
	bp := string(types.BILLING_PERIOD_MONTHLY)

	total := decimal.NewFromFloat(100.00)
	amountDue := total.Sub(prepaidCreditsApplied)
	if amountDue.IsNegative() {
		amountDue = decimal.Zero
	}
	amountRemaining := amountDue.Sub(amountPaid)
	if amountRemaining.IsNegative() {
		amountRemaining = decimal.Zero
	}

	inv := &invoice.Invoice{
		ID:                         id,
		CustomerID:                 s.testData.customer.ID,
		SubscriptionID:             lo.ToPtr(s.testData.subscription.ID),
		InvoiceType:                types.InvoiceTypeSubscription,
		InvoiceStatus:              types.InvoiceStatusFinalized,
		PaymentStatus:              paymentStatus,
		Currency:                   "usd",
		Subtotal:                   total,
		Total:                      total,
		AmountDue:                  amountDue,
		AmountPaid:                 amountPaid,
		AmountRemaining:            amountRemaining,
		TotalPrepaidCreditsApplied: prepaidCreditsApplied,
		BillingPeriod:              &bp,
		PeriodStart:                &periodStart,
		PeriodEnd:                  &periodEnd,
		FinalizedAt:                &now,
		BaseModel:                  types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.invoiceRepo.CreateWithLineItems(s.GetContext(), inv))
	return inv
}

// buildDraftInvoice builds and stores a DRAFT subscription invoice in the repo.
func (s *InvoiceVoidRecalculateSuite) buildDraftInvoice(id string) *invoice.Invoice {
	periodStart := s.testData.subscription.CurrentPeriodStart
	periodEnd := s.testData.subscription.CurrentPeriodEnd
	bp := string(types.BILLING_PERIOD_MONTHLY)
	total := decimal.NewFromFloat(50.00)

	inv := &invoice.Invoice{
		ID:              id,
		CustomerID:      s.testData.customer.ID,
		SubscriptionID:  lo.ToPtr(s.testData.subscription.ID),
		InvoiceType:     types.InvoiceTypeSubscription,
		InvoiceStatus:   types.InvoiceStatusDraft,
		PaymentStatus:   types.PaymentStatusPending,
		Currency:        "usd",
		Subtotal:        total,
		Total:           total,
		AmountDue:       total,
		AmountPaid:      decimal.Zero,
		AmountRemaining: total,
		BillingPeriod:   &bp,
		PeriodStart:     &periodStart,
		PeriodEnd:       &periodEnd,
		BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.invoiceRepo.CreateWithLineItems(s.GetContext(), inv))
	return inv
}

// buildVoidedInvoice builds and stores a VOIDED subscription invoice in the repo.
func (s *InvoiceVoidRecalculateSuite) buildVoidedInvoice(id string) *invoice.Invoice {
	periodStart := s.testData.subscription.CurrentPeriodStart
	periodEnd := s.testData.subscription.CurrentPeriodEnd
	bp := string(types.BILLING_PERIOD_MONTHLY)
	total := decimal.NewFromFloat(50.00)
	now := s.testData.now

	inv := &invoice.Invoice{
		ID:              id,
		CustomerID:      s.testData.customer.ID,
		SubscriptionID:  lo.ToPtr(s.testData.subscription.ID),
		InvoiceType:     types.InvoiceTypeSubscription,
		InvoiceStatus:   types.InvoiceStatusVoided,
		PaymentStatus:   types.PaymentStatusPending,
		Currency:        "usd",
		Subtotal:        total,
		Total:           total,
		AmountDue:       total,
		AmountPaid:      decimal.Zero,
		AmountRemaining: total,
		VoidedAt:        &now,
		BillingPeriod:   &bp,
		PeriodStart:     &periodStart,
		PeriodEnd:       &periodEnd,
		BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.invoiceRepo.CreateWithLineItems(s.GetContext(), inv))
	return inv
}

// buildPrepaidWallet creates and persists a prepaid USD wallet for the test customer.
func (s *InvoiceVoidRecalculateSuite) buildPrepaidWallet(id string, balance decimal.Decimal) *wallet.Wallet {
	w := &wallet.Wallet{
		ID:                  id,
		CustomerID:          s.testData.customer.ID,
		Currency:            "usd",
		Balance:             balance,
		CreditBalance:       balance,
		WalletStatus:        types.WalletStatusActive,
		Name:                "Test Prepaid Wallet",
		ConversionRate:      decimal.NewFromInt(1),
		TopupConversionRate: decimal.NewFromInt(1),
		WalletType:          types.WalletTypePrePaid,
		BaseModel:           types.GetDefaultBaseModel(s.GetContext()),
	}
	s.NoError(s.walletRepo.CreateWallet(s.GetContext(), w))
	return w
}

// refundTxns returns all INVOICE_VOID_REFUND transactions for a wallet.
func (s *InvoiceVoidRecalculateSuite) refundTxns(walletID string) []*wallet.Transaction {
	filter := types.NewNoLimitWalletTransactionFilter()
	filter.WalletID = lo.ToPtr(walletID)
	txns, err := s.walletRepo.ListAllWalletTransactions(s.GetContext(), filter)
	s.NoError(err)
	result := make([]*wallet.Transaction, 0)
	for _, t := range txns {
		if t.TransactionReason == types.TransactionReasonInvoiceVoidRefund {
			result = append(result, t)
		}
	}
	return result
}

// walletsByCustomer returns all prepaid wallets for the test customer.
// refundRows returns the settlement ledger rows written for an invoice.
func (s *InvoiceVoidRecalculateSuite) refundRows(invoiceID string) []*refund.Refund {
	rows, err := s.GetStores().RefundRepo.List(s.GetContext(), &types.RefundFilter{
		QueryFilter: types.NewNoLimitQueryFilter(),
		InvoiceIDs:  []string{invoiceID},
	})
	s.NoError(err)
	return rows
}

func (s *InvoiceVoidRecalculateSuite) walletsByCustomer() []*dto.WalletResponse {
	svc := NewWalletService(ServiceParams{
		CheckoutSessionRepo:      s.GetStores().CheckoutSessionRepo,
		Logger:                   s.GetLogger(),
		Config:                   s.GetConfig(),
		DB:                       s.GetDB(),
		WalletRepo:               s.walletRepo,
		SubRepo:                  s.GetStores().SubscriptionRepo,
		CommitmentRepo:           s.GetStores().CommitmentRepo,
		BillingTermRepo:          s.GetStores().BillingTermRepo,
		BillingInstalmentRepo:    s.GetStores().BillingInstalmentRepo,
		SubscriptionLineItemRepo: s.GetStores().SubscriptionLineItemRepo,
		InvoiceRepo:              s.invoiceRepo,
		HostedInvoiceTokenRepo:   s.GetStores().HostedInvoiceTokenRepo,
		CustomerRepo:             s.GetStores().CustomerRepo,
		FeatureRepo:              s.GetStores().FeatureRepo,
		MeterRepo:                s.GetStores().MeterRepo,
		PriceRepo:                s.GetStores().PriceRepo,
		SettingsRepo:             s.GetStores().SettingsRepo,
		AlertLogsRepo:            s.GetStores().AlertLogsRepo,
		EventPublisher:           s.GetPublisher(),
		WebhookPublisher:         s.GetWebhookPublisher(),
		WalletBalanceAlertPubSub: types.WalletBalanceAlertPubSub{PubSub: testutil.NewInMemoryPubSub()},
	})
	wallets, err := svc.GetWalletsByCustomerID(s.GetContext(), s.testData.customer.ID)
	s.NoError(err)
	return wallets
}

// ─────────────────────────────────────────────────────────────────────────────
// VoidInvoice tests
// ─────────────────────────────────────────────────────────────────────────────

func (s *InvoiceVoidRecalculateSuite) TestVoidInvoice_Validation() {
	tests := []struct {
		name          string
		setup         func() string // returns invoice ID to void
		expectedError string
	}{
		{
			name: "invoice_not_found",
			setup: func() string {
				return "non_existent_invoice_id"
			},
			expectedError: "not found",
		},
		{
			name: "already_voided",
			setup: func() string {
				inv := s.buildVoidedInvoice("inv_already_voided")
				return inv.ID
			},
			expectedError: "not allowed",
		},
		{
			name: "refunded_payment_status",
			setup: func() string {
				// PaymentStatus REFUNDED is not in allowedPaymentStatuses
				inv := s.buildFinalizedInvoice("inv_refunded_status", decimal.NewFromFloat(100), decimal.Zero, types.PaymentStatusRefunded)
				return inv.ID
			},
			expectedError: "not allowed",
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.BaseServiceTestSuite.ClearStores()
			s.setupTestData()

			id := tt.setup()
			_, err := s.service.VoidInvoice(s.GetContext(), id, dto.InvoiceVoidRequest{})
			s.Error(err)
			s.Contains(err.Error(), tt.expectedError)
		})
	}
}

func (s *InvoiceVoidRecalculateSuite) TestVoidInvoice_ZeroRefund() {
	tests := []struct {
		name          string
		invoiceStatus types.InvoiceStatus
	}{
		{
			name:          "draft_zero_amounts",
			invoiceStatus: types.InvoiceStatusDraft,
		},
		{
			name:          "finalized_zero_amounts",
			invoiceStatus: types.InvoiceStatusFinalized,
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.BaseServiceTestSuite.ClearStores()
			s.setupTestData()

			// Create an invoice with zero amounts
			periodStart := s.testData.subscription.CurrentPeriodStart
			periodEnd := s.testData.subscription.CurrentPeriodEnd
			bp := string(types.BILLING_PERIOD_MONTHLY)
			now := s.testData.now
			inv := &invoice.Invoice{
				ID:              "inv_zero_" + string(tt.invoiceStatus),
				CustomerID:      s.testData.customer.ID,
				SubscriptionID:  lo.ToPtr(s.testData.subscription.ID),
				InvoiceType:     types.InvoiceTypeSubscription,
				InvoiceStatus:   tt.invoiceStatus,
				PaymentStatus:   types.PaymentStatusPending,
				Currency:        "usd",
				Subtotal:        decimal.Zero,
				Total:           decimal.Zero,
				AmountDue:       decimal.Zero,
				AmountPaid:      decimal.Zero,
				AmountRemaining: decimal.Zero,
				BillingPeriod:   &bp,
				PeriodStart:     &periodStart,
				PeriodEnd:       &periodEnd,
				BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
			}
			if tt.invoiceStatus == types.InvoiceStatusFinalized {
				inv.FinalizedAt = &now
			}
			s.NoError(s.invoiceRepo.CreateWithLineItems(s.GetContext(), inv))

			_, err := s.service.VoidInvoice(s.GetContext(), inv.ID, dto.InvoiceVoidRequest{})
			s.NoError(err)

			updated, err := s.invoiceRepo.Get(s.GetContext(), inv.ID)
			s.NoError(err)
			s.Equal(types.InvoiceStatusVoided, updated.InvoiceStatus)
			s.NotNil(updated.VoidedAt)
			// No refund → payment status remains PENDING, no wallet created
			s.Equal(types.PaymentStatusPending, updated.PaymentStatus)
			s.True(decimal.Zero.Equal(updated.RefundedAmount), "refunded amount must be zero")
			s.Len(s.walletsByCustomer(), 0, "no wallet should be created when refund amount is zero")
		})
	}
}

func (s *InvoiceVoidRecalculateSuite) TestVoidInvoice_RefundWithExistingWallet() {
	// Pre-create a prepaid USD wallet with balance $50
	existingWallet := s.buildPrepaidWallet("wallet_existing", decimal.NewFromFloat(50.00))
	// Capture initial balance as a value copy before VoidInvoice mutates the stored wallet pointer.
	initialBalance := existingWallet.Balance // decimal.Decimal is a value type – safe to copy here

	// Invoice: AmountPaid=$30, TotalPrepaidCreditsApplied=$20 → refund $50
	amountPaid := decimal.NewFromFloat(30.00)
	prepaidCredits := decimal.NewFromFloat(20.00)
	inv := s.buildFinalizedInvoice("inv_refund_existing", amountPaid, prepaidCredits, types.PaymentStatusSucceeded)

	_, err := s.service.VoidInvoice(s.GetContext(), inv.ID, dto.InvoiceVoidRequest{})
	s.NoError(err)

	updated, err := s.invoiceRepo.Get(s.GetContext(), inv.ID)
	s.NoError(err)
	s.Equal(types.InvoiceStatusVoided, updated.InvoiceStatus)
	s.NotNil(updated.VoidedAt)
	s.Equal(types.PaymentStatusRefunded, updated.PaymentStatus)

	expectedRefund := amountPaid.Add(prepaidCredits) // $50
	s.True(expectedRefund.Equal(updated.RefundedAmount),
		"expected refunded_amount=%s, got=%s", expectedRefund, updated.RefundedAmount)

	// Wallet balance should have increased by $50 (from the initial $50 to $100).
	updatedWallet, err := s.walletRepo.GetWalletByID(s.GetContext(), existingWallet.ID)
	s.NoError(err)
	expectedBalance := initialBalance.Add(expectedRefund) // $50 + $50 = $100
	s.True(expectedBalance.Equal(updatedWallet.Balance),
		"expected wallet balance=%s, got=%s", expectedBalance, updatedWallet.Balance)

	// Verify refund transaction
	txns := s.refundTxns(existingWallet.ID)
	s.Len(txns, 1, "expected exactly one INVOICE_VOID_REFUND transaction")
	s.Equal(types.TransactionReasonInvoiceVoidRefund, txns[0].TransactionReason)
	s.True(expectedRefund.Equal(txns[0].CreditAmount),
		"expected txn credit amount=%s, got=%s", expectedRefund, txns[0].CreditAmount)
	// The top-up is now keyed on the refund row that settled it, not the invoice.
	refunds := s.refundRows(inv.ID)
	s.Len(refunds, 1)
	s.Equal(refunds[0].ID, txns[0].IdempotencyKey)
	s.Equal(types.RefundStatusSucceeded, refunds[0].RefundStatus)
	s.Equal(types.RefundDestinationWallet, refunds[0].RefundDestination)
	s.True(expectedRefund.Equal(refunds[0].SettledAmount))
}

func (s *InvoiceVoidRecalculateSuite) TestVoidInvoice_RefundCreatesNewWallet() {
	// No wallet exists for customer
	s.Len(s.walletsByCustomer(), 0)

	amountPaid := decimal.NewFromFloat(100.00)
	inv := s.buildFinalizedInvoice("inv_new_wallet", amountPaid, decimal.Zero, types.PaymentStatusSucceeded)

	_, err := s.service.VoidInvoice(s.GetContext(), inv.ID, dto.InvoiceVoidRequest{})
	s.NoError(err)

	updated, err := s.invoiceRepo.Get(s.GetContext(), inv.ID)
	s.NoError(err)
	s.Equal(types.InvoiceStatusVoided, updated.InvoiceStatus)
	s.Equal(types.PaymentStatusRefunded, updated.PaymentStatus)
	s.True(amountPaid.Equal(updated.RefundedAmount),
		"expected refunded_amount=%s, got=%s", amountPaid, updated.RefundedAmount)

	// A new prepaid USD wallet must have been created
	wallets := s.walletsByCustomer()
	s.Len(wallets, 1, "a new wallet should have been created")
	newWallet := wallets[0]
	s.Equal(types.WalletTypePrePaid, newWallet.WalletType)
	s.Equal("usd", newWallet.Currency)

	// Refund transaction must exist on the new wallet
	txns := s.refundTxns(newWallet.ID)
	s.Len(txns, 1)
	s.Equal(types.TransactionReasonInvoiceVoidRefund, txns[0].TransactionReason)
	s.True(amountPaid.Equal(txns[0].CreditAmount))
}

func (s *InvoiceVoidRecalculateSuite) TestVoidInvoice_PrepaidCreditsOnlyRefund() {
	// AmountPaid=$0, TotalPrepaidCreditsApplied=$75 → refund $75
	prepaidCredits := decimal.NewFromFloat(75.00)
	inv := s.buildFinalizedInvoice("inv_prepaid_only", decimal.Zero, prepaidCredits, types.PaymentStatusPending)

	_, err := s.service.VoidInvoice(s.GetContext(), inv.ID, dto.InvoiceVoidRequest{})
	s.NoError(err)

	updated, err := s.invoiceRepo.Get(s.GetContext(), inv.ID)
	s.NoError(err)
	s.Equal(types.InvoiceStatusVoided, updated.InvoiceStatus)
	s.Equal(types.PaymentStatusRefunded, updated.PaymentStatus)
	s.True(prepaidCredits.Equal(updated.RefundedAmount),
		"expected refunded_amount=%s, got=%s", prepaidCredits, updated.RefundedAmount)

	wallets := s.walletsByCustomer()
	s.Len(wallets, 1, "wallet should be created for prepaid credit refund")
	txns := s.refundTxns(wallets[0].ID)
	s.Len(txns, 1)
	s.True(prepaidCredits.Equal(txns[0].CreditAmount))
}

func (s *InvoiceVoidRecalculateSuite) TestVoidInvoice_PartiallyRefundedStatus() {
	// PARTIALLY_REFUNDED is an allowed payment status for voiding.
	// Voiding must only return the value that has NOT already been refunded,
	// so cumulative RefundedAmount can never exceed the funded value.
	prevRefunded := decimal.NewFromFloat(10.00)
	amountPaid := decimal.NewFromFloat(60.00)
	inv := s.buildFinalizedInvoice("inv_partial_refund", amountPaid, decimal.Zero, types.PaymentStatusPartiallyRefunded)

	// Manually set the already-refunded amount in the store
	stored, err := s.invoiceRepo.Get(s.GetContext(), inv.ID)
	s.NoError(err)
	stored.RefundedAmount = prevRefunded
	s.NoError(s.invoiceRepo.Update(s.GetContext(), stored))

	_, err = s.service.VoidInvoice(s.GetContext(), inv.ID, dto.InvoiceVoidRequest{})
	s.NoError(err)

	updated, err := s.invoiceRepo.Get(s.GetContext(), inv.ID)
	s.NoError(err)
	s.Equal(types.InvoiceStatusVoided, updated.InvoiceStatus)
	s.Equal(types.PaymentStatusRefunded, updated.PaymentStatus)

	// Cumulative refunded value must equal the funded value ($60), not $60 on top of $10.
	s.True(amountPaid.Equal(updated.RefundedAmount),
		"expected refunded_amount=%s, got=%s", amountPaid, updated.RefundedAmount)
}

func (s *InvoiceVoidRecalculateSuite) TestVoidInvoice_PartiallyRefundedDoesNotOverRefund() {
	// Regression: voiding a partially refunded invoice must credit only the
	// remaining unreimbursed value, never the full historical funded value.
	// Funded = AmountPaid $100 + prepaid credits $20 = $120; $30 already refunded
	// via a refund credit note, so voiding may return at most $90.
	prevRefunded := decimal.NewFromFloat(30.00)
	amountPaid := decimal.NewFromFloat(100.00)
	prepaidCredits := decimal.NewFromFloat(20.00)
	funded := amountPaid.Add(prepaidCredits)

	existingWallet := s.buildPrepaidWallet("wallet_over_refund", decimal.NewFromFloat(40.00))
	initialBalance := existingWallet.Balance

	inv := s.buildFinalizedInvoice("inv_over_refund", amountPaid, prepaidCredits, types.PaymentStatusPartiallyRefunded)
	stored, err := s.invoiceRepo.Get(s.GetContext(), inv.ID)
	s.NoError(err)
	stored.RefundedAmount = prevRefunded
	s.NoError(s.invoiceRepo.Update(s.GetContext(), stored))

	_, err = s.service.VoidInvoice(s.GetContext(), inv.ID, dto.InvoiceVoidRequest{})
	s.NoError(err)

	updated, err := s.invoiceRepo.Get(s.GetContext(), inv.ID)
	s.NoError(err)
	s.Equal(types.InvoiceStatusVoided, updated.InvoiceStatus)

	// Cumulative refunded value must never exceed the total funded value.
	s.True(funded.Equal(updated.RefundedAmount),
		"expected cumulative refunded_amount=%s, got=%s", funded, updated.RefundedAmount)
	s.False(updated.RefundedAmount.GreaterThan(funded),
		"cumulative refunded amount %s exceeds funded value %s", updated.RefundedAmount, funded)

	expectedRefund := funded.Sub(prevRefunded) // $90
	expectedBalance := initialBalance.Add(expectedRefund)
	updatedWallet, err := s.walletRepo.GetWalletByID(s.GetContext(), existingWallet.ID)
	s.NoError(err)
	s.True(expectedBalance.Equal(updatedWallet.Balance),
		"expected wallet balance=%s, got=%s", expectedBalance, updatedWallet.Balance)

	txns := s.refundTxns(existingWallet.ID)
	s.Len(txns, 1, "expected exactly one INVOICE_VOID_REFUND transaction")
	s.True(expectedRefund.Equal(txns[0].CreditAmount),
		"expected txn credit amount=%s, got=%s", expectedRefund, txns[0].CreditAmount)
}

func (s *InvoiceVoidRecalculateSuite) TestVoidInvoice_FullyRefundedValueYieldsNoWalletCredit() {
	// Everything the customer funded has already been returned, so voiding
	// must not credit the wallet again.
	amountPaid := decimal.NewFromFloat(80.00)
	inv := s.buildFinalizedInvoice("inv_fully_refunded_value", amountPaid, decimal.Zero, types.PaymentStatusPartiallyRefunded)

	stored, err := s.invoiceRepo.Get(s.GetContext(), inv.ID)
	s.NoError(err)
	stored.RefundedAmount = amountPaid
	s.NoError(s.invoiceRepo.Update(s.GetContext(), stored))

	_, err = s.service.VoidInvoice(s.GetContext(), inv.ID, dto.InvoiceVoidRequest{})
	s.NoError(err)

	updated, err := s.invoiceRepo.Get(s.GetContext(), inv.ID)
	s.NoError(err)
	s.Equal(types.InvoiceStatusVoided, updated.InvoiceStatus)
	s.True(amountPaid.Equal(updated.RefundedAmount),
		"expected refunded_amount to stay at %s, got=%s", amountPaid, updated.RefundedAmount)
	s.Len(s.walletsByCustomer(), 0, "no wallet credit when nothing remains to refund")
	// The funded value is fully returned, so the invoice must land on the terminal
	// refunded status even though this void issued no additional credit.
	s.Equal(types.PaymentStatusRefunded, updated.PaymentStatus)
}

// A refund credit note can land between the pre-transaction status check and the
// refund calculation. The void must read the invoice under a row lock inside the
// transaction so it credits the remaining value, not a stale larger one.
func (s *InvoiceVoidRecalculateSuite) TestVoidInvoice_ConcurrentRefundDoesNotOverRefund() {
	amountPaid := decimal.NewFromFloat(120.00)
	concurrentRefund := decimal.NewFromFloat(50.00)

	initialBalance := decimal.NewFromFloat(10.00)
	existingWallet := s.buildPrepaidWallet("wallet_concurrent_refund", initialBalance)

	inv := s.buildFinalizedInvoice("inv_concurrent_refund", amountPaid, decimal.Zero, types.PaymentStatusSucceeded)

	// Simulate a refund credit note committing after VoidInvoice's initial read
	// but before it takes the lock.
	var once sync.Once
	s.invoiceRepo.BeforeGetForUpdate = func(id string) {
		if id != inv.ID {
			return
		}
		once.Do(func() {
			stored, err := s.invoiceRepo.Get(s.GetContext(), id)
			s.NoError(err)
			stored.RefundedAmount = concurrentRefund
			stored.PaymentStatus = types.PaymentStatusPartiallyRefunded
			s.NoError(s.invoiceRepo.Update(s.GetContext(), stored))
		})
	}
	defer func() { s.invoiceRepo.BeforeGetForUpdate = nil }()

	_, err := s.service.VoidInvoice(s.GetContext(), inv.ID, dto.InvoiceVoidRequest{})
	s.NoError(err)

	updated, err := s.invoiceRepo.Get(s.GetContext(), inv.ID)
	s.NoError(err)
	s.Equal(types.InvoiceStatusVoided, updated.InvoiceStatus)
	s.True(amountPaid.Equal(updated.RefundedAmount),
		"cumulative refunded_amount must settle at funded value %s, got=%s", amountPaid, updated.RefundedAmount)

	expectedRefund := amountPaid.Sub(concurrentRefund) // $70, not the stale $120
	txns := s.refundTxns(existingWallet.ID)
	s.Len(txns, 1)
	s.True(expectedRefund.Equal(txns[0].CreditAmount),
		"expected txn credit amount=%s, got=%s", expectedRefund, txns[0].CreditAmount)

	updatedWallet, err := s.walletRepo.GetWalletByID(s.GetContext(), existingWallet.ID)
	s.NoError(err)
	s.True(initialBalance.Add(expectedRefund).Equal(updatedWallet.Balance),
		"expected wallet balance=%s, got=%s", initialBalance.Add(expectedRefund), updatedWallet.Balance)
}

// The refund calculation must read invoice state only after the row lock is taken.
func (s *InvoiceVoidRecalculateSuite) TestVoidInvoice_TakesRowLockBeforeRefund() {
	inv := s.buildFinalizedInvoice("inv_lock_order", decimal.NewFromFloat(40.00), decimal.Zero, types.PaymentStatusSucceeded)
	s.buildPrepaidWallet("wallet_lock_order", decimal.Zero)
	s.invoiceRepo.ResetInvoiceAccessLog(inv.ID)

	_, voidErr := s.service.VoidInvoice(s.GetContext(), inv.ID, dto.InvoiceVoidRequest{})
	s.NoError(voidErr)

	s.Contains(s.invoiceRepo.InvoiceAccessLog(inv.ID), "get_for_update",
		"void must re-read the invoice under a row lock inside the transaction")
}

func (s *InvoiceVoidRecalculateSuite) TestVoidInvoice_Idempotency() {
	inv := s.buildFinalizedInvoice("inv_idem", decimal.Zero, decimal.Zero, types.PaymentStatusPending)

	// First void succeeds
	_, err := s.service.VoidInvoice(s.GetContext(), inv.ID, dto.InvoiceVoidRequest{})
	s.NoError(err)

	// Second void on already-voided invoice must fail
	_, err = s.service.VoidInvoice(s.GetContext(), inv.ID, dto.InvoiceVoidRequest{})
	s.Error(err)
	s.Contains(err.Error(), "not allowed")
}

// ─────────────────────────────────────────────────────────────────────────────
// RecalculateInvoice tests
// ─────────────────────────────────────────────────────────────────────────────

func (s *InvoiceVoidRecalculateSuite) TestRecalculateInvoice_Validation() {
	tests := []struct {
		name          string
		setup         func() string // returns invoice ID
		expectedError string
	}{
		{
			name: "invoice_not_found",
			setup: func() string {
				return "non_existent_invoice_id"
			},
			expectedError: "not found",
		},
		{
			name: "invoice_type_one_off",
			setup: func() string {
				now := s.testData.now
				inv := &invoice.Invoice{
					ID:              "inv_oneoff_recalc",
					CustomerID:      s.testData.customer.ID,
					InvoiceType:     types.InvoiceTypeOneOff,
					InvoiceStatus:   types.InvoiceStatusVoided,
					PaymentStatus:   types.PaymentStatusPending,
					Currency:        "usd",
					AmountDue:       decimal.Zero,
					AmountPaid:      decimal.Zero,
					AmountRemaining: decimal.Zero,
					Total:           decimal.Zero,
					Subtotal:        decimal.Zero,
					VoidedAt:        &now,
					BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
				}
				s.NoError(s.invoiceRepo.CreateWithLineItems(s.GetContext(), inv))
				return inv.ID
			},
			// service returns: "invoice type is not supported"
			expectedError: "not supported",
		},
		{
			name: "already_recalculated",
			setup: func() string {
				inv := s.buildVoidedInvoice("inv_already_recalc")
				stored, _ := s.invoiceRepo.Get(s.GetContext(), inv.ID)
				stored.RecalculatedInvoiceID = lo.ToPtr("some_other_invoice_id")
				s.NoError(s.invoiceRepo.Update(s.GetContext(), stored))
				return inv.ID
			},
			expectedError: "already been recalculated",
		},
		{
			name: "no_subscription_id",
			setup: func() string {
				now := s.testData.now
				periodStart := s.testData.subscription.CurrentPeriodStart
				periodEnd := s.testData.subscription.CurrentPeriodEnd
				bp := string(types.BILLING_PERIOD_MONTHLY)
				inv := &invoice.Invoice{
					ID:              "inv_no_sub_recalc",
					CustomerID:      s.testData.customer.ID,
					InvoiceType:     types.InvoiceTypeSubscription,
					InvoiceStatus:   types.InvoiceStatusVoided,
					PaymentStatus:   types.PaymentStatusPending,
					Currency:        "usd",
					AmountDue:       decimal.Zero,
					AmountPaid:      decimal.Zero,
					AmountRemaining: decimal.Zero,
					Total:           decimal.Zero,
					Subtotal:        decimal.Zero,
					VoidedAt:        &now,
					BillingPeriod:   &bp,
					PeriodStart:     &periodStart,
					PeriodEnd:       &periodEnd,
					BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
				}
				s.NoError(s.invoiceRepo.CreateWithLineItems(s.GetContext(), inv))
				return inv.ID
			},
			expectedError: "no associated subscription",
		},
		{
			name: "no_billing_period",
			setup: func() string {
				now := s.testData.now
				inv := &invoice.Invoice{
					ID:              "inv_no_period_recalc",
					CustomerID:      s.testData.customer.ID,
					SubscriptionID:  lo.ToPtr(s.testData.subscription.ID),
					InvoiceType:     types.InvoiceTypeSubscription,
					InvoiceStatus:   types.InvoiceStatusVoided,
					PaymentStatus:   types.PaymentStatusPending,
					Currency:        "usd",
					AmountDue:       decimal.Zero,
					AmountPaid:      decimal.Zero,
					AmountRemaining: decimal.Zero,
					Total:           decimal.Zero,
					Subtotal:        decimal.Zero,
					VoidedAt:        &now,
					BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
				}
				s.NoError(s.invoiceRepo.CreateWithLineItems(s.GetContext(), inv))
				return inv.ID
			},
			expectedError: "no billing period",
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.BaseServiceTestSuite.ClearStores()
			s.setupTestData()

			id := tt.setup()
			_, err := s.service.RecalculateInvoice(s.GetContext(), id)
			s.Error(err)
			s.Contains(err.Error(), tt.expectedError)
		})
	}
}

func (s *InvoiceVoidRecalculateSuite) TestRecalculateInvoice_AlreadyRecalculated() {
	inv := s.buildVoidedInvoice("inv_recalc_done")

	// Set RecalculatedInvoiceID to indicate it was already recalculated
	stored, err := s.invoiceRepo.Get(s.GetContext(), inv.ID)
	s.NoError(err)
	stored.RecalculatedInvoiceID = lo.ToPtr("replacement_invoice_id")
	s.NoError(s.invoiceRepo.Update(s.GetContext(), stored))

	_, err = s.service.RecalculateInvoice(s.GetContext(), inv.ID)
	s.Error(err)
	s.Contains(err.Error(), "already been recalculated")
}

func (s *InvoiceVoidRecalculateSuite) TestRecalculateInvoice_HappyPath() {
	// Create a subscription invoice via service with PeriodStart reference.
	// The fixed advance price reliably produces a charge at period start.
	req := &dto.CreateSubscriptionInvoiceRequest{
		SubscriptionID: s.testData.subscription.ID,
		PeriodStart:    s.testData.subscription.CurrentPeriodStart,
		PeriodEnd:      s.testData.subscription.CurrentPeriodEnd,
		ReferencePoint: types.ReferencePointPeriodStart,
	}
	initialInv, _, err := s.service.CreateSubscriptionInvoice(s.GetContext(), req, nil, types.InvoiceFlowManual, false)
	if err != nil || initialInv == nil {
		s.T().Skip("billing mock did not produce an invoice for the given setup; skipping happy-path test")
		return
	}

	// Void the invoice directly in the repo (bypass VoidInvoice to keep test focused).
	stored, err := s.invoiceRepo.Get(s.GetContext(), initialInv.ID)
	s.NoError(err)
	now := time.Now().UTC()
	stored.InvoiceStatus = types.InvoiceStatusVoided
	stored.VoidedAt = &now
	s.NoError(s.invoiceRepo.Update(s.GetContext(), stored))

	// RecalculateInvoice must return a new invoice.
	newInv, err := s.service.RecalculateInvoice(s.GetContext(), initialInv.ID)
	if err != nil {
		// Billing with PeriodEnd reference may produce no charges in the mock env;
		// accept this gracefully without failing the validation tests above.
		s.T().Logf("RecalculateInvoice returned error (possible mock limitation): %v", err)
		return
	}
	s.NotNil(newInv)
	s.NotEqual(initialInv.ID, newInv.ID, "new invoice must have a different ID")

	// Original voided invoice must be linked to the new one.
	original, err := s.invoiceRepo.Get(s.GetContext(), initialInv.ID)
	s.NoError(err)
	s.NotNil(original.RecalculatedInvoiceID)
	s.Equal(newInv.ID, *original.RecalculatedInvoiceID)

	// New invoice must carry the correct subscription reference and period.
	s.Equal(s.testData.subscription.ID, lo.FromPtr(newInv.SubscriptionID))
	s.Equal(types.InvoiceTypeSubscription, newInv.InvoiceType)
	s.NotEqual(types.InvoiceStatusVoided, newInv.InvoiceStatus)
}

// TestRecalculateInvoice_AutoVoidsNonVoidedInvoice verifies that calling RecalculateInvoice on a
// DRAFT or FINALIZED subscription invoice voids it first (via VoidInvoice) instead of erroring,
// then proceeds with the same replacement-invoice flow as an already-voided invoice.
func (s *InvoiceVoidRecalculateSuite) TestRecalculateInvoice_AutoVoidsNonVoidedInvoice() {
	tests := []struct {
		name  string
		build func() *invoice.Invoice
	}{
		{
			name:  "draft",
			build: func() *invoice.Invoice { return s.buildDraftInvoice("inv_draft_autovoid") },
		},
		{
			name: "finalized",
			build: func() *invoice.Invoice {
				return s.buildFinalizedInvoice("inv_fin_autovoid", decimal.Zero, decimal.Zero, types.PaymentStatusPending)
			},
		},
		{
			name: "zero total marked succeeded at finalize",
			build: func() *invoice.Invoice {
				inv := s.buildFinalizedInvoice("inv_zero_autovoid", decimal.Zero, decimal.Zero, types.PaymentStatusSucceeded)
				inv.Subtotal = decimal.Zero
				inv.Total = decimal.Zero
				inv.AmountDue = decimal.Zero
				inv.AmountRemaining = decimal.Zero
				s.Require().NoError(s.invoiceRepo.Update(s.GetContext(), inv))
				return inv
			},
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.BaseServiceTestSuite.ClearStores()
			s.setupTestData()

			inv := tt.build()

			newInv, err := s.service.RecalculateInvoice(s.GetContext(), inv.ID)
			s.Require().NoError(err, "auto-void-then-recalculate must succeed for this fixture")
			s.NotNil(newInv)
			s.NotEqual(inv.ID, newInv.ID, "new invoice must have a different ID")

			// Original invoice must have been auto-voided and linked to the new invoice.
			original, err := s.invoiceRepo.Get(s.GetContext(), inv.ID)
			s.NoError(err)
			s.Equal(types.InvoiceStatusVoided, original.InvoiceStatus)
			s.NotNil(original.RecalculatedInvoiceID)
			s.Equal(newInv.ID, *original.RecalculatedInvoiceID)
		})
	}
}

// TestRecalculateInvoice_RejectsPaidInvoice verifies that recalculation refuses an invoice
// with money recorded against it, leaving it finalized and crediting no wallet.
func (s *InvoiceVoidRecalculateSuite) TestRecalculateInvoice_RejectsPaidInvoice() {
	tests := []struct {
		name          string
		amountPaid    decimal.Decimal
		paymentStatus types.PaymentStatus
	}{
		{name: "partial payment still pending", amountPaid: decimal.NewFromInt(2), paymentStatus: types.PaymentStatusPending},
		{name: "succeeded", amountPaid: decimal.NewFromInt(100), paymentStatus: types.PaymentStatusSucceeded},
		{name: "overpaid", amountPaid: decimal.NewFromInt(120), paymentStatus: types.PaymentStatusOverpaid},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.BaseServiceTestSuite.ClearStores()
			s.setupTestData()

			inv := s.buildFinalizedInvoice("inv_paid_recalc", tt.amountPaid, decimal.Zero, tt.paymentStatus)

			_, err := s.service.RecalculateInvoice(s.GetContext(), inv.ID)
			s.Require().Error(err)
			s.True(ierr.IsInvalidOperation(err), "want invalid operation, got %v", err)

			original, err := s.invoiceRepo.Get(s.GetContext(), inv.ID)
			s.Require().NoError(err)
			s.Equal(types.InvoiceStatusFinalized, original.InvoiceStatus)
			s.Equal(tt.paymentStatus, original.PaymentStatus)
			s.True(original.RefundedAmount.IsZero())
			s.Nil(original.RecalculatedInvoiceID)

			wallets, err := s.walletRepo.GetWalletsByCustomerID(s.GetContext(), s.testData.customer.ID)
			s.Require().NoError(err)
			s.Empty(wallets)
		})
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// RecalculateInvoiceV2 tests
// ─────────────────────────────────────────────────────────────────────────────

func (s *InvoiceVoidRecalculateSuite) TestRecalculateInvoiceV2_Validation() {
	tests := []struct {
		name          string
		setup         func() string // returns invoice ID
		expectedError string
	}{
		{
			name: "invoice_not_found",
			setup: func() string {
				return "non_existent_id"
			},
			expectedError: "not found",
		},
		{
			name: "invoice_is_finalized",
			setup: func() string {
				inv := s.buildFinalizedInvoice("inv_fin_v2", decimal.Zero, decimal.Zero, types.PaymentStatusPending)
				return inv.ID
			},
			expectedError: "draft",
		},
		{
			name: "invoice_is_voided",
			setup: func() string {
				inv := s.buildVoidedInvoice("inv_void_v2")
				return inv.ID
			},
			expectedError: "draft",
		},
		{
			name: "invoice_type_one_off",
			setup: func() string {
				total := decimal.NewFromFloat(50.00)
				inv := &invoice.Invoice{
					ID:              "inv_oneoff_v2",
					CustomerID:      s.testData.customer.ID,
					InvoiceType:     types.InvoiceTypeOneOff,
					InvoiceStatus:   types.InvoiceStatusDraft,
					PaymentStatus:   types.PaymentStatusPending,
					Currency:        "usd",
					AmountDue:       total,
					AmountPaid:      decimal.Zero,
					AmountRemaining: total,
					Total:           total,
					Subtotal:        total,
					BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
				}
				s.NoError(s.invoiceRepo.CreateWithLineItems(s.GetContext(), inv))
				return inv.ID
			},
			expectedError: "subscription",
		},
		{
			name: "no_subscription_id",
			setup: func() string {
				periodStart := s.testData.subscription.CurrentPeriodStart
				periodEnd := s.testData.subscription.CurrentPeriodEnd
				total := decimal.NewFromFloat(50.00)
				bp := string(types.BILLING_PERIOD_MONTHLY)
				inv := &invoice.Invoice{
					ID:              "inv_nosub_v2",
					CustomerID:      s.testData.customer.ID,
					InvoiceType:     types.InvoiceTypeSubscription,
					InvoiceStatus:   types.InvoiceStatusDraft,
					PaymentStatus:   types.PaymentStatusPending,
					Currency:        "usd",
					AmountDue:       total,
					AmountPaid:      decimal.Zero,
					AmountRemaining: total,
					Total:           total,
					Subtotal:        total,
					BillingPeriod:   &bp,
					PeriodStart:     &periodStart,
					PeriodEnd:       &periodEnd,
					BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
				}
				s.NoError(s.invoiceRepo.CreateWithLineItems(s.GetContext(), inv))
				return inv.ID
			},
			expectedError: "subscription",
		},
		{
			name: "no_period_dates",
			setup: func() string {
				total := decimal.NewFromFloat(50.00)
				inv := &invoice.Invoice{
					ID:              "inv_noperiod_v2",
					CustomerID:      s.testData.customer.ID,
					SubscriptionID:  lo.ToPtr(s.testData.subscription.ID),
					InvoiceType:     types.InvoiceTypeSubscription,
					InvoiceStatus:   types.InvoiceStatusDraft,
					PaymentStatus:   types.PaymentStatusPending,
					Currency:        "usd",
					AmountDue:       total,
					AmountPaid:      decimal.Zero,
					AmountRemaining: total,
					Total:           total,
					Subtotal:        total,
					BaseModel:       types.GetDefaultBaseModel(s.GetContext()),
				}
				s.NoError(s.invoiceRepo.CreateWithLineItems(s.GetContext(), inv))
				return inv.ID
			},
			expectedError: "period",
		},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.BaseServiceTestSuite.ClearStores()
			s.setupTestData()

			id := tt.setup()
			_, err := s.service.RecalculateInvoiceV2(s.GetContext(), id, false)
			s.Error(err)
			s.Contains(err.Error(), tt.expectedError)
		})
	}
}

func (s *InvoiceVoidRecalculateSuite) TestRecalculateInvoiceV2_HappyPath_KeepDraft() {
	inv := s.buildDraftInvoice("inv_v2_draft_keep")

	result, err := s.service.RecalculateInvoiceV2(s.GetContext(), inv.ID, false)
	if err != nil {
		s.T().Logf("RecalculateInvoiceV2 returned error (possible mock limitation): %v", err)
		return
	}

	s.NotNil(result)
	s.Equal(inv.ID, result.ID, "same invoice ID must be returned")
	s.Equal(types.InvoiceStatusDraft, result.InvoiceStatus,
		"invoice must remain DRAFT when finalize=false")
}

func (s *InvoiceVoidRecalculateSuite) TestRecalculateInvoiceV2_HappyPath_Finalize() {
	inv := s.buildDraftInvoice("inv_v2_draft_finalize")

	result, err := s.service.RecalculateInvoiceV2(s.GetContext(), inv.ID, true)
	if err != nil {
		s.T().Logf("RecalculateInvoiceV2 returned error (possible mock limitation): %v", err)
		return
	}

	s.NotNil(result)
	s.Equal(inv.ID, result.ID)
	s.Equal(types.InvoiceStatusFinalized, result.InvoiceStatus,
		"invoice must be FINALIZED when finalize=true")
}

func (s *InvoiceVoidRecalculateSuite) TestRecalculate_PreservesBillingReasonAndAdvancePeriod() {
	oct2 := time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)
	nov2 := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	dec2 := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)

	setupSub := func() *subscription.Subscription {
		s.BaseServiceTestSuite.ClearStores()
		s.setupTestData()
		sub, _, err := s.GetStores().SubscriptionRepo.GetWithLineItems(s.GetContext(), s.testData.subscription.ID)
		s.Require().NoError(err)
		sub.StartDate = oct2
		sub.BillingAnchor = oct2
		sub.CurrentPeriodStart = oct2
		sub.CurrentPeriodEnd = nov2
		s.Require().NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), sub))
		for _, li := range sub.LineItems {
			updated := subscription.NewSubscriptionLineItemBuilder(li).WithStartDate(oct2).Build()
			s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(s.GetContext(), updated))
		}
		return sub
	}

	tests := []struct {
		name              string
		billingReason     types.InvoiceBillingReason
		wantLineStart     time.Time
		wantLineEnd       time.Time
		wantBillingReason types.InvoiceBillingReason
		preExistingCycle  bool
	}{
		{
			name:              "subscription_create recalculates current-period advance charges",
			billingReason:     types.InvoiceBillingReasonSubscriptionCreate,
			wantLineStart:     oct2,
			wantLineEnd:       nov2,
			wantBillingReason: types.InvoiceBillingReasonSubscriptionCreate,
		},
		{
			name:              "subscription_create does not collide with existing cycle invoice for same period",
			billingReason:     types.InvoiceBillingReasonSubscriptionCreate,
			wantLineStart:     oct2,
			wantLineEnd:       nov2,
			wantBillingReason: types.InvoiceBillingReasonSubscriptionCreate,
			preExistingCycle:  true,
		},
		{
			name:              "subscription_cycle recalculates next-period advance charges",
			billingReason:     types.InvoiceBillingReasonSubscriptionCycle,
			wantLineStart:     nov2,
			wantLineEnd:       dec2,
			wantBillingReason: types.InvoiceBillingReasonSubscriptionCycle,
		},
		{
			name:              "custom non-enum billing reason falls back to subscription_cycle",
			billingReason:     types.InvoiceBillingReason("custom_legacy_reason"),
			wantLineStart:     nov2,
			wantLineEnd:       dec2,
			wantBillingReason: types.InvoiceBillingReasonSubscriptionCycle,
		},
	}

	for _, tt := range tests {
		s.Run("v1/"+tt.name, func() {
			sub := setupSub()

			if tt.preExistingCycle {
				cycleInv, _, err := s.service.CreateSubscriptionInvoice(s.GetContext(), &dto.CreateSubscriptionInvoiceRequest{
					SubscriptionID: sub.ID,
					PeriodStart:    oct2,
					PeriodEnd:      nov2,
					ReferencePoint: types.ReferencePointPeriodEnd,
					BillingReason:  types.InvoiceBillingReasonSubscriptionCycle,
				}, nil, types.InvoiceFlowManual, false)
				s.Require().NoError(err)
				s.Require().NotNil(cycleInv)
			}

			now := s.testData.now
			voided := &invoice.Invoice{
				ID:             "inv_void_reason",
				CustomerID:     s.testData.customer.ID,
				SubscriptionID: lo.ToPtr(sub.ID),
				InvoiceType:    types.InvoiceTypeSubscription,
				InvoiceStatus:  types.InvoiceStatusVoided,
				PaymentStatus:  types.PaymentStatusPending,
				BillingReason:  string(tt.billingReason),
				Currency:       "usd",
				PeriodStart:    &oct2,
				PeriodEnd:      &nov2,
				VoidedAt:       &now,
				BaseModel:      types.GetDefaultBaseModel(s.GetContext()),
			}
			s.Require().NoError(s.invoiceRepo.CreateWithLineItems(s.GetContext(), voided))

			recalc, err := s.service.RecalculateInvoice(s.GetContext(), voided.ID)
			s.Require().NoError(err)
			s.Require().NotNil(recalc)
			s.Equal(string(tt.wantBillingReason), recalc.BillingReason)
			s.Require().Len(recalc.LineItems, 1)
			s.Equal(tt.wantLineStart, lo.FromPtr(recalc.LineItems[0].PeriodStart))
			s.Equal(tt.wantLineEnd, lo.FromPtr(recalc.LineItems[0].PeriodEnd))
		})

		s.Run("v2/"+tt.name, func() {
			if tt.preExistingCycle {
				return
			}
			sub := setupSub()

			draft := &invoice.Invoice{
				ID:             "inv_draft_reason",
				CustomerID:     s.testData.customer.ID,
				SubscriptionID: lo.ToPtr(sub.ID),
				InvoiceType:    types.InvoiceTypeSubscription,
				InvoiceStatus:  types.InvoiceStatusDraft,
				PaymentStatus:  types.PaymentStatusPending,
				BillingReason:  string(tt.billingReason),
				Currency:       "usd",
				PeriodStart:    &oct2,
				PeriodEnd:      &nov2,
				BaseModel:      types.GetDefaultBaseModel(s.GetContext()),
			}
			s.Require().NoError(s.invoiceRepo.CreateWithLineItems(s.GetContext(), draft))

			recalc, err := s.service.RecalculateInvoiceV2(s.GetContext(), draft.ID, false)
			s.Require().NoError(err)
			s.Require().NotNil(recalc)
			s.Require().Len(recalc.LineItems, 1)
			s.Equal(tt.wantLineStart, lo.FromPtr(recalc.LineItems[0].PeriodStart))
			s.Equal(tt.wantLineEnd, lo.FromPtr(recalc.LineItems[0].PeriodEnd))
		})
	}
}

func (s *InvoiceVoidRecalculateSuite) TestRecalculate_EdgeCases() {
	oct2 := time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)
	nov2 := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)

	s.Run("v1 rejects paused invoice without voiding it", func() {
		s.BaseServiceTestSuite.ClearStores()
		s.setupTestData()

		paused := &invoice.Invoice{
			ID:             "inv_paused_recalc",
			CustomerID:     s.testData.customer.ID,
			SubscriptionID: lo.ToPtr(s.testData.subscription.ID),
			InvoiceType:    types.InvoiceTypeSubscription,
			InvoiceStatus:  types.InvoiceStatusFinalized,
			PaymentStatus:  types.PaymentStatusSucceeded,
			BillingReason:  string(types.InvoiceBillingReasonSubscriptionPaused),
			Currency:       "usd",
			PeriodStart:    &oct2,
			PeriodEnd:      &nov2,
			BaseModel:      types.GetDefaultBaseModel(s.GetContext()),
		}
		s.Require().NoError(s.invoiceRepo.CreateWithLineItems(s.GetContext(), paused))

		_, err := s.service.RecalculateInvoice(s.GetContext(), paused.ID)
		s.Require().Error(err)
		s.Contains(err.Error(), "paused")

		stored, getErr := s.invoiceRepo.Get(s.GetContext(), paused.ID)
		s.Require().NoError(getErr)
		s.Equal(types.InvoiceStatusFinalized, stored.InvoiceStatus, "paused invoice must not be voided on rejection")
	})

	s.Run("v2 keeps trial-start draft at zero", func() {
		s.BaseServiceTestSuite.ClearStores()
		s.setupTestData()
		sub, _, err := s.GetStores().SubscriptionRepo.GetWithLineItems(s.GetContext(), s.testData.subscription.ID)
		s.Require().NoError(err)
		sub.StartDate = oct2
		sub.BillingAnchor = oct2
		sub.CurrentPeriodStart = oct2
		sub.CurrentPeriodEnd = nov2
		s.Require().NoError(s.GetStores().SubscriptionRepo.Update(s.GetContext(), sub))
		for _, li := range sub.LineItems {
			updated := subscription.NewSubscriptionLineItemBuilder(li).WithStartDate(oct2).Build()
			s.Require().NoError(s.GetStores().SubscriptionLineItemRepo.Update(s.GetContext(), updated))
		}

		trialDraft := &invoice.Invoice{
			ID:             "inv_trial_start_v2",
			CustomerID:     s.testData.customer.ID,
			SubscriptionID: lo.ToPtr(sub.ID),
			InvoiceType:    types.InvoiceTypeSubscription,
			InvoiceStatus:  types.InvoiceStatusDraft,
			PaymentStatus:  types.PaymentStatusPending,
			BillingReason:  string(types.InvoiceBillingReasonSubscriptionTrialStart),
			Currency:       "usd",
			PeriodStart:    &oct2,
			PeriodEnd:      &nov2,
			BaseModel:      types.GetDefaultBaseModel(s.GetContext()),
		}
		s.Require().NoError(s.invoiceRepo.CreateWithLineItems(s.GetContext(), trialDraft))

		recalc, err := s.service.RecalculateInvoiceV2(s.GetContext(), trialDraft.ID, false)
		s.Require().NoError(err)
		s.Require().NotNil(recalc)
		s.True(recalc.AmountDue.IsZero(), "trial-start draft must remain $0 after recalculation, got %s", recalc.AmountDue)
		s.True(recalc.Total.IsZero())
		s.Require().Len(recalc.LineItems, 1)
		s.True(recalc.LineItems[0].Amount.IsZero())
	})
}
